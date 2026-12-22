// Reproduction test for finding CR-D-7:
//   "A committed-chunk read can wait indefinitely on a saturated SQL pool"
//
// Mechanism under test (affected sites, pinned revision 61c9c73):
//   internal/storage/storage.go:198 - ReadFile begins a read-only transaction
//                                   from the caller-provided pool and HOLDS one
//                                   of its connections for the whole read
//   internal/storage/storage.go:553 - getChunkData re-enters the same pool
//                                   (mgr.metaStore.GetObjectKey) for the
//                                   object-key lookup of a committed chunk,
//                                   instead of using the WithTx-bound store
//
// Trigger pre-condition (from the finding itself): a caller-provided capped
// pool (e.g. db.SetMaxOpenConns(1)), which is the standard, supported way to
// configure the *sql.DB that storage.NewManager's public constructor accepts.
// The shipped wiring (internal/wiring/wiring.go openDB) sets no cap; the
// controls below run the same flows with the shipped configuration for
// comparison.
//
// Everything runs through the public API of the storage package on unmodified
// source, against real PostgreSQL and a real LocalStack S3 object store:
//   storage.NewManager / InsertFile / WriteFile / Checkpoint / ReadFile.
// No mocks, no failpoints, no source patches, no timing tricks: the park is
// deterministic (a pool wait, not a race).
package repro_crd7

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/vinimdocarmo/quackfs/internal/storage"
	objectstore "github.com/vinimdocarmo/quackfs/internal/storage/object"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

var (
	pgConn   = envOr("POSTGRES_TEST_CONN", "postgres://postgres:password@localhost/quackfs_test?sslmode=disable")
	s3End    = envOr("AWS_ENDPOINT_URL", "http://localhost:4566")
	s3Region = envOr("AWS_REGION", "us-east-1")
	bucket   = envOr("S3_BUCKET_NAME", "quackfs-bucket-test")
	payload  = "committed chunk payload for CR-D-7 reproduction"
)

// resetDB wipes metadata tables in FK-safe order (same order the repo's own
// test cleanup uses) so reruns are idempotent.
func resetDB(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, table := range []string{
		"heads", "file_snapshot_layers", "chunks", "snapshot_layers",
		"versions", "checkpoint_upload_reservations", "files",
	} {
		if _, err := db.Exec("DELETE FROM " + table); err != nil {
			t.Fatalf("failed to clean %s table: %v", table, err)
		}
	}
}

// setup drives the completely normal public-API flow (create -> write ->
// checkpoint) against a fresh pool with the given cap. checkpoint=true
// publishes the data, making its chunk committed/Flushed. Under maxOpen=1
// this must still succeed: the write and publication paths take-and-release
// pool connections sequentially and run all transaction queries through
// WithTx-bound stores (internal/storage/publication is tx-clean).
func setup(t *testing.T, name string, maxOpen int, checkpoint bool) (*storage.Manager, *sql.DB) {
	t.Helper()

	db, err := sql.Open("postgres", pgConn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if maxOpen > 0 {
		db.SetMaxOpenConns(maxOpen)
		db.SetMaxIdleConns(maxOpen)
	}
	resetDB(t, db)

	store, err := objectstore.NewLocalStack(s3End, s3Region, bucket)
	if err != nil {
		t.Fatalf("NewLocalStack: %v", err)
	}
	mgr := storage.NewManager(db, store, logger.New(os.Stderr))

	ctx := context.Background()
	if _, err := mgr.InsertFile(ctx, name); err != nil {
		t.Fatalf("InsertFile: %v", err)
	}
	if err := mgr.WriteFile(ctx, name, []byte(payload), 0); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if checkpoint {
		if err := mgr.Checkpoint(ctx, name, "v1"); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		t.Logf("setup: file %q written and checkpointed (chunk is committed/Flushed) under MaxOpenConns=%d", name, maxOpen)
	} else {
		t.Logf("setup: file %q written, NOT checkpointed (chunk lives in the active layer) under MaxOpenConns=%d", name, maxOpen)
	}
	return mgr, db
}

// dumpQuackfsGoroutines returns the goroutine blocks that mention quackfs or
// database/sql pool code - evidence of where the parked goroutines sit.
func dumpQuackfsGoroutines(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&buf, 1); err != nil {
		return fmt.Sprintf("(goroutine dump failed: %v)", err)
	}
	var out []string
	for _, block := range strings.Split(buf.String(), "\n\n") {
		if strings.Contains(block, "quackfs/") || strings.Contains(block, "sql.(*DB).conn") {
			out = append(out, block)
		}
	}
	return strings.Join(out, "\n\n")
}

// ---- Controls: the same flows under configurations where the bug must NOT fire ----

// Control 1: shipped wiring configuration (no pool cap) - the committed-chunk
// read returns the published bytes.
func TestCRD7Control_UncappedPool_CommittedReadSucceeds(t *testing.T) {
	mgr, db := setup(t, "crd7-control-uncapped.duckdb", 0, true)
	defer db.Close()

	data, err := mgr.ReadFile(context.Background(), "crd7-control-uncapped.duckdb", 0, uint64(len(payload)))
	if err != nil {
		t.Fatalf("control (uncapped pool): ReadFile failed: %v", err)
	}
	if string(data) != payload {
		t.Fatalf("control (uncapped pool): got %q, want %q", data, payload)
	}
	t.Logf("CONTROL OK (uncapped pool, shipped wiring config): ReadFile returned the committed bytes")
}

// Control 2: capped pool, but the chunk is still in the active layer
// (unflushed). ReadFile serves it from memory and never re-enters the pool.
func TestCRD7Control_CappedPool_ActiveLayerReadSucceeds(t *testing.T) {
	mgr, db := setup(t, "crd7-control-active.duckdb", 1, false)
	defer db.Close()

	data, err := mgr.ReadFile(context.Background(), "crd7-control-active.duckdb", 0, uint64(len(payload)))
	if err != nil {
		t.Fatalf("control (capped pool, active layer): ReadFile failed: %v", err)
	}
	if string(data) != payload {
		t.Fatalf("control (capped pool, active layer): got %q, want %q", data, payload)
	}
	t.Logf("CONTROL OK (MaxOpenConns=1, active-layer chunk): ReadFile returned from memory without re-entering the pool")
}

// ---- The bug ----

// TestCRD7_CappedPool_CommittedChunkReadParksIndefinitely is the main
// reproduction. A single ReadFile of a committed chunk on a caller-provided
// MaxOpenConns=1 pool must park forever: its own read transaction holds the
// pool's only connection (storage.go:198) while getChunkData waits for
// another one (storage.go:553). The test PASSES when the hang is observed
// and FAILS if ReadFile ever returns.
func TestCRD7_CappedPool_CommittedChunkReadParksIndefinitely(t *testing.T) {
	const name = "crd7-bug-capped.duckdb"
	mgr, db := setup(t, name, 1, true)
	defer db.Close()

	ctx := context.Background() // same context storage tests and tools pass
	start := time.Now()

	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := mgr.ReadFile(ctx, name, 0, uint64(len(payload)))
		done <- result{data, err}
	}()

	// database/sql has NO pool wait timeout: conn() queues until a connection
	// frees or the context is canceled. 8s is several times longer than any
	// operation in the flow (each query is single-digit milliseconds).
	select {
	case r := <-done:
		t.Fatalf("BUG NOT REPRODUCED: ReadFile returned after %s (data=%d bytes, err=%v) - the committed-chunk read did not wait on the pool",
			time.Since(start), len(r.data), r.err)
	case <-time.After(8 * time.Second):
	}

	st := db.Stats()
	t.Logf("BUG REPRODUCED: ReadFile has not returned after %s; pool stats: MaxOpenConns=%d Open=%d InUse=%d Idle=%d WaitCount=%d",
		time.Since(start), st.MaxOpenConnections, st.OpenConnections, st.InUse, st.Idle, st.WaitCount)
	if st.InUse != 1 || st.WaitCount < 1 {
		t.Logf("WARNING: unexpected pool stats: %+v", st)
	}

	t.Logf("goroutine stacks of the parked quackfs/database-sql goroutines:\n%s", dumpQuackfsGoroutines(t))

	// Blast radius probe 1: a second ReadFile must park at BeginTx on the
	// saturated pool (it passes mgr.mu.RLock, which is shared).
	reader2 := make(chan result, 1)
	go func() {
		data, err := mgr.ReadFile(ctx, name, 0, uint64(len(payload)))
		reader2 <- result{data, err}
	}()
	select {
	case r := <-reader2:
		t.Logf("second reader returned (data=%d, err=%v)", len(r.data), r.err)
	case <-time.After(3 * time.Second):
		t.Logf("blast radius: a second ReadFile also parked for 3s+ (blocked at BeginTx: the pool has no free connection)")
	}

	// Blast radius probe 2: a WriteFile must park on mgr.mu.Lock(), which the
	// parked readers hold via RLock.
	writer := make(chan error, 1)
	go func() {
		writer <- mgr.WriteFile(ctx, name, []byte("post-park write"), uint64(len(payload)))
	}()
	select {
	case err := <-writer:
		t.Logf("writer returned (err=%v)", err)
	case <-time.After(3 * time.Second):
		t.Logf("blast radius: WriteFile also parked for 3s+ (blocked on mgr.mu: the parked reader holds the RLock)")
	}

	t.Logf("final goroutine stacks (all parked goroutines):\n%s", dumpQuackfsGoroutines(t))
	t.Logf("SUMMARY: single committed-chunk ReadFile on a MaxOpenConns=1 pool parked for %s+ with no pool wait timeout; reads and writes of the whole manager are wedged until the context is canceled (never, for context.Background)",
		time.Since(start))
}

// TestCRD7_CappedPoolTwoConcurrentReaders_BothPark exercises the "all pool
// connections held by read transactions" variant: with MaxOpenConns=2, two
// concurrent ReadFiles each hold one connection in their read tx and each
// wait for the other's. Whether both txs grab a connection before either
// lookup is a short race, so this variant is retried and never fails the
// run: the deterministic MaxOpenConns=1 variant above carries the verdict.
func TestCRD7_CappedPoolTwoConcurrentReaders_BothPark(t *testing.T) {
	const name = "crd7-bug-two-readers.duckdb"
	mgr, db := setup(t, name, 2, true)
	defer db.Close()

	ctx := context.Background()
	type result struct {
		data []byte
		err  error
	}
	for round := 1; round <= 3; round++ {
		r1, r2 := make(chan result, 1), make(chan result, 1)
		start := make(chan struct{})
		go func() { <-start; d, e := mgr.ReadFile(ctx, name, 0, uint64(len(payload))); r1 <- result{d, e} }()
		go func() { <-start; d, e := mgr.ReadFile(ctx, name, 0, uint64(len(payload))); r2 <- result{d, e} }()
		close(start)

		select {
		case <-r1:
			<-r2
			t.Logf("round %d: both readers returned (race lost - txs did not overlap); retrying", round)
			continue
		case <-r2:
			<-r1
			t.Logf("round %d: both readers returned (race lost - txs did not overlap); retrying", round)
			continue
		case <-time.After(5 * time.Second):
			st := db.Stats()
			t.Logf("SATURATION VARIANT REPRODUCED (round %d): both concurrent ReadFiles parked for 5s+ with MaxOpenConns=%d, Open=%d, InUse=%d, WaitCount=%d - each read tx holds one connection and each GetObjectKey waits for the other's",
				round, st.MaxOpenConnections, st.OpenConnections, st.InUse, st.WaitCount)
			t.Logf("goroutine stacks:\n%s", dumpQuackfsGoroutines(t))
			return
		}
	}
	t.Logf("saturation variant not observed in 3 rounds (racy window); the deterministic MaxOpenConns=1 variant is the proof")
}
