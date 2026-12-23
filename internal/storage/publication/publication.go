// Package publication owns the Checkpoint commit protocol: it turns a
// Candidate into a Publication by committing Version Tag and Snapshot Layer
// metadata, along with an object and chunks when the Candidate has data.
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

// Candidate is the immutable contents of a Database File's Active Snapshot
// Layer captured for Publication. The storage Manager captures it under its
// lock; the Active Snapshot Layer never crosses this seam. Filename is
// request context carried for error reporting, not Active Snapshot Layer
// state; it may be empty.
type Candidate struct {
	DatabaseFileID uint64
	Filename       string
	Tag            string
	FromWAL        bool
	Data           []byte
	Chunks         []metadata.Chunk
}

// Publication is the committed result of publishing a Candidate: its
// Snapshot Layer, Version Tag, and the request identity that produced it.
type Publication struct {
	SnapshotLayerID uint64
	VersionTagID    uint64
	Tag             string
	FromWAL         bool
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

// reservationKey is the reservation key namespace: WAL Checkpoints share the
// "wal" key; named Publications use "version_tag:"+Version Tag.
func (r request) reservationKey() string {
	if r.fromWAL {
		return "wal"
	}
	return "version_tag:" + r.tag
}

// WAL checkpoints generate a fresh tag on each call, so a retry matches by
// candidate.
func (r request) matches(confirmed Publication, sameCandidate bool) bool {
	if r.fromWAL {
		return confirmed.FromWAL && sameCandidate
	}
	return r.tag == confirmed.Tag
}

// Publisher publishes Candidates using the Checkpoint commit protocol.
// For Candidates with data, it records a Reservation in one transaction, then
// uploads the object and publishes the metadata in a second transaction.
//
// A Publisher is single-threaded by contract: it takes no locks of its own,
// and callers must serialize calls to Publish and Reconcile (the storage
// Manager holds its mutex around both). The object store upload happens
// inside the Publication transaction, under the caller's lock and the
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

// HasUncertainCommit reports whether databaseFileID has an Uncertain Commit
// awaiting Reconciliation. It is a cheap in-memory check.
func (p *Publisher) HasUncertainCommit(databaseFileID uint64) bool {
	_, ok := p.uncertainCommits[databaseFileID]
	return ok
}

// Publish commits a new Publication with its Version Tag and Snapshot Layer.
// With Candidate data, it records a Reservation first and writes the object
// and chunks in the Publication transaction. If a failed Checkpoint reconciled
// the Candidate, a later named Checkpoint can tag the committed contents
// without uploading data.
//
// Publish reconciles any Uncertain Commit for the file first; if that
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
				p.tagCommittedOnRetry[candidate.DatabaseFileID] = true
			}
			if result.Publication != nil && !candidate.FromWAL {
				delete(p.tagCommittedOnRetry, candidate.DatabaseFileID)
			}
			return result, err
		}
	}
}

// publishTransaction reports whether it committed a new Reservation
// and the caller must retry under a fresh transaction before uploading.
func (p *Publisher) publishTransaction(ctx context.Context, candidate Candidate, req request) (retryInNewTransaction bool, result PublishResult, err error) {
	tx, err := p.committer.Begin(ctx)
	if err != nil {
		p.log.Error("Failed to begin transaction", "error", err)
		return false, result, err
	}
	defer tx.Rollback()

	meta := p.meta.WithTx(tx.SQLTx())

	confirmed, err := p.lockAndReconcile(ctx, meta, candidate.DatabaseFileID)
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

	// Check if the Database File has a Head; if so, it is in read-only mode.
	_, headTag, err := meta.GetHeadVersionTag(ctx, candidate.DatabaseFileID)
	if err == nil {
		p.log.Error("Cannot publish file while a Head pins a Snapshot", "filename", candidate.Filename, "databaseFileID", candidate.DatabaseFileID, "tag", headTag)
		return false, result, fmt.Errorf("cannot checkpoint file: %w, use DeleteHead first", &types.ReadOnlyError{Filename: candidate.Filename, Head: headTag})
	}
	if err != types.ErrNotFound {
		p.log.Error("Failed to check Head Version Tag", "databaseFileID", candidate.DatabaseFileID, "error", err)
		return false, result, fmt.Errorf("failed to check Head Version Tag: %w", err)
	}

	_, err = meta.GetVersionTagIDByDatabaseFileAndTag(ctx, candidate.DatabaseFileID, candidate.Tag)
	if err == nil {
		name := candidate.Filename
		if name == "" {
			name = fmt.Sprintf("file %d", candidate.DatabaseFileID)
		}
		p.log.Error("Version Tag already exists for file", "filename", name, "databaseFileID", candidate.DatabaseFileID, "tag", candidate.Tag)
		return false, result, fmt.Errorf("Version Tag %q already exists for file %s", candidate.Tag, name)
	}
	if err != types.ErrNotFound {
		p.log.Error("Failed to check existing Version Tag", "tag", candidate.Tag, "error", err)
		return false, result, fmt.Errorf("failed to check existing Version Tag: %w", err)
	}

	hasData := len(candidate.Data) != 0
	if !hasData && (candidate.FromWAL || candidate.Tag == "" || !p.tagCommittedOnRetry[candidate.DatabaseFileID]) {
		p.log.Warn("No data to publish", "databaseFileID", candidate.DatabaseFileID)
		return false, result, nil
	}

	var reservationID uuid.UUID
	var objectKey string
	if hasData {
		key := metadata.ReservationKey{
			DatabaseFileID: candidate.DatabaseFileID,
			RequestKey:     req.reservationKey(),
			Digest:         req.digest,
		}
		reservationID, err = meta.FindReservation(ctx, key)
		if err == types.ErrNotFound {
			if err := meta.Reserve(ctx, key); err != nil {
				return false, result, fmt.Errorf("failed to reserve Candidate: %w", err)
			}
			if err := tx.Commit(); err != nil {
				return false, result, fmt.Errorf("failed to commit Reservation: %w", err)
			}
			return true, result, nil
		}
		if err != nil {
			return false, result, fmt.Errorf("failed to find Reservation: %w", err)
		}
		objectKey = "snapshot_layers/" + reservationID.String()
	}

	versionTagID, err := meta.InsertVersionTag(ctx, candidate.Tag)
	if err != nil {
		p.log.Error("Failed to insert Version Tag", "tag", candidate.Tag, "error", err)
		return false, result, fmt.Errorf("failed to insert Version Tag: %w", err)
	}

	snapshotLayerID, err := meta.InsertSnapshotLayer(ctx, versionTagID, objectKey)
	if err != nil {
		p.log.Error("Failed to insert Snapshot Layer", "error", err)
		return false, result, err
	}

	if hasData {
		if err := p.objects.PutObject(ctx, objectKey, candidate.Data); err != nil {
			p.log.Error("Failed to upload data to object store", "error", err)
			return false, result, fmt.Errorf("failed to upload data to object store: %w", err)
		}
	}

	err = meta.AddLayerReference(ctx, candidate.DatabaseFileID, snapshotLayerID)
	if err != nil {
		p.log.Error("Failed to add Layer Reference", "error", err)
		return false, result, fmt.Errorf("failed to add Layer Reference: %w", err)
	}

	if hasData {
		chunks, err := rebaseGapChunks(ctx, meta, candidate.DatabaseFileID, candidate.Chunks)
		if err != nil {
			return false, result, err
		}
		for _, c := range chunks {
			if err := meta.InsertChunk(ctx, snapshotLayerID, c); err != nil {
				p.log.Error("Failed to commit Snapshot Layer's chunks", "error", err)
				return false, result, fmt.Errorf("failed to commit Snapshot Layer's chunks: %w", err)
			}
		}

		if err := meta.DeleteReservation(ctx, reservationID); err != nil {
			return false, result, fmt.Errorf("failed to delete Reservation: %w", err)
		}
	}

	published := Publication{SnapshotLayerID: snapshotLayerID, VersionTagID: versionTagID, Tag: req.tag, FromWAL: req.fromWAL}
	err = tx.Commit()
	if err != nil {
		p.uncertainCommits[candidate.DatabaseFileID] = uncertainCommit{
			Publication: published,
			digest:      req.digest,
			chunks:      candidate.Chunks,
		}
		p.log.Error("Failed to commit transaction", "error", err)
		return false, result, fmt.Errorf("failed to commit transaction: %w", err)
	}

	p.log.Debug("Publication successful", "snapshotLayerID", snapshotLayerID, "objectKey", objectKey)

	result.Publication = &published
	return false, result, nil
}

// Reconcile resolves an Uncertain Commit for databaseFileID: it determines
// whether the Publication actually landed. It returns the confirmed
// Publication, or nil if the Uncertain Commit did not land (the caller may
// republish).
func (p *Publisher) Reconcile(ctx context.Context, databaseFileID uint64) (*Publication, error) {
	tx, err := p.committer.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to begin checkpoint reconciliation: %w", err)
	}
	defer tx.Rollback()

	defer tx.Rollback()

	confirmed, err := p.lockAndReconcile(ctx, p.meta.WithTx(tx.SQLTx()), databaseFileID)
	if err != nil || confirmed == nil {
		return nil, err
	}
	return &confirmed.Publication, nil
}

// lockAndReconcile takes the Database File's advisory lock and resolves any
// Uncertain Commit for it. It runs inside the caller's transaction (through the
// WithTx-bound store) and holds the file lock until that transaction ends.
func (p *Publisher) lockAndReconcile(ctx context.Context, meta *metadata.MetadataStore, databaseFileID uint64) (*uncertainCommit, error) {
	if err := meta.LockDatabaseFileForCheckpoint(ctx, databaseFileID); err != nil {
		return nil, err
	}
	uncertain, ok := p.uncertainCommits[databaseFileID]
	if !ok {
		return nil, nil
	}

	// The Snapshot Layer ID distinguishes our commit from another Manager
	// publishing the same reserved Candidate after our transaction rolled back.
	snapshotLayerID, err := meta.GetSnapshotLayerIDByDatabaseFileAndVersionTagID(ctx, databaseFileID, uncertain.VersionTagID)
	if err != nil && err != types.ErrNotFound {
		return nil, fmt.Errorf("failed to reconcile checkpoint: %w", err)
	}
	if snapshotLayerID == uncertain.SnapshotLayerID {
		delete(p.uncertainCommits, databaseFileID)
		return &uncertain, nil
	}
	delete(p.uncertainCommits, databaseFileID)
	return nil, nil
}

// rebaseGapChunks removes from implicit zero-fill gap chunks any range covered
// by the Database File's committed chunks. A gap is staged against the EOF
// observed at write time; committed chunks overlapping it at Publication were therefore
// written after staging and must win over the stale zeros. Explicit chunks are
// kept unchanged.
func rebaseGapChunks(ctx context.Context, meta *metadata.MetadataStore, databaseFileID uint64, chunks []metadata.Chunk) ([]metadata.Chunk, error) {
	rebased := make([]metadata.Chunk, 0, len(chunks))
	for _, c := range chunks {
		if !c.Gap {
			rebased = append(rebased, c)
			continue
		}

		committed, err := meta.VisibleChunks(ctx, databaseFileID, 0, c.DatabaseFileRange, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to load committed chunks for gap rebase: %w", err)
		}
		for _, span := range subtractRanges(c.DatabaseFileRange, committed) {
			snapshotLayerStart := c.SnapshotLayerRange[0] + (span[0] - c.DatabaseFileRange[0])
			rebased = append(rebased, metadata.Chunk{
				SnapshotLayerRange: [2]uint64{snapshotLayerStart, snapshotLayerStart + (span[1] - span[0])},
				DatabaseFileRange:  span,
			})
		}
	}
	return rebased, nil
}

// subtractRanges returns the portions of base not covered by cuts, in order.
func subtractRanges(base [2]uint64, cuts []metadata.Chunk) [][2]uint64 {
	intervals := make([][2]uint64, 0, len(cuts))
	for _, c := range cuts {
		start := max(base[0], c.DatabaseFileRange[0])
		end := min(base[1], c.DatabaseFileRange[1])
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

// candidateDigest identifies a Candidate for Reservation reuse.
//
// PERSISTED FORMAT: this digest is written into Reservation rows in Postgres
// (reservations.candidate_sha256), so any two Managers in a deployment must
// compute it identically — redefining it strands Reservations and silently
// breaks cross-Manager Reservation reuse. See ADR-0001; never change it
// casually.
func candidateDigest(candidate Candidate) [sha256.Size]byte {
	hash := sha256.New()
	var spans [32]byte

	binary.BigEndian.PutUint64(spans[:8], uint64(len(candidate.Data)))
	hash.Write(spans[:8])
	hash.Write(candidate.Data)
	for _, chunk := range candidate.Chunks {
		binary.BigEndian.PutUint64(spans[:8], chunk.SnapshotLayerRange[0])
		binary.BigEndian.PutUint64(spans[8:16], chunk.SnapshotLayerRange[1])
		binary.BigEndian.PutUint64(spans[16:24], chunk.DatabaseFileRange[0])
		binary.BigEndian.PutUint64(spans[24:], chunk.DatabaseFileRange[1])
		hash.Write(spans[:])
	}

	var digest [sha256.Size]byte
	hash.Sum(digest[:0])
	return digest
}
