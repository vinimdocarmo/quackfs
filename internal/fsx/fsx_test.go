package fsx

import (
	"context"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"bazil.org/fuse"
	"bazil.org/fuse/fs"
	"github.com/charmbracelet/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/db/sqlc"
	"github.com/vinimdocarmo/quackfs/db/types"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/internal/storage/wal"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
	"golang.org/x/sys/unix"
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
	databaseFileID, err := sm.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)
	require.NotZero(t, databaseFileID)

	// Write initial content at offset 0
	err = sm.WriteFile(ctx, filename, initialContent, 0)
	require.NoError(t, err)

	// Create a FUSE file instance
	file := &dbFile{
		name:     filename,
		created:  time.Now(),
		modified: time.Now(),
		accessed: time.Now(),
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
	databaseFileID, err := sm.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)
	require.NotZero(t, databaseFileID)

	// Write empty data at offset 10
	err = sm.WriteFile(ctx, filename, []byte("hello"), 10)
	require.NoError(t, err)

	// Read the file to verify the content
	data, err := sm.ReadFile(ctx, filename, 0, 15)
	require.NoError(t, err)

	require.Equal(t, "hello", string(data[10:]))
	require.Equal(t, "\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00hello", string(data))
}

func TestDatabaseFileReadErrno(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want fuse.Errno
	}{
		{"missing file", types.ErrNotFound, fuse.ENOENT},
		{"missing Head Snapshot Layer", fmt.Errorf("failed to fetch Snapshot Layer for Head Version Tag: %w", types.ErrNotFound), fuse.EIO},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := &dbFile{
				name: "test.duckdb",
				sm:   &fakeFileStore{readErr: tt.err},
				log:  log.New(io.Discard),
			}

			err := file.Read(context.Background(), &fuse.ReadRequest{Size: 1}, &fuse.ReadResponse{})
			require.Equal(t, tt.want, fuse.ToErrno(err))
		})
	}
}

func TestStorageCheckpointOnDuckDBCheckpoint(t *testing.T) {
	if os.Getenv("TEST_FUSE_SKIP") == "true" {
		t.Skip("Skipping FUSE tests")
	}

	for _, name := range []string{"test_db.duckdb", "duckdb", "tmp"} {
		t.Run(name, func(t *testing.T) {
			walDir := t.TempDir()
			sm, cleanup := quackfstest.SetupStorageManager(t)
			defer cleanup()

			if !t.Run("checkpoint", func(t *testing.T) {
				ctx := context.Background()
				if name == "duckdb" {
					_, err := sm.InsertDatabaseFile(ctx, "duckdb.wal")
					require.NoError(t, err)
				}

				mountDir, unmount, errChan := mountFuse(t, sm, walDir)
				defer unmount()

				dbPath := filepath.Join(mountDir, name)
				output, err := exec.Command("duckdb", dbPath, "-c", `
					PRAGMA disable_checkpoint_on_shutdown;
					CREATE TABLE test_table(id INTEGER);
					INSERT INTO test_table VALUES (1), (2);
				`).CombinedOutput()
				require.NoError(t, err, "Failed to create table: %s", output)

				require.FileExists(t, dbPath+".wal")
				versionTags, err := sm.GetVersionTags(ctx, name)
				require.NoError(t, err)
				require.Empty(t, versionTags, "no Snapshot Commit should exist before DuckDB CHECKPOINT")

				output, err = exec.Command("duckdb", dbPath, "-c", "CHECKPOINT;").CombinedOutput()
				require.NoError(t, err, "Failed to checkpoint: %s", output)

				_, err = os.Stat(dbPath + ".wal")
				require.ErrorIs(t, err, os.ErrNotExist, "CHECKPOINT should remove the WAL File")

				entries, err := os.ReadDir(mountDir)
				require.NoError(t, err)
				for _, entry := range entries {
					require.NotEqual(t, name+".wal", entry.Name(), "directory should not list a removed WAL File")
				}

				versionTags, err = sm.GetVersionTags(ctx, name)
				require.NoError(t, err)
				require.Len(t, versionTags, 1, "CHECKPOINT should create one Snapshot Commit")
				select {
				case err := <-errChan:
					require.NoError(t, err, "FUSE server reported an error")
				default:
				}
			}) {
				return
			}

			db := quackfstest.SetupDB(t)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			restarted := storage.NewManager(db, quackfstest.NewTestObjectStore(t), logger.New(os.Stderr))
			mountDir, unmount, errChan := mountFuse(t, restarted, walDir)
			defer unmount()

			output, err := exec.Command("duckdb", filepath.Join(mountDir, name),
				"-readonly", "-csv", "-noheader", "-c", "SELECT id FROM test_table ORDER BY id;").CombinedOutput()
			require.NoError(t, err, "Failed to query after restarting: %s", output)
			require.Equal(t, "1\n2", strings.TrimSpace(string(output)))
			select {
			case err := <-errChan:
				require.NoError(t, err, "FUSE server reported an error")
			default:
			}
		})
	}
}

func TestHeadPinHidesWALFileAndRejectsWrites(t *testing.T) {
	if os.Getenv("TEST_FUSE_SKIP") == "true" {
		t.Skip("Skipping FUSE tests")
	}

	ctx := context.Background()
	const name = "pinned.duckdb"
	walDir := t.TempDir()
	mountDir, sm, cleanup, _ := setupFuseMountWithWALDir(t, walDir)
	defer cleanup()
	headManager, cleanupHeadManager := quackfstest.SetupStorageManager(t)
	defer cleanupHeadManager()

	dbPath := filepath.Join(mountDir, name)
	walPath := dbPath + ".wal"
	runSQL := func(sql string) {
		t.Helper()
		output, err := exec.Command("duckdb", dbPath, "-c",
			"PRAGMA disable_checkpoint_on_shutdown; "+sql).CombinedOutput()
		require.NoError(t, err, "%s", output)
	}
	readRows := func(want string) {
		t.Helper()
		output, err := exec.Command("duckdb", dbPath, "-readonly", "-csv", "-noheader", "-c",
			"SELECT id FROM items ORDER BY id;").CombinedOutput()
		require.NoError(t, err, "%s", output)
		assert.Equal(t, want, strings.TrimSpace(string(output)))
	}

	runSQL("CREATE TABLE items (id INT); INSERT INTO items VALUES (1); CHECKPOINT;")
	versionTags, err := sm.GetVersionTags(ctx, name)
	require.NoError(t, err)
	require.Len(t, versionTags, 1)
	require.NoFileExists(t, walPath)

	require.NoError(t, headManager.SetHead(ctx, name, versionTags[0].Tag))
	output, _ := exec.Command("duckdb", dbPath, "-c",
		"PRAGMA disable_checkpoint_on_shutdown; INSERT INTO items VALUES (2);").CombinedOutput()
	assert.Contains(t, string(output), "Read-only file system")
	assert.NoFileExists(t, filepath.Join(walDir, name+".wal"))
	readRows("1")
	if t.Failed() {
		return
	}

	require.NoError(t, headManager.DeleteHead(ctx, name))
	runSQL("INSERT INTO items VALUES (3);")
	readRows("1\n3")
	walHandle, err := os.OpenFile(walPath, os.O_RDWR, 0)
	require.NoError(t, err)
	defer walHandle.Close()
	buf := make([]byte, 1)
	_, err = walHandle.ReadAt(buf, 0)
	require.NoError(t, err)

	require.NoError(t, headManager.SetHead(ctx, name, versionTags[0].Tag))
	readRows("1")
	_, err = os.Stat(walPath)
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.Error(t, os.Remove(walPath), "a pinned WAL File must not be removable")
	entries, err := os.ReadDir(mountDir)
	require.NoError(t, err)
	for _, entry := range entries {
		assert.NotEqual(t, name+".wal", entry.Name())
	}
	n, _ := walHandle.ReadAt(buf, 0)
	assert.Zero(t, n, "an already open WAL File handle must not return bytes while pinned")
	_, err = walHandle.WriteAt([]byte{0}, 0)
	assert.ErrorIs(t, err, syscall.EROFS)
	assert.ErrorIs(t, walHandle.Truncate(0), syscall.EROFS)

	require.NoError(t, headManager.DeleteHead(ctx, name))
	readRows("1\n3")
	runSQL("CHECKPOINT;")
	require.NoFileExists(t, walPath)
	after, err := sm.GetVersionTags(ctx, name)
	require.NoError(t, err)
	require.Len(t, after, 2)
	readRows("1\n3")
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

	// Create the source database and checkpoint it to produce a committed Snapshot.
	runDuckDB(sourcePath, `
		PRAGMA disable_checkpoint_on_shutdown;
		CREATE TABLE items (id INTEGER, value VARCHAR);
		INSERT INTO items VALUES (1, 'source-initial'), (2, 'shared');
		CHECKPOINT;
	`)

	versionTags, err := sm.GetVersionTags(ctx, sourceName)
	require.NoError(t, err)
	require.NotEmpty(t, versionTags, "checkpoint should create a committed Snapshot")
	sourceVersionTag := versionTags[0].Tag

	require.NoError(t, sm.Clone(ctx, sourceName, cloneName, sourceVersionTag))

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

	sourceVersionTagsAfter, err := sm.GetVersionTags(ctx, sourceName)
	require.NoError(t, err)
	require.Len(t, sourceVersionTagsAfter, 2, "source should have inherited and post-fork committed Snapshots")
	require.Equal(t, sourceVersionTag, sourceVersionTagsAfter[1].Tag)
	sourceLatestTag := sourceVersionTagsAfter[0].Tag
	require.NotEqual(t, sourceVersionTag, sourceLatestTag, "source post-fork checkpoint must commit a new Snapshot")

	cloneVersionTagsAfter, err := sm.GetVersionTags(ctx, cloneName)
	require.NoError(t, err)
	require.Len(t, cloneVersionTagsAfter, 2, "clone should have inherited and post-fork committed Snapshots")
	require.Equal(t, sourceVersionTag, cloneVersionTagsAfter[1].Tag)
	cloneLatestTag := cloneVersionTagsAfter[0].Tag
	require.NotEqual(t, sourceVersionTag, cloneLatestTag, "clone post-fork checkpoint must commit a new Snapshot")

	// Pin both files to their committed post-fork heads so these reads cannot
	// pass on uncheckpointed Active Snapshot Layer data alone.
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

// TestCreateWithConcurrentGCDoesNotDeadlock exercises the netpoller after
// waitForMount has let the kernel cache the first FUSE_POLL's ENOSYS reply.
// If the kernel still issues FUSE_POLL during epoll_ctl, GC can freeze the
// runtime before the server replies. In that case even Go's test timer stalls
// and the FUSE connection must be aborted from outside the test process.
func TestCreateWithConcurrentGCDoesNotDeadlock(t *testing.T) {
	if os.Getenv("TEST_FUSE_SKIP") == "true" {
		t.Skip("Skipping FUSE tests")
	}

	mountDir, _, cleanup, errChan := setupFuseMount(t)
	defer cleanup()

	// Hammer GC to maximize the odds of a stop-the-world landing while a
	// thread is inside epoll_ctl on a FUSE file.
	stopGC := make(chan struct{})
	gcDone := make(chan struct{})
	go func() {
		defer close(gcDone)
		for {
			select {
			case <-stopGC:
				return
			default:
			}
			runtime.GC()
			time.Sleep(1 * time.Millisecond)
		}
	}()
	defer func() {
		close(stopGC)
		<-gcDone
	}()

	// A single hard deadline for the whole loop, sized below the harness's
	// go-test timeout (make test runs -timeout 30s) so this named failure
	// can fire first. It only catches NON-fatal hangs — a runtime that is
	// alive but stuck: the pre-fix deadlock freezes the runtime, and no
	// timer of any kind can fire then.
	deadline := time.After(15 * time.Second)

	for i := range 100 {
		// Unique per run and iteration: the suite executes with -shuffle on
		// and -count > 1 in some loops. WAL Files are used because the FUSE
		// layer only supports removal (os.Remove) for WAL Files.
		path := filepath.Join(mountDir,
			fmt.Sprintf("gc_deadlock_pin_%d_%d.duckdb.wal", time.Now().UnixNano(), i))

		iterDone := make(chan error, 1)
		go func() {
			// os.File is used deliberately here: it is the trigger path
			// (open → netpoller epoll_ctl → kernel FUSE_POLL).
			f, err := os.Create(path)
			if err != nil {
				iterDone <- err
				return
			}
			if _, err := f.WriteString("deadlock pin"); err != nil {
				f.Close()
				iterDone <- err
				return
			}
			if err := f.Close(); err != nil {
				iterDone <- err
				return
			}
			// Removal can transiently fail with EIO under the GC hammer.
			// The exact mechanism is unverified; the observable fact is
			// that the remove round-trip occasionally returns EIO while
			// runtime.GC() churns. That is a pre-existing wart of the
			// remove path, not the property this test pins, so a bounded
			// retry keeps it out of the way.
			for range 5 {
				err = os.Remove(path)
				if err == nil || os.IsNotExist(err) {
					iterDone <- nil
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			iterDone <- err
		}()

		select {
		case err := <-iterDone:
			if err != nil {
				t.Fatalf("create/write/close/remove %s failed: %v", path, err)
			}
		case <-deadline:
			// No goroutine dump here on purpose: runtime.Stack needs a
			// stop-the-world, which is the very thing that deadlocks in
			// the frozen-runtime case. Plain Fatalf prints fine whenever
			// the runtime is alive at all.
			t.Fatalf("mount I/O on %s made no progress within 15s while runtime.GC ran concurrently — possible FUSE_POLL/netpoller/STW deadlock (is the Poll ENOSYS fix from fsx.go missing?)",
				mountDir)
		}
	}

	// Check for any errors from the FUSE server.
	select {
	case err := <-errChan:
		require.NoError(t, err, "FUSE server reported an error")
	default:
	}
}

// waitForMount uses a file descriptor outside the Go netpoller. The poll
// syscall lets the Go scheduler run the FUSE server, so the first FUSE_POLL
// can return ENOSYS and disable polling on this connection before an os.File
// can trigger a synchronous FUSE_POLL during epoll_ctl.
func waitForMount(mountDir string) error {
	const (
		budget  = 5 * time.Second
		retryIn = 50 * time.Millisecond
	)
	probe := filepath.Join(mountDir, "test_mount_ready.duckdb")

	deadline := time.Now().Add(budget)
	for {
		fd, err := syscall.Open(probe, syscall.O_CREAT|syscall.O_RDWR, 0644)
		if err == nil {
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			_, err = unix.Poll(fds, 0)
			syscall.Close(fd)
			if err == nil && fds[0].Revents&unix.POLLIN == 0 {
				err = fmt.Errorf("poll returned events %#x", fds[0].Revents)
			}
		}
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("mount point %s did not answer a probe within %s: %w", mountDir, budget, err)
		}
		time.Sleep(retryIn)
	}
}

// SetupFuseMount creates a temporary mount directory and mounts a FUSE filesystem
// It returns the mountpoint, a cleanup function, and an error status channel
func setupFuseMount(t *testing.T) (string, *storage.Manager, func(), chan error) {
	return setupFuseMountWithWALDir(t, "/tmp")
}

func setupFuseMountWithWALDir(t *testing.T, walDir string) (string, *storage.Manager, func(), chan error) {
	sm, smCleanup := quackfstest.SetupStorageManager(t)
	t.Cleanup(smCleanup)
	mountDir, unmount, errChan := mountFuse(t, sm, walDir)
	return mountDir, sm, unmount, errChan
}

func mountFuse(t *testing.T, sm *storage.Manager, walDir string) (string, func(), chan error) {
	t.Helper()
	// Create a temporary mount directory
	mountDir, err := os.MkdirTemp("", "fusemnt")
	if err != nil {
		t.Fatalf("TempDir error: %v", err)
	}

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
	}

	if err := waitForMount(mountDir); err != nil {
		defer cleanup()
		t.Fatal(err)
	}

	return mountDir, cleanup, errChan
}

func TestOpenDatabaseFileAndWALFileUseDirectIO(t *testing.T) {
	log := logger.New(os.Stderr)

	dbFile := &dbFile{name: "test.duckdb", log: log}
	dbResp := &fuse.OpenResponse{}
	_, err := dbFile.Open(context.Background(), &fuse.OpenRequest{}, dbResp)
	require.NoError(t, err)
	require.NotZero(t, dbResp.Flags&fuse.OpenDirectIO, "Database Files should bypass the kernel page cache")

	walFile := &walFile{name: "test.duckdb.wal", wm: newFakeWalStore(), log: log}
	walResp := &fuse.OpenResponse{}
	_, err = walFile.Open(context.Background(), &fuse.OpenRequest{}, walResp)
	require.NoError(t, err)
	require.NotZero(t, walResp.Flags&fuse.OpenDirectIO, "already-open WAL File handles must see external Head changes")
}

func TestFilePollReturnsENOSYS(t *testing.T) {
	ctx := context.Background()
	req := &fuse.PollRequest{}
	require.ErrorIs(t, (&dbFile{}).Poll(ctx, req, &fuse.PollResponse{}), syscall.ENOSYS)
	require.ErrorIs(t, (&walFile{}).Poll(ctx, req, &fuse.PollResponse{}), syscall.ENOSYS)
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
	_, err := sm.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)
	require.NoError(t, sm.WriteFile(ctx, filename, []byte("initial"), 0))
	require.NoError(t, sm.Checkpoint(ctx, filename, "v1"))
	require.NoError(t, sm.SetHead(ctx, filename, "v1"))

	file := &dbFile{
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

// fakeFileStore is a hand-rolled, in-memory fileStore for unit tests of node
// behavior. It is deliberately not safe for concurrent use: the unit tests
// that use it are single-goroutine.
type fakeFileStore struct {
	sizes map[string]uint64
	data  map[string][]byte
	files []sqlc.DatabaseFile

	sizeOfErr error
	insertErr error
	getAllErr error
	readErr   error
	writeErr  error
}

var _ fileStore = (*fakeFileStore)(nil)

func newFakeFileStore() *fakeFileStore {
	return &fakeFileStore{
		sizes: make(map[string]uint64),
		data:  make(map[string][]byte),
	}
}

func (f *fakeFileStore) SizeOf(ctx context.Context, filename string) (uint64, error) {
	if f.sizeOfErr != nil {
		return 0, f.sizeOfErr
	}
	size, ok := f.sizes[filename]
	if !ok {
		return 0, types.ErrNotFound
	}
	return size, nil
}

func (f *fakeFileStore) InsertDatabaseFile(ctx context.Context, name string) (uint64, error) {
	if f.insertErr != nil {
		return 0, f.insertErr
	}
	file := sqlc.DatabaseFile{ID: uint64(len(f.files) + 1), Name: name}
	f.files = append(f.files, file)
	f.sizes[name] = 0
	return file.ID, nil
}

func (f *fakeFileStore) GetAllDatabaseFiles(ctx context.Context) ([]sqlc.DatabaseFile, error) {
	if f.getAllErr != nil {
		return nil, f.getAllErr
	}
	return f.files, nil
}

func (f *fakeFileStore) ReadFile(ctx context.Context, filename string, offset uint64, size uint64) ([]byte, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	return f.data[filename], nil
}

func (f *fakeFileStore) WriteFile(ctx context.Context, filename string, data []byte, offset uint64) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	f.data[filename] = append(f.data[filename], data...)
	f.sizes[filename] = offset + uint64(len(data))
	return nil
}

// fakeWalStore is a hand-rolled, in-memory walStore for unit tests of node
// behavior. It is deliberately not safe for concurrent use: the unit tests
// that use it are single-goroutine.
type fakeWalStore struct {
	exists   map[string]bool
	sizes    map[string]uint64
	modTimes map[string]time.Time
	data     map[string][]byte
	names    []string

	createErr   error
	existsErr   error
	fileSizeErr error
	modTimeErr  error
	listErr     error
	removeErr   error
	readErr     error
	syncErr     error
	writeErr    error

	created []string
	removed []string
}

var _ walStore = (*fakeWalStore)(nil)

func newFakeWalStore() *fakeWalStore {
	return &fakeWalStore{
		exists:   make(map[string]bool),
		sizes:    make(map[string]uint64),
		modTimes: make(map[string]time.Time),
		data:     make(map[string][]byte),
	}
}

func (f *fakeWalStore) CheckWritable(ctx context.Context, filename string) error {
	return nil
}

func (f *fakeWalStore) Create(ctx context.Context, filename string) error {
	if f.createErr != nil {
		return f.createErr
	}
	f.created = append(f.created, filename)
	f.exists[filename] = true
	return nil
}

func (f *fakeWalStore) Exists(filename string) (bool, error) {
	if f.existsErr != nil {
		return false, f.existsErr
	}
	return f.exists[filename], nil
}

func (f *fakeWalStore) GetFileSize(filename string) (uint64, error) {
	if f.fileSizeErr != nil {
		return 0, f.fileSizeErr
	}
	return f.sizes[filename], nil
}

func (f *fakeWalStore) GetModTime(filename string) (time.Time, error) {
	if f.modTimeErr != nil {
		return time.Time{}, f.modTimeErr
	}
	return f.modTimes[filename], nil
}

func (f *fakeWalStore) ListWALFiles() ([]string, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.names, nil
}

func (f *fakeWalStore) Remove(ctx context.Context, filename string) error {
	if f.removeErr != nil {
		return f.removeErr
	}
	f.removed = append(f.removed, filename)
	delete(f.exists, filename)
	return nil
}

func (f *fakeWalStore) Read(filename string, offset uint64, size uint64) ([]byte, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	return f.data[filename], nil
}

func (f *fakeWalStore) Sync(filename string) error {
	return f.syncErr
}

func (f *fakeWalStore) Write(ctx context.Context, filename string, data []byte, offset uint64) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	f.data[filename] = append(f.data[filename], data...)
	return len(data), nil
}

// quietLogger returns a logger that discards output, keeping fake-driven
// unit test runs silent.
func quietLogger() *log.Logger {
	return log.NewWithOptions(io.Discard, log.Options{})
}

func TestDBFileWriteReadOnlyErrorReturnsEROFS(t *testing.T) {
	sm := newFakeFileStore()
	// The real storage manager wraps the read-only error; the node must
	// unwrap it with errors.As, so the fake wraps it too.
	sm.writeErr = fmt.Errorf("cannot write to file: %w", &types.ReadOnlyError{
		Filename: "pinned.duckdb",
		Head:     "v1",
	})

	file := &dbFile{
		name:     "pinned.duckdb",
		created:  time.Now(),
		modified: time.Now(),
		accessed: time.Now(),
		sm:       sm,
		log:      quietLogger(),
	}

	err := file.Write(context.Background(),
		&fuse.WriteRequest{Data: []byte("more")}, &fuse.WriteResponse{})
	require.ErrorIs(t, err, syscall.EROFS,
		"a write rejected because a Head pins the file must surface as a read-only filesystem error")
}

func TestDBFileAttrUsesCannedSize(t *testing.T) {
	sm := newFakeFileStore()
	const name = "sized.duckdb"
	sm.sizes[name] = 4096

	created := time.Now().Add(-3 * time.Hour)
	modified := time.Now().Add(-2 * time.Hour)
	accessed := time.Now().Add(-1 * time.Hour)

	file := &dbFile{
		name:     name,
		created:  created,
		modified: modified,
		accessed: accessed,
		sm:       sm,
		log:      quietLogger(),
	}

	var attr fuse.Attr
	require.NoError(t, file.Attr(context.Background(), &attr))
	require.Equal(t, os.FileMode(0644), attr.Mode)
	require.Equal(t, uint64(4096), attr.Size)
	require.Equal(t, modified, attr.Mtime)
	require.Equal(t, created, attr.Ctime)
	require.Equal(t, accessed, attr.Atime)
	require.Equal(t, time.Duration(0), attr.Valid,
		"Database File attrs are not cacheable: another process can switch heads and change the size")
}

func TestDBFileMtimeDuringConcurrentWrites(t *testing.T) {
	sm, _, cleanup := setupTestEnvironment(t)
	defer cleanup()

	ctx := context.Background()
	const name = "concurrent_mtime.duckdb"
	_, err := sm.InsertDatabaseFile(ctx, name)
	require.NoError(t, err)

	initialMtime := time.Now().Add(-time.Hour)
	file := &dbFile{name: name, modified: initialMtime, sm: sm, log: quietLogger()}
	req := &fuse.WriteRequest{Data: []byte("data")}

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				var resp fuse.WriteResponse
				var attr fuse.Attr
				if err := file.Write(ctx, req, &resp); err != nil {
					t.Errorf("write: %v", err)
					return
				}
				if err := file.Attr(ctx, &attr); err != nil {
					t.Errorf("get attributes: %v", err)
					return
				}
				if !attr.Mtime.After(initialMtime) {
					t.Errorf("mtime %v did not advance after write", attr.Mtime)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestWalFileAttrFallsBackToNodeTimestampsWhenModTimeMissing(t *testing.T) {
	wm := newFakeWalStore()
	const name = "gone.duckdb.wal"
	wm.exists[name] = true
	wm.sizes[name] = 4096
	// os.IsNotExist matches a *fs.PathError wrapping ENOENT, which is what
	// an os.Stat probe produces. In production the real WAL manager
	// swallows not-exist errors from GetModTime, so this fallback branch
	// is defensive-only — the fake is what makes it reachable at all.
	wm.modTimeErr = &iofs.PathError{Op: "stat", Path: name, Err: syscall.ENOENT}

	created := time.Now().Add(-3 * time.Hour)
	modified := time.Now().Add(-2 * time.Hour)
	accessed := time.Now().Add(-1 * time.Hour)

	file := &walFile{
		name:     name,
		created:  created,
		modified: modified,
		accessed: accessed,
		wm:       wm,
		log:      quietLogger(),
	}

	var attr fuse.Attr
	require.NoError(t, file.Attr(context.Background(), &attr))
	require.Equal(t, os.FileMode(0644), attr.Mode)
	require.Equal(t, uint64(0), attr.Size,
		"the fallback must report size zero, not the size the store probed")
	require.Equal(t, modified, attr.Mtime)
	require.Equal(t, created, attr.Ctime)
	require.Equal(t, accessed, attr.Atime)
}

func TestWalFileAttrSizeProbeErrorPropagates(t *testing.T) {
	wm := newFakeWalStore()
	wm.fileSizeErr = &iofs.PathError{Op: "stat", Path: "gone.duckdb.wal", Err: syscall.ENOENT}

	file := &walFile{
		name:     "gone.duckdb.wal",
		created:  time.Now(),
		modified: time.Now(),
		accessed: time.Now(),
		wm:       wm,
		log:      quietLogger(),
	}

	var attr fuse.Attr
	err := file.Attr(context.Background(), &attr)
	require.ErrorIs(t, err, os.ErrNotExist,
		"an error from the size probe must propagate, not fall back")
}

func TestDirLookupMissingDatabaseFileReturnsENOENT(t *testing.T) {
	dir := Dir{sm: newFakeFileStore(), wm: newFakeWalStore(), log: quietLogger()}

	_, err := dir.Lookup(context.Background(), &fuse.LookupRequest{Name: "missing.duckdb"}, &fuse.LookupResponse{})
	require.ErrorIs(t, err, syscall.ENOENT,
		"looking up a Database File absent from storage must surface as ENOENT")
}

func TestDirLookupInvalidExtensionReturnsENOENT(t *testing.T) {
	dir := Dir{sm: newFakeFileStore(), wm: newFakeWalStore(), log: quietLogger()}

	// Lookup rejects invalid extensions with ENOENT (not EINVAL, which
	// Create and Remove use): to the kernel a bad name simply doesn't
	// resolve to anything in this directory.
	_, err := dir.Lookup(context.Background(), &fuse.LookupRequest{Name: "notes.txt"}, &fuse.LookupResponse{})
	require.ErrorIs(t, err, syscall.ENOENT,
		"looking up a name with an invalid extension must surface as ENOENT")
}

func TestDirLookupWALFileReturnsNode(t *testing.T) {
	wm := newFakeWalStore()
	const name = "db.duckdb.wal"
	modTime := time.Now().Add(-30 * time.Minute).Truncate(time.Second)
	wm.exists[name] = true
	wm.sizes[name] = 512
	wm.modTimes[name] = modTime

	dir := Dir{sm: newFakeFileStore(), wm: wm, log: quietLogger()}

	resp := &fuse.LookupResponse{EntryValid: time.Second}
	node, err := dir.Lookup(context.Background(), &fuse.LookupRequest{Name: name}, resp)
	require.NoError(t, err)
	require.Zero(t, resp.EntryValid, "WAL lookup must revalidate after an external Head change")

	file, ok := node.(*walFile)
	require.True(t, ok, "a WAL File name must resolve to a walFile node")
	require.Equal(t, modTime, file.created, "the node's created time seeds from the WAL mod time")
	require.Equal(t, modTime, file.modified, "the node's modified time seeds from the WAL mod time")

	var attr fuse.Attr
	require.NoError(t, file.Attr(context.Background(), &attr))
	require.Equal(t, os.FileMode(0644), attr.Mode)
	require.Equal(t, uint64(512), attr.Size)
	require.Equal(t, modTime, attr.Mtime)
	require.Zero(t, attr.Valid)
}
