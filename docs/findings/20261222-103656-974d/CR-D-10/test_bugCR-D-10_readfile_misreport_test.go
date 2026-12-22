package storage

// Reproduction test for finding CR-D-10:
// "A failed file-ID lookup is misreported as file not found"
//
// Mechanism under test (worktree @ 61c9c73):
//
//   - Manager.ReadFile (internal/storage/storage.go:210-218) begins a
//     read-only transaction, then resolves the filename via the tx-bound
//     meta.GetFileIDByName.
//   - MetadataStore.GetFileIDByName (internal/storage/metadata/metadata.go:72)
//     returns a zero ID for EVERY lookup error, not only sql.ErrNoRows.
//   - ReadFile checks `fileID == 0` BEFORE `err != nil`, so any lookup error
//     (statement timeout, cancelled context, dropped connection, permission
//     error, ...) is reported to the caller as "file not found". The
//     err-preserving branch directly below it is dead code.
//
// The sole production consumer of ReadFile is the FUSE read path
// (internal/fsx/fsx.go:451, dbFile.Read), which returns this error verbatim to
// the kernel — so this is the error end users observe when reading an
// existing file during a metadata-store failure.
//
// Two triggers are exercised:
//
//  1. TestReproCRD10ReadFileMisreportsLookupFailureAsNotFound (deterministic):
//     an operator/migration session holds an ACCESS EXCLUSIVE lock on `files`
//     (exactly what ALTER TABLE takes) while the reader's session has a
//     production-standard statement_timeout. The reader's read-only
//     transaction begins fine, but its `SELECT id FROM files WHERE name = $1`
//     blocks on the lock and fails with SQLSTATE 57014
//     ("canceling statement due to statement timeout") — a query error after
//     the read transaction has begun.
//
//  2. TestReproCRD10Level1UserAbortedRead (timing assistance only, no fault
//     injected): a read whose request context is cancelled mid-flight (a user
//     aborting a hung read). The cancellation is swept across the window
//     between BeginTx and the file-ID query.
//
// Expected (correct) behavior: ReadFile returns the underlying lookup error
// (e.g. "failed to get file ID: pq: canceling statement due to statement
// timeout"), as its own dead error-handling branch and the sibling SizeOf
// path (storage.go:171-178) intend. Observed (buggy) behavior: ReadFile
// returns "file not found" for a file that exists.

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	clog "github.com/charmbracelet/log"
	_ "github.com/lib/pq"

	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

// reproObjectStore satisfies the unexported objectStore interface. The
// reproduction never reaches the object store (the fault happens during the
// metadata lookup, before any chunk access), so any call fails loudly rather
// than silently fabricating data.
type reproObjectStore struct{}

func (reproObjectStore) PutObject(ctx context.Context, key string, data []byte) error {
	return fmt.Errorf("reproObjectStore.PutObject unexpectedly called (key=%s)", key)
}

func (reproObjectStore) GetObject(ctx context.Context, key string, dataRange [2]uint64) ([]byte, error) {
	return nil, fmt.Errorf("reproObjectStore.GetObject unexpectedly called (key=%s)", key)
}

type reproEnv struct {
	mgr   *Manager
	pool  *sql.DB
	admin *sql.DB
	db    string
}

// setupReproCRD10 provisions an isolated environment for one test: an admin
// connection (for the lock/timeout), a Manager whose pool inherits a 2s
// statement_timeout, and a file created through the public API
// (InsertFile + WriteFile — writes stay in the active layer, so no object
// store is involved).
func setupReproCRD10(t *testing.T, filename string, mgrLog *clog.Logger) *reproEnv {
	t.Helper()

	connStr := os.Getenv("POSTGRES_TEST_CONN")
	if connStr == "" {
		t.Fatal("POSTGRES_TEST_CONN not set")
	}

	ctx := context.Background()

	admin, err := sql.Open("postgres", connStr)
	if err != nil {
		t.Fatalf("open admin: %v", err)
	}
	if err := admin.PingContext(ctx); err != nil {
		t.Fatalf("ping admin: %v", err)
	}

	var dbName string
	if err := admin.QueryRowContext(ctx, "SELECT current_database()").Scan(&dbName); err != nil {
		t.Fatalf("current_database: %v", err)
	}

	// Production-style statement_timeout: statements blocked longer than 2s
	// fail with SQLSTATE 57014 instead of hanging. ALTER DATABASE applies to
	// NEW sessions only, so it must run before the Manager's pool opens its
	// connections.
	if _, err := admin.ExecContext(ctx, fmt.Sprintf(`ALTER DATABASE %s SET statement_timeout TO '2s'`, dbName)); err != nil {
		t.Fatalf("set statement_timeout: %v", err)
	}

	pool, err := sql.Open("postgres", connStr)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	mgr := NewManager(pool, reproObjectStore{}, mgrLog)

	// Start from a clean slate for this file.
	if _, err := pool.ExecContext(ctx, "DELETE FROM files WHERE name = $1", filename); err != nil {
		t.Fatalf("cleanup stale row: %v", err)
	}

	if _, err := mgr.InsertFile(ctx, filename); err != nil {
		t.Fatalf("InsertFile: %v", err)
	}
	if err := mgr.WriteFile(ctx, filename, []byte("hello from CR-D-10"), 0); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	env := &reproEnv{mgr: mgr, pool: pool, admin: admin, db: dbName}

	t.Cleanup(func() {
		_, _ = pool.ExecContext(context.Background(), "DELETE FROM files WHERE name = $1", filename)
		_, _ = admin.ExecContext(context.Background(), fmt.Sprintf("ALTER DATABASE %s RESET statement_timeout", dbName))
		_ = pool.Close()
		_ = admin.Close()
	})
	return env
}

// TestReproCRD10ReadFileMisreportsLookupFailureAsNotFound is the
// deterministic reproduction. During a metadata lookup failure (SELECT on
// `files` blocked by a migration-style ACCESS EXCLUSIVE lock, failing with a
// statement timeout), ReadFile reports "file not found" for a file that
// exists, while the sibling read path SizeOf preserves the real error.
func TestReproCRD10ReadFileMisreportsLookupFailureAsNotFound(t *testing.T) {
	const filename = "repro-crd10.duckdb"
	env := setupReproCRD10(t, filename, logger.New(os.Stderr))
	ctx := context.Background()

	// Control read with no fault: the file reads fine.
	data, err := env.mgr.ReadFile(ctx, filename, 0, 6)
	if err != nil {
		t.Fatalf("control read before the fault should succeed, got: %v", err)
	}
	if string(data) != "hello " {
		t.Fatalf("control read content: got %q, want %q", data, "hello ")
	}
	t.Logf("control read OK: %q — the file exists and reads fine", data)

	// Fault: an operator/migration session holds ACCESS EXCLUSIVE on `files`
	// (this is the lock ALTER TABLE takes). The reader's read-only
	// transaction still begins, but its `SELECT id FROM files WHERE name=$1`
	// blocks on the lock and fails after the 2s statement_timeout.
	adminTx, err := env.admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("admin BeginTx: %v", err)
	}
	defer adminTx.Rollback()
	if _, err := adminTx.ExecContext(ctx, "LOCK TABLE files IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatalf("admin LOCK TABLE: %v", err)
	}
	t.Log("fault injected: ACCESS EXCLUSIVE lock held on `files` (migration scenario)")

	// THE BUG: ReadFile on the EXISTING file misreports the lookup failure.
	start := time.Now()
	_, readErr := env.mgr.ReadFile(ctx, filename, 0, 6)
	elapsed := time.Since(start)
	if readErr == nil {
		t.Fatal("ReadFile unexpectedly succeeded while `files` was locked")
	}
	t.Logf("ReadFile during fault: err=%q after %v", readErr, elapsed)

	if elapsed < 1500*time.Millisecond {
		t.Fatalf("ReadFile failed too fast (%v): the lookup was expected to block on the lock and hit the 2s statement_timeout", elapsed)
	}
	if readErr.Error() != "file not found" {
		t.Fatalf("expected the misreported error %q, got: %v", "file not found", readErr)
	}
	if strings.Contains(readErr.Error(), "timeout") {
		t.Fatalf("the real cause leaked into ReadFile's error, contradicting the finding: %v", readErr)
	}
	t.Log(`BUG REPRODUCED: ReadFile returned "file not found" for an existing file; the real cause (statement timeout, SQLSTATE 57014) is hidden`)

	// Contrast: the sizing read path (what FUSE stat/Lookup use via SizeOf,
	// fsx.go:143/420) preserves the real DB error during the same fault.
	_, sizeErr := env.mgr.SizeOf(ctx, filename)
	t.Logf("SizeOf during the same fault: err=%v", sizeErr)
	if sizeErr == nil || !strings.Contains(sizeErr.Error(), "statement timeout") {
		t.Fatalf("expected SizeOf to surface the real DB error (statement timeout), got: %v", sizeErr)
	}

	// After the lock is released, the same read succeeds: the file existed
	// all along, so the earlier "file not found" was a misreport.
	if err := adminTx.Rollback(); err != nil {
		t.Fatalf("release lock: %v", err)
	}
	data, err = env.mgr.ReadFile(ctx, filename, 0, 6)
	if err != nil {
		t.Fatalf("read after the fault cleared should succeed, got: %v", err)
	}
	if string(data) != "hello " {
		t.Fatalf("post-fault read content: got %q, want %q", data, "hello ")
	}
	t.Logf("read after fault cleared: %q — the file existed all along", data)
}

// TestReproCRD10Level1UserAbortedRead is the timing-assisted variant: no DB
// fault is injected; a read's request context is cancelled mid-flight (a user
// aborting a hung read). If the cancellation lands after BeginTx succeeded
// but before the file-ID query completed, ReadFile must report the
// cancellation — the bug makes it report "file not found" instead.
func TestReproCRD10Level1UserAbortedRead(t *testing.T) {
	const filename = "repro-crd10-sweep.duckdb"
	env := setupReproCRD10(t, filename, clog.New(io.Discard))

	// Sanity: the file reads fine with a live context.
	if _, err := env.mgr.ReadFile(context.Background(), filename, 0, 6); err != nil {
		t.Fatalf("sanity read: %v", err)
	}

	hitDelay := time.Duration(-1)
	for i := 0; i < 250 && hitDelay < 0; i++ {
		delay := time.Duration(i) * 40 * time.Microsecond
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(delay)
			cancel()
		}()
		_, err := env.mgr.ReadFile(ctx, filename, 0, 6)
		cancel()
		if err == nil {
			continue // cancellation landed after the read completed
		}
		if err.Error() == "file not found" {
			// Candidate misreport: prove the file still exists with an
			// immediate control read on a fresh context (retries tolerate a
			// pooled connection left dirty by the cancelled BEGIN).
			confirmed := false
			for attempt := 0; attempt < 3 && !confirmed; attempt++ {
				fresh, freshErr := env.mgr.ReadFile(context.Background(), filename, 0, 6)
				if freshErr == nil && string(fresh) == "hello " {
					confirmed = true
				} else {
					time.Sleep(50 * time.Millisecond)
				}
			}
			if confirmed {
				hitDelay = delay
				break
			}
			// Inconclusive iteration; keep sweeping.
			continue
		}
		// Otherwise the outcome was correctly reported (e.g. "failed to
		// begin transaction: context canceled" when the cancellation landed
		// before BeginTx) — keep sweeping.
	}
	if hitDelay >= 0 {
		t.Logf("LEVEL 1 HIT: cancelling the read context ~%v into the call made ReadFile return %q for an existing file; a control read immediately after succeeds", hitDelay, "file not found")
	} else {
		t.Log("Level 1 sweep did not land the cancellation in the window this run (timing); the deterministic test carries the reproduction")
	}
}
