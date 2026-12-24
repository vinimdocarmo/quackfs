package storage_test

// Finding MC-5 (round 3 re-confirmation, source revision 3884302): "Restart
// after commit-before-unlink republishes the same WAL generation" (invariant
// OnePublicationPerWALGeneration, counterexample
// spec/output/MC_hunt_1_nounlink_bfs.out, config MC_hunt_1_durable_publication.cfg,
// 48-state first witness, faults.crash = 1).
//
// Mechanism under test: WALManager.Remove (internal/storage/wal/wal.go:246)
// first commits the durable publication (CheckpointWAL at wal.go:273 — the SQL
// commit in internal/storage/snapshotcommit/snapshotcommit.go:343, which also
// CONSUMES the upload reservation, DeleteReservation at snapshotcommit.go:337)
// and only then unlinks the WAL companion (os.Remove at wal.go:281). A process
// death in that window leaves the companion on disk with its generation
// already published and the reservation consumed; the uncertain-commit marker
// and failedRemovals are in-memory only (snapshotcommit.go:162, wal.go:32),
// and CheckpointWAL mints a fresh uuid tag per call (storage.go:491), so after
// a restart the replayed companion publishes a SECOND complete version covering
// the same WAL generation's effects.
//
// Escalation ladder, in source order:
//   Level 0 — pure black-box control (correct behavior; the crash window is
//             not enterable through the public API).
//   Level 1 — environment assistance, NO source change: chflags uchg makes
//             the companion un-deletable (the EPERM a failing disk / locked
//             file would give), so the REAL wm.Remove runs end to end: the
//             commit succeeds, the unlink fails. That is the counterexample's
//             durable post-window state; restart + replay + a second real
//             wm.Remove then republish the same WAL generation.
//   Level 2 — state injection: mgr.CheckpointWAL is the exact statement
//             wm.Remove executes at wal.go:273, so calling it directly and
//             not unlinking instantiates the CE's crash step (states 24->25,
//             faults.crash=1).
//   Level 3 — minimal source modification (failpoint): a patch inserts an
//             env-gated os.Exit(137) between wal.go:273 and wal.go:281 so a
//             REAL process dies in the window; the parent re-execs the test
//             binary for the pre-crash and post-crash phases. The test skips
//             itself when running against unpatched source.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/db/sqlc"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/internal/storage/wal"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

// mc5FileStore is a file-backed object store so object data survives process
// death (as S3 would), letting the Level-3 pre-crash and post-crash child
// processes share one store by directory.
type mc5FileStore struct {
	dir string
	mu  sync.Mutex
}

func mc5NewFileStore(t *testing.T) (*mc5FileStore, string) {
	t.Helper()
	dir := t.TempDir()
	return &mc5FileStore{dir: dir}, dir
}

func mc5FileStoreAt(dir string) *mc5FileStore {
	return &mc5FileStore{dir: dir}
}

func (s *mc5FileStore) path(key string) string {
	return filepath.Join(s.dir, filepath.FromSlash(key))
}

func (s *mc5FileStore) PutObject(_ context.Context, key string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.path(key)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o644)
}

func (s *mc5FileStore) GetObject(_ context.Context, key string, dataRange [2]uint64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := os.ReadFile(s.path(key))
	if err != nil {
		return nil, err
	}
	if dataRange[0] > dataRange[1] || dataRange[1] >= uint64(len(data)) {
		return nil, fmt.Errorf("invalid range %v for object of size %d", dataRange, len(data))
	}
	return append([]byte(nil), data[dataRange[0]:dataRange[1]+1]...), nil
}

func (s *mc5FileStore) objectCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0
	}
	for _, e := range entries {
		if e.IsDir() {
			sub, err := os.ReadDir(filepath.Join(s.dir, e.Name()))
			if err != nil {
				continue
			}
			for _, se := range sub {
				if !se.IsDir() {
					n++
				}
			}
		} else {
			n++
		}
	}
	return n
}

// mc5Sweep empties the metadata tables the current schema (db/schema.sql)
// defines, in foreign-key-safe order.
func mc5Sweep(t *testing.T) {
	t.Helper()
	db := quackfstest.SetupDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	for _, table := range []string{
		"heads", "layer_references", "chunks", "snapshot_layers",
		"version_tags", "reservations", "database_files",
	} {
		_, err := db.Exec("DELETE FROM " + table)
		require.NoError(t, err, "failed to clean %s", table)
	}
}

func mc5DBCount(t *testing.T, query string) int64 {
	t.Helper()
	db := quackfstest.SetupDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	var n int64
	require.NoError(t, db.QueryRow(query).Scan(&n))
	return n
}

func mc5Tags(versionTags []sqlc.VersionTag) []string {
	tags := make([]string, 0, len(versionTags))
	for _, v := range versionTags {
		tags = append(tags, v.Tag)
	}
	return tags
}

func mc5ReadFull(t *testing.T, mgr *storage.Manager, filename string) []byte {
	t.Helper()
	ctx := context.Background()
	size, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err)
	data, err := mgr.ReadFile(ctx, filename, 0, size)
	require.NoError(t, err)
	return data
}

// mc5AssertOnePublished asserts the pre-violation half: exactly one version,
// the companion still on disk, and the reservation consumed (the successful
// publication deleted it in the same transaction — snapshotcommit.go:337).
func mc5AssertOnePublished(t *testing.T, mgr *storage.Manager, filename, walPath string) {
	t.Helper()
	versionTags, err := mgr.GetVersionTags(context.Background(), filename)
	require.NoError(t, err)
	require.Len(t, versionTags, 1, "pre-violation: one version published for this WAL generation")
	require.FileExists(t, walPath, "the WAL companion is still on disk (crash before unlink)")
	require.Equal(t, int64(0), mc5DBCount(t, "SELECT count(*) FROM reservations"),
		"the successful publication CONSUMED its reservation (snapshotcommit.go:337): the cross-crash dedup half is gone")
}

// mc5AssertRepublished asserts the MC-5 violation: one WAL generation
// published as two distinct complete versions, a duplicate object uploaded,
// and readers able to see both versions' identical effects.
func mc5AssertRepublished(t *testing.T, mgr *storage.Manager, filename string, store *mc5FileStore) {
	t.Helper()
	ctx := context.Background()

	versionTags, err := mgr.GetVersionTags(ctx, filename)
	require.NoError(t, err)
	tags := mc5Tags(versionTags)
	require.Len(t, versionTags, 2,
		"OnePublicationPerWALGeneration: the same WAL generation must not be published twice; got %d versions %v", len(versionTags), tags)
	require.NotEqual(t, versionTags[0].ID, versionTags[1].ID, "two distinct version rows")
	require.NotEqual(t, versionTags[0].Tag, versionTags[1].Tag,
		"CheckpointWAL minted a fresh uuid tag for the retry (storage.go:491), so the tag-uniqueness guard never fires")

	require.Equal(t, 2, store.objectCount(),
		"the retry uploaded a duplicate object holding the same bytes")

	// Readers (op log / time travel via SetHead, cmd/op/main.go:441,380) see
	// two complete versions covering the same WAL generation's effects.
	for _, tag := range tags {
		require.NoError(t, mgr.SetHead(ctx, filename, tag))
		require.Equal(t, "first", string(mc5ReadFull(t, mgr, filename)),
			"version %s covers the same WAL generation's effects", tag)
	}
	require.NoError(t, mgr.DeleteHead(ctx, filename))
	require.Equal(t, "first", string(mc5ReadFull(t, mgr, filename)), "unversioned read still resolves the effects")

	t.Logf("MC-5 REPRODUCED: one WAL generation published as two complete versions %v (duplicate objects: %d)", tags, store.objectCount())
}

// mc5PreCrash runs the writer sequence of the counterexample (CE states
// 2-5): create the database file and its WAL companion, write the
// generation's bytes into the active layer, and mirror them into the
// companion.
func mc5PreCrash(t *testing.T, mgr *storage.Manager, wm *wal.WALManager, filename, walName string) {
	t.Helper()
	ctx := context.Background()
	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)
	n, err := wm.Write(ctx, walName, []byte("first"), 0)
	require.NoError(t, err)
	require.Equal(t, len("first"), n)
	require.NoError(t, mgr.WriteFile(ctx, filename, []byte("first"), 0))
}

// ---------------------------------------------------------------------------
// Level 0 — pure black-box control.
// ---------------------------------------------------------------------------

func TestMC5Level0BlackBoxControl(t *testing.T) {
	mc5Sweep(t)
	ctx := context.Background()
	store, _ := mc5NewFileStore(t)
	mgr, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	t.Cleanup(cleanup)

	filename := "mc5_l0_control.duckdb"
	walName := filename + ".wal"
	walDir := t.TempDir()
	wm := wal.NewWALManager(walDir, mgr, logger.New(os.Stderr))

	mc5PreCrash(t, mgr, wm, filename, walName)

	// Normal DuckDB CHECKPOINT flow: the removal publishes and unlinks.
	require.NoError(t, wm.Remove(ctx, walName))
	require.NoFileExists(t, wm.GetFilePath(walName))

	versionTags, err := mgr.GetVersionTags(ctx, filename)
	require.NoError(t, err)
	require.Len(t, versionTags, 1, "Level 0 control: exactly one publication per WAL generation")
	require.Equal(t, "first", string(mc5ReadFull(t, mgr, filename)))

	t.Logf("Level 0: black-box flow published exactly one version (%s) and unlinked the companion; "+
		"the crash window between wal.go:273 (commit) and wal.go:281 (unlink) is not enterable "+
		"through the public API, so this level cannot trigger the finding", versionTags[0].Tag)
}

// ---------------------------------------------------------------------------
// Level 1 — environment assistance (no source change): a real wm.Remove
// whose unlink fails, leaving the commit-before-unlink durable state.
// ---------------------------------------------------------------------------

func TestMC5Level1UnlinkFailureRepublishesSameWALGeneration(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the chflags-based unlink failure is darwin-only")
	}
	mc5Sweep(t)
	ctx := context.Background()
	store, _ := mc5NewFileStore(t)
	mgr, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	t.Cleanup(cleanup)

	filename := "mc5_l1_unlinkfail.duckdb"
	walName := filename + ".wal"
	walDir := t.TempDir()
	walPath := filepath.Join(walDir, walName)
	wm := wal.NewWALManager(walDir, mgr, logger.New(os.Stderr))

	mc5PreCrash(t, mgr, wm, filename, walName)

	// Make the companion un-deletable — the EPERM a locked file / failing
	// disk returns. The system logic is untouched.
	require.NoError(t, exec.Command("chflags", "uchg", walPath).Run())

	// The REAL entry path (FUSE Dir.Remove -> wm.Remove): the checkpoint
	// commit succeeds (version published, reservation consumed), the unlink
	// fails, and wm.Remove returns an error having already published.
	require.Error(t, wm.Remove(ctx, walName), "the unlink fails after the commit")
	mc5AssertOnePublished(t, mgr, filename, walPath)

	// The companion becomes deletable again (the crash/unlink failure was
	// the only obstacle), then the manager restarts (CE states 25-26).
	require.NoError(t, exec.Command("chflags", "nouchg", walPath).Run())
	db := quackfstest.SetupDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	restarted := storage.NewManager(db, store, logger.New(os.Stderr))
	wmRestarted := wal.NewWALManager(walDir, restarted, logger.New(os.Stderr))

	// CE states 27-29: the still-present companion's effects are replayed
	// into the active layer (what DuckDB does when it opens a database
	// whose .wal is present).
	require.NoError(t, restarted.WriteFile(ctx, filename, []byte("first"), 0))

	// CE states 30-48: the next real removal publishes again — fresh uuid
	// tag, reservation lookup misses (the first publication consumed it).
	require.NoError(t, wmRestarted.Remove(ctx, walName))
	require.NoFileExists(t, walPath)

	mc5AssertRepublished(t, restarted, filename, store)
}

// ---------------------------------------------------------------------------
// Level 2 — state injection: instantiate the CE crash step via the exact
// statement wm.Remove executes at wal.go:273.
// ---------------------------------------------------------------------------

func TestMC5Level2CrashPointInjectionRepublishesSameWALGeneration(t *testing.T) {
	mc5Sweep(t)
	ctx := context.Background()
	store, _ := mc5NewFileStore(t)
	mgr, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	t.Cleanup(cleanup)

	filename := "mc5_l2_crashpoint.duckdb"
	walName := filename + ".wal"
	walDir := t.TempDir()
	walPath := filepath.Join(walDir, walName)
	wm := wal.NewWALManager(walDir, mgr, logger.New(os.Stderr))

	mc5PreCrash(t, mgr, wm, filename, walName)

	// STATE INJECTION (documented as such): the counterexample's crash step
	// (CE states 24->25, faults.crash=1) is a process death between
	// wal.go:273 and wal.go:281. mgr.CheckpointWAL is the exact call
	// wm.Remove makes at wal.go:273; invoking it and not unlinking leaves
	// the identical post-crash durable state.
	require.NoError(t, mgr.CheckpointWAL(ctx, filename))
	mc5AssertOnePublished(t, mgr, filename, walPath)

	// Restart (fresh Manager, in-memory state lost), replay, second removal.
	db := quackfstest.SetupDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	restarted := storage.NewManager(db, store, logger.New(os.Stderr))
	wmRestarted := wal.NewWALManager(walDir, restarted, logger.New(os.Stderr))
	require.NoError(t, restarted.WriteFile(ctx, filename, []byte("first"), 0))
	require.NoError(t, wmRestarted.Remove(ctx, walName))
	require.NoFileExists(t, walPath)

	mc5AssertRepublished(t, restarted, filename, store)
}

// ---------------------------------------------------------------------------
// Level 3 — minimal source modification (failpoint): a REAL process dies in
// the commit-before-unlink window. Requires the patch described in the test
// file header (env-gated os.Exit(137) between wal.go:273 and wal.go:281);
// skips itself when running against unpatched source.
// ---------------------------------------------------------------------------

func TestMC5Level3ProcessDeathInWindowRepublishesSameWALGeneration(t *testing.T) {
	switch os.Getenv("MC5_PHASE") {
	case "die-in-window":
		mc5ChildDieInWindow(t)
		return
	case "post-crash":
		mc5ChildPostCrash(t)
		return
	case "":
		// parent below
	default:
		t.Fatalf("unknown MC5_PHASE %q", os.Getenv("MC5_PHASE"))
	}

	mc5Sweep(t)
	bin := os.Args[0]
	walDir := t.TempDir()
	storeDir := t.TempDir()
	filename := "mc5_l3_processdeath.duckdb"
	walName := filename + ".wal"
	walPath := filepath.Join(walDir, walName)

	// Phase 1: a real process runs the writer sequence and the real
	// wm.Remove; the failpoint kills it after the SQL commit, before the
	// unlink.
	out, code := mc5RunChild(t, bin, "die-in-window", walDir, storeDir, filename, "1")
	t.Logf("Level 3 phase 1 (die-in-window child): exit=%d\n%s", code, mc5TrimTestNoise(out))
	if code == 0 && strings.Contains(out, "MC5-NO-FAILPOINT") {
		t.Skip("Level 3 needs the documented wal.go failpoint patch (env-gated os.Exit between CheckpointWAL and os.Remove); source is unpatched")
	}
	require.Equal(t, 137, code, "the child should have died inside the commit-before-unlink window.\nchild output:\n%s", out)
	require.FileExists(t, walPath, "the process died before the WAL unlink")

	// Durable post-crash state: exactly one published version, reservation
	// consumed, one uploaded object.
	require.Equal(t, int64(1), mc5DBCount(t, "SELECT count(*) FROM version_tags"),
		"post-crash: the pre-crash publication committed")
	require.Equal(t, int64(0), mc5DBCount(t, "SELECT count(*) FROM reservations"),
		"post-crash: the successful publication consumed the reservation (snapshotcommit.go:337)")
	store := mc5FileStoreAt(storeDir)
	require.Equal(t, 1, store.objectCount(), "post-crash: one uploaded object")

	// Phase 2: a fresh process restarts, replays the companion, and runs the
	// next real removal.
	out, code = mc5RunChild(t, bin, "post-crash", walDir, storeDir, filename, "0")
	t.Logf("Level 3 phase 2 (post-crash child): exit=%d\n%s", code, mc5TrimTestNoise(out))
	require.Equal(t, 0, code, "post-crash child failed.\nchild output:\n%s", out)
	require.Contains(t, out, "MC-5 REPRODUCED", "the post-crash child must report the violation.\nchild output:\n%s", out)
	require.NoFileExists(t, walPath, "the second removal unlinked the companion")
}

func mc5RunChild(t *testing.T, bin, phase, walDir, storeDir, filename, dieFlag string) (string, int) {
	t.Helper()
	cmd := exec.Command(bin,
		"-test.run", "^TestMC5Level3ProcessDeathInWindowRepublishesSameWALGeneration$",
		"-test.v", "-test.timeout", "120s")
	cmd.Env = append(os.Environ(),
		"MC5_PHASE="+phase,
		"MC5_WALDIR="+walDir,
		"MC5_STOREDIR="+storeDir,
		"MC5_FILENAME="+filename,
		"QUACKFS_MC5_DIE_IN_WINDOW="+dieFlag,
	)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	if err == nil {
		return buf.String(), 0
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("failed to run child phase %s: %v", phase, err)
	}
	return buf.String(), exitErr.ExitCode()
}

// mc5TrimTestNoise strips go-test framing lines from child output so parent
// logs stay readable.
func mc5TrimTestNoise(out string) string {
	lines := strings.Split(out, "\n")
	kept := make([]string, 0, len(lines))
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || t == "PASS" || strings.HasPrefix(t, "=== RUN") ||
			strings.HasPrefix(t, "--- PASS") || strings.HasPrefix(t, "ok  \t") ||
			strings.Contains(t, "testing: warning") {
			continue
		}
		kept = append(kept, l)
	}
	return strings.Join(kept, "\n")
}

func mc5ChildDieInWindow(t *testing.T) {
	ctx := context.Background()
	walDir := os.Getenv("MC5_WALDIR")
	storeDir := os.Getenv("MC5_STOREDIR")
	filename := os.Getenv("MC5_FILENAME")
	walName := filename + ".wal"

	store := mc5FileStoreAt(storeDir)
	mgr, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	t.Cleanup(cleanup) // never runs: the process dies inside wm.Remove
	wm := wal.NewWALManager(walDir, mgr, logger.New(os.Stderr))

	mc5PreCrash(t, mgr, wm, filename, walName)

	// The real entry path. With the failpoint patch compiled in, the
	// process exits 137 inside this call — after CheckpointWAL's SQL
	// commit, before os.Remove. Without the patch, the removal completes.
	require.NoError(t, wm.Remove(ctx, walName))
	require.NoFileExists(t, wm.GetFilePath(walName))
	fmt.Println("MC5-NO-FAILPOINT")
}

func mc5ChildPostCrash(t *testing.T) {
	ctx := context.Background()
	walDir := os.Getenv("MC5_WALDIR")
	storeDir := os.Getenv("MC5_STOREDIR")
	filename := os.Getenv("MC5_FILENAME")
	walName := filename + ".wal"

	// A fresh process: new Manager over the same Postgres, same WAL
	// directory, same object store.
	db := quackfstest.SetupDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	store := mc5FileStoreAt(storeDir)
	restarted := storage.NewManager(db, store, logger.New(os.Stderr))
	wm := wal.NewWALManager(walDir, restarted, logger.New(os.Stderr))

	require.FileExists(t, wm.GetFilePath(walName), "post-crash: the companion survived the process death")

	// CE states 27-29: replay the companion's effects, then the next real
	// removal (CE states 30-48).
	require.NoError(t, restarted.WriteFile(ctx, filename, []byte("first"), 0))
	require.NoError(t, wm.Remove(ctx, walName))
	require.NoFileExists(t, wm.GetFilePath(walName))

	mc5AssertRepublished(t, restarted, filename, store)
}
