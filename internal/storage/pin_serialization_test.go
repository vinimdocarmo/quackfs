package storage_test

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
)

// gatedObjectStore blocks PutObject for gateData until unblock is called,
// holding the publication transaction open at its upload point.
type gatedObjectStore struct {
	*recordingObjectStore
	gateData    []byte
	entered     chan struct{}
	release     chan struct{}
	enteredOnce sync.Once
	releaseOnce sync.Once
}

func newGatedObjectStore(gateData []byte) *gatedObjectStore {
	return &gatedObjectStore{
		recordingObjectStore: newRecordingObjectStore(),
		gateData:             gateData,
		entered:              make(chan struct{}),
		release:              make(chan struct{}),
	}
}

func (s *gatedObjectStore) PutObject(ctx context.Context, key string, data []byte) error {
	if bytes.Equal(data, s.gateData) {
		s.enteredOnce.Do(func() { close(s.entered) })
		<-s.release
	}
	return s.recordingObjectStore.PutObject(ctx, key, data)
}

func (s *gatedObjectStore) unblock() {
	s.releaseOnce.Do(func() { close(s.release) })
}

// TestSetHeadSerializesWithPublication pins the file while a publication
// transaction holds the per-file advisory lock. SetHead must wait for that
// publication to finish before committing the pin instead of landing between
// the publication's head check and its commit.
func TestSetHeadSerializesWithPublication(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	store := newGatedObjectStore([]byte("v2-data"))
	defer store.unblock()

	writer, cleanupWriter := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	t.Cleanup(cleanupWriter)
	pinner, cleanupPinner := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	t.Cleanup(cleanupPinner)

	const filename = "pin_serialization.duckdb"
	_, err := writer.InsertFile(ctx, filename)
	require.NoError(t, err)
	require.NoError(t, writer.WriteFile(ctx, filename, []byte("v1-data"), 0))
	require.NoError(t, writer.Checkpoint(ctx, filename, "v1"))
	require.NoError(t, writer.WriteFile(ctx, filename, []byte("v2-data"), 0))

	checkpointDone := make(chan error, 1)
	go func() {
		checkpointDone <- writer.Checkpoint(ctx, filename, "v2")
	}()

	select {
	case <-store.entered:
	case <-ctx.Done():
		t.Fatal("publication never reached its gated upload")
	}

	setHeadDone := make(chan error, 1)
	go func() {
		setHeadDone <- pinner.SetHead(ctx, filename, "v1")
	}()

	probeDB := quackfstest.SetupDB(t)
	t.Cleanup(func() { require.NoError(t, probeDB.Close()) })

	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case err := <-setHeadDone:
			store.unblock()
			select {
			case <-checkpointDone:
			case <-time.After(5 * time.Second):
			}
			t.Fatalf("SetHead returned while Checkpoint held the publication advisory lock: %v", err)
		case <-ctx.Done():
			t.Fatalf("waiting for SetHead to block on the publication lock: %v", ctx.Err())
		default:
		}

		var waiting bool
		require.NoError(t, probeDB.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_locks
				WHERE locktype = 'advisory' AND NOT granted
			)`).Scan(&waiting))
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("SetHead never waited for the publication advisory lock")
		}
		time.Sleep(5 * time.Millisecond)
	}

	store.unblock()

	select {
	case err := <-checkpointDone:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatalf("waiting for checkpoint: %v", ctx.Err())
	}
	select {
	case err := <-setHeadDone:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatalf("waiting for SetHead: %v", ctx.Err())
	}

	head, err := pinner.GetHead(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, "v1", head)

	versions, err := writer.GetFileVersions(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, []string{"v2", "v1"}, versionTags(versions))
}
