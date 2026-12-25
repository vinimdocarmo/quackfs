package storage_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"sync/atomic"
	"testing"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/internal/storage/wal"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

func TestWALRemovalRetryAfterLostCommitReply(t *testing.T) {
	for _, tt := range []struct {
		name      string
		loseReply bool
		walWrite  string
		walOffset uint64
		wantWAL   string
	}{
		{name: "no fault"},
		{name: "same generation", loseReply: true},
		{name: "identical rewrite", loseReply: true, walWrite: "R1"},
		{name: "changed in place", loseReply: true, walWrite: "R2", wantWAL: "R2"},
		{name: "newer generation", loseReply: true, walWrite: "R2", walOffset: 2, wantWAL: "R1R2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := newRecordingObjectStore()
			reader, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
			t.Cleanup(cleanup)
			log := logger.New(os.Stderr)

			connector, err := pq.NewConnector(quackfstest.GetTestConnectionString(t))
			require.NoError(t, err)
			var writerDB *sql.DB
			if tt.loseReply {
				writerDB = sql.OpenDB(&lostReplyConnector{Connector: connector})
			} else {
				writerDB = sql.OpenDB(connector)
			}
			t.Cleanup(func() { require.NoError(t, writerDB.Close()) })
			writer := storage.NewManager(writerDB, store, log)
			wm := wal.NewWALManager(t.TempDir(), writer, log)

			const filename = "wal_retry.duckdb"
			const walName = filename + ".wal"
			_, err = writer.InsertDatabaseFile(ctx, filename)
			require.NoError(t, err)
			_, err = wm.Write(ctx, walName, []byte("R1"), 0)
			require.NoError(t, err)
			require.NoError(t, wm.Sync(walName))
			require.NoError(t, writer.WriteFile(ctx, filename, []byte("gen1"), 0))

			err = wm.Remove(ctx, walName)
			if tt.loseReply {
				require.ErrorContains(t, err, "commit reply lost")
				require.FileExists(t, wm.GetFilePath(walName))
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, "gen1", string(readFull(t, reader, filename)))

			if tt.walWrite != "" {
				_, err := wm.Write(ctx, walName, []byte(tt.walWrite), tt.walOffset)
				require.NoError(t, err)
				require.NoError(t, wm.Sync(walName))
			}

			if tt.wantWAL != "" {
				require.Error(t, wm.Remove(ctx, walName), "retry must not unlink a newer WAL")
				require.NoError(t, writer.WriteFile(ctx, filename, []byte("unrelated"), 32))
				require.Error(t, wm.Remove(ctx, walName), "an unrelated database write does not cover the newer WAL")
				walData, err := os.ReadFile(wm.GetFilePath(walName))
				require.NoError(t, err)
				require.Equal(t, tt.wantWAL, string(walData))
			} else {
				if tt.loseReply {
					require.NoError(t, wm.Remove(ctx, walName))
				}
				require.NoFileExists(t, wm.GetFilePath(walName))
			}
			versionTags, err := reader.GetVersionTags(ctx, filename)
			require.NoError(t, err)
			require.Len(t, versionTags, 1)
			require.Equal(t, "gen1", string(readFull(t, reader, filename)))
		})
	}
}

func TestWALRemovalRetryAfterManagerRestart(t *testing.T) {
	ctx := context.Background()
	store := newRecordingObjectStore()
	restarted, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	t.Cleanup(cleanup)
	log := logger.New(os.Stderr)

	connector, err := pq.NewConnector(quackfstest.GetTestConnectionString(t))
	require.NoError(t, err)
	writerDB := sql.OpenDB(&lostReplyConnector{Connector: connector})
	t.Cleanup(func() { require.NoError(t, writerDB.Close()) })
	writer := storage.NewManager(writerDB, store, log)
	walDir := t.TempDir()
	wm := wal.NewWALManager(walDir, writer, log)

	const filename = "wal_remove_restart.duckdb"
	const walName = filename + ".wal"
	const offset = 4
	_, err = writer.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)
	_, err = wm.Write(ctx, walName, []byte("WAL"), 0)
	require.NoError(t, err)
	require.NoError(t, writer.WriteFile(ctx, filename, []byte("first"), offset))
	require.ErrorContains(t, wm.Remove(ctx, walName), "commit reply lost")
	require.FileExists(t, wm.GetFilePath(walName))
	firstTags, err := restarted.GetVersionTags(ctx, filename)
	require.NoError(t, err)
	require.Len(t, firstTags, 1)
	require.Equal(t, 1, store.objectCount())

	wm = wal.NewWALManager(walDir, restarted, log)
	replay, err := wm.Read(walName, 0, 3)
	require.NoError(t, err)
	require.Equal(t, "WAL", string(replay))
	require.NoError(t, restarted.WriteFile(ctx, filename, []byte("first"), offset))
	require.NoError(t, wm.Remove(ctx, walName))
	require.NoFileExists(t, wm.GetFilePath(walName))

	tags, err := restarted.GetVersionTags(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, firstTags, tags, "retry published a second Version Tag")
	history, _, err := restarted.GetSnapshotHistory(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, firstTags, history)
	require.Equal(t, 1, store.objectCount())
	require.Equal(t, "\x00\x00\x00\x00first", string(readFull(t, restarted, filename)))

	_, err = wm.Write(ctx, walName, []byte("WAL"), 0)
	require.NoError(t, err)
	require.NoError(t, restarted.WriteFile(ctx, filename, []byte("first"), offset))
	require.NoError(t, wm.Remove(ctx, walName))
	require.NoFileExists(t, wm.GetFilePath(walName))
	tags, err = restarted.GetVersionTags(ctx, filename)
	require.NoError(t, err)
	require.Len(t, tags, 2, "a new WAL File with the same contents must publish")
	require.Equal(t, 2, store.objectCount())
}

func TestWALRemovalAfterCheckpointWithoutUnlink(t *testing.T) {
	ctx := context.Background()
	store := newRecordingObjectStore()
	mgr, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	t.Cleanup(cleanup)
	log := logger.New(os.Stderr)

	const filename = "wal_checkpoint_window.duckdb"
	const walName = filename + ".wal"
	walDir := t.TempDir()
	wm := wal.NewWALManager(walDir, mgr, log)

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)
	_, err = wm.Write(ctx, walName, []byte("WAL"), 0)
	require.NoError(t, err)
	require.NoError(t, mgr.WriteFile(ctx, filename, []byte("first"), 0))

	// A process dying after the Snapshot Commit and before the WAL File
	// unlink leaves this durable state: the commit landed and the WAL File
	// is still present.
	require.NoError(t, mgr.CheckpointWAL(ctx, filename))
	firstTags, err := mgr.GetVersionTags(ctx, filename)
	require.NoError(t, err)
	require.Len(t, firstTags, 1)
	require.Equal(t, 1, store.objectCount())

	db := quackfstest.SetupDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	restarted := storage.NewManager(db, store, log)
	wm = wal.NewWALManager(walDir, restarted, log)

	// Restart replays the still-present WAL File, then removes it.
	require.NoError(t, restarted.WriteFile(ctx, filename, []byte("first"), 0))
	require.NoError(t, wm.Remove(ctx, walName))
	require.NoFileExists(t, wm.GetFilePath(walName))

	tags, err := restarted.GetVersionTags(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, firstTags, tags, "retry published a second Version Tag")
	history, _, err := restarted.GetSnapshotHistory(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, firstTags, history)
	require.Equal(t, 1, store.objectCount())
	require.Equal(t, "first", string(readFull(t, restarted, filename)))
}

func TestFailedCheckpointRetryDropsReconciledActiveSnapshotLayer(t *testing.T) {
	for _, tt := range []struct {
		name  string
		write string
		want  string
	}{
		{name: "checkpoint without new writes", want: "BBBB"},
		{name: "checkpoint after a fresh partial write", write: "CC", want: "CCBB"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := quackfstest.NewTestObjectStore(t)
			other, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
			t.Cleanup(cleanup)
			connector, err := pq.NewConnector(quackfstest.GetTestConnectionString(t))
			require.NoError(t, err)
			db := sql.OpenDB(&lostReplyConnector{Connector: connector})
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			writer := storage.NewManager(db, store, logger.New(os.Stderr))

			const filename = "reconciled_checkpoint.duckdb"
			_, err = writer.InsertDatabaseFile(ctx, filename)
			require.NoError(t, err)
			require.NoError(t, writer.WriteFile(ctx, filename, []byte("AAAA"), 0))
			require.ErrorContains(t, writer.Checkpoint(ctx, filename, "v1"), "commit reply lost")
			require.Equal(t, "AAAA", string(readFull(t, other, filename)))

			require.NoError(t, other.WriteFile(ctx, filename, []byte("BBBB"), 0))
			require.NoError(t, other.Checkpoint(ctx, filename, "v2"))
			require.ErrorContains(t, writer.Checkpoint(ctx, filename, "v2"), "already exists")

			if tt.write != "" {
				require.NoError(t, writer.WriteFile(ctx, filename, []byte(tt.write), 0))
			}
			assert.Equal(t, tt.want, string(readFull(t, writer, filename)))
			require.NoError(t, writer.Checkpoint(ctx, filename, "v3"))
			require.Equal(t, tt.want, string(readFull(t, other, filename)))

			require.NoError(t, other.WriteFile(ctx, filename, []byte("DDDD"), 0))
			require.NoError(t, other.Checkpoint(ctx, filename, "v4"))
			require.NoError(t, other.SetHead(ctx, filename, "v3"))
			require.Equal(t, tt.want, string(readFull(t, other, filename)))
		})
	}
}

type lostReplyConnector struct {
	driver.Connector
	commits atomic.Int32
}

func (c *lostReplyConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &lostReplyConn{Conn: conn, commits: &c.commits}, nil
}

type lostReplyConn struct {
	driver.Conn
	commits *atomic.Int32
}

func (c *lostReplyConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &lostReplyTx{Tx: tx, commits: c.commits}, nil
}

type lostReplyTx struct {
	driver.Tx
	commits *atomic.Int32
}

func (t *lostReplyTx) Commit() error {
	if err := t.Tx.Commit(); err != nil {
		return err
	}
	const firstSnapshotCommitTransaction = 2
	if t.commits.Add(1) == firstSnapshotCommitTransaction {
		return errors.New("commit reply lost")
	}
	return nil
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
	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)
	require.NoError(t, wm.Create(ctx, walName))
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

	versionTags, err := restarted.GetVersionTags(ctx, filename)
	require.NoError(t, err)
	require.Len(t, versionTags, 1)
	require.Equal(t, 1, store.objectCount(), "replaying the same bytes did not reuse the original upload")
	require.Equal(t, "first", string(readFull(t, restarted, filename)))
}

func TestCheckpointRetryPreservesSnapshotCommitOrder(t *testing.T) {
	t.Run("different pending writes", func(t *testing.T) {
		testCheckpointRetryAfterAnotherSnapshotCommit(t, "other")
	})
	t.Run("identical pending writes", func(t *testing.T) {
		testCheckpointRetryAfterAnotherSnapshotCommit(t, "first")
	})
}

func testCheckpointRetryAfterAnotherSnapshotCommit(t *testing.T, otherData string) {
	t.Helper()
	ctx := context.Background()
	store := newRecordingObjectStore()
	mgr, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	t.Cleanup(cleanup)
	enableRetry := rejectCheckpointCommits(t)

	filename := "checkpoint_order.duckdb"
	databaseFileID, err := mgr.InsertDatabaseFile(ctx, filename)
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
	require.ErrorContains(t, mgr.Checkpoint(ctx, filename, "v2"), "already exists")
	require.Equal(t, "first", string(readFull(t, mgr, filename)))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v1"))
	require.Equal(t, 2, store.objectCount(), "retry allocated another object after an intervening checkpoint")
	snapshotLayers, err := mgr.LoadSnapshotLayersByDatabaseFileID(ctx, databaseFileID)
	require.NoError(t, err)
	require.Len(t, snapshotLayers, 2)
	require.Equal(t, firstKey, snapshotLayers[1].ObjectKey, "an intervening checkpoint consumed v1's reservation")

	versionTags, err := mgr.GetVersionTags(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, []string{"v1", "v2"}, tagValues(versionTags))
	require.Equal(t, "first", string(readFull(t, mgr, filename)))
	require.NoError(t, mgr.SetHead(ctx, filename, "v2"))
	require.Equal(t, otherData, string(readFull(t, mgr, filename)))
}

// rejectCheckpointCommits installs a Postgres deferred constraint trigger
// that makes every Snapshot Commit transaction fail at commit. The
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
