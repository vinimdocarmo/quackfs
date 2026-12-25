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

// Chunk holds information about where data was written in a Snapshot Layer.
type Chunk struct {
	SnapshotLayerID    uint64    // 0 if Committed is false
	Committed          bool      // whether the chunk belongs to a committed Snapshot Layer
	SnapshotLayerRange [2]uint64 // Range within a Snapshot Layer as an array of two integers
	DatabaseFileRange  [2]uint64 // Range within the logical Database File as an array of two integers
	// Gap is true only for an Active Snapshot Layer chunk holding implicit zero
	// fill before a sparse write. It is never persisted.
	Gap bool
}

// SnapshotLayer represents a Snapshot Layer.
// When Active is true, it is the current Active Snapshot Layer: held in memory
// and not yet committed. The Active Snapshot Layer is where written data
// accumulates.
//
// On DuckDB CHECKPOINT, the WAL File is removed, which triggers a
// Manager.CheckpointWAL() call. The Active Snapshot Layer, its data and chunks
// are committed as an immutable Snapshot Layer. A new empty Active Snapshot
// Layer then starts, and the cycle continues.
//
// Data is always written in an append-only fashion; the writes and their
// offsets are stored in the chunks metadata, with each write represented by a
// chunk.
type SnapshotLayer struct {
	ID             uint64
	DatabaseFileID uint64
	Active         bool // whether this is the current Active Snapshot Layer (memory resident)
	VersionTagID   uint64
	Tag            string
	Chunks         []Chunk
	Size           uint64
	Data           []byte
	ObjectKey      string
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

func (ms *MetadataStore) GetDatabaseFileIDByName(ctx context.Context, name string) (uint64, error) {
	databaseFileID, err := ms.queries.GetDatabaseFileIDByName(ctx, name)
	if err != nil {
		if err == sql.ErrNoRows {
			return 0, types.ErrNotFound
		}
		return 0, err
	}

	return databaseFileID, nil
}

// CalcSizeOf calculates the total byte size of the logical Database File.
// When upToSnapshotLayerID is non-zero, only chunks in Snapshot Layers up to
// and including that Snapshot Layer are considered.
func (ms *MetadataStore) CalcSizeOf(ctx context.Context, databaseFileID, upToSnapshotLayerID uint64) (uint64, error) {
	fileSize, err := ms.queries.CalcDatabaseFileSize(ctx, sqlc.CalcDatabaseFileSizeParams{
		UpToSnapshotLayerID: int64(upToSnapshotLayerID),
		DatabaseFileID:      databaseFileID,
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

func (ms *MetadataStore) InsertChunk(ctx context.Context, snapshotLayerID uint64, c Chunk) error {
	snapshotLayerRange := types.Range(c.SnapshotLayerRange)
	databaseFileRange := types.Range(c.DatabaseFileRange)

	params := sqlc.InsertChunkParams{
		SnapshotLayerID:    snapshotLayerID,
		SnapshotLayerRange: snapshotLayerRange,
		DatabaseFileRange:  databaseFileRange,
	}

	err := ms.queries.InsertChunk(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to insert chunk: %w", err)
	}

	return nil
}

func (ms *MetadataStore) LoadSnapshotLayersByDatabaseFileID(ctx context.Context, databaseFileID uint64) ([]*SnapshotLayer, error) {
	rows, err := ms.queries.GetSnapshotLayersByDatabaseFileID(ctx, databaseFileID)
	if err != nil {
		return nil, err
	}

	var snapshotLayers []*SnapshotLayer

	for _, row := range rows {
		snapshotLayer := &SnapshotLayer{
			ID:             row.ID,
			DatabaseFileID: row.DatabaseFileID,
			VersionTagID:   row.VersionTagID,
			Tag:            row.Tag,
			ObjectKey:      row.ObjectKey,
		}
		snapshotLayers = append(snapshotLayers, snapshotLayer)
	}

	return snapshotLayers, nil
}

func (ms *MetadataStore) InsertVersionTag(ctx context.Context, tag string) (uint64, error) {
	versionTagID, err := ms.queries.InsertVersionTag(ctx, tag)
	if err != nil {
		return 0, fmt.Errorf("failed to insert Version Tag: %w", err)
	}
	return versionTagID, nil
}

func (ms *MetadataStore) InsertSnapshotLayer(ctx context.Context, versionTagID uint64, objectKey string) (uint64, error) {
	snapshotLayerID, err := ms.queries.InsertSnapshotLayer(ctx, sqlc.InsertSnapshotLayerParams{
		VersionTagID: versionTagID,
		ObjectKey:    objectKey,
	})
	if err != nil {
		return 0, fmt.Errorf("failed to insert Snapshot Layer: %w", err)
	}
	return snapshotLayerID, nil
}

type ReservationKey struct {
	DatabaseFileID uint64
	RequestKey     string
	Digest         [sha256.Size]byte
}

func (ms *MetadataStore) FindReservation(ctx context.Context, key ReservationKey) (uuid.UUID, error) {
	reservationID, err := ms.queries.FindReservation(ctx, sqlc.FindReservationParams{
		DatabaseFileID:  key.DatabaseFileID,
		RequestKey:      key.RequestKey,
		CandidateSha256: key.Digest[:],
	})
	if err == sql.ErrNoRows {
		return uuid.Nil, types.ErrNotFound
	}
	return reservationID, err
}

func (ms *MetadataStore) Reserve(ctx context.Context, key ReservationKey) error {
	return ms.queries.Reserve(ctx, sqlc.ReserveParams{
		ReservationID:   uuid.New(),
		DatabaseFileID:  key.DatabaseFileID,
		RequestKey:      key.RequestKey,
		CandidateSha256: key.Digest[:],
	})
}

func (ms *MetadataStore) DeleteReservation(ctx context.Context, reservationID uuid.UUID) error {
	return ms.queries.DeleteReservation(ctx, reservationID)
}

// WALGeneration identifies the Snapshot Commit published for a WAL File
// generation. It is kept until the WAL File is unlinked.
type WALGeneration struct {
	DatabaseFileID  uint64
	WALFingerprint  *[sha256.Size]byte
	CandidateDigest [sha256.Size]byte
	SnapshotLayerID uint64
	VersionTagID    uint64
	Tag             string
}

// Matches reports whether the WAL Generation is the one identified by the
// WAL File fingerprint, falling back to the Candidate digest when either side
// has no fingerprint.
func (g *WALGeneration) Matches(candidateDigest [sha256.Size]byte, walFingerprint *[sha256.Size]byte) bool {
	if g.WALFingerprint != nil && walFingerprint != nil {
		return *g.WALFingerprint == *walFingerprint
	}
	return g.CandidateDigest == candidateDigest
}

func (ms *MetadataStore) FindWALGeneration(ctx context.Context, databaseFileID uint64) (*WALGeneration, error) {
	row, err := ms.queries.FindWALGeneration(ctx, databaseFileID)
	if err == sql.ErrNoRows {
		return nil, types.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find WAL Generation: %w", err)
	}

	var fingerprint *[sha256.Size]byte
	if row.WalSha256 != nil {
		var f [sha256.Size]byte
		copy(f[:], row.WalSha256)
		fingerprint = &f
	}

	var digest [sha256.Size]byte
	copy(digest[:], row.CandidateSha256)

	return &WALGeneration{
		DatabaseFileID:  databaseFileID,
		WALFingerprint:  fingerprint,
		CandidateDigest: digest,
		SnapshotLayerID: row.SnapshotLayerID,
		VersionTagID:    row.VersionTagID,
		Tag:             row.Tag,
	}, nil
}

func (ms *MetadataStore) RecordWALGeneration(ctx context.Context, generation WALGeneration) error {
	var fingerprint []byte
	if generation.WALFingerprint != nil {
		fingerprint = generation.WALFingerprint[:]
	}
	digest := generation.CandidateDigest[:]
	err := ms.queries.RecordWALGeneration(ctx, sqlc.RecordWALGenerationParams{
		DatabaseFileID:  generation.DatabaseFileID,
		WalSha256:       fingerprint,
		CandidateSha256: digest,
		SnapshotLayerID: generation.SnapshotLayerID,
		VersionTagID:    generation.VersionTagID,
	})
	if err != nil {
		return fmt.Errorf("failed to record WAL Generation: %w", err)
	}
	return nil
}

func (ms *MetadataStore) DeleteWALGeneration(ctx context.Context, databaseFileID uint64) error {
	if err := ms.queries.DeleteWALGeneration(ctx, databaseFileID); err != nil {
		return fmt.Errorf("failed to delete WAL Generation: %w", err)
	}
	return nil
}

func (ms *MetadataStore) LockDatabaseFileForCheckpoint(ctx context.Context, databaseFileID uint64) error {
	err := ms.queries.LockDatabaseFileForCheckpoint(ctx, int64(databaseFileID))
	if err != nil {
		return fmt.Errorf("failed to lock Database File for Checkpoint: %w", err)
	}
	return nil
}

// AddLayerReference records that a Database File's history includes a
// Snapshot Layer.
func (ms *MetadataStore) AddLayerReference(ctx context.Context, databaseFileID uint64, snapshotLayerID uint64) error {
	err := ms.queries.AddLayerReference(ctx, sqlc.AddLayerReferenceParams{
		DatabaseFileID:  databaseFileID,
		SnapshotLayerID: snapshotLayerID,
	})
	if err != nil {
		return fmt.Errorf("failed to add Layer Reference: %w", err)
	}
	return nil
}

// CopyLayerReferences copies a Database File's Layer References through
// upToSnapshotLayerID to another Database File.
func (ms *MetadataStore) CopyLayerReferences(ctx context.Context, targetDatabaseFileID, sourceDatabaseFileID, upToSnapshotLayerID uint64) error {
	err := ms.queries.CopyLayerReferences(ctx, sqlc.CopyLayerReferencesParams{
		TargetDatabaseFileID: int64(targetDatabaseFileID),
		SourceDatabaseFileID: int64(sourceDatabaseFileID),
		UpToSnapshotLayerID:  int64(upToSnapshotLayerID),
	})
	if err != nil {
		return fmt.Errorf("failed to copy Layer References: %w", err)
	}
	return nil
}

func (ms *MetadataStore) GetVersionTagIDByDatabaseFileAndTag(ctx context.Context, databaseFileID uint64, tag string) (uint64, error) {
	versionTagID, err := ms.queries.GetVersionTagIDByDatabaseFileAndTag(ctx, sqlc.GetVersionTagIDByDatabaseFileAndTagParams{
		DatabaseFileID: databaseFileID,
		Tag:            tag,
	})
	if err != nil {
		if err == sql.ErrNoRows {
			return 0, types.ErrNotFound
		}
		return 0, fmt.Errorf("failed to get Version Tag by Database File and tag: %w", err)
	}
	return versionTagID, nil
}

func (ms *MetadataStore) GetObjectKey(ctx context.Context, snapshotLayerID uint64) (string, error) {
	objectKey, err := ms.queries.GetObjectKey(ctx, snapshotLayerID)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", fmt.Errorf("error retrieving object key: %w", err)
	}
	return objectKey, nil
}

// GetSnapshotLayerIDByDatabaseFileAndVersionTagID resolves the Snapshot Layer associated
// with a Database File through a Snapshot Commit without loading its chunks.
func (ms *MetadataStore) GetSnapshotLayerIDByDatabaseFileAndVersionTagID(ctx context.Context, databaseFileID, versionTagID uint64) (uint64, error) {
	snapshotLayerID, err := ms.queries.GetSnapshotLayerIDByDatabaseFileAndVersionTagID(ctx, sqlc.GetSnapshotLayerIDByDatabaseFileAndVersionTagIDParams{
		DatabaseFileID: databaseFileID,
		VersionTagID:   versionTagID,
	})
	if err != nil {
		if err == sql.ErrNoRows {
			return 0, types.ErrNotFound
		}
		return 0, fmt.Errorf("failed to get Snapshot Layer by Database File and Version Tag: %w", err)
	}

	return snapshotLayerID, nil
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

// toChunk converts chunk row data into a Chunk.
func toChunk(snapshotLayerID uint64, snapshotLayerRange types.Range, databaseFileRange types.Range, committed bool) Chunk {
	return Chunk{
		SnapshotLayerID:    snapshotLayerID,
		Committed:          committed,
		SnapshotLayerRange: [2]uint64(snapshotLayerRange),
		DatabaseFileRange:  [2]uint64(databaseFileRange),
	}
}

// getCommittedChunksInRange retrieves committed chunks overlapping the
// requested range.
func (ms *MetadataStore) getCommittedChunksInRange(ctx context.Context, databaseFileID uint64, offsetRange [2]uint64, upToSnapshotLayerID uint64) ([]Chunk, error) {
	var chunks []Chunk

	params := sqlc.GetCommittedChunksInRangeParams{
		UpToSnapshotLayerID: int64(upToSnapshotLayerID),
		DatabaseFileID:      databaseFileID,
		Range:               types.Range(offsetRange),
	}
	rows, err := ms.queries.GetCommittedChunksInRange(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("failed to query Snapshot Layer chunks for read: %w", err)
	}

	for _, row := range rows {
		chunk := toChunk(row.SnapshotLayerID, row.SnapshotLayerRange, row.DatabaseFileRange, true)
		chunks = append(chunks, chunk)
	}

	return chunks, nil
}

// VisibleChunks returns the chunks that make up a Database File's Visible
// Chunks in the requested range: all chunks in the Snapshot Layers of the
// Snapshot the read sees. A zero upToSnapshotLayerID means the Database File
// has no Head, so the latest Snapshot plus the Active Snapshot Layer's chunks
// are visible; a non-zero upToSnapshotLayerID bounds the read to the Head's
// Snapshot and excludes the Active Snapshot Layer.
func (ms *MetadataStore) VisibleChunks(ctx context.Context, databaseFileID uint64, upToSnapshotLayerID uint64, offsetRange [2]uint64, activeSnapshotLayer *SnapshotLayer) ([]Chunk, error) {
	chunks, err := ms.getCommittedChunksInRange(ctx, databaseFileID, offsetRange, upToSnapshotLayerID)
	if err != nil {
		return nil, err
	}

	if activeSnapshotLayer != nil && upToSnapshotLayerID == 0 {
		for _, chunk := range activeSnapshotLayer.Chunks {
			if RangesOverlap(chunk.DatabaseFileRange, offsetRange) {
				chunks = append(chunks, chunk)
			}
		}
	}

	return chunks, nil
}

// SetHead pins a Database File to the Snapshot defined by versionTagID.
func (ms *MetadataStore) SetHead(ctx context.Context, databaseFileID uint64, versionTagID uint64) error {
	err := ms.queries.SetHead(ctx, sqlc.SetHeadParams{
		DatabaseFileID: databaseFileID,
		VersionTagID:   versionTagID,
	})
	if err != nil {
		return fmt.Errorf("failed to set Head: %w", err)
	}
	return nil
}

// GetHeadVersionTag gets the current Version Tag the Head pins the Database File to.
func (ms *MetadataStore) GetHeadVersionTag(ctx context.Context, databaseFileID uint64) (uint64, string, error) {
	version, err := ms.queries.GetHeadVersionTag(ctx, databaseFileID)
	if err != nil {
		if err == sql.ErrNoRows {
			return 0, "", types.ErrNotFound
		}
		return 0, "", err
	}
	return version.VersionTagID, version.Tag, nil
}

// DeleteHead removes the Head for a Database File.
func (ms *MetadataStore) DeleteHead(ctx context.Context, databaseFileID uint64) error {
	err := ms.queries.DeleteHead(ctx, databaseFileID)
	if err != nil {
		return fmt.Errorf("failed to delete Head: %w", err)
	}
	return nil
}

// GetAllHeads returns all Heads.
func (ms *MetadataStore) GetAllHeads(ctx context.Context) ([]sqlc.GetAllHeadsRow, error) {
	rows, err := ms.queries.GetAllHeads(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get all Heads: %w", err)
	}
	return rows, nil
}

// GetVersionTags returns all Version Tags for a specific Database File ID.
func (ms *MetadataStore) GetVersionTags(ctx context.Context, databaseFileID uint64) ([]sqlc.VersionTag, error) {
	versionTags, err := ms.queries.GetVersionTagsByDatabaseFileID(ctx, databaseFileID)
	if err != nil {
		return nil, fmt.Errorf("failed to get Database File Version Tags: %w", err)
	}

	return versionTags, nil
}
