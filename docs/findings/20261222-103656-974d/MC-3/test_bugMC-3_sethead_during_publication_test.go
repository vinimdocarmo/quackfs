package storage_test

// Reproduction test for Specular finding MC-3:
// "A checkpoint becomes visible after Head is pinned".
//
// Mechanism under test (see the finding and internal/storage code):
//
//   - Publisher.publishTransaction (internal/storage/publication/publication.go)
//     begins a transaction, takes pg_advisory_xact_lock(fileID)
//     (LockFileForCheckpoint), checks the head pointer at publication.go:207,
//     then uploads the object INSIDE the transaction (publication.go:268) and
//     commits at publication.go:292. Nothing re-checks the head before commit.
//   - Manager.SetHead (internal/storage/storage.go:577-632) commits the pin in
//     its own transaction and never takes the checkpoint advisory lock
//     (storage.go:617/623), so it is free to commit while a publication
//     transaction is in flight.
//
// The reproduction uses two real storage.Manager instances over the same
// PostgreSQL + S3 — exactly what the FUSE daemon (which checkpoints when
// DuckDB removes a WAL file) and the `op head set` CLI (a separate process
// via wiring.OpenMetadata) are in production.
//
// Success criterion (the NoPublicationWhilePinned violation):
//   - Manager A's Checkpoint(v2) returns nil (no ReadOnlyError, although the
//     pin was committed before the publication committed), AND
//   - Manager B's SetHead(v1) returned nil, AND
//   - the final state has the head pinned at v1 while version v2 is listed by
//     GetFileVersions — a new version became visible after the file was
//     pinned, contradicting README ("head set ... blocks new checkpoints").
//
// The commit ordering (SetHead commit < publication commit < checkpoint
// return) is proven with read-only SQL probes so a legal interleaving
// (checkpoint fully finishing before the pin lands) cannot be miscounted.

// HOW TO RUN - this file must sit inside the module (internal/storage/)
// because it imports internal test helpers. The canonical copy lives at
// .specular-output/repro/test_bugMC-3_sethead_during_publication_test.go;
// copy it into internal/storage/ (keeping the _test.go suffix) and run from
// the repository root:
//
//	# 1. Test PostgreSQL + LocalStack S3 (one-time, any machine):
//	docker run --rm -d --name mc3-postgres -p 127.0.0.1:5433:5432 \
//	  -e POSTGRES_USER=postgres -e POSTGRES_PASSWORD=password postgres:16
//	docker run --rm -d --name mc3-localstack -p 127.0.0.1:4567:4566 \
//	  localstack/localstack:4.14.0
//	docker exec mc3-postgres psql -U postgres -c 'CREATE DATABASE quackfs_test;'
//	docker exec -i mc3-postgres psql -U postgres -d quackfs_test < db/schema.sql
//	docker exec mc3-localstack awslocal s3 mb s3://quackfs-bucket-test
//
//	# 2. Run the reproduction:
//	cp .specular-output/repro/test_bugMC-3_sethead_during_publication_test.go \
//	   internal/storage/
//	POSTGRES_TEST_CONN='postgres://postgres:password@127.0.0.1:5433/quackfs_test?sslmode=disable' \
//	AWS_ENDPOINT_URL='http://127.0.0.1:4567' S3_BUCKET_NAME='quackfs-bucket-test' \
//	go test ./internal/storage/ -run TestMC3PublicationVisibleAfterHeadPinned -v -count=1
//
// Test semantics: PASS means the MC-3 violation was observed and verified
// (the assertions describe the anomalous state). If the pin correctly
// blocked the publication, the level0 subtest fails after its attempts and
// the level1 subtest fails on the "publication must be rejected" assertion.

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
)

// gatedStore wraps the test object store and blocks the Nth PutObject until
// released. This is timing assistance only (a slow S3 upload — which is the
// real-world shape: the upload happens inside the publication transaction,
// so any large file keeps it open for seconds); no system logic is changed.
type gatedStore struct {
	inner    quackfstest.ObjectStore
	mu       sync.Mutex
	calls    int
	gateAt   int // 1-based PutObject call number to gate
	entered  chan struct{}
	release  chan struct{}
	enteredOnce sync.Once
}

func newGatedStore(inner quackfstest.ObjectStore, gateAt int) *gatedStore {
	return &gatedStore{
		inner:   inner,
		gateAt:  gateAt,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (g *gatedStore) PutObject(ctx context.Context, key string, data []byte) error {
	g.mu.Lock()
	g.calls++
	n := g.calls
	g.mu.Unlock()
	if n == g.gateAt {
		g.enteredOnce.Do(func() { close(g.entered) })
		<-g.release // hold the publication transaction open, mid-upload
	}
	return g.inner.PutObject(ctx, key, data)
}

func (g *gatedStore) GetObject(ctx context.Context, key string, dataRange [2]uint64) ([]byte, error) {
	return g.inner.GetObject(ctx, key, dataRange)
}

// versionCommitted reports whether `tag` is already visible as a committed,
// file-attached version of `filename` (read-only probe on its own
// connection, so uncommitted rows inside the in-flight publication
// transaction are not seen).
func versionCommitted(t *testing.T, db *sql.DB, filename, tag string) bool {
	t.Helper()
	var ok bool
	err := db.QueryRow(`
		SELECT EXISTS (
			SELECT 1
			FROM versions v
			JOIN snapshot_layers sl ON sl.version_id = v.id
			JOIN file_snapshot_layers fsl ON fsl.snapshot_layer_id = sl.id
			JOIN files f ON f.id = fsl.file_id
			WHERE f.name = $1 AND v.tag = $2
		)`, filename, tag).Scan(&ok)
	require.NoError(t, err, "version probe failed")
	return ok
}

// headCommitted reports whether a head row exists for `filename`.
func headCommitted(t *testing.T, db *sql.DB, filename string) bool {
	t.Helper()
	var ok bool
	err := db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM heads h JOIN files f ON f.id = h.file_id WHERE f.name = $1
		)`, filename).Scan(&ok)
	require.NoError(t, err, "head probe failed")
	return ok
}

// reservationCommitted reports whether the publication's upload reservation
// for `version:<tag>` has committed — i.e. the publisher has finished its
// first (reservation) transaction and is in or entering its second
// (publication) transaction, past which the head check runs.
func reservationCommitted(t *testing.T, db *sql.DB, filename, tag string) bool {
	t.Helper()
	var ok bool
	err := db.QueryRow(`
		SELECT EXISTS (
			SELECT 1
			FROM checkpoint_upload_reservations r
			JOIN files f ON f.id = r.file_id
			WHERE f.name = $1 AND r.request_key = $2
		)`, filename, "version:"+tag).Scan(&ok)
	require.NoError(t, err, "reservation probe failed")
	return ok
}

// waitFor polls probe every 2ms until it returns true or the deadline hits.
func waitFor(what string, deadline time.Duration, probe func() bool) bool {
	start := time.Now()
	for time.Since(start) < deadline {
		if probe() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return probe()
}

// setupFile publishes v1 (small) and stages a large active layer for v2 on
// mgrA. The large payload keeps the publication transaction's in-transaction
// S3 upload open long enough for a concurrent SetHead to land inside the
// window between the head check (publication.go:207) and the commit
// (publication.go:292) — the realistic shape for a DuckDB-sized file.
func setupFile(t *testing.T, mgrA *storage.Manager, filename string, bigPayload []byte) {
	t.Helper()
	ctx := context.Background()

	_, err := mgrA.InsertFile(ctx, filename)
	require.NoError(t, err, "insert file")

	require.NoError(t, mgrA.WriteFile(ctx, filename, []byte("mc3-v1-content"), 0), "write v1 data")
	require.NoError(t, mgrA.Checkpoint(ctx, filename, "v1"), "checkpoint v1")

	require.NoError(t, mgrA.WriteFile(ctx, filename, bigPayload, 0), "stage v2 active layer")
}

// pinBlocksCheckpointControl pins the file sequentially and proves the
// documented contract still holds in the sequential order: a checkpoint
// that STARTS after the pin must fail with ReadOnlyError. The race below is
// what escapes this guard.
func pinBlocksCheckpointControl(t *testing.T, mgrA, mgrB *storage.Manager, filename string) {
	t.Helper()
	ctx := context.Background()

	require.NoError(t, mgrB.SetHead(ctx, filename, "v1"), "sequential SetHead (control)")
	err := mgrA.Checkpoint(ctx, filename, "v2-control")
	require.Error(t, err, "sequential checkpoint must fail while pinned")
	require.Contains(t, err.Error(), "use DeleteHead first",
		"sequential checkpoint must be the documented read-only rejection")
	require.NoError(t, mgrB.DeleteHead(ctx, filename), "clear head after control")
}

func TestMC3PublicationVisibleAfterHeadPinned(t *testing.T) {
	connStr := os.Getenv("POSTGRES_TEST_CONN")
	if connStr == "" {
		t.Skip("Skipping test: POSTGRES_TEST_CONN environment variable not set")
	}

	probeDB, err := sql.Open("postgres", connStr)
	require.NoError(t, err, "open probe connection")
	defer probeDB.Close()

	// A is the writer/checkpointer (stand-in for the FUSE daemon process);
	// B is the pinning client (stand-alone for the `op head set` process).
	// Two Manager instances = two processes: separate in-process mutexes,
	// one shared PostgreSQL + S3. mgr.mu cannot serialize them.
	mgrB, cleanupB := quackfstest.SetupStorageManagerWithObjectStore(t, nil)
	defer cleanupB()
	mgrA, cleanupA := quackfstest.SetupStorageManagerWithObjectStore(t, nil)
	defer cleanupA()

	// ------------------- Control: sequential order -------------------
	t.Run("control_sequential_pin_blocks_checkpoint", func(t *testing.T) {
		filename := "mc3_control.duckdb"
		setupFile(t, mgrA, filename, []byte("small control payload"))
		pinBlocksCheckpointControl(t, mgrA, mgrB, filename)
	})

	// ------------------- Level 0: natural race, no hooks -------------------
	// Fire SetHead from manager B as soon as the publication's reservation
	// transaction has committed (observable committed state); the rest is up
	// to real scheduling. Ordering is verified afterwards, so a legal
	// interleaving is counted as such, never as a false trigger.
	t.Run("level0_natural_race", func(t *testing.T) {
		big := make([]byte, 64<<20) // 64 MiB active layer for v2
		for i := range big {
			big[i] = byte('x')
		}

		const attempts = 12
		for i := 0; i < attempts; i++ {
			filename := fmt.Sprintf("mc3_race_%02d.duckdb", i)
			setupFile(t, mgrA, filename, big)

			ckErrCh := make(chan error, 1)
			start := time.Now()
			go func() {
				ckErrCh <- mgrA.Checkpoint(context.Background(), filename, "v2")
			}()

			// Wait until the publication is in (or entering) its second
			// transaction — committed, observable state only.
			sawReservation := waitFor("v2 reservation", 10*time.Second, func() bool {
				return reservationCommitted(t, probeDB, filename, "v2")
			})
			require.True(t, sawReservation, "reservation for v2 never committed (attempt %d)", i)

			// No alignment sleep: fire the pin immediately and let the real
			// schedulers race. A context timeout guards against SetHead ever
			// being serialized behind the advisory lock (it must not be).
			pinCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			setHeadStart := time.Now()
			setHeadErr := mgrB.SetHead(pinCtx, filename, "v1")
			setHeadDur := time.Since(setHeadStart)
			cancel()

			// Ordering probe: is v2 still invisible at the moment SetHead
			// has already returned (= its transaction committed)?
			v2VisibleAtPin := versionCommitted(t, probeDB, filename, "v2")

			ckErr := <-ckErrCh
			ckDur := time.Since(start)

			switch {
			case setHeadErr == nil && ckErr == nil && !v2VisibleAtPin:
				// SetHead committed before the publication commit (v2 was
				// still invisible), and the publication still succeeded —
				// its head check must have run before the pin committed.
				// This is exactly the MC-3 counterexample ordering.
				t.Logf("level0: TRIGGERED on attempt %d: checkpointDur=%v setHeadDur=%v", i, ckDur, setHeadDur)
				assertMC3Violated(t, mgrA, mgrB, filename)
				return
			case setHeadErr == nil && ckErr == nil && v2VisibleAtPin:
				t.Logf("level0: attempt %d: legal order (publication committed before pin; checkpointDur=%v)", i, ckDur)
			case setHeadErr == nil && ckErr != nil:
				t.Logf("level0: attempt %d: legal order (head check saw the pin, checkpoint rejected: %v; checkpointDur=%v)", i, ckErr, ckDur)
			default:
				t.Fatalf("level0: attempt %d: unexpected SetHead error: %v", i, setHeadErr)
			}

			// Clean the pin so nothing leaks into the next attempt's file.
			require.NoError(t, mgrB.DeleteHead(context.Background(), filename), "cleanup head after attempt %d", i)
		}
		t.Fatalf("level0: natural race did not trigger the violation in %d attempts (see level1 below for the deterministic trigger)", attempts)
	})

	// ------------------- Level 1: deterministic via gated upload -------------------
	// Same mechanism, timing assistance only: hold v2's in-transaction S3
	// upload open (a big/slow upload) while B commits SetHead, then let the
	// publication commit. No system logic is altered.
	t.Run("level1_gated_upload", func(t *testing.T) {
		store := newGatedStore(quackfstest.NewTestObjectStore(t), 2) // gate v2's upload (v1's was call 1)
		mgrGated, cleanupG := quackfstest.SetupStorageManagerWithObjectStore(t, store)
		defer cleanupG()

		filename := "mc3_gated.duckdb"
		setupFile(t, mgrGated, filename, []byte("mc3-gated-v2-payload"))

		ckErrCh := make(chan error, 1)
		go func() {
			ckErrCh <- mgrGated.Checkpoint(context.Background(), filename, "v2")
		}()

		// The publication transaction is now open, past its head check, and
		// blocked inside PutObject while holding pg_advisory_xact_lock.
		select {
		case <-store.entered:
		case <-time.After(30 * time.Second):
			t.Fatal("publication never reached its in-transaction upload")
		}

		// The pin must commit WHILE the publication transaction is in
		// flight holding the advisory lock — proving SetHead is not
		// serialized behind it.
		pinCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		pinStart := time.Now()
		require.NoError(t, mgrB.SetHead(pinCtx, filename, "v1"),
			"SetHead must commit while the publication transaction is in flight (it takes no advisory lock)")
		pinDur := time.Since(pinStart)
		require.Less(t, pinDur, 30*time.Second, "SetHead must not block on the publication's advisory lock")

		// Ordering proof: the pin has committed, v2 has not (publication is
		// still gated mid-upload).
		require.True(t, headCommitted(t, probeDB, filename), "heads row must be committed by SetHead")
		require.False(t, versionCommitted(t, probeDB, filename, "v2"),
			"v2 must still be invisible while the publication is held mid-upload")

		close(store.release) // let the (slow) upload finish and the tx commit

		select {
		case ckErr := <-ckErrCh:
			// THE BUG: the checkpoint succeeded even though the pin was
			// committed before the publication committed.
			require.NoError(t, ckErr,
				"publication must be rejected when the pin committed first — instead it succeeded")
		case <-time.After(60 * time.Second):
			t.Fatal("publication did not finish after release")
		}

		assertMC3Violated(t, mgrGated, mgrB, filename)
		t.Logf("level1: TRIGGERED (deterministic): SetHead committed mid-upload (pinDur=%v) "+
			"while the publication transaction held the advisory lock; the publication then "+
			"committed successfully and v2 is visible on the pinned file", pinDur)
	})
}

// assertMC3Violated checks the final durable state against the
// NoPublicationWhilePinned contract:
//   - the head is pinned at v1 (the file is "read-only"),
//   - yet the new version v2 IS listed for the pinned file (a new version
//     became visible after the pin), and
//   - a head read still returns v1's bytes (the pinned view itself is
//     consistent — the harm is the escaped publication, matching the
//     finding: "The new, complete version then appears in history while the
//     pin remains installed").
func assertMC3Violated(t *testing.T, mgrA, mgrB *storage.Manager, filename string) {
	t.Helper()
	ctx := context.Background()

	head, err := mgrB.GetHead(ctx, filename)
	require.NoError(t, err, "GetHead after race")
	require.Equal(t, "v1", head, "the pin must be installed at v1")

	versions, err := mgrB.GetFileVersions(ctx, filename)
	require.NoError(t, err, "GetFileVersions after race")
	tags := map[string]bool{}
	for _, v := range versions {
		tags[v.Tag] = true
	}
	require.True(t, tags["v1"], "v1 must be listed")
	require.True(t, tags["v2"],
		"MC-3 VIOLATION: version v2 became visible while the file is pinned at v1 — "+
			"\"head set ... blocks new checkpoints\" (README) did not hold")

	// The head-pinned read must still see v1's content (time-travel itself
	// is not corrupted; the violation is the publication escaping the pin).
	got, err := mgrB.ReadFile(ctx, filename, 0, 64)
	require.NoError(t, err, "head-pinned read")
	require.Equal(t, []byte("mc3-v1-content"), got, "head-pinned read must return v1 bytes")
}
