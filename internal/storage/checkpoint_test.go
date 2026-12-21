package storage_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/internal/storage/wal"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

func TestWALRemovalRetriesFailedCheckpointWithoutOrphaningLayer(t *testing.T) {
	ctx := context.Background()
	store := newRecordingObjectStore()
	mgr, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	t.Cleanup(cleanup)

	enableRetry := rejectCheckpointCommits(t)

	filename := "retry_checkpoint.duckdb"
	walName := filename + ".wal"
	walDir := t.TempDir()
	walPath := filepath.Join(walDir, walName)
	wm := wal.NewWALManager(walDir, mgr, logger.New(os.Stderr))
	_, err := mgr.InsertFile(ctx, filename)
	require.NoError(t, err)
	require.NoError(t, wm.Create(walName))
	require.NoError(t, mgr.WriteFile(ctx, filename, []byte("first"), 0))

	require.ErrorContains(t, wm.Remove(ctx, walName), "check_violation")
	require.FileExists(t, walPath)
	versions, err := mgr.GetFileVersions(ctx, filename)
	require.NoError(t, err)
	require.Empty(t, versions)
	require.Equal(t, 1, store.objectCount(), "the first upload happened before commit failed")

	enableRetry()
	require.NoError(t, wm.Remove(ctx, walName))
	require.NoFileExists(t, walPath)
	versions, err = mgr.GetFileVersions(ctx, filename)
	require.NoError(t, err)
	require.Len(t, versions, 1)
	require.Equal(t, 1, store.objectCount(), "retry left an extra layer object")
	require.Equal(t, "first", string(readFull(t, mgr, filename)))
}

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

func TestWALRemovalRetriesWhenCheckpointCommitReplyIsLost(t *testing.T) {
	t.Run("reject a duplicate named checkpoint before WAL retry", func(t *testing.T) {
		testWALRemovalAfterLostCheckpointReply(t, false)
	})
	t.Run("retry with new writes", func(t *testing.T) {
		testWALRemovalAfterLostCheckpointReply(t, true)
	})
}

func testWALRemovalAfterLostCheckpointReply(t *testing.T, writeBeforeRetry bool) {
	t.Helper()
	ctx := context.Background()
	store := &lostCheckpointReplyStore{recordingObjectStore: newRecordingObjectStore()}
	reader, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	t.Cleanup(cleanup)

	baseConnector, err := pq.NewConnector(quackfstest.GetTestConnectionString(t))
	require.NoError(t, err)
	db := sql.OpenDB(lostCheckpointReplyConnector{Connector: baseConnector, loseReply: &store.loseReply})
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	mgr := storage.NewManager(db, store, logger.New(os.Stderr))
	wm := wal.NewWALManager(t.TempDir(), mgr, logger.New(os.Stderr))

	filename := "lost_commit_reply.duckdb"
	walName := filename + ".wal"
	_, err = mgr.InsertFile(ctx, filename)
	require.NoError(t, err)
	require.NoError(t, mgr.WriteFile(ctx, filename, []byte("old"), 0))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v1"))
	require.NoError(t, wm.Create(walName))
	require.NoError(t, mgr.WriteFile(ctx, filename, []byte("first"), 0))

	require.ErrorIs(t, wm.Remove(ctx, walName), errLostCheckpointReply)
	require.FileExists(t, wm.GetFilePath(walName))
	versions, err := reader.GetFileVersions(ctx, filename)
	require.NoError(t, err)
	require.Len(t, versions, 2, "PostgreSQL committed before the reply was lost")

	expectedData := "first"
	expectedVersions := 2
	if writeBeforeRetry {
		require.NoError(t, mgr.WriteFile(ctx, filename, []byte(" next"), 5))
		expectedData = "first next"
		expectedVersions++
	} else {
		require.ErrorContains(t, mgr.Checkpoint(ctx, filename, "v1"), "already exists")
	}

	require.NoError(t, wm.Remove(ctx, walName))
	require.NoFileExists(t, wm.GetFilePath(walName))
	versions, err = reader.GetFileVersions(ctx, filename)
	require.NoError(t, err)
	require.Len(t, versions, expectedVersions)
	require.Equal(t, expectedVersions, store.objectCount())
	require.Equal(t, expectedData, string(readFull(t, reader, filename)))
}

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

var errLostCheckpointReply = errors.New("checkpoint commit reply lost")

type lostCheckpointReplyStore struct {
	*recordingObjectStore
	loseReply atomic.Bool
}

func (s *lostCheckpointReplyStore) PutObject(ctx context.Context, key string, data []byte) error {
	err := s.recordingObjectStore.PutObject(ctx, key, data)
	if err == nil && s.putCount() == 2 {
		s.loseReply.Store(true)
	}
	return err
}

type lostCheckpointReplyConnector struct {
	driver.Connector
	loseReply *atomic.Bool
}

func (c lostCheckpointReplyConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return lostCheckpointReplyConn{Conn: conn, loseReply: c.loseReply}, nil
}

type lostCheckpointReplyConn struct {
	driver.Conn
	loseReply *atomic.Bool
}

func (c lostCheckpointReplyConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return lostCheckpointReplyTx{Tx: tx, loseReply: c.loseReply}, nil
}

type lostCheckpointReplyTx struct {
	driver.Tx
	loseReply *atomic.Bool
}

func (tx lostCheckpointReplyTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	if tx.loseReply.Swap(false) {
		return errLostCheckpointReply
	}
	return nil
}
