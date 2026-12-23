package storage_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
)

// TestSmallReadOfLargeChunkDownloadsOnlyTheWindow covers Specular finding
// CR-D-9: a page-sized read of a large committed chunk must download and
// return only the requested window, not the whole chunk.
func TestSmallReadOfLargeChunkDownloadsOnlyTheWindow(t *testing.T) {
	store := &countingObjectStore{inner: quackfstest.NewTestObjectStore(t)}
	mgr, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	defer cleanup()

	ctx := context.Background()
	filename := "large-chunk.duckdb"
	const gapSize = 16 << 20
	const readSize = 4096

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)

	// Writing past EOF stages the whole [0, gapSize) gap as one chunk.
	marker := []byte("marker-after-gap")
	require.NoError(t, mgr.WriteFile(ctx, filename, marker, gapSize))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v1"))

	before := store.downloadedBytes()
	data, err := mgr.ReadFile(ctx, filename, gapSize/2, readSize)
	require.NoError(t, err)
	require.Equal(t, make([]byte, readSize), data)
	require.Equal(t, readSize, cap(data), "the result must not pin a chunk-sized backing array")
	require.LessOrEqual(t, store.downloadedBytes()-before, readSize, "a 4 KiB read must not download the whole chunk")

	before = store.downloadedBytes()
	data, err = mgr.ReadFile(ctx, filename, gapSize-4, 8)
	require.NoError(t, err)
	require.Equal(t, append(make([]byte, 4), marker[:4]...), data, "a read spanning two chunks must merge them in order")
	require.LessOrEqual(t, store.downloadedBytes()-before, 8)
}

// TestRangeReadAcrossSnapshotLayersIsByteIdentical reads windows that cut
// through chunks from several Snapshot Layers and the Active Snapshot Layer.
func TestRangeReadAcrossSnapshotLayersIsByteIdentical(t *testing.T) {
	store := &countingObjectStore{inner: quackfstest.NewTestObjectStore(t)}
	mgr, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	defer cleanup()

	ctx := context.Background()
	filename := "snapshot-layers.duckdb"

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)

	require.NoError(t, mgr.WriteFile(ctx, filename, bytes.Repeat([]byte{'A'}, 20), 0))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v1"))
	require.NoError(t, mgr.WriteFile(ctx, filename, bytes.Repeat([]byte{'B'}, 6), 5))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v2"))
	require.NoError(t, mgr.WriteFile(ctx, filename, []byte("CC"), 8))

	want := []byte("AAAAABBBCCBAAAAAAAAA")
	for offset := 0; offset < len(want); offset++ {
		for size := 1; offset+size <= len(want)+2; size++ {
			before := store.downloadedBytes()
			got, err := mgr.ReadFile(ctx, filename, uint64(offset), uint64(size))
			require.NoError(t, err)
			end := min(offset+size, len(want))
			require.Equal(t, want[offset:end], got, "read [%d, %d)", offset, offset+size)
			require.Len(t, got, cap(got), "read [%d, %d)", offset, offset+size)
			require.LessOrEqual(t, store.downloadedBytes()-before, 2*size, "read [%d, %d) downloads at most one window per Snapshot Layer", offset, offset+size)
		}
	}
}
