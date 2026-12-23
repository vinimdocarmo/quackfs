package storage_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

// TestStaleSparseGapDoesNotOverwriteCommittedDisjointWrite is derived from
// Specular finding MC-7. Manager A stages an implicit zero-fill gap [0,4)
// plus an explicit write [4,6). Manager B then writes [0,2) and publishes v1.
// When A later publishes its stale Active Snapshot Layer as v2, its gap zeros must not
// overwrite B's committed bytes in the latest Snapshot.
func TestStaleSparseGapDoesNotOverwriteCommittedDisjointWrite(t *testing.T) {
	mgrA, cleanupA := quackfstest.SetupStorageManager(t)
	defer cleanupA()

	ctx := context.Background()
	filename := "main"

	dbB := quackfstest.SetupDB(t)
	defer dbB.Close()
	mgrB := storage.NewManager(dbB, quackfstest.NewTestObjectStore(t), logger.New(os.Stderr))

	dbC := quackfstest.SetupDB(t)
	defer dbC.Close()
	mgrC := storage.NewManager(dbC, quackfstest.NewTestObjectStore(t), logger.New(os.Stderr))

	_, err := mgrA.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "failed to insert file")

	require.NoError(t, mgrA.WriteFile(ctx, filename, []byte{0x01, 0x01}, 4), "A's write at offset 4 must be acknowledged")
	require.NoError(t, mgrB.WriteFile(ctx, filename, []byte{0x02, 0x02}, 0), "B's write at offset 0 must be acknowledged")
	require.NoError(t, mgrB.Checkpoint(ctx, filename, "v1"), "B's checkpoint of v1 must succeed")
	require.NoError(t, mgrA.Checkpoint(ctx, filename, "v2"), "A's checkpoint of v2 must succeed")

	size, err := mgrC.SizeOf(ctx, filename)
	require.NoError(t, err)
	data, err := mgrC.ReadFile(ctx, filename, 0, 6)
	require.NoError(t, err, "fresh read of the latest Snapshot must not error")

	expected := []byte{0x02, 0x02, 0x00, 0x00, 0x01, 0x01}
	require.Equal(t, expected, data, "A's stale gap must not overwrite B's committed write in the latest Snapshot")
	require.Equal(t, uint64(6), size, "latest Snapshot size should cover both writes")

	require.NoError(t, mgrC.SetHead(ctx, filename, "v1"), "pinning head to v1")
	pinned, err := mgrC.ReadFile(ctx, filename, 0, 8)
	require.NoError(t, err)
	require.Equal(t, []byte{0x02, 0x02}, pinned, "v1 must still contain B's write")
	require.NoError(t, mgrC.DeleteHead(ctx, filename), "unpinning head")

	at4, err := mgrC.ReadFile(ctx, filename, 4, 2)
	require.NoError(t, err)
	require.Equal(t, []byte{0x01, 0x01}, at4, "A's own explicit write must be intact")
}

// TestSparseGapPreservedWithoutCommittedOverlap is the control: a sparse write
// that does not race a committed write still publishes its zero-filled gap.
func TestSparseGapPreservedWithoutCommittedOverlap(t *testing.T) {
	mgrA, cleanupA := quackfstest.SetupStorageManager(t)
	defer cleanupA()

	ctx := context.Background()
	filename := "main"

	_, err := mgrA.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)

	dbB := quackfstest.SetupDB(t)
	defer dbB.Close()
	mgrB := storage.NewManager(dbB, quackfstest.NewTestObjectStore(t), logger.New(os.Stderr))

	require.NoError(t, mgrB.WriteFile(ctx, filename, []byte{0x02, 0x02}, 0))
	require.NoError(t, mgrB.Checkpoint(ctx, filename, "v1"))

	require.NoError(t, mgrA.WriteFile(ctx, filename, []byte{0x01, 0x01}, 4))
	require.NoError(t, mgrA.Checkpoint(ctx, filename, "v2"))

	dbC := quackfstest.SetupDB(t)
	defer dbC.Close()
	mgrC := storage.NewManager(dbC, quackfstest.NewTestObjectStore(t), logger.New(os.Stderr))

	data, err := mgrC.ReadFile(ctx, filename, 0, 6)
	require.NoError(t, err)
	require.Equal(t, []byte{0x02, 0x02, 0x00, 0x00, 0x01, 0x01}, data,
		"control: without a committed overlap, the sparse gap is preserved")

	gap, err := mgrC.ReadFile(ctx, filename, 2, 2)
	require.NoError(t, err)
	require.Equal(t, []byte{0x00, 0x00}, gap,
		"control: the gap chunk must be published, not just zero-filled by the reader")
}

// TestStaleSparseGapPartialOverlapLeavesReadableLatestSnapshot covers a partial
// overlap that leaves a one-byte gap chunk. Single-byte chunks are read with
// an inclusive object range whose start and end are equal.
func TestStaleSparseGapPartialOverlapLeavesReadableLatestSnapshot(t *testing.T) {
	mgrA, cleanupA := quackfstest.SetupStorageManager(t)
	defer cleanupA()

	ctx := context.Background()
	filename := "main"

	dbB := quackfstest.SetupDB(t)
	defer dbB.Close()
	mgrB := storage.NewManager(dbB, quackfstest.NewTestObjectStore(t), logger.New(os.Stderr))

	dbC := quackfstest.SetupDB(t)
	defer dbC.Close()
	mgrC := storage.NewManager(dbC, quackfstest.NewTestObjectStore(t), logger.New(os.Stderr))

	_, err := mgrA.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "failed to insert file")

	require.NoError(t, mgrA.WriteFile(ctx, filename, []byte{0x01, 0x01}, 3), "A's write at offset 3 must be acknowledged")
	require.NoError(t, mgrB.WriteFile(ctx, filename, []byte{0x02, 0x02}, 0), "B's write at offset 0 must be acknowledged")
	require.NoError(t, mgrB.Checkpoint(ctx, filename, "v1"), "B's checkpoint of v1 must succeed")
	require.NoError(t, mgrA.Checkpoint(ctx, filename, "v2"), "A's checkpoint of v2 must succeed")

	data, err := mgrC.ReadFile(ctx, filename, 0, 5)
	require.NoError(t, err, "latest Snapshot with a one-byte rebased gap chunk must be readable")
	require.Equal(t, []byte{0x02, 0x02, 0x00, 0x01, 0x01}, data)
}
