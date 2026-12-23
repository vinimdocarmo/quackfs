package storage

import (
	"context"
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
	"github.com/vinimdocarmo/quackfs/internal/storage/publication"
)

type objectStore interface {
	// PutObject stores an immutable object or succeeds if it already exists.
	PutObject(ctx context.Context, key string, data []byte) error
	// GetObject returns a slice of data from the given offset up to size bytes.
	// Range is inclusive of the start and the end (i.e. [start, end])
	GetObject(ctx context.Context, key string, dataRange [2]uint64) ([]byte, error)
}

type walCheckpointState uint8

const (
	walCheckpointFailed walCheckpointState = iota + 1
	walAdvancedSinceFailedCheckpoint
)

type Manager struct {
	db             *sql.DB
	queries        *sqlc.Queries
	log            *log.Logger
	mu             sync.RWMutex
	activeLayers   map[uint64]*metadata.Layer
	walCheckpoints map[string]walCheckpointState
	objectStore    objectStore
	metaStore      *metadata.MetadataStore
	publisher      *publication.Publisher
}

// NewManager creates (or reloads) a StorageManager using the provided metadataStore.
func NewManager(db *sql.DB, store objectStore, log *log.Logger) *Manager {
	managerLog := log.With()
	managerLog.SetPrefix("💽 storage")

	metaStore := metadata.NewMetadataStore(db)

	sm := &Manager{
		db:             db,
		queries:        sqlc.New(db),
		log:            managerLog,
		activeLayers:   make(map[uint64]*metadata.Layer),
		walCheckpoints: make(map[string]walCheckpointState),
		objectStore:    store,
		metaStore:      metaStore,
		publisher:      publication.New(publication.NewDBCommitter(db), metaStore, store, managerLog),
	}

	return sm
}

// WriteFile writes data to the active layer at the specified offset.
func (mgr *Manager) WriteFile(ctx context.Context, filename string, data []byte, offset uint64) error {
	mgr.mu.Lock()         // Lock before accessing activeLayers
	defer mgr.mu.Unlock() // Ensure unlock when function returns

	mgr.log.Debug("Writing data", "filename", filename, "size", len(data), "offset", offset)

	// Get the file ID from the file name
	fileID, err := mgr.metaStore.GetFileIDByName(ctx, filename)
	if err != nil {
		mgr.log.Error("Failed to get file ID", "filename", filename, "error", err)
		return fmt.Errorf("failed to get file ID: %w", err)
	}

	// Check if file has a head pointer, if so it's in read-only mode
	_, headTag, err := mgr.metaStore.GetHeadVersion(ctx, fileID)
	if err == nil {
		mgr.log.Error("Cannot write to file with head pointing to version", "filename", filename)
		return fmt.Errorf("cannot write to file: %w", &types.ReadOnlyError{Filename: filename, Head: headTag})
	}
	if err != types.ErrNotFound {
		mgr.log.Error("Failed to check head version", "filename", filename, "error", err)
		return fmt.Errorf("failed to check head version: %w", err)
	}

	if mgr.publisher.HasUncertainCommit(fileID) {
		published, err := mgr.publisher.Reconcile(ctx, fileID)
		if err != nil {
			return err
		}
		if published != nil {
			// The uncertain commit landed; the stale active layer must go.
			delete(mgr.activeLayers, fileID)
		}
	}

	active, exists := mgr.activeLayers[fileID]
	if !exists {
		active = &metadata.Layer{
			FileID: fileID,
			Chunks: []metadata.Chunk{},
			Data:   []byte{},
			Active: true,
		}
		mgr.activeLayers[fileID] = active
	}

	fileSize, err := mgr.calcSizeOf(ctx, fileID, 0)
	if err != nil {
		mgr.log.Error("Failed to calculate size of file", "error", err)
		return fmt.Errorf("failed to calculate size of file: %w", err)
	}

	if offset > fileSize {
		// Calculate how many zero bytes to add
		bytesToAdd := offset - fileSize

		// Create a buffer of zero bytes
		zeroes := make([]byte, bytesToAdd)

		appendActiveChunk(active, zeroes, [2]uint64{fileSize, fileSize + bytesToAdd}, true)
	}

	mgr.log.Debug("active layer info", "chunks", len(active.Chunks), "bytes", humanize.Bytes(active.Size))

	appendActiveChunk(active, data, [2]uint64{offset, offset + uint64(len(data))}, false)
	if len(data) > 0 && mgr.walCheckpoints[filename] == walAdvancedSinceFailedCheckpoint {
		mgr.walCheckpoints[filename] = walCheckpointFailed
	}

	return nil
}

// appendActiveChunk appends data to the active layer and records the chunk's
// layer range after the previous chunk's layer end offset.
func appendActiveChunk(activeLayer *metadata.Layer, data []byte, fileRange [2]uint64, gap bool) {
	var layerStart uint64
	if len(activeLayer.Chunks) > 0 {
		layerStart = activeLayer.Chunks[len(activeLayer.Chunks)-1].LayerRange[1]
	}

	activeLayer.Data = append(activeLayer.Data, data...)
	activeLayer.Chunks = append(activeLayer.Chunks, metadata.Chunk{
		LayerRange: [2]uint64{layerStart, layerStart + uint64(len(data))},
		FileRange:  fileRange,
		Flushed:    false, // since we're writing to the active layer, it's not flushed yet
		Gap:        gap,
	})
	activeLayer.Size = layerStart + uint64(len(data))
}

func (mgr *Manager) GetActiveLayerSize(ctx context.Context, fileID uint64) uint64 {
	mgr.mu.RLock() // Read lock is sufficient for reading
	defer mgr.mu.RUnlock()

	activeLayer, exists := mgr.activeLayers[fileID]
	if !exists {
		return 0
	}
	return activeLayer.Size
}

func (mgr *Manager) GetActiveLayerData(ctx context.Context, fileID uint64) []byte {
	mgr.mu.RLock() // Read lock is sufficient for reading
	defer mgr.mu.RUnlock()

	l, exists := mgr.activeLayers[fileID]
	if !exists {
		return nil
	}

	return slices.Clone(l.Data)
}

func (mgr *Manager) SizeOf(ctx context.Context, filename string) (uint64, error) {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()

	fileID, err := mgr.metaStore.GetFileIDByName(ctx, filename)
	if err != nil {
		return 0, err
	}

	layerID, _, err := mgr.resolveHeadLayerID(ctx, mgr.metaStore, fileID)
	if err != nil {
		return 0, err
	}
	return mgr.calcSizeOf(ctx, fileID, layerID)
}

// ReadFile returns a slice of data from the given offset up to size bytes.
// It automatically uses the head version if available, otherwise uses the latest version.
func (mgr *Manager) ReadFile(ctx context.Context, filename string, offset uint64, size uint64) ([]byte, error) {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()

	mgr.log.Debug("reading file",
		"filename", filename,
		"offset", offset,
		"size", size)

	tx, err := mgr.db.BeginTx(ctx, &sql.TxOptions{
		ReadOnly: true,
	})
	if err != nil {
		mgr.log.Error("Failed to begin transaction", "error", err)
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}

	defer tx.Rollback()

	meta := mgr.metaStore.WithTx(tx)

	fileID, err := meta.GetFileIDByName(ctx, filename)
	if fileID == 0 {
		mgr.log.Error("File not found", "filename", filename)
		return nil, fmt.Errorf("file not found")
	}
	if err != nil {
		mgr.log.Error("Failed to get file ID", "filename", filename, "error", err)
		return nil, fmt.Errorf("failed to get file ID: %w", err)
	}

	// Check if the file has a head pointer and use that version if available
	versionedLayerID, headVersionTag, err := mgr.resolveHeadLayerID(ctx, meta, fileID)
	if err != nil {
		mgr.log.Error("Failed to resolve head version", "filename", filename, "error", err)
		return nil, err
	}
	if versionedLayerID != 0 {
		mgr.log.Debug("using head version for file", "filename", filename, "version", headVersionTag)
	}

	// File ranges have signed 64-bit bounds in PostgreSQL.
	if size == 0 || offset >= math.MaxInt64 {
		return []byte{}, nil
	}
	size = min(size, math.MaxInt64-offset)

	activeLayer, exists := mgr.activeLayers[fileID]
	var activeLayerPtr *metadata.Layer
	if exists {
		activeLayerPtr = activeLayer
	}

	chunks, err := meta.VisibleChunks(ctx, fileID, versionedLayerID, [2]uint64{offset, offset + size},
		activeLayerPtr)
	if err != nil {
		mgr.log.Error("Failed to get overlapping chunks", "error", err)
		return nil, err
	}

	var maxEndOffset uint64
	for _, chunk := range chunks {
		if chunk.FileRange[1] > maxEndOffset {
			maxEndOffset = chunk.FileRange[1]
		}
	}

	buf := []byte{}
	if maxEndOffset > offset {
		buf = make([]byte, maxEndOffset-offset)
	}

	for _, chunk := range chunks {
		var bufferPos uint64
		var chunkStartPos uint64
		var dataSize uint64
		var data []byte

		// The layer for this chunk hasn't been flushed to storage yet. It's in the active layer.
		if !chunk.Flushed {
			data = activeLayer.Data[chunk.LayerRange[0]:chunk.LayerRange[1]]
		} else {
			data, err = mgr.getChunkData(ctx, chunk)
			if err != nil {
				mgr.log.Error("Failed to get chunk data", "error", err)
				return nil, fmt.Errorf("failed to get chunk data: %w", err)
			}
		}

		if chunk.FileRange[0] < offset {
			// Chunk starts before the requested offset
			// We only want to copy the portion starting from the requested offset
			chunkStartPos = offset - chunk.FileRange[0]
			bufferPos = 0

			dataSize = uint64(len(data)) - chunkStartPos
		} else {
			bufferPos = chunk.FileRange[0] - offset
			chunkStartPos = 0
			dataSize = uint64(len(data))
		}

		// Calculate the end position in the buffer
		endPos := bufferPos + dataSize

		if endPos <= uint64(len(buf)) {
			copy(buf[bufferPos:endPos], data[chunkStartPos:chunkStartPos+dataSize])
		}
	}

	if uint64(len(buf)) > size {
		buf = buf[:size]
	}

	if err = tx.Commit(); err != nil {
		mgr.log.Error("Failed to commit transaction", "error", err)
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	if versionedLayerID != 0 {
		mgr.log.Debug("Returning data range with head version",
			"offset", offset,
			"size", len(buf),
			"version", headVersionTag)
	} else {
		mgr.log.Debug("Returning data range (latest version)",
			"offset", offset,
			"size", len(buf))
	}

	return buf, nil
}

// InsertFile inserts a new file into the files table and returns its ID.
func (mgr *Manager) InsertFile(ctx context.Context, name string) (uint64, error) {
	mgr.log.Debug("Inserting new file into metadata store", "name", name)

	fileID, err := mgr.queries.InsertFile(ctx, name)
	if err != nil {
		mgr.log.Error("Failed to insert new file", "name", name, "error", err)
		return 0, err
	}

	mgr.log.Debug("File inserted successfully", "name", name, "fileID", fileID)
	return fileID, nil
}

// Clone creates a new writable file that shares all committed snapshot layers
// from source up to and including the requested version. It copies only
// metadata associations in a single transaction and never writes to the object
// store. Uncommitted active data and WAL files are not part of a clone.
func (mgr *Manager) Clone(ctx context.Context, source, target, version string) error {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	if err := ValidateDatabaseFilename(target); err != nil {
		return err
	}
	if source == "" {
		return fmt.Errorf("source filename must not be empty")
	}
	if version == "" {
		return fmt.Errorf("version must not be empty")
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

	sourceID, err := meta.GetFileIDByName(ctx, source)
	if err != nil {
		if errors.Is(err, types.ErrNotFound) {
			return fmt.Errorf("source file %q not found", source)
		}
		mgr.log.Error("Failed to get source file ID", "source", source, "error", err)
		return fmt.Errorf("failed to get source file ID: %w", err)
	}

	versionID, err := meta.GetVersionIDByFileAndTag(ctx, sourceID, version)
	if err != nil {
		if errors.Is(err, types.ErrNotFound) {
			return fmt.Errorf("version %q not found for file %s", version, source)
		}
		mgr.log.Error("Failed to resolve source version", "source", source, "version", version, "error", err)
		return fmt.Errorf("failed to resolve version %q: %w", version, err)
	}

	layerID, err := meta.GetLayerIDByFileAndVersionID(ctx, sourceID, versionID)
	if err != nil {
		if errors.Is(err, types.ErrNotFound) {
			return fmt.Errorf("version %q not found for file %s", version, source)
		}
		mgr.log.Error("Failed to resolve source layer", "source", source, "version", version, "error", err)
		return fmt.Errorf("failed to resolve snapshot layer for version %q: %w", version, err)
	}

	targetID, err := mgr.queries.WithTx(tx).InsertFile(ctx, target)
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("target file %q already exists", target)
		}
		mgr.log.Error("Failed to create clone target file", "target", target, "error", err)
		return fmt.Errorf("failed to create target file %q: %w", target, err)
	}

	if err := meta.CopyFileSnapshotLayers(ctx, targetID, sourceID, layerID); err != nil {
		mgr.log.Error("Failed to copy snapshot layers to clone", "source", source, "target", target, "error", err)
		return fmt.Errorf("failed to copy snapshot layers: %w", err)
	}

	if err := tx.Commit(); err != nil {
		mgr.log.Error("Failed to commit clone transaction", "error", err)
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	committed = true

	mgr.log.Info("File cloned successfully", "source", source, "target", target, "version", version)
	return nil
}

func isUniqueViolation(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "23505"
}

// resolveHeadLayerID returns the head's snapshot layer ID and version tag,
// resolving the head against the given store — the pool-backed store, or a
// WithTx-bound copy to resolve inside the caller's transaction.
// A zero layer ID means no head is set.
func (mgr *Manager) resolveHeadLayerID(ctx context.Context, meta *metadata.MetadataStore, fileID uint64) (uint64, string, error) {
	headVersionID, headVersionTag, err := meta.GetHeadVersion(ctx, fileID)
	if err != nil {
		if err == types.ErrNotFound {
			return 0, "", nil
		}
		return 0, "", fmt.Errorf("failed to check head version: %w", err)
	}

	layerID, err := meta.GetLayerIDByFileAndVersionID(ctx, fileID, headVersionID)
	if err != nil {
		return 0, "", fmt.Errorf("failed to fetch layer for head version: %w", err)
	}

	return layerID, headVersionTag, nil
}

// calcSizeOf calculates the total byte size of the virtual file from all layers and their chunks, respecting layer creation order and handling overlapping file ranges.
//
// File offset →    0    5    10   15   20   25   30   35   40
// Layer 3 (newest) ···╔═════╗···╔═══╗··························
// Layer 2          ········╔══════════╗·······╔═══════════════╗
// Layer 1 (oldest) ╔═══════════════════════════╗···············
//
//									                           ↑
//		      							                       |
//	              							         File size = 44
//
// File size is determined by the highest end offset across all chunks.
//
// The caller must hold mgr.mu for reading or writing.
func (mgr *Manager) calcSizeOf(ctx context.Context, fileID, versionedLayerID uint64) (uint64, error) {
	highestOffsetCommitted, err := mgr.metaStore.CalcSizeOf(ctx, fileID, versionedLayerID)
	if err != nil {
		return 0, err
	}

	if versionedLayerID != 0 {
		return highestOffsetCommitted, nil
	}

	var highestOffsetInActiveLayer uint64
	if activeLayer, exists := mgr.activeLayers[fileID]; exists && activeLayer != nil {
		for _, chunk := range activeLayer.Chunks {
			if chunk.FileRange[1] > highestOffsetInActiveLayer {
				highestOffsetInActiveLayer = chunk.FileRange[1]
			}
		}
	}

	return max(highestOffsetCommitted, highestOffsetInActiveLayer), nil
}

// Checkpoint persists the active layer to storage and creates a new version
func (mgr *Manager) Checkpoint(ctx context.Context, filename string, version string) error {
	return mgr.checkpoint(ctx, filename, version, false)
}

func (mgr *Manager) CheckpointWAL(ctx context.Context, filename string) error {
	return mgr.checkpoint(ctx, filename, uuid.NewString(), true)
}

// RecordWALWrite invalidates a failed checkpoint attempt when its WAL companion changes.
func (mgr *Manager) RecordWALWrite(filename string) {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	if mgr.walCheckpoints[filename] == walCheckpointFailed {
		mgr.walCheckpoints[filename] = walAdvancedSinceFailedCheckpoint
	}
}

func (mgr *Manager) checkpoint(ctx context.Context, filename, tag string, fromWAL bool) (err error) {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	if fromWAL {
		if mgr.walCheckpoints[filename] == walAdvancedSinceFailedCheckpoint {
			return fmt.Errorf("cannot checkpoint %s: WAL advanced after a failed checkpoint without a new database write", filename)
		}
		defer func() {
			if err != nil {
				mgr.walCheckpoints[filename] = walCheckpointFailed
			} else {
				delete(mgr.walCheckpoints, filename)
			}
		}()
	}

	fileID, err := mgr.metaStore.GetFileIDByName(ctx, filename)
	if err != nil {
		if err == types.ErrNotFound {
			mgr.log.Warn("File not found, nothing to checkpoint", "filename", filename)
			return nil
		}
		mgr.log.Error("Failed to get file ID", "filename", filename, "error", err)
		return fmt.Errorf("failed to get file ID: %w", err)
	}

	published, err := mgr.publisher.Publish(ctx, mgr.snapshotCandidate(fileID, filename, tag, fromWAL))
	if err != nil {
		return err
	}
	if published != nil {
		delete(mgr.activeLayers, fileID)
	}

	return nil
}

// snapshotCandidate copies the file's active layer into an immutable
// Candidate. The caller must hold mgr.mu.
func (mgr *Manager) snapshotCandidate(fileID uint64, filename, tag string, fromWAL bool) publication.Candidate {
	active := mgr.activeLayers[fileID]
	if active == nil {
		return publication.Candidate{FileID: fileID, Filename: filename, Tag: tag, FromWAL: fromWAL}
	}

	return publication.Candidate{
		FileID:   fileID,
		Filename: filename,
		Tag:      tag,
		FromWAL:  fromWAL,
		Data:     slices.Clone(active.Data),
		Chunks:   slices.Clone(active.Chunks),
	}
}

// GetAllFiles returns a list of all files in the database
func (mgr *Manager) GetAllFiles(ctx context.Context) ([]sqlc.File, error) {
	return mgr.queries.GetAllFiles(ctx)
}

// LoadLayersByFileID delegates to the metadata store
func (mgr *Manager) LoadLayersByFileID(ctx context.Context, fileID uint64) ([]*metadata.Layer, error) {
	return mgr.metaStore.LoadLayersByFileID(ctx, fileID)
}

// getChunkData retrieves chunk data from the object store using range requests
func (mgr *Manager) getChunkData(ctx context.Context, c metadata.Chunk) ([]byte, error) {
	objectKey, err := mgr.metaStore.GetObjectKey(ctx, c.LayerID)
	if err != nil {
		return nil, fmt.Errorf("error retrieving object key: %w", err)
	}

	if objectKey == "" {
		return []byte{}, nil
	}

	layerSize := c.LayerRange[1] - c.LayerRange[0]
	dataRange := [2]uint64{c.LayerRange[0], c.LayerRange[1] - 1} // layer range is exclusive of the end, but object range is inclusive
	data, err := mgr.objectStore.GetObject(ctx, objectKey, dataRange)
	if err != nil {
		return nil, fmt.Errorf("error retrieving data from object store: %w", err)
	}

	if uint64(len(data)) != layerSize {
		return nil, fmt.Errorf("received incorrect number of bytes from object store: got %d, expected %d", len(data), layerSize)
	}

	return data, nil
}

// SetHead sets the head pointer for a file to a specific version
func (mgr *Manager) SetHead(ctx context.Context, filename string, version string) error {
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

	meta := mgr.metaStore.WithTx(tx)

	// Get the file ID
	fileID, err := meta.GetFileIDByName(ctx, filename)
	if err != nil {
		mgr.log.Error("Failed to get file ID", "filename", filename, "error", err)
		return fmt.Errorf("failed to get file ID: %w", err)
	}

	versionID, err := meta.GetVersionIDByFileAndTag(ctx, fileID, version)
	if err != nil {
		mgr.log.Error("Failed to resolve version tag", "version", version, "error", err)
		return fmt.Errorf("failed to resolve version tag %q: %w", version, err)
	}

	// Set the head
	err = meta.SetHead(ctx, fileID, versionID)
	if err != nil {
		mgr.log.Error("Failed to set head", "filename", filename, "version", version, "error", err)
		return fmt.Errorf("failed to set head: %w", err)
	}

	err = tx.Commit()
	if err != nil {
		mgr.log.Error("Failed to commit transaction", "error", err)
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	mgr.log.Info("Head set successfully", "filename", filename, "version", version)

	return nil
}

// GetHead gets the current version the file head is pointing to
func (mgr *Manager) GetHead(ctx context.Context, filename string) (string, error) {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()

	// Get the file ID
	fileID, err := mgr.metaStore.GetFileIDByName(ctx, filename)
	if err != nil {
		mgr.log.Error("Failed to get file ID", "filename", filename, "error", err)
		return "", fmt.Errorf("failed to get file ID: %w", err)
	}

	// Get the head version
	_, versionTag, err := mgr.metaStore.GetHeadVersion(ctx, fileID)
	if err != nil {
		if err == types.ErrNotFound {
			mgr.log.Info("No head set for file", "filename", filename)
			return "", nil
		}
		mgr.log.Error("Failed to get head version", "filename", filename, "error", err)
		return "", fmt.Errorf("failed to get head version: %w", err)
	}

	return versionTag, nil
}

// DeleteHead removes the head pointer for a file
func (mgr *Manager) DeleteHead(ctx context.Context, filename string) error {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	// Get the file ID
	fileID, err := mgr.metaStore.GetFileIDByName(ctx, filename)
	if err != nil {
		mgr.log.Error("Failed to get file ID", "filename", filename, "error", err)
		return fmt.Errorf("failed to get file ID: %w", err)
	}

	// Delete the head
	err = mgr.metaStore.DeleteHead(ctx, fileID)
	if err != nil {
		mgr.log.Error("Failed to delete head", "filename", filename, "error", err)
		return fmt.Errorf("failed to delete head: %w", err)
	}

	mgr.log.Info("Head deleted successfully", "filename", filename)

	return nil
}

// GetAllHeads returns all head pointers with file names and version tags
func (mgr *Manager) GetAllHeads(ctx context.Context) ([]sqlc.GetAllHeadsRow, error) {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()

	heads, err := mgr.metaStore.GetAllHeads(ctx)
	if err != nil {
		mgr.log.Error("Failed to get all heads", "error", err)
		return nil, fmt.Errorf("failed to get all heads: %w", err)
	}

	return heads, nil
}

// GetFileVersions returns all versions for a specific file
func (mgr *Manager) GetFileVersions(ctx context.Context, filename string) ([]sqlc.Version, error) {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()

	// Get the file ID
	fileID, err := mgr.metaStore.GetFileIDByName(ctx, filename)
	if err != nil {
		mgr.log.Error("Failed to get file ID", "filename", filename, "error", err)
		return nil, fmt.Errorf("failed to get file ID: %w", err)
	}

	// Get all versions for the file
	versions, err := mgr.metaStore.GetFileVersions(ctx, fileID)
	if err != nil {
		mgr.log.Error("Failed to get file versions", "filename", filename, "error", err)
		return nil, fmt.Errorf("failed to get file versions: %w", err)
	}

	return versions, nil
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
