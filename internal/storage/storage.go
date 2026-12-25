package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"

	"github.com/charmbracelet/log"
	"github.com/dustin/go-humanize"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/vinimdocarmo/quackfs/db/sqlc"
	"github.com/vinimdocarmo/quackfs/db/types"
	"github.com/vinimdocarmo/quackfs/internal/storage/metadata"
	"github.com/vinimdocarmo/quackfs/internal/storage/snapshotcommit"
)

type objectStore interface {
	// PutObject stores an immutable object or succeeds if it already exists.
	PutObject(ctx context.Context, key string, data []byte) error
	// GetObject returns a slice of data from the given offset up to size bytes.
	// Range is inclusive of the start and the end (i.e. [start, end])
	GetObject(ctx context.Context, key string, dataRange [2]uint64) ([]byte, error)
}

type Manager struct {
	db                   *sql.DB
	queries              *sqlc.Queries
	log                  *log.Logger
	mu                   sync.RWMutex
	activeSnapshotLayers map[uint64]*metadata.SnapshotLayer
	objectStore          objectStore
	metaStore            *metadata.MetadataStore
	snapshotCommitWriter *snapshotcommit.Writer
}

// NewManager creates (or reloads) a StorageManager using the provided metadataStore.
func NewManager(db *sql.DB, store objectStore, log *log.Logger) *Manager {
	managerLog := log.With()
	managerLog.SetPrefix("💽 storage")

	metaStore := metadata.NewMetadataStore(db)

	sm := &Manager{
		db:                   db,
		queries:              sqlc.New(db),
		log:                  managerLog,
		activeSnapshotLayers: make(map[uint64]*metadata.SnapshotLayer),
		objectStore:          store,
		metaStore:            metaStore,
		snapshotCommitWriter: snapshotcommit.New(snapshotcommit.NewDBCommitter(db), metaStore, store, managerLog),
	}

	return sm
}

// WriteFile writes data to the Active Snapshot Layer at the specified offset.
func (mgr *Manager) WriteFile(ctx context.Context, filename string, data []byte, offset uint64) error {
	mgr.mu.Lock()         // Lock before accessing activeSnapshotLayers
	defer mgr.mu.Unlock() // Ensure unlock when function returns

	mgr.log.Debug("Writing data", "filename", filename, "size", len(data), "offset", offset)

	// Get the file ID from the file name
	databaseFileID, err := mgr.metaStore.GetDatabaseFileIDByName(ctx, filename)
	if err != nil {
		mgr.log.Error("Failed to get file ID", "filename", filename, "error", err)
		return fmt.Errorf("failed to get file ID: %w", err)
	}

	// Check if the Database File has a Head; if so, it is in read-only mode.
	_, headTag, err := mgr.metaStore.GetHeadVersionTag(ctx, databaseFileID)
	if err == nil {
		mgr.log.Error("Cannot write to file with a Head pinning a Snapshot", "filename", filename)
		return fmt.Errorf("cannot write to file: %w", &types.ReadOnlyError{Filename: filename, Head: headTag})
	}
	if err != types.ErrNotFound {
		mgr.log.Error("Failed to check Head Version Tag", "filename", filename, "error", err)
		return fmt.Errorf("failed to check Head Version Tag: %w", err)
	}

	if mgr.snapshotCommitWriter.HasUncertainCommit(databaseFileID) {
		confirmed, err := mgr.snapshotCommitWriter.Reconcile(ctx, databaseFileID)
		if err != nil {
			return err
		}
		if confirmed != nil {
			// The Uncertain Commit landed; the stale Active Snapshot Layer must go.
			delete(mgr.activeSnapshotLayers, databaseFileID)
		}
	}

	activeSnapshotLayer, exists := mgr.activeSnapshotLayers[databaseFileID]
	if !exists {
		activeSnapshotLayer = &metadata.SnapshotLayer{
			DatabaseFileID: databaseFileID,
			Chunks:         []metadata.Chunk{},
			Data:           []byte{},
			Active:         true,
		}
		mgr.activeSnapshotLayers[databaseFileID] = activeSnapshotLayer
	}

	fileSize, err := mgr.calcSizeOf(ctx, databaseFileID, 0)
	if err != nil {
		mgr.log.Error("Failed to calculate size of file", "error", err)
		return fmt.Errorf("failed to calculate size of file: %w", err)
	}

	if offset > fileSize {
		// Calculate how many zero bytes to add
		bytesToAdd := offset - fileSize

		// Create a buffer of zero bytes
		zeroes := make([]byte, bytesToAdd)

		appendActiveSnapshotChunk(activeSnapshotLayer, zeroes, [2]uint64{fileSize, fileSize + bytesToAdd}, true)
	}

	mgr.log.Debug("Active Snapshot Layer info", "chunks", len(activeSnapshotLayer.Chunks), "bytes", humanize.Bytes(activeSnapshotLayer.Size))

	appendActiveSnapshotChunk(activeSnapshotLayer, data, [2]uint64{offset, offset + uint64(len(data))}, false)

	return nil
}

// appendActiveSnapshotChunk appends data to the Active Snapshot Layer and
// records the chunk's Snapshot Layer range after the previous chunk's end.
func appendActiveSnapshotChunk(activeSnapshotLayer *metadata.SnapshotLayer, data []byte, databaseFileRange [2]uint64, gap bool) {
	var snapshotLayerStart uint64
	if len(activeSnapshotLayer.Chunks) > 0 {
		snapshotLayerStart = activeSnapshotLayer.Chunks[len(activeSnapshotLayer.Chunks)-1].SnapshotLayerRange[1]
	}

	activeSnapshotLayer.Data = append(activeSnapshotLayer.Data, data...)
	activeSnapshotLayer.Chunks = append(activeSnapshotLayer.Chunks, metadata.Chunk{
		SnapshotLayerRange: [2]uint64{snapshotLayerStart, snapshotLayerStart + uint64(len(data))},
		DatabaseFileRange:  databaseFileRange,
		Committed:          false, // data is in the Active Snapshot Layer
		Gap:                gap,
	})
	activeSnapshotLayer.Size = snapshotLayerStart + uint64(len(data))
}

func (mgr *Manager) GetActiveSnapshotLayerSize(ctx context.Context, databaseFileID uint64) uint64 {
	mgr.mu.RLock() // Read lock is sufficient for reading
	defer mgr.mu.RUnlock()

	activeSnapshotLayer, exists := mgr.activeSnapshotLayers[databaseFileID]
	if !exists {
		return 0
	}
	return activeSnapshotLayer.Size
}

func (mgr *Manager) GetActiveSnapshotLayerData(ctx context.Context, databaseFileID uint64) []byte {
	mgr.mu.RLock() // Read lock is sufficient for reading
	defer mgr.mu.RUnlock()

	activeSnapshotLayer, exists := mgr.activeSnapshotLayers[databaseFileID]
	if !exists {
		return nil
	}

	return slices.Clone(activeSnapshotLayer.Data)
}

func (mgr *Manager) SizeOf(ctx context.Context, filename string) (uint64, error) {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()

	databaseFileID, err := mgr.metaStore.GetDatabaseFileIDByName(ctx, filename)
	if err != nil {
		return 0, err
	}

	snapshotLayerID, _, err := mgr.resolveHeadSnapshotLayerID(ctx, mgr.metaStore, databaseFileID)
	if err != nil {
		return 0, err
	}
	return mgr.calcSizeOf(ctx, databaseFileID, snapshotLayerID)
}

// beginReadSnapshot starts a read-only repeatable-read transaction so every
// statement in a multi-statement read sees one snapshot.
func (mgr *Manager) beginReadSnapshot(ctx context.Context) (*sql.Tx, error) {
	return mgr.db.BeginTx(ctx, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
}

// ReadFile returns a slice of data from the given offset up to size bytes.
// It reads the Head's Snapshot when a Head is set, otherwise the latest Snapshot
// plus any Active Snapshot Layer.
func (mgr *Manager) ReadFile(ctx context.Context, filename string, offset uint64, size uint64) ([]byte, error) {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()

	mgr.log.Debug("reading file",
		"filename", filename,
		"offset", offset,
		"size", size)

	tx, err := mgr.beginReadSnapshot(ctx)
	if err != nil {
		mgr.log.Error("Failed to begin transaction", "error", err)
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}

	defer tx.Rollback()

	meta := mgr.metaStore.WithTx(tx)

	databaseFileID, err := meta.GetDatabaseFileIDByName(ctx, filename)
	if errors.Is(err, types.ErrNotFound) {
		mgr.log.Error("File not found", "filename", filename)
		return nil, types.ErrNotFound
	}
	if err != nil {
		mgr.log.Error("Failed to get file ID", "filename", filename, "error", err)
		return nil, fmt.Errorf("failed to get file ID: %w", err)
	}

	// Check if the Database File has a Head and use its Snapshot when set.
	headSnapshotLayerID, headVersionTag, err := mgr.resolveHeadSnapshotLayerID(ctx, meta, databaseFileID)
	if err != nil {
		mgr.log.Error("Failed to resolve Head Snapshot", "filename", filename, "error", err)
		return nil, err
	}
	if headSnapshotLayerID != 0 {
		mgr.log.Debug("using Head Snapshot for file", "filename", filename, "tag", headVersionTag)
	}

	// File ranges have signed 64-bit bounds in PostgreSQL.
	if size == 0 || offset >= math.MaxInt64 {
		return []byte{}, nil
	}
	size = min(size, math.MaxInt64-offset)

	activeSnapshotLayer, exists := mgr.activeSnapshotLayers[databaseFileID]
	var activeSnapshotLayerPtr *metadata.SnapshotLayer
	if exists {
		activeSnapshotLayerPtr = activeSnapshotLayer
	}

	chunks, err := meta.VisibleChunks(ctx, databaseFileID, headSnapshotLayerID, [2]uint64{offset, offset + size},
		activeSnapshotLayerPtr)
	if err != nil {
		mgr.log.Error("Failed to get Visible Chunks", "error", err)
		return nil, err
	}

	var maxEndOffset uint64
	for _, chunk := range chunks {
		if chunk.DatabaseFileRange[1] > maxEndOffset {
			maxEndOffset = chunk.DatabaseFileRange[1]
		}
	}

	buf := []byte{}
	if maxEndOffset > offset {
		buf = make([]byte, min(size, maxEndOffset-offset))
	}

	for _, chunk := range chunks {
		lo := max(chunk.DatabaseFileRange[0], offset)
		hi := min(chunk.DatabaseFileRange[1], offset+size)
		snapshotLayerStart := chunk.SnapshotLayerRange[0] + lo - chunk.DatabaseFileRange[0]
		chunk.DatabaseFileRange = [2]uint64{lo, hi}
		chunk.SnapshotLayerRange = [2]uint64{snapshotLayerStart, snapshotLayerStart + hi - lo}

		var data []byte

		// This chunk is not in a committed Snapshot Layer yet; its bytes are
		// in the Active Snapshot Layer.
		if !chunk.Committed {
			data = activeSnapshotLayer.Data[chunk.SnapshotLayerRange[0]:chunk.SnapshotLayerRange[1]]
		} else {
			data, err = mgr.getChunkData(ctx, meta, chunk)
			if err != nil {
				mgr.log.Error("Failed to get chunk data", "error", err)
				return nil, fmt.Errorf("failed to get chunk data: %w", err)
			}
		}

		copy(buf[lo-offset:], data)
	}

	if err = tx.Commit(); err != nil {
		mgr.log.Error("Failed to commit transaction", "error", err)
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	if headSnapshotLayerID != 0 {
		mgr.log.Debug("Returning data range from Head Snapshot",
			"offset", offset,
			"size", len(buf),
			"versionTag", headVersionTag)
	} else {
		mgr.log.Debug("Returning data range from unpinned Database File",
			"offset", offset,
			"size", len(buf))
	}

	return buf, nil
}

// InsertDatabaseFile inserts a new Database File into database_files and returns its ID.
func (mgr *Manager) InsertDatabaseFile(ctx context.Context, name string) (uint64, error) {
	mgr.log.Debug("Inserting new file into metadata store", "name", name)

	databaseFileID, err := mgr.queries.InsertDatabaseFile(ctx, name)
	if err != nil {
		mgr.log.Error("Failed to insert new file", "name", name, "error", err)
		return 0, err
	}

	mgr.log.Debug("File inserted successfully", "name", name, "databaseFileID", databaseFileID)
	return databaseFileID, nil
}

// Clone creates a new writable Database File that shares all committed
// Snapshot Layers of the source Snapshot named by the Version Tag.
// It copies only Layer References in a single transaction and never writes to
// the object store. Uncommitted Active Snapshot Layer data and WAL Files are
// not part of a clone.
func (mgr *Manager) Clone(ctx context.Context, source, target, versionTag string) error {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	if err := ValidateDatabaseFilename(target); err != nil {
		return err
	}
	if source == "" {
		return fmt.Errorf("source filename must not be empty")
	}
	if versionTag == "" {
		return fmt.Errorf("Version Tag must not be empty")
	}

	tx, err := mgr.db.BeginTx(ctx, nil)
	if err != nil {
		mgr.log.Error("Failed to begin clone transaction", "error", err)
		return fmt.Errorf("failed to begin transaction: %w", err)
	}

	committed := false
	defer func() {
		if p := recover(); p != nil {
			if rbErr := tx.Rollback(); rbErr != nil && rbErr != sql.ErrTxDone {
				mgr.log.Error("Failed to rollback transaction after panic", "error", rbErr)
			}
			panic(p)
		} else if !committed {
			if rbErr := tx.Rollback(); rbErr != nil && rbErr != sql.ErrTxDone {
				mgr.log.Error("Failed to rollback transaction", "error", rbErr)
			}
		}
	}()

	meta := mgr.metaStore.WithTx(tx)

	sourceID, err := meta.GetDatabaseFileIDByName(ctx, source)
	if err != nil {
		if errors.Is(err, types.ErrNotFound) {
			return fmt.Errorf("source file %q not found", source)
		}
		mgr.log.Error("Failed to get source file ID", "source", source, "error", err)
		return fmt.Errorf("failed to get source file ID: %w", err)
	}

	versionTagID, err := meta.GetVersionTagIDByDatabaseFileAndTag(ctx, sourceID, versionTag)
	if err != nil {
		if errors.Is(err, types.ErrNotFound) {
			return fmt.Errorf("Version Tag %q not found for Database File %s", versionTag, source)
		}
		mgr.log.Error("Failed to resolve source Version Tag", "source", source, "versionTag", versionTag, "error", err)
		return fmt.Errorf("failed to resolve Version Tag %q: %w", versionTag, err)
	}

	snapshotLayerID, err := meta.GetSnapshotLayerIDByDatabaseFileAndVersionTagID(ctx, sourceID, versionTagID)
	if err != nil {
		if errors.Is(err, types.ErrNotFound) {
			return fmt.Errorf("Version Tag %q not found for Database File %s", versionTag, source)
		}
		mgr.log.Error("Failed to resolve source Snapshot Layer", "source", source, "versionTag", versionTag, "error", err)
		return fmt.Errorf("failed to resolve Snapshot Layer for Version Tag %q: %w", versionTag, err)
	}

	targetID, err := mgr.queries.WithTx(tx).InsertDatabaseFile(ctx, target)
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("target file %q already exists", target)
		}
		mgr.log.Error("Failed to create clone target file", "target", target, "error", err)
		return fmt.Errorf("failed to create target file %q: %w", target, err)
	}

	if err := meta.CopyLayerReferences(ctx, targetID, sourceID, snapshotLayerID); err != nil {
		mgr.log.Error("Failed to copy Layer References to clone", "source", source, "target", target, "error", err)
		return fmt.Errorf("failed to copy Layer References: %w", err)
	}

	if err := tx.Commit(); err != nil {
		mgr.log.Error("Failed to commit clone transaction", "error", err)
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	committed = true

	mgr.log.Info("Database File cloned successfully", "source", source, "target", target, "versionTag", versionTag)
	return nil
}

func isUniqueViolation(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "23505"
}

// resolveHeadSnapshotLayerID returns the Head's Snapshot Layer ID and Version
// Tag, resolving the Head against the given store — the pool-backed store, or
// a WithTx-bound copy to resolve inside the caller's transaction.
// A zero Snapshot Layer ID means no Head is set.
func (mgr *Manager) resolveHeadSnapshotLayerID(ctx context.Context, meta *metadata.MetadataStore, databaseFileID uint64) (uint64, string, error) {
	headVersionTagID, headVersionTag, err := meta.GetHeadVersionTag(ctx, databaseFileID)
	if err != nil {
		if err == types.ErrNotFound {
			return 0, "", nil
		}
		return 0, "", fmt.Errorf("failed to check Head Version Tag: %w", err)
	}

	snapshotLayerID, err := meta.GetSnapshotLayerIDByDatabaseFileAndVersionTagID(ctx, databaseFileID, headVersionTagID)
	if err != nil {
		return 0, "", fmt.Errorf("failed to fetch Snapshot Layer for Head Version Tag: %w", err)
	}

	return snapshotLayerID, headVersionTag, nil
}

// calcSizeOf calculates the total byte size of the logical Database File from
// all Snapshot Layers and their chunks, respecting Snapshot Layer order and
// handling overlapping Database File ranges.
//
// File offset →         0    5    10   15   20   25   30   35   40
// Snapshot Layer 3 (newest) ···╔═════╗···╔═══╗··························
// Snapshot Layer 2          ········╔══════════╗·······╔═══════════════╗
// Snapshot Layer 1 (oldest) ╔═══════════════════════════╗···············
//
//									                           ↑
//		      							                       |
//	              							         File size = 44
//
// File size is determined by the highest end offset across all chunks.
//
// The caller must hold mgr.mu for reading or writing.
func (mgr *Manager) calcSizeOf(ctx context.Context, databaseFileID, upToSnapshotLayerID uint64) (uint64, error) {
	highestOffsetCommitted, err := mgr.metaStore.CalcSizeOf(ctx, databaseFileID, upToSnapshotLayerID)
	if err != nil {
		return 0, err
	}

	if upToSnapshotLayerID != 0 {
		return highestOffsetCommitted, nil
	}

	var highestOffsetInActiveSnapshotLayer uint64
	if activeSnapshotLayer, exists := mgr.activeSnapshotLayers[databaseFileID]; exists && activeSnapshotLayer != nil {
		for _, chunk := range activeSnapshotLayer.Chunks {
			if chunk.DatabaseFileRange[1] > highestOffsetInActiveSnapshotLayer {
				highestOffsetInActiveSnapshotLayer = chunk.DatabaseFileRange[1]
			}
		}
	}

	return max(highestOffsetCommitted, highestOffsetInActiveSnapshotLayer), nil
}

// Checkpoint creates a Snapshot Commit from the Active Snapshot Layer. After
// Reconciliation confirms an earlier Snapshot Commit, it can tag the committed
// contents without new writes.
func (mgr *Manager) Checkpoint(ctx context.Context, filename string, versionTag string) error {
	return mgr.checkpoint(ctx, filename, versionTag, false, nil)
}

func (mgr *Manager) CheckpointWAL(ctx context.Context, filename string) error {
	return mgr.checkpoint(ctx, filename, uuid.NewString(), true, nil)
}

// CheckpointWALWithFingerprint creates a WAL Checkpoint for the WAL File
// generation identified by fingerprint, so a later Checkpoint for the same
// generation reconciles to this Snapshot Commit instead of publishing another.
func (mgr *Manager) CheckpointWALWithFingerprint(ctx context.Context, filename string, fingerprint *[sha256.Size]byte) error {
	return mgr.checkpoint(ctx, filename, uuid.NewString(), true, fingerprint)
}

// ClearWALGeneration removes the durable WAL Generation record once its WAL
// File has been unlinked.
func (mgr *Manager) ClearWALGeneration(ctx context.Context, filename string) error {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	databaseFileID, err := mgr.metaStore.GetDatabaseFileIDByName(ctx, filename)
	if err == types.ErrNotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to get file ID: %w", err)
	}
	if err := mgr.metaStore.DeleteWALGeneration(ctx, databaseFileID); err != nil {
		return fmt.Errorf("failed to delete WAL Generation: %w", err)
	}
	return nil
}

// CheckWALWritable checks the Head of a Database File. An orphan WAL File
// has no Head.
func (mgr *Manager) CheckWALWritable(ctx context.Context, dbFilename string) error {
	return checkWALWritable(ctx, mgr.metaStore, dbFilename)
}

func checkWALWritable(ctx context.Context, meta *metadata.MetadataStore, dbFilename string) error {
	databaseFileID, err := meta.GetDatabaseFileIDByName(ctx, dbFilename)
	if err == types.ErrNotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to get file ID: %w", err)
	}

	_, headTag, err := meta.GetHeadVersionTag(ctx, databaseFileID)
	switch err {
	case nil:
		return &types.ReadOnlyError{Filename: dbFilename, Head: headTag}
	case types.ErrNotFound:
		return nil
	default:
		return fmt.Errorf("failed to check Head Version Tag: %w", err)
	}
}

// WithWritableWAL runs a local WAL mutation while a concurrent SetHead on the
// same Database File is excluded. It acquires a PostgreSQL advisory lock keyed
// by the Database File name, re-reads the Head under that lock, and only then
// runs mutate. The transaction is never committed: it exists solely to hold
// the advisory lock, which is released when the transaction is rolled back.
// mutate is therefore a fire-and-forget local operation — it must not take
// mgr.mu and must not call back into Manager.
func (mgr *Manager) WithWritableWAL(ctx context.Context, dbFilename string, mutate func() error) error {
	conn, err := mgr.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("failed to acquire connection for WAL mutation: %w", err)
	}
	defer conn.Close()

	// Cancellation can interrupt the queries, but must not release the lock
	// during a local filesystem syscall. Read the Head after acquiring the lock.
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("failed to begin WAL mutation transaction: %w", err)
	}
	defer tx.Rollback()

	if err := lockWALHead(ctx, tx, dbFilename); err != nil {
		return err
	}
	if err := checkWALWritable(ctx, mgr.metaStore.WithTx(tx), dbFilename); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return mutate()
}

func lockWALHead(ctx context.Context, tx *sql.Tx, dbFilename string) error {
	// Lock by name so an orphan WAL File and a later SetHead use the same key.
	// PostgreSQL's two-integer keys are separate from the Checkpoint advisory locks.
	const namespace = 0x57414c // WAL
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1::integer, hashtext($2))`, namespace, dbFilename)
	if err != nil {
		return fmt.Errorf("failed to lock WAL Head: %w", err)
	}
	return nil
}

func (mgr *Manager) checkpoint(ctx context.Context, filename, tag string, fromWAL bool, walFingerprint *[sha256.Size]byte) error {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	databaseFileID, err := mgr.metaStore.GetDatabaseFileIDByName(ctx, filename)
	if err != nil {
		if err == types.ErrNotFound {
			mgr.log.Warn("File not found, nothing to checkpoint", "filename", filename)
			return nil
		}
		mgr.log.Error("Failed to get file ID", "filename", filename, "error", err)
		return fmt.Errorf("failed to get file ID: %w", err)
	}

	result, err := mgr.snapshotCommitWriter.Commit(ctx, mgr.captureCandidate(databaseFileID, filename, tag, fromWAL, walFingerprint))
	if result.SnapshotCommit != nil || result.CandidateCommitReconciled {
		delete(mgr.activeSnapshotLayers, databaseFileID)
	}
	return err
}

// captureCandidate copies the Database File's Active Snapshot Layer into an
// immutable Candidate. The caller must hold mgr.mu.
func (mgr *Manager) captureCandidate(databaseFileID uint64, filename, tag string, fromWAL bool, walFingerprint *[sha256.Size]byte) snapshotcommit.Candidate {
	activeSnapshotLayer := mgr.activeSnapshotLayers[databaseFileID]
	if activeSnapshotLayer == nil {
		return snapshotcommit.Candidate{
			DatabaseFileID: databaseFileID,
			Filename:       filename,
			Tag:            tag,
			FromWAL:        fromWAL,
			WALFingerprint: walFingerprint,
		}
	}

	return snapshotcommit.Candidate{
		DatabaseFileID: databaseFileID,
		Filename:       filename,
		Tag:            tag,
		FromWAL:        fromWAL,
		WALFingerprint: walFingerprint,
		Data:           slices.Clone(activeSnapshotLayer.Data),
		Chunks:         slices.Clone(activeSnapshotLayer.Chunks),
	}
}

// GetAllDatabaseFiles returns all Database Files.
func (mgr *Manager) GetAllDatabaseFiles(ctx context.Context) ([]sqlc.DatabaseFile, error) {
	return mgr.queries.GetAllDatabaseFiles(ctx)
}

// LoadSnapshotLayersByDatabaseFileID delegates to the metadata store.
func (mgr *Manager) LoadSnapshotLayersByDatabaseFileID(ctx context.Context, databaseFileID uint64) ([]*metadata.SnapshotLayer, error) {
	return mgr.metaStore.LoadSnapshotLayersByDatabaseFileID(ctx, databaseFileID)
}

// getChunkData retrieves chunk data from the object store using range requests.
// Inside a transaction, meta must be its WithTx-bound copy: the pool-backed
// store needs a second connection and parks forever on a capped pool.
func (mgr *Manager) getChunkData(ctx context.Context, meta *metadata.MetadataStore, c metadata.Chunk) ([]byte, error) {
	objectKey, err := meta.GetObjectKey(ctx, c.SnapshotLayerID)
	if err != nil {
		return nil, fmt.Errorf("error retrieving object key: %w", err)
	}

	if objectKey == "" {
		return []byte{}, nil
	}

	snapshotLayerSize := c.SnapshotLayerRange[1] - c.SnapshotLayerRange[0]
	dataRange := [2]uint64{c.SnapshotLayerRange[0], c.SnapshotLayerRange[1] - 1} // Snapshot Layer range is exclusive of the end, but object range is inclusive
	data, err := mgr.objectStore.GetObject(ctx, objectKey, dataRange)
	if err != nil {
		return nil, fmt.Errorf("error retrieving data from object store: %w", err)
	}

	if uint64(len(data)) != snapshotLayerSize {
		return nil, fmt.Errorf("received incorrect number of bytes from object store: got %d, expected %d", len(data), snapshotLayerSize)
	}

	return data, nil
}

// lockDatabaseFileForHeadUpdate takes the advisory lock held from a
// Checkpoint's Head check through its database transaction commit.
func (mgr *Manager) lockDatabaseFileForHeadUpdate(ctx context.Context, meta *metadata.MetadataStore, filename string) (uint64, error) {
	databaseFileID, err := meta.GetDatabaseFileIDByName(ctx, filename)
	if err != nil {
		mgr.log.Error("Failed to get Database File ID", "filename", filename, "error", err)
		return 0, fmt.Errorf("failed to get Database File ID: %w", err)
	}
	if err := meta.LockDatabaseFileForCheckpoint(ctx, databaseFileID); err != nil {
		return 0, err
	}
	return databaseFileID, nil
}

// SetHead pins a Database File to the Snapshot named by the Version Tag.
func (mgr *Manager) SetHead(ctx context.Context, filename string, versionTag string) error {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	tx, err := mgr.db.BeginTx(ctx, nil)
	if err != nil {
		mgr.log.Error("Failed to begin transaction", "error", err)
		return err
	}

	// Setup deferred rollback in case of error or panic
	defer func() {
		if p := recover(); p != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				mgr.log.Error("Failed to rollback transaction after panic", "error", rbErr)
			}
			panic(p)
		} else if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				mgr.log.Error("Failed to rollback transaction", "error", rbErr)
			}
		}
	}()

	if err = lockWALHead(ctx, tx, filename); err != nil {
		return err
	}
	meta := mgr.metaStore.WithTx(tx)

	databaseFileID, err := mgr.lockDatabaseFileForHeadUpdate(ctx, meta, filename)
	if err != nil {
		return err
	}

	versionTagID, err := meta.GetVersionTagIDByDatabaseFileAndTag(ctx, databaseFileID, versionTag)
	if err != nil {
		mgr.log.Error("Failed to resolve Version Tag", "versionTag", versionTag, "error", err)
		return fmt.Errorf("failed to resolve Version Tag %q: %w", versionTag, err)
	}

	// Set the Head
	err = meta.SetHead(ctx, databaseFileID, versionTagID)
	if err != nil {
		mgr.log.Error("Failed to set Head", "filename", filename, "versionTag", versionTag, "error", err)
		return fmt.Errorf("failed to set Head: %w", err)
	}

	err = tx.Commit()
	if err != nil {
		mgr.log.Error("Failed to commit transaction", "error", err)
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	mgr.log.Info("Head set successfully", "filename", filename, "versionTag", versionTag)

	return nil
}

// GetHead gets the Version Tag of the Snapshot the Database File's Head pins.
func (mgr *Manager) GetHead(ctx context.Context, filename string) (string, error) {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()

	// Get the file ID
	databaseFileID, err := mgr.metaStore.GetDatabaseFileIDByName(ctx, filename)
	if err != nil {
		mgr.log.Error("Failed to get file ID", "filename", filename, "error", err)
		return "", fmt.Errorf("failed to get file ID: %w", err)
	}

	// Get the Head Version Tag
	_, versionTag, err := mgr.metaStore.GetHeadVersionTag(ctx, databaseFileID)
	if err != nil {
		if err == types.ErrNotFound {
			mgr.log.Info("No Head set for Database File", "filename", filename)
			return "", nil
		}
		mgr.log.Error("Failed to get Head Version Tag", "filename", filename, "error", err)
		return "", fmt.Errorf("failed to get Head Version Tag: %w", err)
	}

	return versionTag, nil
}

// DeleteHead removes the Head for a Database File.
func (mgr *Manager) DeleteHead(ctx context.Context, filename string) error {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	tx, err := mgr.db.BeginTx(ctx, nil)
	if err != nil {
		mgr.log.Error("Failed to begin transaction", "error", err)
		return err
	}
	defer tx.Rollback()

	meta := mgr.metaStore.WithTx(tx)

	databaseFileID, err := mgr.lockDatabaseFileForHeadUpdate(ctx, meta, filename)
	if err != nil {
		return err
	}

	err = meta.DeleteHead(ctx, databaseFileID)
	if err != nil {
		mgr.log.Error("Failed to delete Head", "filename", filename, "error", err)
		return fmt.Errorf("failed to delete Head: %w", err)
	}

	if err = tx.Commit(); err != nil {
		mgr.log.Error("Failed to commit transaction", "error", err)
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	mgr.log.Info("Head deleted successfully", "filename", filename)

	return nil
}

// GetAllHeads returns all Heads with Database File names and Version Tags.
func (mgr *Manager) GetAllHeads(ctx context.Context) ([]sqlc.GetAllHeadsRow, error) {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()

	heads, err := mgr.metaStore.GetAllHeads(ctx)
	if err != nil {
		mgr.log.Error("Failed to get all Heads", "error", err)
		return nil, fmt.Errorf("failed to get all Heads: %w", err)
	}

	return heads, nil
}

// GetVersionTags returns all Version Tags for a specific Database File.
func (mgr *Manager) GetVersionTags(ctx context.Context, filename string) ([]sqlc.VersionTag, error) {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()

	// Get the file ID
	databaseFileID, err := mgr.metaStore.GetDatabaseFileIDByName(ctx, filename)
	if err != nil {
		mgr.log.Error("Failed to get file ID", "filename", filename, "error", err)
		return nil, fmt.Errorf("failed to get file ID: %w", err)
	}

	// Get all Version Tags for the Database File
	versionTags, err := mgr.metaStore.GetVersionTags(ctx, databaseFileID)
	if err != nil {
		mgr.log.Error("Failed to get Database File Version Tags", "filename", filename, "error", err)
		return nil, fmt.Errorf("failed to get Database File Version Tags: %w", err)
	}

	return versionTags, nil
}

// GetSnapshotHistory returns a Database File's newest-first Version Tags and
// Head Version Tag from one consistent transaction view. The Head Version Tag
// is empty when there is no Head.
func (mgr *Manager) GetSnapshotHistory(ctx context.Context, filename string) ([]sqlc.VersionTag, string, error) {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()

	tx, err := mgr.beginReadSnapshot(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	meta := mgr.metaStore.WithTx(tx)
	databaseFileID, err := meta.GetDatabaseFileIDByName(ctx, filename)
	if err != nil {
		return nil, "", fmt.Errorf("failed to get file ID: %w", err)
	}

	versionTags, err := meta.GetVersionTags(ctx, databaseFileID)
	if err != nil {
		return nil, "", err
	}

	var headTag string
	if len(versionTags) != 0 {
		_, headTag, err = meta.GetHeadVersionTag(ctx, databaseFileID)
		if err != nil && !errors.Is(err, types.ErrNotFound) {
			return nil, "", fmt.Errorf("failed to get Head Version Tag: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, "", fmt.Errorf("failed to commit transaction: %w", err)
	}
	return versionTags, headTag, nil
}

// close closes the database.
func (mgr *Manager) Close() error {
	mgr.log.Debug("Closing metadata store database connection")
	err := mgr.db.Close()
	if err != nil {
		mgr.log.Error("Error closing database connection", "error", err)
	} else {
		mgr.log.Debug("Database connection closed successfully")
	}
	return err
}
