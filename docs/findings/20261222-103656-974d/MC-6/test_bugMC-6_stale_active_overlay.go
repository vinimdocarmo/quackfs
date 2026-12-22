package storage_test

// Reproduction for finding MC-6: "Failed checkpoint reconciliation leaves a
// stale active overlay" (invariant NoStaleActiveReplay, counterexample
// spec/output/trace-NoStaleActiveReplay.out, config
// MC_hunt_3_reconciliation_and_overlays.cfg).
//
// All production code under test is unmodified: two real storage.Manager
// instances ("A" and "B") share one Postgres database and one S3 bucket
// (the cross-manager deployment ADR-0001 designs for). The single injected
// event is the production network fault the publication module explicitly
// models ("the reply was lost", publication.go:139-142): the COMMIT of
// manager A's first publication transaction is executed for real against
// Postgres and then the error a TCP reset would produce is returned to the
// client. The injection happens at the database/sql/driver boundary, the
// same seam as the repo's own fakeCommitter.loseReplyOn test hook
// (publication_test.go:113-157), but one level lower so the REAL Manager and
// REAL Publisher stay in the call path.
//
// Counterexample trace mapping (worker a = mgrA, worker b = mgrB, file main):
//   states 2-24: a's checkpoint v1 commits on the server but the outcome is
//                lost (result "commitError"); marker set, active layer kept.
//   states 26-49: b publishes v2 (newer data) — committed latest moves on.
//   states 50-55: a's checkpoint under tag v2 reconciles: the uncertain v1
//                commit is confirmed and the marker consumed, then the
//                duplicate-tag guard fails the publish (result "duplicate");
//                the Manager retains the stale active layer.
//   states 57-60: a read through a returns v1's stale bytes instead of the
//                newer committed v2 layer (flags.stale = TRUE).

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/charmbracelet/log"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

// ---------------------------------------------------------------------------
// Lost-reply fault injection at the driver boundary.
//
// mc6Fault arms exactly one commit: the commit of the next transaction that
// inserted a version row. That commit is executed for real (it lands in
// Postgres, exactly like a server that processed COMMIT before the TCP
// connection reset) and then the error the client would see is returned.
// ---------------------------------------------------------------------------

type mc6Fault struct {
	mu    sync.Mutex
	armed bool
	fired bool
}

func (f *mc6Fault) arm() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.armed = true
}

func (f *mc6Fault) consume() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.armed && !f.fired {
		f.fired = true
		return true
	}
	return false
}

func (f *mc6Fault) didFire() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fired
}

// mc6Connector wraps lib/pq's connector so every connection hands back an
// mc6Conn.
type mc6Connector struct {
	inner driver.Connector
	fault *mc6Fault
}

func (c *mc6Connector) Connect(ctx context.Context) (driver.Conn, error) {
	ci, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &mc6Conn{Conn: ci, fault: c.fault}, nil
}

func (c *mc6Connector) Driver() driver.Driver { return c.inner.Driver() }

// mc6Conn delegates everything to the real lib/pq connection, watching for
// the version insert that marks a publication transaction.
type mc6Conn struct {
	driver.Conn
	fault            *mc6Fault
	sawVersionInsert bool
}

func (c *mc6Conn) track(query string) {
	if strings.Contains(strings.ToUpper(query), "INSERT INTO VERSIONS") {
		c.sawVersionInsert = true
	}
}

func (c *mc6Conn) Begin() (driver.Tx, error) {
	real, err := c.Conn.Begin()
	if err != nil {
		return nil, err
	}
	c.sawVersionInsert = false // a fresh transaction started on this connection
	return &mc6Tx{Tx: real, conn: c}, nil
}

// BeginTx delegates to the real connection's BeginTx — lib/pq supports
// read-only transactions and storage.go:198-203 begins one on every read —
// while still wrapping the transaction so the publication commit stays
// observable.
func (c *mc6Conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	bt, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return c.Begin()
	}
	real, err := bt.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.sawVersionInsert = false // a fresh transaction started on this connection
	return &mc6Tx{Tx: real, conn: c}, nil
}

func (c *mc6Conn) Prepare(query string) (driver.Stmt, error) {
	c.track(query)
	return c.Conn.Prepare(query)
}

func (c *mc6Conn) Exec(query string, args []driver.Value) (driver.Result, error) {
	c.track(query)
	e, ok := c.Conn.(driver.Execer)
	if !ok {
		return nil, driver.ErrSkip
	}
	return e.Exec(query, args)
}

func (c *mc6Conn) Query(query string, args []driver.Value) (driver.Rows, error) {
	c.track(query)
	q, ok := c.Conn.(driver.Queryer)
	if !ok {
		return nil, driver.ErrSkip
	}
	return q.Query(query, args)
}

func (c *mc6Conn) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *mc6Conn) ResetSession(ctx context.Context) error {
	if v, ok := c.Conn.(driver.SessionResetter); ok {
		return v.ResetSession(ctx)
	}
	return nil
}

// mc6Tx wraps the real transaction. Its Commit performs the REAL commit and,
// when armed for this publication, returns the "reply lost" error afterwards.
type mc6Tx struct {
	driver.Tx
	conn *mc6Conn
}

func (t *mc6Tx) Commit() error {
	if t.conn.sawVersionInsert && t.conn.fault.consume() {
		if err := t.Tx.Commit(); err != nil {
			return err
		}
		// The commit landed in Postgres; the client sees what a connection
		// reset between COMMIT and CommandComplete produces.
		return errors.New("mc6: connection reset while awaiting COMMIT reply (commit landed, reply lost)")
	}
	return t.Tx.Commit()
}

// ---------------------------------------------------------------------------
// Test harness
// ---------------------------------------------------------------------------

func mc6CleanupTables(t *testing.T, db *sql.DB) {
	t.Helper()
	tables := []string{
		"heads",
		"file_snapshot_layers",
		"chunks",
		"snapshot_layers",
		"versions",
		"checkpoint_upload_reservations",
		"files",
	}
	for _, table := range tables {
		_, err := db.Exec("DELETE FROM " + table)
		require.NoError(t, err)
	}
}

func mc6Setup(t *testing.T) (mgrA, mgrB *storage.Manager, fault *mc6Fault, fileID uint64, filename string) {
	t.Helper()

	connStr := os.Getenv("POSTGRES_TEST_CONN")
	if connStr == "" {
		t.Fatal("POSTGRES_TEST_CONN not set")
	}

	// Manager B: plain, healthy connection to the shared Postgres.
	dbB, err := sql.Open("postgres", connStr)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dbB.Close()) })

	// Start every test from a clean database.
	mc6CleanupTables(t, dbB)
	t.Cleanup(func() { mc6CleanupTables(t, dbB) })

	// Manager A: same Postgres, but its *sql.DB is built over the
	// lost-reply-injecting driver connector.
	inner, err := pq.NewConnector(connStr)
	require.NoError(t, err)
	fault = &mc6Fault{}
	dbA := sql.OpenDB(&mc6Connector{inner: inner, fault: fault})
	t.Cleanup(func() { require.NoError(t, dbA.Close()) })

	lg := logger.New(os.Stderr)
	lg.SetLevel(log.FatalLevel) // keep test output readable

	// Both managers share one S3 bucket, as in a real deployment.
	mgrA = storage.NewManager(dbA, quackfstest.NewTestObjectStore(t), lg)
	mgrB = storage.NewManager(dbB, quackfstest.NewTestObjectStore(t), lg)

	filename = "mc6_main.duckdb"
	var err2 error
	fileID, err2 = mgrA.InsertFile(context.Background(), filename)
	require.NoError(t, err2)

	return mgrA, mgrB, fault, fileID, filename
}

// mc6AmbiguousV1Checkpoint performs the counterexample's states 2-25:
// manager A writes v1's data and checkpoints under tag "v1"; the publication
// transaction really commits in Postgres but the reply is lost.
func mc6AmbiguousV1Checkpoint(t *testing.T, mgrA *storage.Manager, fault *mc6Fault, dbB *sql.DB, filename string) {
	t.Helper()
	ctx := context.Background()

	require.NoError(t, mgrA.WriteFile(ctx, filename, []byte("AAAA"), 0))

	fault.arm()
	err := mgrA.Checkpoint(ctx, filename, "v1")
	require.Error(t, err, "the lost commit reply fails the checkpoint (counterexample state 24: result commitError)")
	require.True(t, fault.didFire(), "the fault must have fired on v1's publication commit")

	// The ambiguous commit really landed: v1 exists in Postgres
	// (counterexample state 23: rows gain v1 while the reply is lost).
	var v1Landed bool
	require.NoError(t, dbB.QueryRow(`SELECT EXISTS (SELECT 1 FROM versions WHERE tag = 'v1')`).Scan(&v1Landed))
	require.True(t, v1Landed, "v1 must have actually committed server-side (the uncertain commit landed)")
}

// TestMC6StaleActiveOverlayAfterFailedReconciliation is the main
// reproduction: the failed (duplicate-tag) checkpoint consumes the
// uncertain-commit marker without the Manager cleaning the stale active
// layer, so reads through manager A serve v1's stale bytes over the newer
// committed v2 layer, and the stale data is later republished as v3.
func TestMC6StaleActiveOverlayAfterFailedReconciliation(t *testing.T) {
	ctx := context.Background()
	mgrA, mgrB, fault, fileID, filename := mc6Setup(t)

	// --- Counterexample states 2-25: manager A's ambiguous v1 commit. ---
	mc6AmbiguousV1Checkpoint(t, mgrA, fault, quackfstest.SetupDB(t), filename)
	require.Equal(t, []byte("AAAA"), mgrA.GetActiveLayerData(ctx, fileID),
		"the uncertain commit keeps A's active layer in place (by design, while the outcome is unknown)")

	// --- Counterexample states 26-49: manager B publishes newer data as v2. ---
	require.NoError(t, mgrB.WriteFile(ctx, filename, []byte("BBBB"), 0))
	require.NoError(t, mgrB.Checkpoint(ctx, filename, "v2"))

	// Control: the committed latest content of the file is now "BBBB".
	gotB, err := mgrB.ReadFile(ctx, filename, 0, 4)
	require.NoError(t, err)
	require.Equal(t, "BBBB", string(gotB), "control read through manager B sees the newest committed layer v2")

	// --- Counterexample states 50-55: manager A checkpoints under the
	// already-published tag "v2". Reconciliation confirms v1 (consuming the
	// marker), the request does not match (v2 != v1), and the duplicate-tag
	// guard fails the publish — leaving the stale active layer in place. ---
	err = mgrA.Checkpoint(ctx, filename, "v2")
	require.Error(t, err)
	require.ErrorContains(t, err, "already exists", "the duplicate-tag guard fired (state 55: result duplicate)")

	// --- THE BUG (counterexample states 57-59): a read through manager A
	// returns the stale active layer's bytes, not the newer committed v2. ---
	gotA, err := mgrA.ReadFile(ctx, filename, 0, 4)
	require.NoError(t, err)
	t.Logf("read through manager A: %q (committed latest content: %q)", string(gotA), string(gotB))
	require.Equal(t, "AAAA", string(gotA),
		"BUG: manager A serves the stale v1 overlay; correct behavior is the committed latest content %q", string(gotB))

	// --- Permanence (counterexample state 60, flags.stale = TRUE): nothing
	// resolves the stale layer afterwards. The next successful checkpoint
	// publishes the STALE data as a fresh version (the "published again"
	// harm), which then shadows v2 for every reader. ---
	require.NoError(t, mgrA.Checkpoint(ctx, filename, "v3"))

	gotB2, err := mgrB.ReadFile(ctx, filename, 0, 4)
	require.NoError(t, err)
	t.Logf("read through manager B after A republished the stale layer as v3: %q", string(gotB2))
	require.Equal(t, "AAAA", string(gotB2),
		"BUG: the stale v1 data became the newest committed version v3, shadowing v2's committed %q for every reader", string(gotB))
	require.Nil(t, mgrA.GetActiveLayerData(ctx, fileID),
		"the successful v3 publish finally dropped A's active layer — only after republishing the stale bytes")
}

// TestMC6WriteFileCannotRecoverAfterMarkerConsumed proves the one cleanup
// mechanism for a stale active layer — WriteFile's reconcile path
// (storage.go:86-95) — can no longer fire once the failed checkpoint consumed
// the uncertain-commit marker: a write after the failed checkpoint appends to
// the stale layer instead of starting from the committed state.
func TestMC6WriteFileCannotRecoverAfterMarkerConsumed(t *testing.T) {
	ctx := context.Background()
	mgrA, mgrB, fault, _, filename := mc6Setup(t)

	mc6AmbiguousV1Checkpoint(t, mgrA, fault, quackfstest.SetupDB(t), filename)

	require.NoError(t, mgrB.WriteFile(ctx, filename, []byte("BBBB"), 0))
	require.NoError(t, mgrB.Checkpoint(ctx, filename, "v2"))

	err := mgrA.Checkpoint(ctx, filename, "v2")
	require.Error(t, err)
	require.ErrorContains(t, err, "already exists")

	// A write through manager A after the marker was consumed. Had the
	// uncertain marker survived, WriteFile's reconcile path would have
	// dropped the stale layer and the write would land on the committed
	// state ("CCBB"). With the marker consumed it appends to the stale
	// layer instead.
	require.NoError(t, mgrA.WriteFile(ctx, filename, []byte("CC"), 0))

	gotA, err := mgrA.ReadFile(ctx, filename, 0, 4)
	require.NoError(t, err)
	t.Logf("read through manager A after write: %q", string(gotA))
	require.Equal(t, "CCAA", string(gotA),
		"BUG: the write landed on the stale v1 overlay (CC + stale AA); the reconciled outcome would be CC over committed BB (\"CCBB\")")
}
