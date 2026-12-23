package storage_test

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

// TestCommittedChunkReadOnCappedPool reads a committed chunk through a
// caller-provided pool capped at n connections with n concurrent readers.
// database/sql has no pool wait timeout, so the deadline turns a read that
// waits for a second connection into a failure instead of a hang.
func TestCommittedChunkReadOnCappedPool(t *testing.T) {
	for _, conns := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d connections", conns), func(t *testing.T) {
			_, cleanup := quackfstest.SetupStorageManager(t)
			t.Cleanup(cleanup)
			db := quackfstest.SetupDB(t)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			db.SetMaxOpenConns(conns)
			mgr := storage.NewManager(db, quackfstest.NewTestObjectStore(t), logger.New(os.Stderr))

			ctx := context.Background()
			const filename = "capped_pool.duckdb"
			want := []byte("committed chunk")
			_, err := mgr.InsertDatabaseFile(ctx, filename)
			require.NoError(t, err)
			require.NoError(t, mgr.WriteFile(ctx, filename, want, 0))
			require.NoError(t, mgr.Checkpoint(ctx, filename, "v1"))

			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			var wg sync.WaitGroup
			for range conns {
				wg.Add(1)
				go func() {
					defer wg.Done()
					data, err := mgr.ReadFile(ctx, filename, 0, uint64(len(want)))
					assert.NoError(t, err)
					assert.Equal(t, want, data)
				}()
			}
			wg.Wait()
		})
	}
}
