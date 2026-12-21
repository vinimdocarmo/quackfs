// Package publication owns the checkpoint commit protocol: it turns a
// Candidate into a Publication by reserving an upload, writing the object,
// and committing version, layer, and chunk metadata.
//
// See docs/adr/0001-publication-module-contract.md for the recorded
// constraints: the module is single-threaded by contract, and the candidate
// digest is a persisted wire format.
package publication

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"fmt"

	"github.com/charmbracelet/log"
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
// SQLTx exposes the underlying *sql.Tx because the metadata store's API
// needs the concrete transaction for its WithTx and positional-tx calls.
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

// request is the publication request identity: the version tag and whether
// the checkpoint came from a WAL removal.
type request struct {
	tag     string
	fromWAL bool
}

// reservationKey is the reservation key namespace: WAL checkpoints share the
// "wal" key; tagged versions use "version:"+tag.
func (r request) reservationKey() string {
	if r.fromWAL {
		return "wal"
	}
	return "version:" + r.tag
}

// matches reports whether a confirmed publication already satisfies this
// request. Any WAL publication satisfies a WAL request; otherwise the tags
// must be equal.
func (r request) matches(published Publication) bool {
	if r.fromWAL {
		return published.FromWAL
	}
	return r.tag == published.Tag
}

// Publisher publishes Candidates using the checkpoint commit protocol:
// reserve the upload in one transaction, then upload the object and publish
// the metadata in a second transaction, retrying under a fresh transaction
// after a new reservation.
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
	// (the reply was lost). It is the in-memory half of uncertain-commit
	// tracking; the Postgres reservation row is the cross-crash half.
	uncertainCommits map[uint64]Publication
}

// New creates a Publisher. See the Publisher documentation for the
// single-threaded contract callers must uphold.
func New(committer Committer, metaStore *metadata.MetadataStore, objects ObjectStore, log *log.Logger) *Publisher {
	pubLog := log.With()
	pubLog.SetPrefix("📤 publication")

	return &Publisher{
		committer:        committer,
		meta:             metaStore,
		objects:          objects,
		log:              pubLog,
		uncertainCommits: make(map[uint64]Publication),
	}
}

// HasUncertainCommit reports whether fileID has an uncertain commit awaiting
// Reconciliation. It is a cheap in-memory check.
func (p *Publisher) HasUncertainCommit(fileID uint64) bool {
	_, ok := p.uncertainCommits[fileID]
	return ok
}

// Publish publishes the Candidate: it reserves the upload, writes the object,
// and commits version, layer, and chunk metadata in a single transaction.
//
// Publish reconciles any uncertain commit for the file first; if that
// publication already satisfies this request, it returns the confirmed
// Publication without publishing again.
//
// A nil *Publication with a nil error means nothing was published and
// nothing needed to be: the candidate had no data.
func (p *Publisher) Publish(ctx context.Context, candidate Candidate) (*Publication, error) {
	req := request{tag: candidate.Tag, fromWAL: candidate.FromWAL}
	for {
		retryInNewTransaction, published, err := p.publishTransaction(ctx, candidate, req)
		if err != nil || !retryInNewTransaction {
			return published, err
		}
	}
}

// publishTransaction reports whether it committed a new upload reservation
// and the caller must retry under a fresh transaction before uploading.
func (p *Publisher) publishTransaction(ctx context.Context, candidate Candidate, req request) (retryInNewTransaction bool, published *Publication, err error) {
	tx, err := p.committer.Begin(ctx)
	if err != nil {
		p.log.Error("Failed to begin transaction", "error", err)
		return false, nil, err
	}
	defer tx.Rollback()

	sqlTx := tx.SQLTx()

	confirmed, err := p.lockAndReconcile(ctx, sqlTx, candidate.FileID)
	if err != nil {
		return false, nil, err
	}
	if confirmed != nil && req.matches(*confirmed) {
		return false, confirmed, nil
	}

	// Check if file has a head pointer, if so it's in read-only mode
	_, headTag, err := p.meta.GetHeadVersion(ctx, candidate.FileID, metadata.WithTx(sqlTx))
	if err == nil {
		p.log.Error("Cannot publish file with head pointing to version", "filename", candidate.Filename, "fileID", candidate.FileID, "tag", headTag)
		return false, nil, fmt.Errorf("cannot checkpoint file: %w, use DeleteHead first", &types.ReadOnlyError{Filename: candidate.Filename, Head: headTag})
	}
	if err != types.ErrNotFound {
		p.log.Error("Failed to check head version", "fileID", candidate.FileID, "error", err)
		return false, nil, fmt.Errorf("failed to check head version: %w", err)
	}

	_, err = p.meta.GetVersionIDByFileAndTag(ctx, sqlTx, candidate.FileID, candidate.Tag)
	if err == nil {
		name := candidate.Filename
		if name == "" {
			name = fmt.Sprintf("file %d", candidate.FileID)
		}
		p.log.Error("Version tag already exists for file", "filename", name, "fileID", candidate.FileID, "tag", candidate.Tag)
		return false, nil, fmt.Errorf("version tag %q already exists for file %s", candidate.Tag, name)
	}
	if err != types.ErrNotFound {
		p.log.Error("Failed to check existing version tag", "tag", candidate.Tag, "error", err)
		return false, nil, fmt.Errorf("failed to check existing version tag: %w", err)
	}

	if len(candidate.Data) == 0 {
		p.log.Warn("No data to publish", "fileID", candidate.FileID)
		return false, nil, nil
	}

	key := metadata.CheckpointUploadKey{
		FileID:     candidate.FileID,
		RequestKey: req.reservationKey(),
		Digest:     candidateDigest(candidate),
	}
	uploadID, err := p.meta.FindCheckpointUploadReservation(ctx, sqlTx, key)
	if err == types.ErrNotFound {
		if err := p.meta.ReserveCheckpointUpload(ctx, sqlTx, key); err != nil {
			return false, nil, fmt.Errorf("failed to reserve checkpoint upload: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return false, nil, fmt.Errorf("failed to commit checkpoint reservation: %w", err)
		}
		return true, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("failed to find checkpoint reservation: %w", err)
	}

	versionID, err := p.meta.InsertVersion(ctx, sqlTx, candidate.Tag)
	if err != nil {
		p.log.Error("Failed to insert new version", "tag", candidate.Tag, "error", err)
		return false, nil, fmt.Errorf("failed to insert new version: %w", err)
	}

	objectKey := "layers/" + uploadID.String()
	layerID, err := p.meta.InsertLayer(ctx, sqlTx, versionID, objectKey)
	if err != nil {
		p.log.Error("Failed to insert layer", "error", err)
		return false, nil, err
	}

	err = p.objects.PutObject(ctx, objectKey, candidate.Data)
	if err != nil {
		p.log.Error("Failed to upload data to object store", "error", err)
		return false, nil, fmt.Errorf("failed to upload data to object store: %w", err)
	}

	err = p.meta.AttachLayerToFile(ctx, sqlTx, candidate.FileID, layerID)
	if err != nil {
		p.log.Error("Failed to attach layer to file", "error", err)
		return false, nil, fmt.Errorf("failed to attach layer to file: %w", err)
	}

	for _, c := range candidate.Chunks {
		err = p.meta.InsertChunk(ctx, layerID, c, metadata.WithTx(sqlTx))
		if err != nil {
			p.log.Error("Failed to commit layer's chunks", "error", err)
			return false, nil, fmt.Errorf("failed to commit layer's chunks: %w", err)
		}
	}

	if err := p.meta.DeleteCheckpointUploadReservation(ctx, sqlTx, uploadID); err != nil {
		return false, nil, fmt.Errorf("failed to delete checkpoint reservation: %w", err)
	}

	err = tx.Commit()
	if err != nil {
		p.uncertainCommits[candidate.FileID] = Publication{LayerID: layerID, VersionID: versionID, Tag: req.tag, FromWAL: req.fromWAL}
		p.log.Error("Failed to commit transaction", "error", err)
		return false, nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	p.log.Debug("Publication successful", "layerID", layerID, "objectKey", objectKey)

	return false, &Publication{LayerID: layerID, VersionID: versionID, Tag: req.tag, FromWAL: req.fromWAL}, nil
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

	return p.lockAndReconcile(ctx, tx.SQLTx(), fileID)
}

// lockAndReconcile takes the file's advisory lock and resolves any uncertain
// commit for the file. It runs inside the caller's transaction and holds the
// file lock until that transaction ends.
func (p *Publisher) lockAndReconcile(ctx context.Context, tx *sql.Tx, fileID uint64) (*Publication, error) {
	if err := p.meta.LockFileForCheckpoint(ctx, tx, fileID); err != nil {
		return nil, err
	}
	uncertain, ok := p.uncertainCommits[fileID]
	if !ok {
		return nil, nil
	}

	// The layer ID distinguishes our commit from another manager publishing
	// the same reserved candidate after our transaction rolled back.
	layerID, err := p.meta.GetLayerIDByFileAndVersionID(ctx, fileID, uncertain.VersionID, metadata.WithTx(tx))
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
