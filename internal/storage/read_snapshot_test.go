package storage_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
)

// TestReadFileHeadAndVisibleChunksShareSnapshot widens the window between
// ReadFile resolving the unpinned Head and reading Visible Chunks. While the
// reader is held on its chunk query, v2 is published and v1 is pinned. The
// read must use one repeatable-read snapshot, never bytes from the layer
// published after it resolved its Head.
func TestReadFileHeadAndVisibleChunksShareSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	base := quackfstest.GetTestConnectionString(t)
	writerProxy := quackfstest.NewPGProxy(t, base)
	readerProxy := quackfstest.NewPGProxy(t, base)

	writer, cleanupWriter := quackfstest.SetupStorageManagerWithProxy(t, writerProxy)
	t.Cleanup(cleanupWriter)
	reader, cleanupReader := quackfstest.SetupStorageManagerWithProxy(t, readerProxy)
	t.Cleanup(cleanupReader)
	pinner, cleanupPinner := quackfstest.SetupStorageManager(t)
	t.Cleanup(cleanupPinner)

	const filename = "read_snapshot.duckdb"
	_, err := writer.InsertFile(ctx, filename)
	require.NoError(t, err)
	require.NoError(t, writer.WriteFile(ctx, filename, []byte("AAAA"), 0))
	require.NoError(t, writer.Checkpoint(ctx, filename, "v1"))
	require.NoError(t, writer.WriteFile(ctx, filename, []byte("BBBB"), 4))

	writerProxy.SetHolds(map[string]time.Duration{"InsertChunk": 750 * time.Millisecond})
	readerProxy.SetHolds(map[string]time.Duration{"GetOverlappingChunksWithVersion": 2 * time.Second})

	var (
		readData []byte
		readErr  error
		pubErr   error
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		pubErr = writer.Checkpoint(ctx, filename, "v2")
	}()
	go func() {
		defer wg.Done()
		readData, readErr = reader.ReadFile(ctx, filename, 0, 16)
	}()

	require.NoError(t, writerProxy.WaitForHold("InsertChunk", 10*time.Second),
		"writer never reached the publication's chunk insert")
	require.NoError(t, readerProxy.WaitForHold("GetOverlappingChunksWithVersion", 10*time.Second),
		"reader never reached its Visible Chunks query")

	require.NoError(t, pinner.SetHead(ctx, filename, "v1"))
	require.NoError(t, quackfstest.WaitForDone(ctx, &wg))

	require.NoError(t, pubErr)
	require.NoError(t, readErr)
	require.Equal(t, "AAAA", string(readData),
		"read must use the snapshot it resolved its Head from, not post-pin publication bytes")

	fresh, err := pinner.ReadFile(ctx, filename, 0, 16)
	require.NoError(t, err)
	require.Equal(t, "AAAA", string(fresh), "fresh read under the Head must return the pinned Visible Chunks")

	size, err := pinner.SizeOf(ctx, filename)
	require.NoError(t, err)
	require.EqualValues(t, 4, size, "pinned size must be v1's size")
}
