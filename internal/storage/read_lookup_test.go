package storage_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/db/types"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

func TestReadFileLookup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	reader := quackfstest.SetupDB(t)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	reader.SetMaxOpenConns(1)
	mgr := storage.NewManager(reader, nil, logger.New(os.Stderr))

	filename := "read-lookup-" + uuid.NewString() + ".duckdb"
	databaseFileID, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := reader.ExecContext(cleanupCtx, "DELETE FROM database_files WHERE id = $1", databaseFileID)
		require.NoError(t, err)
	})
	require.NoError(t, mgr.WriteFile(ctx, filename, []byte("hello from CR-D-10"), 0))

	t.Run("existing file", func(t *testing.T) {
		data, err := mgr.ReadFile(ctx, filename, 0, 6)
		require.NoError(t, err)
		require.Equal(t, "hello ", string(data))
	})
	t.Run("missing file", func(t *testing.T) {
		_, err := mgr.ReadFile(ctx, "missing-"+filename, 0, 6)
		require.ErrorIs(t, err, types.ErrNotFound)
	})

	lockDB := quackfstest.SetupDB(t)
	defer lockDB.Close()
	blockingTx, err := lockDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer blockingTx.Rollback()
	_, err = blockingTx.ExecContext(ctx, "LOCK TABLE database_files IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)

	t.Run("statement timeout", func(t *testing.T) {
		_, err := reader.ExecContext(ctx, "SET statement_timeout = '250ms'")
		require.NoError(t, err)

		_, err = mgr.ReadFile(ctx, filename, 0, 6)
		var pgErr *pq.Error
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, pq.ErrorCode("57014"), pgErr.Code)
		require.Contains(t, pgErr.Message, "statement timeout")
	})

	t.Run("request cancelled", func(t *testing.T) {
		_, err := reader.ExecContext(ctx, "SET statement_timeout = 0")
		require.NoError(t, err)
		var readerPID int
		require.NoError(t, reader.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&readerPID))

		readCtx, cancelRead := context.WithCancel(ctx)
		defer cancelRead()
		readResult := make(chan error, 1)
		go func() {
			_, err := mgr.ReadFile(readCtx, filename, 0, 6)
			readResult <- err
		}()

		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			var blocked bool
			err := blockingTx.QueryRowContext(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM pg_locks
					WHERE pid = $1 AND relation = 'database_files'::regclass AND NOT granted
				)`, readerPID).Scan(&blocked)
			require.NoError(t, err)
			if blocked {
				break
			}
			select {
			case err := <-readResult:
				t.Fatalf("ReadFile returned before waiting for the table lock: %v", err)
			case <-ctx.Done():
				t.Fatalf("waiting for ReadFile to block: %v", ctx.Err())
			case <-ticker.C:
			}
		}

		cancelRead()
		select {
		case err := <-readResult:
			if !errors.Is(err, context.Canceled) {
				var pgErr *pq.Error
				require.ErrorAs(t, err, &pgErr)
				require.Equal(t, pq.ErrorCode("57014"), pgErr.Code)
				require.Contains(t, pgErr.Message, "user request")
			}
		case <-ctx.Done():
			t.Fatalf("waiting for ReadFile to return after cancellation: %v", ctx.Err())
		}
	})
}
