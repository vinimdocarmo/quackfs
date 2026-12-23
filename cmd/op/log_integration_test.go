package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	charmlog "github.com/charmbracelet/log"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/internal/storage/metadata"
)

func TestPlainLogReadsHistoryAndHeadFromSameSnapshot(t *testing.T) {
	if _, ok := os.LookupEnv("POSTGRES_TEST_CONN"); !ok {
		t.Skip("POSTGRES_TEST_CONN is required for the PostgreSQL integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	reader := quackfstest.SetupDB(t)
	reader.SetMaxOpenConns(1)
	store := storage.NewManager(reader, nil, testLogger)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err := reader.ExecContext(ctx, "SET statement_timeout = '10s'")
	require.NoError(t, err)
	var readerPID int
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&readerPID))

	writer := quackfstest.SetupDB(t)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	writerStore := storage.NewManager(writer, nil, testLogger)
	filename := "log-history-" + uuid.NewString() + ".duckdb"
	fileID, err := writerStore.InsertFile(ctx, filename)
	require.NoError(t, err)

	var versionIDs []int64
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, query := range []string{
			"DELETE FROM heads WHERE file_id = $1",
			"DELETE FROM file_snapshot_layers WHERE file_id = $1",
			"DELETE FROM files WHERE id = $1",
		} {
			_, err := writer.ExecContext(cleanupCtx, query, fileID)
			require.NoError(t, err)
		}
		_, err := writer.ExecContext(cleanupCtx, "DELETE FROM snapshot_layers WHERE version_id = ANY($1)", pq.Array(versionIDs))
		require.NoError(t, err)
		_, err = writer.ExecContext(cleanupCtx, "DELETE FROM versions WHERE id = ANY($1)", pq.Array(versionIDs))
		require.NoError(t, err)
	})

	meta := metadata.NewMetadataStore(writer)
	insertVersionAndSetHead := func(tx *sql.Tx, tag string) {
		t.Helper()
		m := meta.WithTx(tx)
		require.NoError(t, m.DeleteHead(ctx, fileID))
		versionID, err := m.InsertVersion(ctx, tag)
		require.NoError(t, err)
		versionIDs = append(versionIDs, int64(versionID))
		layerID, err := m.InsertLayer(ctx, versionID, filename+"/"+tag)
		require.NoError(t, err)
		require.NoError(t, m.AttachLayerToFile(ctx, fileID, layerID))
		require.NoError(t, m.SetHead(ctx, fileID, versionID))
		require.NoError(t, tx.Commit())
	}

	initialTx, err := writer.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer initialTx.Rollback()
	insertVersionAndSetHead(initialTx, "v1")

	logHistory := func() (string, error) {
		open := func(*charmlog.Logger) (versionStore, func(), error) {
			return store, func() {}, nil
		}
		var stdout, stderr bytes.Buffer
		code := run([]string{"log", "-file", filename, "-plain"}, &stdout, &stderr, false, 0, testLogger, open)
		if code != 0 || stderr.Len() != 0 {
			return stdout.String(), fmt.Errorf("op log exited %d, stderr: %q", code, stderr.String())
		}
		return stdout.String(), nil
	}

	updateTx, err := writer.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer updateTx.Rollback()
	_, err = updateTx.ExecContext(ctx, "LOCK TABLE heads IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)

	type logResult struct {
		output string
		err    error
	}
	result := make(chan logResult, 1)
	go func() {
		output, err := logHistory()
		result <- logResult{output, err}
	}()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var readerWaitingForHeadsLock bool
		err := updateTx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_locks WHERE pid = $1 AND relation = 'heads'::regclass AND NOT granted
		)`, readerPID).Scan(&readerWaitingForHeadsLock)
		require.NoError(t, err)
		if readerWaitingForHeadsLock {
			break
		}
		select {
		case early := <-result:
			t.Fatalf("op log returned before waiting for the heads lock: %q, %v", early.output, early.err)
		case <-ctx.Done():
			t.Fatalf("waiting for op log to reach the heads lock: %v", ctx.Err())
		case <-ticker.C:
		}
	}
	insertVersionAndSetHead(updateTx, "v2")

	select {
	case before := <-result:
		require.NoError(t, before.err)
		assert.Regexp(t, `(?m)^v1[^\n]*<---$`, before.output, "the only version in the old snapshot must be marked as head")
		assert.NotContains(t, before.output, "v2")
	case <-ctx.Done():
		t.Fatalf("waiting for op log after the metadata commit: %v", ctx.Err())
	}

	after, err := logHistory()
	require.NoError(t, err)
	assert.Regexp(t, `(?m)^v2[^\n]*<---\nv1 `, after, "a fresh log must show the new head first")
	assert.NotRegexp(t, `(?m)^v1[^\n]*<---$`, after)

	require.NoError(t, writerStore.DeleteHead(ctx, filename))
	unpinned, err := logHistory()
	require.NoError(t, err)
	assert.Regexp(t, `(?m)^v2[^\n]*\nv1 `, unpinned)
	assert.NotContains(t, unpinned, "<---")
}
