// Reproduction for finding MC-1:
// "Retry unlinks a newer WAL generation after acknowledging an older checkpoint"
// (model-checking counterexample, invariant UnlinkMatchesWALGeneration,
// config MC_hunt_1_durable_publication.cfg, CE spec/output/MC_hunt_1_durable_publication_bfs.out)
//
// This file is dropped into internal/storage/ of the pinned source (revision
// 61c9c73) and exercises the counterexample's action sequence through the real
// public storage/WAL API — the same APIs DuckDB drives over FUSE:
//
//	walFile.Write  -> wal.WALManager.Write   (fsx.go:356)  companion .wal file write
//	dbFile.Write   -> storage.Manager.WriteFile (fsx.go:464) DB-file write -> active layer
//	Dir.Remove     -> wal.WALManager.Remove   (fsx.go:211)  WAL unlink -> CheckpointWAL
//
// The counterexample's single injected fault (faults.commit = 1: "publication
// commit lands, reply lost") is realized at the ENVIRONMENT level, exactly like
// the validated trace harness did: a net.Dialer wrapper on the writer's Postgres
// connection drops one COMMIT response AFTER Postgres already sent
// ReadyForQuery, so the transaction is durably committed while the manager sees
// a commit error. No system logic is modified; this is the real-world
// "connection dropped after COMMIT was processed" fault that
// publication.Publisher.uncertainCommits exists to handle.
//
// Counterexample state mapping:
//
//	states 2-5   : gen-1 lands (companion record + active layer)
//	states 6-26 : wm.Remove #1 — publication commits, reply lost, remove fails
//	state 27    : gen-2 record appended to the SAME companion file (no DB-file
//	              write in between: a commit between checkpoints)
//	states 28-32: wm.Remove #2 — lockAndReconcile confirms the gen-1 uncertain
//	              commit, request.matches (publication.go:115) accepts ANY WAL
//	              publication, so the gen-1 publication is acknowledged, the
//	              active layer is discarded (storage.go:517), and the companion
//	              is unlinked (wal.go:235)
//	state 33    : UnlinkMatchesWALGeneration violated — the gen-2 record is
//	              destroyed while unpublished
//
// THIS TEST PASSES WHEN THE BUG IS PRESENT. The expected CORRECT behavior is
// noted at each BUG assertion (the retry must not acknowledge a publication
// that does not cover the companion's current generation, and must not unlink
// an unpublished companion).
package storage_test

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/internal/storage/wal"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

// ---------------------------------------------------------------------------
// In-memory object store (same seam the storage package's own tests use).
// ---------------------------------------------------------------------------

type mc1Store struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newMc1Store() *mc1Store { return &mc1Store{objects: make(map[string][]byte)} }

func (s *mc1Store) PutObject(_ context.Context, key string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = append([]byte(nil), data...)
	return nil
}

func (s *mc1Store) GetObject(_ context.Context, key string, dataRange [2]uint64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects[key]
	if !ok {
		return nil, fmt.Errorf("object %s not found", key)
	}
	if dataRange[0] > dataRange[1] || dataRange[1] >= uint64(len(data)) {
		return nil, fmt.Errorf("invalid range %v for object of size %d", dataRange, len(data))
	}
	return append([]byte(nil), data[dataRange[0]:dataRange[1]+1]...), nil
}

func (s *mc1Store) objectCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.objects)
}

// ---------------------------------------------------------------------------
// Lost-reply dialer: drops the reply of the Nth explicit COMMIT after
// PostgreSQL has answered it (ReadyForQuery drained, then connection closed).
// Adapted from the validated trace harness (harness/src/scenarios_test.go).
// ---------------------------------------------------------------------------

type mc1Dialer struct {
	net.Dialer
	dropOnNth int32 // 0 = never drop; N = drop the reply of the Nth explicit COMMIT
	commits   atomic.Int32
}

func (d *mc1Dialer) arm(dropOnNth int32) { d.dropOnNth = dropOnNth }

func (d *mc1Dialer) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

func (d *mc1Dialer) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return d.DialContext(ctx, network, address)
}

func (d *mc1Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := d.Dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return &mc1Conn{Conn: conn, dialer: d}, nil
}

type mc1Conn struct {
	net.Conn
	dialer *mc1Dialer
	drain  bool
}

func (c *mc1Conn) Write(data []byte) (int, error) {
	if len(data) == 12 && data[0] == 'Q' && string(data[5:]) == "COMMIT\x00" {
		if c.dialer.commits.Add(1) == c.dialer.dropOnNth {
			c.drain = true
		}
	}
	return c.Conn.Write(data)
}

func (c *mc1Conn) Read(data []byte) (int, error) {
	if !c.drain {
		return c.Conn.Read(data)
	}
	defer c.Conn.Close()
	header := make([]byte, 5)
	for {
		if _, err := io.ReadFull(c.Conn, header); err != nil {
			return 0, err
		}
		size := int64(binary.BigEndian.Uint32(header[1:])) - 4
		if _, err := io.CopyN(io.Discard, c.Conn, size); err != nil {
			return 0, err
		}
		if header[0] == 'Z' {
			// Postgres finished processing the COMMIT and answered. The reply
			// is "lost" from here on: the client sees a broken connection.
			return 0, io.EOF
		}
	}
}

// ---------------------------------------------------------------------------
// Fixture: an isolated PostgreSQL database plus the schema.
// ---------------------------------------------------------------------------

const mc1SchemaPath = "../../db/schema.sql"

type mc1Fixture struct {
	t      *testing.T
	dsn    string
	store  *mc1Store
	dialer *mc1Dialer
}

func mc1Setup(t *testing.T) *mc1Fixture {
	t.Helper()

	root := os.Getenv("MC1_ROOT_DSN")
	if root == "" {
		root = "postgres://postgres:password@localhost/postgres?sslmode=disable"
	}
	admin, err := sql.Open("postgres", root)
	require.NoError(t, err)
	require.NoError(t, admin.Ping())

	name := "mc1_" + strings.ReplaceAll(fmt.Sprintf("%d", time.Now().UnixNano()), "-", "")
	_, err = admin.Exec("CREATE DATABASE " + name)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec("DROP DATABASE IF EXISTS " + name)
		require.NoError(t, err)
		require.NoError(t, admin.Close())
	})

	f := &mc1Fixture{
		t:      t,
		dsn:    strings.Replace(root, "/postgres?", "/"+name+"?", 1),
		store:  newMc1Store(),
		dialer: &mc1Dialer{},
	}

	schema, err := os.ReadFile(mc1SchemaPath)
	require.NoError(t, err)
	schemaDB := f.openDB(nil)
	defer func() { require.NoError(t, schemaDB.Close()) }()
	_, err = schemaDB.Exec(string(schema))
	require.NoError(t, err)
	return f
}

func (f *mc1Fixture) openDB(dialer *mc1Dialer) *sql.DB {
	f.t.Helper()
	conn, err := pq.NewConnector(f.dsn)
	require.NoError(f.t, err)
	if dialer != nil {
		conn.Dialer(dialer)
	}
	return sql.OpenDB(conn)
}

// manager builds a storage.Manager whose Postgres traffic optionally goes
// through the lost-reply dialer.
func (f *mc1Fixture) manager(dialer *mc1Dialer) *storage.Manager {
	f.t.Helper()
	db := f.openDB(dialer)
	f.t.Cleanup(func() { require.NoError(f.t, db.Close()) })
	return storage.NewManager(db, f.store, logger.New(os.Stderr))
}

func mc1ReadFull(t *testing.T, mgr *storage.Manager, filename string) []byte {
	t.Helper()
	ctx := context.Background()
	size, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err)
	data, err := mgr.ReadFile(ctx, filename, 0, size)
	require.NoError(t, err)
	return data
}

// ---------------------------------------------------------------------------
// The bug: retry acknowledges the older checkpoint and unlinks the newer
// companion generation. PASSES when the MC-1 bug is present.
// ---------------------------------------------------------------------------

func TestMC1RetryUnlinksNewerWALGeneration(t *testing.T) {
	f := mc1Setup(t)
	ctx := context.Background()

	// The writer's Postgres connection can drop one COMMIT reply after the
	// server committed (environment fault; system logic untouched).
	writer := f.manager(f.dialer)

	filename := "main.duckdb"
	walName := filename + ".wal"
	walDir := t.TempDir()
	wm := wal.NewWALManager(walDir, writer, logger.New(os.Stderr))

	fileID, err := writer.InsertFile(ctx, filename)
	require.NoError(t, err)
	require.NoError(t, wm.Create(walName))

	// CE states 2-5: generation 1 lands. The active layer receives the
	// checkpoint pages (dbFile.Write -> WriteFile) and DuckDB's T1 WAL record
	// goes to the companion file (walFile.Write -> wm.Write).
	require.NoError(t, writer.WriteFile(ctx, filename, []byte("gen1"), 0))
	n, err := wm.Write(walName, []byte("R1"), 0)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.NoError(t, wm.Sync(walName))

	// CE states 6-26: first removal. Inside wm.Remove -> CheckpointWAL the
	// publication protocol runs: reservation tx commits (explicit COMMIT #1),
	// then the publication tx commits (explicit COMMIT #2). Drop the reply of
	// #2: Postgres durably commits the gen-1 publication, the manager sees a
	// commit error, records the uncertain commit, and the removal fails.
	f.dialer.arm(2)
	err = wm.Remove(ctx, walName)
	require.Error(t, err, "the lost commit reply must fail the first WAL removal")
	t.Logf("first wm.Remove error (Postgres committed; reply lost): %v", err)
	require.FileExists(t, wm.GetFilePath(walName), "the failed removal must leave the companion on disk")

	// The gen-1 publication landed despite the lost reply (CE state 25: the
	// publication row exists while the caller saw commitError).
	clean := f.manager(nil)
	versions, err := clean.GetFileVersions(ctx, filename)
	require.NoError(t, err)
	require.Len(t, versions, 1, "gen-1 publication landed despite the lost reply")
	t.Logf("gen-1 publication landed: %d version(s), tag %q", len(versions), versions[0].Tag)
	require.Equal(t, "gen1", string(writer.GetActiveLayerData(ctx, fileID)),
		"the active layer survived the failed checkpoint")
	companion, err := os.ReadFile(wm.GetFilePath(walName))
	require.NoError(t, err)
	require.Equal(t, "R1", string(companion))

	// CE state 27: generation 2 is committed into the SAME companion file,
	// with no DB-file write in between (a commit between checkpoints). The
	// FUSE write succeeds and is synced — the client believes it is durable.
	n, err = wm.Write(walName, []byte("R2"), 2)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.NoError(t, wm.Sync(walName))
	companion, err = os.ReadFile(wm.GetFilePath(walName))
	require.NoError(t, err)
	require.Equal(t, "R1R2", string(companion))
	t.Logf("companion now holds %q; active layer still %q", companion, writer.GetActiveLayerData(ctx, fileID))

	// CE states 28-33: the removal is retried.
	err = wm.Remove(ctx, walName)

	// BUG 1: the retry succeeds by acknowledging the gen-1 publication.
	// Correct behavior: the current companion generation (2) was never
	// published, so the checkpoint must not be acknowledged — the retry must
	// publish the pending generation or fail, never claim success.
	require.NoError(t, err, "BUG MC-1: retry acknowledged the older checkpoint and returned success")
	t.Logf("BUG MC-1: retry wm.Remove returned nil while the companion held unpublished generation 2")

	// BUG 2: the companion file with the unpublished gen-2 record is unlinked.
	require.NoFileExists(t, wm.GetFilePath(walName), "BUG MC-1: companion with unpublished gen-2 record was unlinked")
	t.Logf("BUG MC-1: companion unlinked; the acknowledged-durable R2 record is gone from disk")

	// BUG 3: generation 2 was never published and never will be.
	versions, err = clean.GetFileVersions(ctx, filename)
	require.NoError(t, err)
	require.Len(t, versions, 1, "BUG MC-1: no version was published for generation 2")
	require.Equal(t, 1, f.store.objectCount(), "BUG MC-1: no object was uploaded for generation 2")
	require.Empty(t, writer.GetActiveLayerData(ctx, fileID), "BUG MC-1: the active layer was discarded on the stale acknowledgment")
	t.Logf("BUG MC-1: versions=%d objects=%d activeLayer=%q — generation 2 exists nowhere",
		len(versions), f.store.objectCount(), writer.GetActiveLayerData(ctx, fileID))

	// Consequence for a real consumer: a FUSE client (DuckDB) wrote R2 through
	// walFile.Write, got success plus fsync, and the record is now destroyed.
	// A fresh manager — what any reader or a post-crash process sees — serves
	// only gen-1 content. The loss is permanent: the record is in no store.
	fresh := f.manager(nil)
	data := mc1ReadFull(t, fresh, filename)
	require.Equal(t, "gen1", string(data), "BUG MC-1: generation 2 is permanently lost")
	t.Logf("BUG MC-1 REPRODUCED: fresh manager reads %q — the acknowledged-durable generation-2 record is unrecoverable", data)
	_, err = os.Stat(wm.GetFilePath(walName))
	require.True(t, os.IsNotExist(err))
}

// ---------------------------------------------------------------------------
// Level 0 control: the same API sequence with NO fault. The first removal
// succeeds (gen-1 is published and the companion unlinked), and the second
// cycle — companion write, then DB-file write, then removal, the order DuckDB
// uses when it checkpoints — publishes generation 2 correctly. Nothing is
// lost. Documents that Level 0 does not trigger the anomaly.
// ---------------------------------------------------------------------------

func TestMC1Level0ControlNoFault(t *testing.T) {
	f := mc1Setup(t)
	ctx := context.Background()

	writer := f.manager(nil) // dialer present but never armed

	filename := "main.duckdb"
	walName := filename + ".wal"
	wm := wal.NewWALManager(t.TempDir(), writer, logger.New(os.Stderr))

	_, err := writer.InsertFile(ctx, filename)
	require.NoError(t, err)
	require.NoError(t, wm.Create(walName))

	// Generation 1.
	require.NoError(t, writer.WriteFile(ctx, filename, []byte("gen1"), 0))
	_, err = wm.Write(walName, []byte("R1"), 0)
	require.NoError(t, err)
	require.NoError(t, wm.Sync(walName))

	// First removal succeeds: gen-1 published, companion unlinked.
	require.NoError(t, wm.Remove(ctx, walName))
	require.NoFileExists(t, wm.GetFilePath(walName))
	versions, err := writer.GetFileVersions(ctx, filename)
	require.NoError(t, err)
	require.Len(t, versions, 1)
	require.Equal(t, "gen1", string(mc1ReadFull(t, writer, filename)))

	// Generation 2 on a fresh companion, then DuckDB's checkpoint order:
	// DB-file write first, WAL removal after.
	_, err = wm.Write(walName, []byte("R2"), 0)
	require.NoError(t, err)
	require.NoError(t, wm.Sync(walName))
	require.NoError(t, writer.WriteFile(ctx, filename, []byte("gen2"), 0))

	require.NoError(t, wm.Remove(ctx, walName))
	require.NoFileExists(t, wm.GetFilePath(walName))
	versions, err = writer.GetFileVersions(ctx, filename)
	require.NoError(t, err)
	require.Len(t, versions, 2, "the retry published generation 2")
	require.Equal(t, "gen2", string(mc1ReadFull(t, writer, filename)))
	t.Logf("Level 0 control: no anomaly — both removals published their generation (versions=%d)", len(versions))
}
