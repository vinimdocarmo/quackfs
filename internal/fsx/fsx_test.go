package fsx

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"bazil.org/fuse"
	"bazil.org/fuse/fs"
	"github.com/charmbracelet/log"
	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/internal/storage/wal"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

// TestWriteBeyondFileSize tests writing to an offset beyond the current file size
func TestWriteBeyondFileSize(t *testing.T) {
	// Set up test environment
	sm, log, cleanup := setupTestEnvironment(t)
	defer cleanup()

	ctx := context.Background()

	// Create a test file
	filename := "test_write_beyond.duckdb"
	initialContent := []byte("initial")
	fileID, err := sm.InsertFile(ctx, filename)
	require.NoError(t, err)
	require.NotZero(t, fileID)

	// Write initial content at offset 0
	err = sm.WriteFile(ctx, filename, initialContent, 0)
	require.NoError(t, err)

	// Create a FUSE file instance
	file := &File{
		name:     filename,
		created:  time.Now(),
		modified: time.Now(),
		accessed: time.Now(),
		fileSize: uint64(len(initialContent)),
		sm:       sm,
		log:      log,
	}

	// Write data at an offset beyond the current file size
	beyondOffset := int64(20)
	beyondData := []byte("beyond data")

	// Create a write request
	req := &fuse.WriteRequest{
		Data:   beyondData,
		Offset: beyondOffset,
	}
	resp := &fuse.WriteResponse{}

	// Perform the write
	err = file.Write(context.Background(), req, resp)
	require.NoError(t, err)
	require.Equal(t, len(beyondData), resp.Size)

	fileSize, err := sm.SizeOf(ctx, filename)
	require.NoError(t, err)

	// Read the entire file to verify the content
	data, err := sm.ReadFile(ctx, filename, 0, fileSize)
	require.NoError(t, err)

	// Verify the file size
	expectedSize := uint64(beyondOffset) + uint64(len(beyondData))
	require.Equal(t, expectedSize, uint64(len(data)))

	// Verify initial content is preserved
	require.Equal(t, initialContent, data[:len(initialContent)])

	// Verify the gap is filled with zeroes
	for i := len(initialContent); i < int(beyondOffset); i++ {
		require.Equal(t, byte(0), data[i], "Expected zero at position %d", i)
	}

	// Verify the beyond data is written correctly
	require.Equal(t, beyondData, data[beyondOffset:beyondOffset+int64(len(beyondData))])
}

func TestFileEmptyWriteNonZeroOffset(t *testing.T) {
	// Set up test environment
	sm, _, cleanup := setupTestEnvironment(t)
	defer cleanup()

	ctx := context.Background()

	// Create a test file
	filename := "test_empty_write.duckdb"
	fileID, err := sm.InsertFile(ctx, filename)
	require.NoError(t, err)
	require.NotZero(t, fileID)

	// Write empty data at offset 10
	err = sm.WriteFile(ctx, filename, []byte("hello"), 10)
	require.NoError(t, err)

	// Read the file to verify the content
	data, err := sm.ReadFile(ctx, filename, 0, 15)
	require.NoError(t, err)

	require.Equal(t, "hello", string(data[10:]))
	require.Equal(t, "\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00hello", string(data))
}

// TestStorageCheckpointOnDuckDBCheckpoint tests removal of .duckdb.wal files with checkpointing
func TestStorageCheckpointOnDuckDBCheckpoint(t *testing.T) {
	if os.Getenv("TEST_FUSE_SKIP") == "true" {
		t.Skip("Skipping FUSE tests")
	}

	// Create and mount the FUSE filesystem
	mountDir, _, cleanup, errChan := setupFuseMount(t)
	defer cleanup()

	// Create a DuckDB database file path in the mounted filesystem
	dbFile := "test_db.duckdb"
	dbFilePath := filepath.Join(mountDir, dbFile)

	// Create a simple table and insert some data to generate WAL file
	createTableCmd := exec.Command("duckdb", dbFilePath, "-c",
		`
		PRAGMA disable_checkpoint_on_shutdown;
		CREATE TABLE test_table(id INTEGER, value VARCHAR);
		INSERT INTO test_table VALUES (1, 'test value 1'), (2, 'test value 2');
		`)
	output, err := createTableCmd.CombinedOutput()
	require.NoError(t, err, "Failed to create table: %s", string(output))

	// The WAL file should now exist
	walFile := dbFile + ".wal"
	walFilePath := filepath.Join(mountDir, walFile)
	_, err = os.Stat(walFilePath)
	require.NoError(t, err, "WAL file should exist after database operations")

	// Now run a CHECKPOINT command that should flush the WAL to the database and delelte it
	checkpointCmd := exec.Command("duckdb", dbFilePath, "-c", "CHECKPOINT;")
	output, err = checkpointCmd.CombinedOutput()
	require.NoError(t, err, "Failed to checkpoint: %s", string(output))

	// WAL file should not exist anymore
	_, err = os.Stat(walFilePath)
	require.Error(t, err, "WAL file should not exist after checkpoint")
	require.True(t, os.IsNotExist(err), "Error should indicate WAL file does not exist")

	// Now try to read from the database to verify it's still functional
	// The data should have been properly saved during checkpoint
	queryCmd := exec.Command("duckdb", dbFilePath, "-c", "SELECT * FROM test_table;")
	output, err = queryCmd.CombinedOutput()
	require.NoError(t, err, "Failed to query database: %s", string(output))

	// Verify the output contains our test value
	require.Contains(t, string(output), "test value 1", "Database should contain our test data")
	require.Contains(t, string(output), "test value 2", "Database should contain our test data")

	// Check for any errors from the FUSE server
	select {
	case err := <-errChan:
		require.NoError(t, err, "FUSE server reported an error")
	default:
		// No error, which is good
	}
}

func TestCloneAndIndependentDuckDBWritesEndToEnd(t *testing.T) {
	if os.Getenv("TEST_FUSE_SKIP") == "true" {
		t.Skip("Skipping FUSE tests")
	}

	ctx := context.Background()
	walDir := t.TempDir()
	mountDir, sm, cleanup, errChan := setupFuseMountWithWALDir(t, walDir)
	defer cleanup()

	sourceName := "e2e_source.duckdb"
	cloneName := "e2e_clone.duckdb"
	sourcePath := filepath.Join(mountDir, sourceName)
	clonePath := filepath.Join(mountDir, cloneName)

	runDuckDB := func(dbPath, sql string) string {
		t.Helper()
		cmd := exec.Command("duckdb", dbPath, "-c", sql)
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "duckdb command failed: %s", string(output))
		return string(output)
	}

	queryCommitted := func(dbPath string) string {
		t.Helper()
		cmd := exec.Command("duckdb", dbPath, "-readonly", "-csv", "-noheader", "-c",
			"SELECT id, value FROM items ORDER BY id;")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "duckdb query failed: %s", string(output))
		return strings.TrimSpace(string(output))
	}

	// Create the source database and checkpoint it to produce a committed version.
	runDuckDB(sourcePath, `
		PRAGMA disable_checkpoint_on_shutdown;
		CREATE TABLE items (id INTEGER, value VARCHAR);
		INSERT INTO items VALUES (1, 'source-initial'), (2, 'shared');
		CHECKPOINT;
	`)

	versions, err := sm.GetFileVersions(ctx, sourceName)
	require.NoError(t, err)
	require.NotEmpty(t, versions, "checkpoint should create a committed version")
	sourceVersion := versions[0].Tag

	require.NoError(t, sm.Clone(ctx, sourceName, cloneName, sourceVersion))

	// Both files accept independent SQL writes and checkpoints over FUSE.
	runDuckDB(sourcePath, `
		PRAGMA disable_checkpoint_on_shutdown;
		INSERT INTO items VALUES (3, 'source-only');
		DELETE FROM items WHERE id = 2;
		CHECKPOINT;
	`)
	runDuckDB(clonePath, `
		PRAGMA disable_checkpoint_on_shutdown;
		INSERT INTO items VALUES (4, 'clone-only');
		UPDATE items SET value = 'clone-shared' WHERE id = 2;
		CHECKPOINT;
	`)

	sourceVersionsAfter, err := sm.GetFileVersions(ctx, sourceName)
	require.NoError(t, err)
	require.Len(t, sourceVersionsAfter, 2, "source should have inherited and post-fork committed versions")
	require.Equal(t, sourceVersion, sourceVersionsAfter[1].Tag)
	sourceLatestTag := sourceVersionsAfter[0].Tag
	require.NotEqual(t, sourceVersion, sourceLatestTag, "source post-fork checkpoint must commit a new version")

	cloneVersionsAfter, err := sm.GetFileVersions(ctx, cloneName)
	require.NoError(t, err)
	require.Len(t, cloneVersionsAfter, 2, "clone should have inherited and post-fork committed versions")
	require.Equal(t, sourceVersion, cloneVersionsAfter[1].Tag)
	cloneLatestTag := cloneVersionsAfter[0].Tag
	require.NotEqual(t, sourceVersion, cloneLatestTag, "clone post-fork checkpoint must commit a new version")

	// Pin both files to their committed post-fork heads so these reads cannot
	// pass on uncheckpointed active-layer data alone.
	require.NoError(t, sm.SetHead(ctx, sourceName, sourceLatestTag))
	require.NoError(t, sm.SetHead(ctx, cloneName, cloneLatestTag))

	sourceRows := queryCommitted(sourcePath)
	require.Equal(t, "1,source-initial\n3,source-only", sourceRows)

	cloneRows := queryCommitted(clonePath)
	require.Equal(t, "1,source-initial\n2,clone-shared\n4,clone-only", cloneRows)

	select {
	case err := <-errChan:
		require.NoError(t, err, "FUSE server reported an error")
	default:
	}
}

// WaitForMount attempts to create a file in the mount directory to verify mount is ready
func waitForMount(mountDir string, t *testing.T) {
	const attempts = 10
	for range attempts {
		testFile := filepath.Join(mountDir, "test_mount_ready.duckdb")
		f, err := os.Create(testFile)
		if err == nil {
			f.Close()
			os.Remove(testFile)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("Mount point %s does not appear to be ready after %d attempts", mountDir, attempts)
}

// SetupFuseMount creates a temporary mount directory and mounts a FUSE filesystem
// It returns the mountpoint, a cleanup function, and an error status channel
func setupFuseMount(t *testing.T) (string, *storage.Manager, func(), chan error) {
	return setupFuseMountWithWALDir(t, "/tmp")
}

func setupFuseMountWithWALDir(t *testing.T, walDir string) (string, *storage.Manager, func(), chan error) {
	// Create a temporary mount directory
	mountDir, err := os.MkdirTemp("", "fusemnt")
	if err != nil {
		t.Fatalf("TempDir error: %v", err)
	}

	sm, smCleanup := quackfstest.SetupStorageManager(t)

	// Create a test log
	log := logger.New(os.Stderr)

	// Setup error channel to monitor mount process
	errChan := make(chan error, 1)

	// Mount the FUSE filesystem
	conn, err := fuse.Mount(mountDir, fuse.FSName("myfusefs"), fuse.Subtype("myfusefs"))
	if err != nil {
		os.RemoveAll(mountDir)
		t.Fatalf("Failed to mount FUSE: %v", err)
	}

	// The WAL manager is composed here, mirroring how main wires the FUSE layer.
	wm := wal.NewWALManager(walDir, sm, log)

	// Serve the filesystem in a goroutine
	go func() {
		errChan <- fs.Serve(conn, NewFS(sm, wm, log))
	}()

	// Create cleanup function
	cleanup := func() {
		fuse.Unmount(mountDir)
		conn.Close()
		os.RemoveAll(mountDir)
		smCleanup()
	}

	// Test the mount point by trying to access it
	waitForMount(mountDir, t)

	return mountDir, sm, cleanup, errChan
}

func TestOpenDatabaseFileUsesDirectIO(t *testing.T) {
	log := logger.New(os.Stderr)

	dbFile := &File{name: "test.duckdb", log: log}
	dbResp := &fuse.OpenResponse{}
	_, err := dbFile.Open(context.Background(), &fuse.OpenRequest{}, dbResp)
	require.NoError(t, err)
	require.NotZero(t, dbResp.Flags&fuse.OpenDirectIO, "database files should bypass the kernel page cache")

	walFile := &File{name: "test.duckdb.wal", log: log}
	walResp := &fuse.OpenResponse{}
	_, err = walFile.Open(context.Background(), &fuse.OpenRequest{}, walResp)
	require.NoError(t, err)
	require.Zero(t, walResp.Flags&fuse.OpenDirectIO, "WAL files are locally backed and do not need direct IO")
}

func TestMountedFileReflectsExternalHeadSwitch(t *testing.T) {
	if os.Getenv("TEST_FUSE_SKIP") == "true" {
		t.Skip("Skipping FUSE tests")
	}

	mountDir, sm, cleanup, _ := setupFuseMount(t)
	defer cleanup()
	headManager, cleanupHeadManager := quackfstest.SetupStorageManager(t)
	defer cleanupHeadManager()

	ctx := context.Background()
	const name = "test_external_head.duckdb"
	path := filepath.Join(mountDir, name)
	file, err := os.Create(path)
	require.NoError(t, err)
	defer file.Close()

	_, err = file.WriteString("old")
	require.NoError(t, err)
	require.NoError(t, sm.Checkpoint(ctx, name, "v1"))
	_, err = file.WriteAt([]byte("newer"), 0)
	require.NoError(t, err)
	require.NoError(t, sm.Checkpoint(ctx, name, "v2"))

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.EqualValues(t, 5, info.Size())
	buf := make([]byte, 5)
	_, err = file.ReadAt(buf, 0)
	require.NoError(t, err)
	require.Equal(t, "newer", string(buf))

	require.NoError(t, headManager.SetHead(ctx, name, "v1"))
	info, err = os.Stat(path)
	require.NoError(t, err)
	require.EqualValues(t, 3, info.Size())
	n, err := file.ReadAt(buf, 0)
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, "old", string(buf[:n]))

	require.NoError(t, headManager.DeleteHead(ctx, name))
	info, err = os.Stat(path)
	require.NoError(t, err)
	require.EqualValues(t, 5, info.Size())
	_, err = file.ReadAt(buf, 0)
	require.NoError(t, err)
	require.Equal(t, "newer", string(buf))
}

func TestWriteToHeadPinnedFileReturnsEROFS(t *testing.T) {
	sm, log, cleanup := setupTestEnvironment(t)
	defer cleanup()

	ctx := context.Background()
	filename := "head_pinned_write.duckdb"
	_, err := sm.InsertFile(ctx, filename)
	require.NoError(t, err)
	require.NoError(t, sm.WriteFile(ctx, filename, []byte("initial"), 0))
	require.NoError(t, sm.Checkpoint(ctx, filename, "v1"))
	require.NoError(t, sm.SetHead(ctx, filename, "v1"))

	file := &File{
		name:     filename,
		created:  time.Now(),
		modified: time.Now(),
		accessed: time.Now(),
		sm:       sm,
		log:      log,
	}
	err = file.Write(ctx, &fuse.WriteRequest{Data: []byte("more"), Offset: 0}, &fuse.WriteResponse{})
	require.ErrorIs(t, err, syscall.EROFS, "writes to a head-pinned file should surface as a read-only filesystem error")
}

// setupTestEnvironment creates a storage manager and logger for testing
func setupTestEnvironment(t *testing.T) (*storage.Manager, *log.Logger, func()) {
	sm, smCleanup := quackfstest.SetupStorageManager(t)
	log := logger.New(os.Stderr)

	cleanup := func() {
		smCleanup()
	}

	return sm, log, cleanup
}
