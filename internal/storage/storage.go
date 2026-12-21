package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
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
)

type objectStore interface {
	// PutObject stores an immutable object or succeeds if it already exists.
	PutObject(ctx context.Context, key string, data []byte) error
	// GetObject returns a slice of data from the given offset up to size bytes.
	// Range is inclusive of the start and the end (i.e. [start, end])
	GetObject(ctx context.Context, key string, dataRange [2]uint64) ([]byte, error)
}

type Manager struct {
	db          *sql.DB
	log         *log.Logger
	mu          sync.RWMutex
	memtable    map[uint64]*activeLayer
	objectStore objectStore
	metaStore   *metadata.MetadataStore
}

type activeLayer struct {
	metadata.Layer
	uncertainCommit *checkpointPublication
}

type checkpointPublication struct {
	layerID   uint64
	versionID uint64
	request   checkpointRequest
}

type checkpointRequest struct {
	version string
	fromWAL bool
}

func (r checkpointRequest) reservationKey() string {
	if r.fromWAL {
		return "wal"
	}
	return "version:" + r.version
}

func (r checkpointRequest) matches(published checkpointRequest) bool {
	if r.fromWAL {
		return published.fromWAL
	}
	return r.version == published.version
}

// NewManager creates (or reloads) a StorageManager using the provided metadataStore.
func NewManager(db *sql.DB, store objectStore, log *log.Logger) *Manager {
	managerLog := log.With()
	managerLog.SetPrefix("💽 storage")

	sm := &Manager{
		db:          db,
		log:         managerLog,
		memtable:    make(map[uint64]*activeLayer),
		objectStore: store,
		metaStore:   metadata.NewMetadataStore(db),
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
	_, _, err = mgr.metaStore.GetHeadVersion(ctx, fileID)
	if err == nil {
		mgr.log.Error("Cannot write to file with head pointing to version", "filename", filename)
		return fmt.Errorf("cannot write to file: %s is in read-only mode because a head is set", filename)
	}
	if err != types.ErrNotFound {
		mgr.log.Error("Failed to check head version", "filename", filename, "error", err)
		return fmt.Errorf("failed to check head version: %w", err)
	}

	if active := mgr.memtable[fileID]; active != nil && active.uncertainCommit != nil {
		if err := mgr.reconcileCheckpointBeforeWrite(ctx, fileID); err != nil {
			return err
		}
	}

	active, exists := mgr.memtable[fileID]
	if !exists {
		active = &activeLayer{Layer: metadata.Layer{
			FileID: fileID,
			Chunks: []metadata.Chunk{},
			Data:   []byte{},
			Active: true,
		}}
		mgr.memtable[fileID] = active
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

		appendActiveChunk(&active.Layer, zeroes, [2]uint64{fileSize, fileSize + bytesToAdd})
	}

	mgr.log.Debug("active layer info", "chunks", len(active.Chunks), "bytes", humanize.Bytes(active.Size))

	appendActiveChunk(&active.Layer, data, [2]uint64{offset, offset + uint64(len(data))})

	return nil
}

// appendActiveChunk appends data to the active layer and records the chunk's
// layer range after the previous chunk's layer end offset.
func appendActiveChunk(activeLayer *metadata.Layer, data []byte, fileRange [2]uint64) {
	var layerStart uint64
	if len(activeLayer.Chunks) > 0 {
		layerStart = activeLayer.Chunks[len(activeLayer.Chunks)-1].LayerRange[1]
	}

	activeLayer.Data = append(activeLayer.Data, data...)
	activeLayer.Chunks = append(activeLayer.Chunks, metadata.Chunk{
		LayerRange: [2]uint64{layerStart, layerStart + uint64(len(data))},
		FileRange:  fileRange,
		Flushed:    false, // since we're writing to the active layer, it's not flushed yet
	})
	activeLayer.Size = layerStart + uint64(len(data))
}

func (mgr *Manager) GetActiveLayerSize(ctx context.Context, fileID uint64) uint64 {
	mgr.mu.RLock() // Read lock is sufficient for reading
	defer mgr.mu.RUnlock()

	activeLayer, exists := mgr.memtable[fileID]
	if !exists {
		return 0
	}
	return activeLayer.Size
}

func (mgr *Manager) GetActiveLayerData(ctx context.Context, fileID uint64) []byte {
	mgr.mu.RLock() // Read lock is sufficient for reading
	defer mgr.mu.RUnlock()

	l, exists := mgr.memtable[fileID]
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

	layerID, _, err := mgr.resolveHeadLayerID(ctx, fileID)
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

	fileID, err := mgr.metaStore.GetFileIDByName(ctx, filename, metadata.WithTx(tx))
	if fileID == 0 {
		mgr.log.Error("File not found", "filename", filename)
		return nil, fmt.Errorf("file not found")
	}
	if err != nil {
		mgr.log.Error("Failed to get file ID", "filename", filename, "error", err)
		return nil, fmt.Errorf("failed to get file ID: %w", err)
	}

	// Check if the file has a head pointer and use that version if available
	versionedLayerID, headVersionTag, err := mgr.resolveHeadLayerID(ctx, fileID, metadata.WithTx(tx))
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

	activeLayer, exists := mgr.memtable[fileID]
	var activeLayerPtr *metadata.Layer
	if exists {
		activeLayerPtr = &activeLayer.Layer
	}

	chunks, err := mgr.metaStore.GetAllOverlappingChunks(ctx, tx, fileID, [2]uint64{offset, offset + size},
		activeLayerPtr, metadata.WithVersionedLayerID(versionedLayerID))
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

	fileID, err := mgr.metaStore.InsertFile(ctx, name)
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

	sourceID, err := mgr.metaStore.GetFileIDByName(ctx, source, metadata.WithTx(tx))
	if err != nil {
		if errors.Is(err, types.ErrNotFound) {
			return fmt.Errorf("source file %q not found", source)
		}
		mgr.log.Error("Failed to get source file ID", "source", source, "error", err)
		return fmt.Errorf("failed to get source file ID: %w", err)
	}

	versionID, err := mgr.metaStore.GetVersionIDByFileAndTag(ctx, tx, sourceID, version)
	if err != nil {
		if errors.Is(err, types.ErrNotFound) {
			return fmt.Errorf("version %q not found for file %s", version, source)
		}
		mgr.log.Error("Failed to resolve source version", "source", source, "version", version, "error", err)
		return fmt.Errorf("failed to resolve version %q: %w", version, err)
	}

	layerID, err := mgr.metaStore.GetLayerIDByFileAndVersionID(ctx, sourceID, versionID, metadata.WithTx(tx))
	if err != nil {
		if errors.Is(err, types.ErrNotFound) {
			return fmt.Errorf("version %q not found for file %s", version, source)
		}
		mgr.log.Error("Failed to resolve source layer", "source", source, "version", version, "error", err)
		return fmt.Errorf("failed to resolve snapshot layer for version %q: %w", version, err)
	}

	targetID, err := mgr.metaStore.InsertFileTx(ctx, tx, target)
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("target file %q already exists", target)
		}
		mgr.log.Error("Failed to create clone target file", "target", target, "error", err)
		return fmt.Errorf("failed to create target file %q: %w", target, err)
	}

	if err := mgr.metaStore.CopyFileSnapshotLayers(ctx, tx, targetID, sourceID, layerID); err != nil {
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

// resolveHeadLayerID returns the head's snapshot layer ID and version tag.
// A zero layer ID means no head is set.
func (mgr *Manager) resolveHeadLayerID(ctx context.Context, fileID uint64, opts ...metadata.QueryOpt) (uint64, string, error) {
	headVersionID, headVersionTag, err := mgr.metaStore.GetHeadVersion(ctx, fileID, opts...)
	if err != nil {
		if err == types.ErrNotFound {
			return 0, "", nil
		}
		return 0, "", fmt.Errorf("failed to check head version: %w", err)
	}

	layerID, err := mgr.metaStore.GetLayerIDByFileAndVersionID(ctx, fileID, headVersionID, opts...)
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
	if activeLayer, exists := mgr.memtable[fileID]; exists && activeLayer != nil {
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
	return mgr.checkpoint(ctx, filename, checkpointRequest{version: version})
}

func (mgr *Manager) CheckpointWAL(ctx context.Context, filename string) error {
	return mgr.checkpoint(ctx, filename, checkpointRequest{version: uuid.NewString(), fromWAL: true})
}

func (mgr *Manager) checkpoint(ctx context.Context, filename string, request checkpointRequest) error {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	for {
		retryInNewTransaction, err := mgr.checkpointTransaction(ctx, filename, request)
		if err != nil || !retryInNewTransaction {
			return err
		}
	}
}

// checkpointTransaction reports whether it committed a new upload reservation
// and the caller must retry under a fresh transaction before uploading.
func (mgr *Manager) checkpointTransaction(ctx context.Context, filename string, request checkpointRequest) (retryInNewTransaction bool, err error) {
	tx, err := mgr.db.BeginTx(ctx, nil)
	if err != nil {
		mgr.log.Error("Failed to begin transaction", "error", err)
		return false, err
	}
	defer tx.Rollback()

	fileID, err := mgr.metaStore.GetFileIDByName(ctx, filename, metadata.WithTx(tx))
	if err != nil {
		if err == types.ErrNotFound {
			mgr.log.Warn("File not found, nothing to checkpoint", "filename", filename)
			return false, nil
		}
		mgr.log.Error("Failed to get file ID", "filename", filename, "error", err)
		return false, fmt.Errorf("failed to get file ID: %w", err)
	}

	published, err := mgr.lockAndReconcileCheckpoint(ctx, tx, fileID)
	if err != nil {
		return false, err
	}
	if published != nil && request.matches(published.request) {
		return false, nil
	}

	// Check if file has a head pointer, if so it's in read-only mode
	_, _, err = mgr.metaStore.GetHeadVersion(ctx, fileID, metadata.WithTx(tx))
	if err == nil {
		mgr.log.Error("Cannot checkpoint file with head pointing to version", "filename", filename)
		return false, fmt.Errorf("cannot checkpoint file: %s is in read-only mode because a head is set, use DeleteHead first", filename)
	} else if err != types.ErrNotFound {
		mgr.log.Error("Failed to check head version", "filename", filename, "error", err)
		return false, fmt.Errorf("failed to check head version: %w", err)
	}

	_, err = mgr.metaStore.GetVersionIDByFileAndTag(ctx, tx, fileID, request.version)
	if err == nil {
		mgr.log.Error("Version tag already exists for file", "filename", filename, "tag", request.version)
		return false, fmt.Errorf("version tag %q already exists for file %s", request.version, filename)
	}
	if err != types.ErrNotFound {
		mgr.log.Error("Failed to check existing version tag", "tag", request.version, "error", err)
		return false, fmt.Errorf("failed to check existing version tag: %w", err)
	}

	active := mgr.memtable[fileID]
	if active == nil || len(active.Data) == 0 {
		mgr.log.Warn("No active layer or data to checkpoint", "filename", filename)
		return false, nil
	}

	key := metadata.CheckpointUploadKey{
		FileID:     fileID,
		RequestKey: request.reservationKey(),
		Digest:     active.checkpointDigest(),
	}
	uploadID, err := mgr.metaStore.FindCheckpointUploadReservation(ctx, tx, key)
	if err == types.ErrNotFound {
		if err := mgr.metaStore.ReserveCheckpointUpload(ctx, tx, key); err != nil {
			return false, fmt.Errorf("failed to reserve checkpoint upload: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("failed to commit checkpoint reservation: %w", err)
		}
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to find checkpoint reservation: %w", err)
	}

	versionID, err := mgr.metaStore.InsertVersion(ctx, tx, request.version)
	if err != nil {
		mgr.log.Error("Failed to insert new version", "tag", request.version, "error", err)
		return false, fmt.Errorf("failed to insert new version: %w", err)
	}

	objectKey := "layers/" + uploadID.String()
	layerID, err := mgr.metaStore.InsertLayer(ctx, tx, versionID, objectKey)
	if err != nil {
		mgr.log.Error("Failed to insert layer", "error", err)
		return false, err
	}

	err = mgr.objectStore.PutObject(ctx, objectKey, active.Data)
	if err != nil {
		mgr.log.Error("Failed to upload data to object store", "error", err)
		return false, fmt.Errorf("failed to upload data to object store: %w", err)
	}

	err = mgr.metaStore.AttachLayerToFile(ctx, tx, fileID, layerID)
	if err != nil {
		mgr.log.Error("Failed to attach layer to file", "error", err)
		return false, fmt.Errorf("failed to attach layer to file: %w", err)
	}

	for _, c := range active.Chunks {
		err = mgr.metaStore.InsertChunk(ctx, layerID, c, metadata.WithTx(tx))
		if err != nil {
			mgr.log.Error("Failed to commit layer's chunks", "error", err)
			return false, fmt.Errorf("failed to commit layer's chunks: %w", err)
		}
	}

	if err := mgr.metaStore.DeleteCheckpointUploadReservation(ctx, tx, uploadID); err != nil {
		return false, fmt.Errorf("failed to delete checkpoint reservation: %w", err)
	}

	err = tx.Commit()
	if err != nil {
		active.uncertainCommit = &checkpointPublication{layerID: layerID, versionID: versionID, request: request}
		mgr.log.Error("Failed to commit transaction", "error", err)
		return false, fmt.Errorf("failed to commit transaction: %w", err)
	}

	delete(mgr.memtable, fileID)

	mgr.log.Debug("Checkpoint successful", "layerID", layerID, "objectKey", objectKey)

	return false, nil
}

func (active *activeLayer) checkpointDigest() [sha256.Size]byte {
	hash := sha256.New()
	var spans [32]byte

	binary.BigEndian.PutUint64(spans[:8], uint64(len(active.Data)))
	hash.Write(spans[:8])
	hash.Write(active.Data)
	for _, chunk := range active.Chunks {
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

func (mgr *Manager) reconcileCheckpointBeforeWrite(ctx context.Context, fileID uint64) error {
	tx, err := mgr.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin checkpoint reconciliation: %w", err)
	}
	defer tx.Rollback()

	_, err = mgr.lockAndReconcileCheckpoint(ctx, tx, fileID)
	return err
}

// lockAndReconcileCheckpoint runs under mgr.mu and holds the file lock until tx ends.
func (mgr *Manager) lockAndReconcileCheckpoint(ctx context.Context, tx *sql.Tx, fileID uint64) (*checkpointPublication, error) {
	if err := mgr.metaStore.LockFileForCheckpoint(ctx, tx, fileID); err != nil {
		return nil, err
	}
	active := mgr.memtable[fileID]
	if active == nil || active.uncertainCommit == nil {
		return nil, nil
	}

	// The version ID distinguishes our commit from another manager publishing
	// the same reserved candidate after our transaction rolled back.
	pending := active.uncertainCommit
	layerID, err := mgr.metaStore.GetLayerIDByFileAndVersionID(ctx, fileID, pending.versionID, metadata.WithTx(tx))
	if err != nil && err != types.ErrNotFound {
		return nil, fmt.Errorf("failed to reconcile checkpoint: %w", err)
	}
	if layerID == pending.layerID {
		delete(mgr.memtable, fileID)
		return pending, nil
	}
	active.uncertainCommit = nil
	return nil, nil
}

// GetAllFiles returns a list of all files in the database
func (mgr *Manager) GetAllFiles(ctx context.Context) ([]sqlc.File, error) {
	return mgr.metaStore.GetAllFiles(ctx)
}

// LoadLayersByFileID delegates to the metadata store
func (mgr *Manager) LoadLayersByFileID(ctx context.Context, fileID uint64, opts ...metadata.QueryOpt) ([]*metadata.Layer, error) {
	return mgr.metaStore.LoadLayersByFileID(ctx, fileID, opts...)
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

	// Get the file ID
	fileID, err := mgr.metaStore.GetFileIDByName(ctx, filename, metadata.WithTx(tx))
	if err != nil {
		mgr.log.Error("Failed to get file ID", "filename", filename, "error", err)
		return fmt.Errorf("failed to get file ID: %w", err)
	}

	versionID, err := mgr.metaStore.GetVersionIDByFileAndTag(ctx, tx, fileID, version)
	if err != nil {
		mgr.log.Error("Failed to resolve version tag", "version", version, "error", err)
		return fmt.Errorf("failed to resolve version tag %q: %w", version, err)
	}

	// Set the head
	err = mgr.metaStore.SetHead(ctx, fileID, versionID, metadata.WithTx(tx))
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
