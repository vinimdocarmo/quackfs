package storage_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage/wal"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

func TestWALRemovalRetriesFailedCheckpointWithoutOrphaningLayer(t *testing.T) {
	ctx := context.Background()
	store := newRecordingObjectStore()
	mgr, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	defer cleanup()

	db := quackfstest.SetupDB(t)
	defer db.Close()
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
	defer func() {
		_, err := db.Exec(`DROP FUNCTION reject_checkpoint() CASCADE`)
		require.NoError(t, err)
	}()

	filename := "retry_checkpoint.duckdb"
	walName := filename + ".wal"
	walDir := t.TempDir()
	walPath := filepath.Join(walDir, walName)
	wm := wal.NewWALManager(walDir, mgr, logger.New(os.Stderr))
	_, err = mgr.InsertFile(ctx, filename)
	require.NoError(t, err)
	require.NoError(t, wm.Create(walName))
	require.NoError(t, mgr.WriteFile(ctx, filename, []byte("first"), 0))

	require.ErrorContains(t, wm.Remove(ctx, walName), "check_violation")
	require.FileExists(t, walPath)
	versions, err := mgr.GetFileVersions(ctx, filename)
	require.NoError(t, err)
	require.Empty(t, versions)
	require.Equal(t, 1, store.objectCount(), "the first upload happened before commit failed")

	_, err = db.Exec(`ALTER TABLE chunks DISABLE TRIGGER reject_checkpoint`)
	require.NoError(t, err)
	require.NoError(t, wm.Remove(ctx, walName))
	require.NoFileExists(t, walPath)
	versions, err = mgr.GetFileVersions(ctx, filename)
	require.NoError(t, err)
	require.Len(t, versions, 1)
	require.Equal(t, 1, store.objectCount(), "retry left an extra layer object")
	require.Equal(t, "first", string(readFull(t, mgr, filename)))
}
