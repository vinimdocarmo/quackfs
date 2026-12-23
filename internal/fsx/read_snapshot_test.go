package fsx

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
)

// TestFUSEPinnedReadUsesOneSnapshot drives the pin/publication race through a
// real FUSE mount: a user process reads a mounted Database File while a
// publication commits and the file is pinned. The read must return the pinned
// view, never bytes from the publication that landed between the read's Head
// resolution and its visible-chunks query.
func TestFUSEPinnedReadUsesOneSnapshot(t *testing.T) {
	if os.Getenv("TEST_FUSE_SKIP") == "true" {
		t.Skip("Skipping FUSE tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	base := quackfstest.GetTestConnectionString(t)
	writerProxy := quackfstest.NewPGProxy(t, base)
	mountProxy := quackfstest.NewPGProxy(t, base)

	t.Setenv("POSTGRES_TEST_CONN", writerProxy.ConnString())
	writer, writerCleanup := quackfstest.SetupStorageManager(t)
	t.Cleanup(writerCleanup)
	t.Setenv("POSTGRES_TEST_CONN", base)
	pinner, pinnerCleanup := quackfstest.SetupStorageManager(t)
	t.Cleanup(pinnerCleanup)
	t.Setenv("POSTGRES_TEST_CONN", mountProxy.ConnString())
	mountDir, _, mountCleanup, errChan := setupFuseMount(t)
	defer mountCleanup()

	const name = "fuse_read_snapshot.duckdb"
	path := filepath.Join(mountDir, name)

	_, err := writer.InsertFile(ctx, name)
	require.NoError(t, err)
	require.NoError(t, writer.WriteFile(ctx, name, []byte("AAAAAAAA"), 0))
	require.NoError(t, writer.Checkpoint(ctx, name, "v1"))
	require.NoError(t, writer.WriteFile(ctx, name, []byte("BBBB"), 0))

	file, err := os.Open(path)
	require.NoError(t, err)
	defer file.Close()

	control := make([]byte, 8)
	n, err := file.ReadAt(control, 0)
	require.NoError(t, err)
	require.Equal(t, 8, n)
	require.Equal(t, "AAAAAAAA", string(control), "pre-race read must return v1's bytes")

	writerProxy.SetHolds(map[string]time.Duration{"InsertChunk": 750 * time.Millisecond})
	mountProxy.SetHolds(map[string]time.Duration{"GetOverlappingChunksWithVersion": 2 * time.Second})

	buf := make([]byte, 8)
	var (
		readN   int
		readErr error
		pubErr  error
		wg      sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		pubErr = writer.Checkpoint(ctx, name, "v2")
	}()
	go func() {
		defer wg.Done()
		readN, readErr = file.ReadAt(buf, 0)
	}()

	require.NoError(t, writerProxy.WaitForHold("InsertChunk", 10*time.Second),
		"writer never reached the publication's chunk insert")
	require.NoError(t, mountProxy.WaitForHold("GetOverlappingChunksWithVersion", 10*time.Second),
		"mounted read never reached its visible-chunks query")

	require.NoError(t, pinner.SetHead(ctx, name, "v1"))

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("concurrent mounted read and publication did not finish")
	}

	require.NoError(t, pubErr)
	require.NoError(t, readErr)
	require.Equal(t, 8, readN)
	require.Equal(t, "AAAAAAAA", string(buf[:readN]),
		"mounted read must not return bytes from a post-pin publication")

	fresh := make([]byte, 8)
	n, err = file.ReadAt(fresh, 0)
	require.NoError(t, err)
	require.Equal(t, "AAAAAAAA", string(fresh[:n]), "fresh read under the pin must return the pinned view")

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.EqualValues(t, 8, info.Size(), "mounted file size under the pin must be v1's size")

	size, err := pinner.SizeOf(ctx, name)
	require.NoError(t, err)
	require.EqualValues(t, 8, size, "pinned size must be v1's size")

	select {
	case err := <-errChan:
		t.Fatalf("FUSE server reported an error: %v", err)
	default:
	}
}
