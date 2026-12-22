package metadata

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/vinimdocarmo/quackfs/db/sqlc"
	"github.com/vinimdocarmo/quackfs/db/types"
)

// Chunk holds information about where data was written in the layer data
type Chunk struct {
	LayerID    uint64    // 0 if flushed is false
	Flushed    bool      // whether the chunk metadata has been persisted to the database
	LayerRange [2]uint64 // Range within a layer as an array of two integers
	FileRange  [2]uint64 // Range within the virtual file as an array of two integers
	// Gap is true only for an active-layer chunk holding implicit zero fill
	// before a sparse write. It is never persisted.
	Gap bool
}

// Layer represents a snapshot layer.
// When Active is true it means that the layer is currently in memory
// and not yet persisted to storage. The active layer is the layer where
// data written is stored.
//
// On DuckDB CHECKPOINT, the WAL file is removed which will trigger a
// Manager.CheckpointWAL() call. The active layer, its data and its chunks
// are persisted to storage. The active layer is then reset to a new empty
// layer and the cycle continues.
//
// data is always written in a append-only fashion. The writes are their offsets
// are stored in the chunks metadata. Which write will be represented by a
// chunkMetadata.
type Layer struct {
	ID        uint64
	FileID    uint64
	Active    bool // whether or not it is the current active layer (memory resident)
	VersionID uint64
	Tag       string
	Chunks    []Chunk
	Size      uint64
	Data      []byte
	ObjectKey string
}

// MetadataStore reads and writes the filesystem's metadata. Methods run
// against the pool the store was created with, or — on a copy returned by
// WithTx — inside that transaction.
type MetadataStore struct {
	queries *sqlc.Queries
}

func NewMetadataStore(db *sql.DB) *MetadataStore {
	return &MetadataStore{
		queries: sqlc.New(db),
	}
}

// WithTx returns a copy of the store bound to tx: every method the copy
// runs executes inside the transaction. Like sqlc's WithTx, the copy is
// meant to live within a single transaction's lexical scope; the receiver
// is left untouched and keeps using the pool.
func (ms *MetadataStore) WithTx(tx *sql.Tx) *MetadataStore {
	return &MetadataStore{
		queries: ms.queries.WithTx(tx),
	}
}

func (ms *MetadataStore) GetFileIDByName(ctx context.Context, name string) (uint64, error) {
	fileID, err := ms.queries.GetFileIDByName(ctx, name)
	if err != nil {
		if err == sql.ErrNoRows {
			return 0, types.ErrNotFound
		}
		return 0, err
	}

	return fileID, nil
}

// CalcSizeOf calculates the total byte size of the DuckDB database file.
// When versionedLayerID is non-zero, only chunks in layers up to and including
// that layer are considered.
func (ms *MetadataStore) CalcSizeOf(ctx context.Context, fileID, versionedLayerID uint64) (uint64, error) {
	fileSize, err := ms.queries.CalcFileSize(ctx, sqlc.CalcFileSizeParams{
		VersionedLayerID: int64(versionedLayerID),
		FileID:           fileID,
	})

	if err != nil {
		// If the file has no chunks, its size is 0
		if err == sql.ErrNoRows {
			return 0, nil
		}
		return 0, err
	}

	return uint64(fileSize), nil
}

func (ms *MetadataStore) InsertChunk(ctx context.Context, layerID uint64, c Chunk) error {
	layerRange := types.Range(c.LayerRange)
	fileRange := types.Range(c.FileRange)

	params := sqlc.InsertChunkParams{
		SnapshotLayerID: layerID,
		LayerRange:      layerRange,
		FileRange:       fileRange,
	}

	err := ms.queries.InsertChunk(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to insert chunk: %w", err)
	}

	return nil
}

func (ms *MetadataStore) LoadLayersByFileID(ctx context.Context, fileID uint64) ([]*Layer, error) {
	rows, err := ms.queries.GetLayersByFileID(ctx, fileID)
	if err != nil {
		return nil, err
	}

	var layers []*Layer

	for _, row := range rows {
		layer := &Layer{
			ID:        row.ID,
			FileID:    row.FileID,
			VersionID: row.VersionID,
			Tag:       row.Tag,
			ObjectKey: row.ObjectKey,
		}
		layers = append(layers, layer)
	}

	return layers, nil
}

func (ms *MetadataStore) InsertVersion(ctx context.Context, version string) (uint64, error) {
	versionID, err := ms.queries.InsertVersion(ctx, version)
	if err != nil {
		return 0, fmt.Errorf("failed to insert new version: %w", err)
	}
	return versionID, nil
}

func (ms *MetadataStore) InsertLayer(ctx context.Context, versionID uint64, objectKey string) (uint64, error) {
	layerID, err := ms.queries.InsertLayer(ctx, sqlc.InsertLayerParams{
		VersionID: versionID,
		ObjectKey: objectKey,
	})
	if err != nil {
		return 0, fmt.Errorf("failed to insert layer: %w", err)
	}
	return layerID, nil
}

type CheckpointUploadKey struct {
	FileID     uint64
	RequestKey string
	Digest     [sha256.Size]byte
}

func (ms *MetadataStore) FindCheckpointUploadReservation(ctx context.Context, key CheckpointUploadKey) (uuid.UUID, error) {
	uploadID, err := ms.queries.FindCheckpointUploadReservation(ctx, sqlc.FindCheckpointUploadReservationParams{
		FileID:          int64(key.FileID),
		RequestKey:      key.RequestKey,
		CandidateSha256: key.Digest[:],
	})
	if err == sql.ErrNoRows {
		return uuid.Nil, types.ErrNotFound
	}
	return uploadID, err
}

func (ms *MetadataStore) ReserveCheckpointUpload(ctx context.Context, key CheckpointUploadKey) error {
	return ms.queries.ReserveCheckpointUpload(ctx, sqlc.ReserveCheckpointUploadParams{
		UploadID:        uuid.New(),
		FileID:          int64(key.FileID),
		RequestKey:      key.RequestKey,
		CandidateSha256: key.Digest[:],
	})
}

func (ms *MetadataStore) DeleteCheckpointUploadReservation(ctx context.Context, uploadID uuid.UUID) error {
	return ms.queries.DeleteCheckpointUploadReservation(ctx, uploadID)
}

func (ms *MetadataStore) LockFileForCheckpoint(ctx context.Context, fileID uint64) error {
	err := ms.queries.LockFileForCheckpoint(ctx, int64(fileID))
	if err != nil {
		return fmt.Errorf("failed to lock file for checkpoint: %w", err)
	}
	return nil
}

func (ms *MetadataStore) AttachLayerToFile(ctx context.Context, fileID uint64, layerID uint64) error {
	err := ms.queries.AttachLayerToFile(ctx, sqlc.AttachLayerToFileParams{
		FileID:          fileID,
		SnapshotLayerID: layerID,
	})
	if err != nil {
		return fmt.Errorf("failed to attach layer to file: %w", err)
	}
	return nil
}

func (ms *MetadataStore) CopyFileSnapshotLayers(ctx context.Context, targetFileID, sourceFileID, upToLayerID uint64) error {
	err := ms.queries.CopyFileSnapshotLayers(ctx, sqlc.CopyFileSnapshotLayersParams{
		TargetFileID: int64(targetFileID),
		SourceFileID: int64(sourceFileID),
		UpToLayerID:  int64(upToLayerID),
	})
	if err != nil {
		return fmt.Errorf("failed to copy snapshot layers: %w", err)
	}
	return nil
}

func (ms *MetadataStore) GetVersionIDByFileAndTag(ctx context.Context, fileID uint64, tag string) (uint64, error) {
	versionID, err := ms.queries.GetVersionIDByFileAndTag(ctx, sqlc.GetVersionIDByFileAndTagParams{
		FileID: fileID,
		Tag:    tag,
	})
	if err != nil {
		if err == sql.ErrNoRows {
			return 0, types.ErrNotFound
		}
		return 0, fmt.Errorf("failed to get version by file and tag: %w", err)
	}
	return versionID, nil
}

func (ms *MetadataStore) GetObjectKey(ctx context.Context, layerID uint64) (string, error) {
	objectKey, err := ms.queries.GetObjectKey(ctx, layerID)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", fmt.Errorf("error retrieving object key: %w", err)
	}
	return objectKey, nil
}

// GetLayerIDByFileAndVersionID resolves the snapshot layer attached to a file
// for the given version without loading the layer's chunks.
func (ms *MetadataStore) GetLayerIDByFileAndVersionID(ctx context.Context, fileID, versionID uint64) (uint64, error) {
	layerID, err := ms.queries.GetLayerIDByFileAndVersionID(ctx, sqlc.GetLayerIDByFileAndVersionIDParams{
		FileID:    fileID,
		VersionID: versionID,
	})
	if err != nil {
		if err == sql.ErrNoRows {
			return 0, types.ErrNotFound
		}
		return 0, fmt.Errorf("failed to get layer by file and version: %w", err)
	}

	return layerID, nil
}

// ParseRange parses strings of the form "[start, end)" into two uint64 values
func ParseRange(rg string) (uint64, uint64, error) {
	parts := strings.Split(strings.Trim(rg, "[)"), ",")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid range format: %s", rg)
	}

	start, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil {
		return 0, 0, err
	}

	end, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return 0, 0, err
	}

	return start, end, nil
}

// RangesOverlap checks if two ranges [start1, end1) and [start2, end2) overlap
func RangesOverlap(range1 [2]uint64, range2 [2]uint64) bool {
	return range1[0] < range2[1] && range2[0] < range1[1]
}

// Helper function to convert chunk row data into a Chunk struct
func toChunk(layerID uint64, layerRange types.Range, fileRange types.Range, flushed bool) Chunk {
	return Chunk{
		LayerID:    layerID,
		Flushed:    flushed,
		LayerRange: [2]uint64(layerRange),
		FileRange:  [2]uint64(fileRange),
	}
}

// getOverlappingChunks retrieves chunks that overlap with a specific range for a file
func (ms *MetadataStore) getOverlappingChunks(ctx context.Context, fileID uint64, offsetRange [2]uint64, versionedLayerID uint64) ([]Chunk, error) {
	var chunks []Chunk

	params := sqlc.GetOverlappingChunksWithVersionParams{
		VersionedLayerID: int64(versionedLayerID),
		FileID:           fileID,
		Range:            types.Range(offsetRange),
	}
	rows, err := ms.queries.GetOverlappingChunksWithVersion(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("failed to query chunks with version: %w", err)
	}

	for _, row := range rows {
		chunk := toChunk(row.SnapshotLayerID, row.LayerRange, row.FileRange, true)
		chunks = append(chunks, chunk)
	}

	return chunks, nil
}

// VisibleChunks returns the chunks that make up a file's visible contents in
// the requested range: all chunks in Snapshot Layers up to and including
// upToLayerID. An upToLayerID of 0 means unversioned — every snapshot layer
// is visible, plus the Active Layer's chunks; a non-zero upToLayerID bounds
// the read to that layer and excludes the Active Layer.
func (ms *MetadataStore) VisibleChunks(ctx context.Context, fileID uint64, upToLayerID uint64, offsetRange [2]uint64, activeLayer *Layer) ([]Chunk, error) {
	chunks, err := ms.getOverlappingChunks(ctx, fileID, offsetRange, upToLayerID)
	if err != nil {
		return nil, err
	}

	if activeLayer != nil && upToLayerID == 0 {
		for _, chunk := range activeLayer.Chunks {
			if RangesOverlap(chunk.FileRange, offsetRange) {
				chunks = append(chunks, chunk)
			}
		}
	}

	return chunks, nil
}

// SetHead sets the head pointer for a file to a specific version
func (ms *MetadataStore) SetHead(ctx context.Context, fileID uint64, versionID uint64) error {
	err := ms.queries.SetHead(ctx, sqlc.SetHeadParams{
		FileID:    fileID,
		VersionID: versionID,
	})
	if err != nil {
		return fmt.Errorf("failed to set head: %w", err)
	}
	return nil
}

// GetHeadVersion gets the current version the file head is pointing to
func (ms *MetadataStore) GetHeadVersion(ctx context.Context, fileID uint64) (uint64, string, error) {
	version, err := ms.queries.GetHeadVersion(ctx, fileID)
	if err != nil {
		if err == sql.ErrNoRows {
			return 0, "", types.ErrNotFound
		}
		return 0, "", err
	}
	return version.VersionID, version.VersionTag, nil
}

// DeleteHead removes the head pointer for a file
func (ms *MetadataStore) DeleteHead(ctx context.Context, fileID uint64) error {
	err := ms.queries.DeleteHead(ctx, fileID)
	if err != nil {
		return fmt.Errorf("failed to delete head: %w", err)
	}
	return nil
}

// GetAllHeads returns all head pointers
func (ms *MetadataStore) GetAllHeads(ctx context.Context) ([]sqlc.GetAllHeadsRow, error) {
	rows, err := ms.queries.GetAllHeads(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get all heads: %w", err)
	}
	return rows, nil
}

// GetFileVersions returns all versions for a specific file ID
func (ms *MetadataStore) GetFileVersions(ctx context.Context, fileID uint64) ([]sqlc.Version, error) {
	versions, err := ms.queries.GetFileVersions(ctx, fileID)
	if err != nil {
		return nil, fmt.Errorf("failed to get file versions: %w", err)
	}

	return versions, nil
}
