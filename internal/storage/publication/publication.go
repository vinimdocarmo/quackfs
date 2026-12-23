// Package publication owns the checkpoint commit protocol: it turns a
// Candidate into a Publication by committing version and layer metadata,
// along with an object and chunks when the Candidate has data.
//
// See docs/adr/0001-publication-module-contract.md for the recorded
// constraints: the module is single-threaded by contract, and the candidate
// digest is a persisted wire format.
package publication

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/charmbracelet/log"
	"github.com/google/uuid"
	"github.com/vinimdocarmo/quackfs/db/types"
	"github.com/vinimdocarmo/quackfs/internal/storage/metadata"
)

// Candidate is an immutable snapshot of a file's active layer, eligible for
// publication. The storage Manager snapshots it under its lock; the active
// layer never crosses this seam. Filename is request context carried for
// error reporting, not active-layer state; it may be empty.
type Candidate struct {
	FileID   uint64
	Filename string
	Tag      string
	FromWAL  bool
	Data     []byte
	Chunks   []metadata.Chunk
}

// Publication is the committed result of publishing a Candidate: its layer,
// version, and the request identity that produced it.
type Publication struct {
	LayerID   uint64
	VersionID uint64
	Tag       string
	FromWAL   bool
}

// PublishResult reports the Publication that satisfies the current request.
// CandidateCommitReconciled reports whether this call confirmed an earlier
// commit of the same Candidate, even if the current request fails.
type PublishResult struct {
	Publication               *Publication
	CandidateCommitReconciled bool
}

// ObjectStore is the subset of object storage used by the Publisher.
type ObjectStore interface {
	// PutObject stores an immutable object or succeeds if it already exists.
	PutObject(ctx context.Context, key string, data []byte) error
	// GetObject returns a slice of data from the given offset up to size bytes.
	// Range is inclusive of the start and the end (i.e. [start, end])
	GetObject(ctx context.Context, key string, dataRange [2]uint64) ([]byte, error)
}

// Committer begins the transactions a Publisher runs its protocol in.
type Committer interface {
	// Begin starts a transaction the publisher runs inside.
	Begin(ctx context.Context) (Tx, error)
}

// Tx is a transaction begun by a Committer.
//
// SQLTx exposes the underlying *sql.Tx so the metadata store can bind a
// copy of itself to the transaction via WithTx.
type Tx interface {
	Commit() error
	Rollback() error
	SQLTx() *sql.Tx
}

// NewDBCommitter returns the production Committer backed by a *sql.DB.
func NewDBCommitter(db *sql.DB) Committer {
	return dbCommitter{db: db}
}

type dbCommitter struct {
	db *sql.DB
}

func (c dbCommitter) Begin(ctx context.Context) (Tx, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	return dbTx{tx: tx}, nil
}

// dbTx wraps *sql.Tx so fakes can intercept Commit while the publisher can
// still reach the concrete transaction for metadata store calls.
type dbTx struct {
	tx *sql.Tx
}

func (t dbTx) Commit() error   { return t.tx.Commit() }
func (t dbTx) Rollback() error { return t.tx.Rollback() }
func (t dbTx) SQLTx() *sql.Tx  { return t.tx }

// request is the publication request identity for reservation and reconciliation.
type request struct {
	tag     string
	fromWAL bool
	digest  [sha256.Size]byte
}

type uncertainCommit struct {
	Publication
	digest [sha256.Size]byte
	chunks []metadata.Chunk
}

// The chunk comparison also covers gap flags absent from the digest.
func (u uncertainCommit) matchesCandidate(digest [sha256.Size]byte, chunks []metadata.Chunk) bool {
	return u.digest == digest && slices.Equal(u.chunks, chunks)
}

// reservationKey is the reservation key namespace: WAL checkpoints share the
// "wal" key; tagged versions use "version:"+tag.
func (r request) reservationKey() string {
	if r.fromWAL {
		return "wal"
	}
	return "version:" + r.tag
}

// WAL checkpoints generate a fresh tag on each call, so a retry matches by
// candidate.
func (r request) matches(confirmed Publication, sameCandidate bool) bool {
	if r.fromWAL {
		return confirmed.FromWAL && sameCandidate
	}
	return r.tag == confirmed.Tag
}

// Publisher publishes Candidates using the checkpoint commit protocol.
// For Candidates with data, it reserves the upload in one transaction, then
// uploads the object and publishes the metadata in a second transaction.
//
// A Publisher is single-threaded by contract: it takes no locks of its own,
// and callers must serialize calls to Publish and Reconcile (the storage
// Manager holds its mutex around both). The object store upload happens
// inside the publication transaction, under the caller's lock and the
// Postgres advisory lock, preserving the cross-manager safety argument
// recorded in ADR-0001.
type Publisher struct {
	committer Committer
	meta      *metadata.MetadataStore
	objects   ObjectStore
	log       *log.Logger

	// uncertainCommits records Publications whose commit outcome is unknown
	// (the reply was lost).
	uncertainCommits map[uint64]uncertainCommit

	// A failed request can reconcile and retire the Candidate. The next
	// named checkpoint for that file can tag the committed contents instead.
	tagCommittedOnRetry map[uint64]bool
}

// New creates a Publisher. See the Publisher documentation for the
// single-threaded contract callers must uphold.
func New(committer Committer, metaStore *metadata.MetadataStore, objects ObjectStore, log *log.Logger) *Publisher {
	pubLog := log.With()
	pubLog.SetPrefix("📤 publication")

	return &Publisher{
		committer:           committer,
		meta:                metaStore,
		objects:             objects,
		log:                 pubLog,
		uncertainCommits:    make(map[uint64]uncertainCommit),
		tagCommittedOnRetry: make(map[uint64]bool),
	}
}

// HasUncertainCommit reports whether fileID has an uncertain commit awaiting
// Reconciliation. It is a cheap in-memory check.
func (p *Publisher) HasUncertainCommit(fileID uint64) bool {
	_, ok := p.uncertainCommits[fileID]
	return ok
}

// Publish commits a new version and layer. With Candidate data, it reserves
// an upload first and writes the object and chunks in the publication
// transaction. If a failed checkpoint reconciled the Candidate, a later
// named checkpoint can tag the committed contents without uploading data.
//
// Publish reconciles any uncertain commit for the file first; if that
// publication already satisfies this request, it returns the confirmed
// Publication without publishing again.
//
// A nil Publication with a nil error means the checkpoint was a no-op.
func (p *Publisher) Publish(ctx context.Context, candidate Candidate) (PublishResult, error) {
	req := request{tag: candidate.Tag, fromWAL: candidate.FromWAL, digest: candidateDigest(candidate)}
	var candidateCommitReconciled bool
	for {
		retryInNewTransaction, result, err := p.publishTransaction(ctx, candidate, req)
		candidateCommitReconciled = candidateCommitReconciled || result.CandidateCommitReconciled
		if err != nil || !retryInNewTransaction {
			result.CandidateCommitReconciled = candidateCommitReconciled
			if err != nil && candidateCommitReconciled {
				p.tagCommittedOnRetry[candidate.FileID] = true
			}
			if result.Publication != nil && !candidate.FromWAL {
				delete(p.tagCommittedOnRetry, candidate.FileID)
			}
			return result, err
		}
	}
}

// publishTransaction reports whether it committed a new upload reservation
// and the caller must retry under a fresh transaction before uploading.
func (p *Publisher) publishTransaction(ctx context.Context, candidate Candidate, req request) (retryInNewTransaction bool, result PublishResult, err error) {
	tx, err := p.committer.Begin(ctx)
	if err != nil {
		p.log.Error("Failed to begin transaction", "error", err)
		return false, result, err
	}
	defer tx.Rollback()

	meta := p.meta.WithTx(tx.SQLTx())

	confirmed, err := p.lockAndReconcile(ctx, meta, candidate.FileID)
	if err != nil {
		return false, result, err
	}
	if confirmed != nil {
		result.CandidateCommitReconciled = confirmed.matchesCandidate(req.digest, candidate.Chunks)
		if req.matches(confirmed.Publication, result.CandidateCommitReconciled) {
			result.Publication = &confirmed.Publication
			return false, result, nil
		}
	}

	// Check if file has a head pointer, if so it's in read-only mode
	_, headTag, err := meta.GetHeadVersion(ctx, candidate.FileID)
	if err == nil {
		p.log.Error("Cannot publish file with head pointing to version", "filename", candidate.Filename, "fileID", candidate.FileID, "tag", headTag)
		return false, result, fmt.Errorf("cannot checkpoint file: %w, use DeleteHead first", &types.ReadOnlyError{Filename: candidate.Filename, Head: headTag})
	}
	if err != types.ErrNotFound {
		p.log.Error("Failed to check head version", "fileID", candidate.FileID, "error", err)
		return false, result, fmt.Errorf("failed to check head version: %w", err)
	}

	_, err = meta.GetVersionIDByFileAndTag(ctx, candidate.FileID, candidate.Tag)
	if err == nil {
		name := candidate.Filename
		if name == "" {
			name = fmt.Sprintf("file %d", candidate.FileID)
		}
		p.log.Error("Version tag already exists for file", "filename", name, "fileID", candidate.FileID, "tag", candidate.Tag)
		return false, result, fmt.Errorf("version tag %q already exists for file %s", candidate.Tag, name)
	}
	if err != types.ErrNotFound {
		p.log.Error("Failed to check existing version tag", "tag", candidate.Tag, "error", err)
		return false, result, fmt.Errorf("failed to check existing version tag: %w", err)
	}

	hasData := len(candidate.Data) != 0
	if !hasData && (candidate.FromWAL || candidate.Tag == "" || !p.tagCommittedOnRetry[candidate.FileID]) {
		p.log.Warn("No data to publish", "fileID", candidate.FileID)
		return false, result, nil
	}

	var uploadID uuid.UUID
	var objectKey string
	if hasData {
		key := metadata.CheckpointUploadKey{
			FileID:     candidate.FileID,
			RequestKey: req.reservationKey(),
			Digest:     req.digest,
		}
		uploadID, err = meta.FindCheckpointUploadReservation(ctx, key)
		if err == types.ErrNotFound {
			if err := meta.ReserveCheckpointUpload(ctx, key); err != nil {
				return false, result, fmt.Errorf("failed to reserve checkpoint upload: %w", err)
			}
			if err := tx.Commit(); err != nil {
				return false, result, fmt.Errorf("failed to commit checkpoint reservation: %w", err)
			}
			return true, result, nil
		}
		if err != nil {
			return false, result, fmt.Errorf("failed to find checkpoint reservation: %w", err)
		}
		objectKey = "layers/" + uploadID.String()
	}

	versionID, err := meta.InsertVersion(ctx, candidate.Tag)
	if err != nil {
		p.log.Error("Failed to insert new version", "tag", candidate.Tag, "error", err)
		return false, result, fmt.Errorf("failed to insert new version: %w", err)
	}

	layerID, err := meta.InsertLayer(ctx, versionID, objectKey)
	if err != nil {
		p.log.Error("Failed to insert layer", "error", err)
		return false, result, err
	}

	if hasData {
		if err := p.objects.PutObject(ctx, objectKey, candidate.Data); err != nil {
			p.log.Error("Failed to upload data to object store", "error", err)
			return false, result, fmt.Errorf("failed to upload data to object store: %w", err)
		}
	}

	err = meta.AttachLayerToFile(ctx, candidate.FileID, layerID)
	if err != nil {
		p.log.Error("Failed to attach layer to file", "error", err)
		return false, result, fmt.Errorf("failed to attach layer to file: %w", err)
	}

	if hasData {
		chunks, err := rebaseGapChunks(ctx, meta, candidate.FileID, candidate.Chunks)
		if err != nil {
			return false, result, err
		}
		for _, c := range chunks {
			if err := meta.InsertChunk(ctx, layerID, c); err != nil {
				p.log.Error("Failed to commit layer's chunks", "error", err)
				return false, result, fmt.Errorf("failed to commit layer's chunks: %w", err)
			}
		}

		if err := meta.DeleteCheckpointUploadReservation(ctx, uploadID); err != nil {
			return false, result, fmt.Errorf("failed to delete checkpoint reservation: %w", err)
		}
	}

	published := Publication{LayerID: layerID, VersionID: versionID, Tag: req.tag, FromWAL: req.fromWAL}
	err = tx.Commit()
	if err != nil {
		p.uncertainCommits[candidate.FileID] = uncertainCommit{
			Publication: published,
			digest:      req.digest,
			chunks:      candidate.Chunks,
		}
		p.log.Error("Failed to commit transaction", "error", err)
		return false, result, fmt.Errorf("failed to commit transaction: %w", err)
	}

	p.log.Debug("Publication successful", "layerID", layerID, "objectKey", objectKey)

	result.Publication = &published
	return false, result, nil
}

// Reconcile resolves an uncertain commit for fileID: it determines whether
// the publication actually landed. It returns the confirmed Publication, or
// nil if the uncertain commit did not land (the caller may republish).
func (p *Publisher) Reconcile(ctx context.Context, fileID uint64) (*Publication, error) {
	tx, err := p.committer.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to begin checkpoint reconciliation: %w", err)
	}
	defer tx.Rollback()

	defer tx.Rollback()

	confirmed, err := p.lockAndReconcile(ctx, p.meta.WithTx(tx.SQLTx()), fileID)
	if err != nil || confirmed == nil {
		return nil, err
	}
	return &confirmed.Publication, nil
}

// lockAndReconcile takes the file's advisory lock and resolves any uncertain
// commit for the file. It runs inside the caller's transaction (through the
// WithTx-bound store) and holds the file lock until that transaction ends.
func (p *Publisher) lockAndReconcile(ctx context.Context, meta *metadata.MetadataStore, fileID uint64) (*uncertainCommit, error) {
	if err := meta.LockFileForCheckpoint(ctx, fileID); err != nil {
		return nil, err
	}
	uncertain, ok := p.uncertainCommits[fileID]
	if !ok {
		return nil, nil
	}

	// The layer ID distinguishes our commit from another manager publishing
	// the same reserved candidate after our transaction rolled back.
	layerID, err := meta.GetLayerIDByFileAndVersionID(ctx, fileID, uncertain.VersionID)
	if err != nil && err != types.ErrNotFound {
		return nil, fmt.Errorf("failed to reconcile checkpoint: %w", err)
	}
	if layerID == uncertain.LayerID {
		delete(p.uncertainCommits, fileID)
		return &uncertain, nil
	}
	delete(p.uncertainCommits, fileID)
	return nil, nil
}

// rebaseGapChunks removes from implicit zero-fill gap chunks any range covered
// by the file's committed chunks. A gap is staged against the EOF observed at
// write time; committed chunks overlapping it at publication were therefore
// written after staging and must win over the stale zeros. Explicit chunks are
// kept unchanged.
func rebaseGapChunks(ctx context.Context, meta *metadata.MetadataStore, fileID uint64, chunks []metadata.Chunk) ([]metadata.Chunk, error) {
	rebased := make([]metadata.Chunk, 0, len(chunks))
	for _, c := range chunks {
		if !c.Gap {
			rebased = append(rebased, c)
			continue
		}

		committed, err := meta.VisibleChunks(ctx, fileID, 0, c.FileRange, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to load committed chunks for gap rebase: %w", err)
		}
		for _, span := range subtractRanges(c.FileRange, committed) {
			layerStart := c.LayerRange[0] + (span[0] - c.FileRange[0])
			rebased = append(rebased, metadata.Chunk{
				LayerRange: [2]uint64{layerStart, layerStart + (span[1] - span[0])},
				FileRange:  span,
			})
		}
	}
	return rebased, nil
}

// subtractRanges returns the portions of base not covered by cuts, in order.
func subtractRanges(base [2]uint64, cuts []metadata.Chunk) [][2]uint64 {
	intervals := make([][2]uint64, 0, len(cuts))
	for _, c := range cuts {
		start := max(base[0], c.FileRange[0])
		end := min(base[1], c.FileRange[1])
		if start < end {
			intervals = append(intervals, [2]uint64{start, end})
		}
	}
	slices.SortFunc(intervals, func(a, b [2]uint64) int {
		return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1]))
	})

	var remaining [][2]uint64
	cursor := base[0]
	for _, interval := range intervals {
		if interval[0] > cursor {
			remaining = append(remaining, [2]uint64{cursor, interval[0]})
		}
		cursor = max(cursor, interval[1])
	}
	if cursor < base[1] {
		remaining = append(remaining, [2]uint64{cursor, base[1]})
	}
	return remaining
}

// candidateDigest identifies a Candidate for reservation reuse.
//
// PERSISTED FORMAT: this digest is written into reservation rows in Postgres
// (checkpoint_upload_reservations.candidate_sha256), so any two managers in
// a deployment must compute it identically — redefining it orphans
// reservations and silently breaks cross-manager reservation reuse. See
// ADR-0001; never change it casually.
func candidateDigest(candidate Candidate) [sha256.Size]byte {
	hash := sha256.New()
	var spans [32]byte

	binary.BigEndian.PutUint64(spans[:8], uint64(len(candidate.Data)))
	hash.Write(spans[:8])
	hash.Write(candidate.Data)
	for _, chunk := range candidate.Chunks {
		binary.BigEndian.PutUint64(spans[:8], chunk.LayerRange[0])
		binary.BigEndian.PutUint64(spans[8:16], chunk.LayerRange[1])
		binary.BigEndian.PutUint64(spans[16:24], chunk.FileRange[0])
		binary.BigEndian.PutUint64(spans[24:], chunk.FileRange[1])
		hash.Write(spans[:])
	}

	var digest [sha256.Size]byte
	hash.Sum(digest[:0])
	return digest
}
