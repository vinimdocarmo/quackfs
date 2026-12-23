package storage_test

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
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

// TestHeadMutationsSerializeWithPublication mutates the Head while a
// publication transaction holds the per-file advisory lock. SetHead and
// DeleteHead must wait for that publication to finish before committing
// instead of landing between the publication's Head check and its commit.
func TestHeadMutationsSerializeWithPublication(t *testing.T) {
	for _, tt := range []struct {
		name     string
		mutate   func(context.Context, *storage.Manager, string) error
		wantHead string
		wantRead string
	}{
		{
			name: "set head",
			mutate: func(ctx context.Context, mgr *storage.Manager, filename string) error {
				return mgr.SetHead(ctx, filename, "v1")
			},
			wantHead: "v1",
			wantRead: "v1-data",
		},
		{
			name: "delete head",
			mutate: func(ctx context.Context, mgr *storage.Manager, filename string) error {
				return mgr.DeleteHead(ctx, filename)
			},
			wantHead: "",
			wantRead: "v2-data",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			store := newGatedObjectStore([]byte("v2-data"))
			defer store.unblock()

			writer, cleanupWriter := quackfstest.SetupStorageManagerWithObjectStore(t, store)
			t.Cleanup(cleanupWriter)
			actor, cleanupActor := quackfstest.SetupStorageManagerWithObjectStore(t, store)
			t.Cleanup(cleanupActor)

			const filename = "head_serialization.duckdb"
			databaseFileID, err := writer.InsertDatabaseFile(ctx, filename)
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

			actionDone := make(chan error, 1)
			go func() {
				actionDone <- tt.mutate(ctx, actor, filename)
			}()

			probeDB := quackfstest.SetupDB(t)
			t.Cleanup(func() { require.NoError(t, probeDB.Close()) })

			deadline := time.Now().Add(5 * time.Second)
			for {
				select {
				case err := <-actionDone:
					store.unblock()
					select {
					case <-checkpointDone:
					case <-time.After(5 * time.Second):
					}
					t.Fatalf("%s returned while Checkpoint held the publication advisory lock: %v", tt.name, err)
				case <-ctx.Done():
					t.Fatalf("waiting for %s to block on the publication lock: %v", tt.name, ctx.Err())
				default:
				}

				var waiting bool
				require.NoError(t, probeDB.QueryRowContext(ctx, `
					SELECT EXISTS (
						SELECT 1 FROM pg_locks
						WHERE locktype = 'advisory' AND NOT granted
							AND ((classid::bigint << 32) | objid::bigint) = $1
					)`, int64(databaseFileID)).Scan(&waiting))
				if waiting {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s never waited for the publication advisory lock", tt.name)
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
			case err := <-actionDone:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatalf("waiting for %s: %v", tt.name, ctx.Err())
			}

			head, err := actor.GetHead(ctx, filename)
			require.NoError(t, err)
			require.Equal(t, tt.wantHead, head)

			data, err := actor.ReadFile(ctx, filename, 0, 64)
			require.NoError(t, err)
			require.Equal(t, tt.wantRead, string(data))

			versionTags, err := writer.GetVersionTags(ctx, filename)
			require.NoError(t, err)
			require.Equal(t, []string{"v2", "v1"}, tagValues(versionTags))
		})
	}
}
