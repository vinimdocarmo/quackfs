package storage_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/internal/storage/wal"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

func TestCheckpointReplayReusesUploadAfterManagerRestart(t *testing.T) {
	ctx := context.Background()
	store := newRecordingObjectStore()
	mgr, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	t.Cleanup(cleanup)
	enableRetry := rejectCheckpointCommits(t)

	filename := "restart_checkpoint.duckdb"
	walName := filename + ".wal"
	walDir := t.TempDir()
	log := logger.New(os.Stderr)
	wm := wal.NewWALManager(walDir, mgr, log)
	_, err := mgr.InsertFile(ctx, filename)
	require.NoError(t, err)
	require.NoError(t, wm.Create(walName))
	require.NoError(t, mgr.WriteFile(ctx, filename, []byte("first"), 0))
	require.ErrorContains(t, wm.Remove(ctx, walName), "check_violation")
	require.FileExists(t, wm.GetFilePath(walName))
	require.Equal(t, 1, store.objectCount())

	enableRetry()
	db := quackfstest.SetupDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	restarted := storage.NewManager(db, store, log)
	wm = wal.NewWALManager(walDir, restarted, log)
	require.NoError(t, restarted.WriteFile(ctx, filename, []byte("first"), 0))
	require.NoError(t, wm.Remove(ctx, walName))
	require.NoFileExists(t, wm.GetFilePath(walName))

	versions, err := restarted.GetFileVersions(ctx, filename)
	require.NoError(t, err)
	require.Len(t, versions, 1)
	require.Equal(t, 1, store.objectCount(), "replaying the same bytes did not reuse the original upload")
	require.Equal(t, "first", string(readFull(t, restarted, filename)))
}

func TestCheckpointRetryPreservesPublicationOrder(t *testing.T) {
	t.Run("different pending writes", func(t *testing.T) {
		testCheckpointRetryAfterAnotherPublication(t, "other")
	})
	t.Run("identical pending writes", func(t *testing.T) {
		testCheckpointRetryAfterAnotherPublication(t, "first")
	})
}

func testCheckpointRetryAfterAnotherPublication(t *testing.T, otherData string) {
	t.Helper()
	ctx := context.Background()
	store := newRecordingObjectStore()
	mgr, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	t.Cleanup(cleanup)
	enableRetry := rejectCheckpointCommits(t)

	filename := "checkpoint_order.duckdb"
	fileID, err := mgr.InsertFile(ctx, filename)
	require.NoError(t, err)
	require.NoError(t, mgr.WriteFile(ctx, filename, []byte("first"), 0))
	require.ErrorContains(t, mgr.Checkpoint(ctx, filename, "v1"), "check_violation")
	require.Len(t, store.objects, 1)
	var firstKey string
	for key := range store.objects {
		firstKey = key
	}
	enableRetry()

	db := quackfstest.SetupDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	other := storage.NewManager(db, store, logger.New(os.Stderr))
	require.NoError(t, other.WriteFile(ctx, filename, []byte(otherData), 0))
	require.NoError(t, other.Checkpoint(ctx, filename, "v2"))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v1"))
	require.Equal(t, 2, store.objectCount(), "retry allocated another object after an intervening checkpoint")
	layers, err := mgr.LoadLayersByFileID(ctx, fileID)
	require.NoError(t, err)
	require.Len(t, layers, 2)
	require.Equal(t, firstKey, layers[1].ObjectKey, "an intervening checkpoint consumed v1's reservation")

	versions, err := mgr.GetFileVersions(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, []string{"v1", "v2"}, versionTags(versions))
	require.Equal(t, "first", string(readFull(t, mgr, filename)))
	require.NoError(t, mgr.SetHead(ctx, filename, "v2"))
	require.Equal(t, otherData, string(readFull(t, mgr, filename)))
}

// rejectCheckpointCommits installs a Postgres deferred constraint trigger
// that makes every checkpoint publication transaction fail at commit. The
// kept multi-manager scenarios go through Manager's external interface, so
// the database itself is the only injection point for commit failures.
func rejectCheckpointCommits(t *testing.T) func() {
	t.Helper()
	db := quackfstest.SetupDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err := db.Exec(`
		CREATE FUNCTION reject_checkpoint() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE check_violation;
		END;
		$$;
		CREATE CONSTRAINT TRIGGER reject_checkpoint
		AFTER INSERT ON chunks DEFERRABLE INITIALLY DEFERRED
		FOR EACH ROW EXECUTE FUNCTION reject_checkpoint();
	`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := db.Exec(`DROP FUNCTION reject_checkpoint() CASCADE`)
		require.NoError(t, err)
	})
	return func() {
		t.Helper()
		_, err := db.Exec(`ALTER TABLE chunks DISABLE TRIGGER reject_checkpoint`)
		require.NoError(t, err)
	}
}
