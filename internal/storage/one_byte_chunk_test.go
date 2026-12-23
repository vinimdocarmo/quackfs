package storage_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
)

// TestCommittedOneByteChunkReadsBack covers Specular finding CR-D-6: a
// committed Snapshot Layer that contains a one-byte chunk must remain
// readable through the production S3 adapter. getChunkData maps SnapshotLayerRange
// [X, X+1) to the inclusive object range {X, X}.
func TestCommittedOneByteChunkReadsBack(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	filename := "one-byte.bin"

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)

	require.NoError(t, mgr.WriteFile(ctx, filename, []byte{'A'}, 0))
	active, err := mgr.ReadFile(ctx, filename, 0, 1)
	require.NoError(t, err, "one-byte chunk must be readable from the Active Snapshot Layer")
	require.Equal(t, []byte{'A'}, active)

	require.NoError(t, mgr.Checkpoint(ctx, filename, "v1"))

	latestV1, err := mgr.ReadFile(ctx, filename, 0, 1)
	require.NoError(t, err, "the latest Snapshot containing a committed one-byte chunk must be readable")
	require.Equal(t, []byte{'A'}, latestV1)

	require.NoError(t, mgr.WriteFile(ctx, filename, []byte("BC"), 1))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v2"))

	latestV2, err := mgr.ReadFile(ctx, filename, 0, 3)
	require.NoError(t, err, "later Snapshots must still read the earlier one-byte chunk")
	require.Equal(t, []byte("ABC"), latestV2)

	require.NoError(t, mgr.SetHead(ctx, filename, "v2"))
	pinnedV2, err := mgr.ReadFile(ctx, filename, 0, 3)
	require.NoError(t, err, "time-travel pin at v2 must read the one-byte chunk")
	require.Equal(t, []byte("ABC"), pinnedV2)

	require.NoError(t, mgr.SetHead(ctx, filename, "v1"))
	pinnedV1, err := mgr.ReadFile(ctx, filename, 0, 1)
	require.NoError(t, err, "a Head pinned to the Snapshot containing a one-byte chunk must be readable")
	require.Equal(t, []byte{'A'}, pinnedV1)
}

// TestCommittedSparseOneByteGapReadsBack covers the other public path to a
// one-byte chunk: a sparse write whose implicit zero-fill is a single byte.
func TestCommittedSparseOneByteGapReadsBack(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	filename := "sparse-gap.bin"

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)

	require.NoError(t, mgr.WriteFile(ctx, filename, []byte{'B'}, 1))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v1"))

	data, err := mgr.ReadFile(ctx, filename, 0, 2)
	require.NoError(t, err, "committed sparse write with a one-byte zero-fill chunk must be readable")
	require.Equal(t, []byte{0x00, 'B'}, data)
}
