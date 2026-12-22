package storage_test

// Reproduction test for finding MC-4: "A main-file read combines a
// pre-pin cutoff with a post-pin publication".
//
// Mechanism under test (all through real storage.Manager code paths):
//  1. Manager.ReadFile runs a read-only PostgreSQL transaction with no
//     explicit isolation level (server default: READ COMMITTED).
//  2. It resolves the file's Head first (storage.go:221). While the
//     file is unpinned that yields a zero cutoff ("read every layer").
//  3. The visible-chunk range query (storage.go:242) is a *separate
//     statement*, so at READ COMMITTED it takes a fresh snapshot: any
//     commit that lands between the two statements is visible to it.
//  4. db/queries/chunks.sql:33 applies no upper bound when the cutoff
//     is zero, so chunks from a layer committed in that window are
//     included.
//  5. A pin (SetHead) and a publication commit (publication.go:206-292)
//     can both land in that window: the guard inside the publication's
//     commit transaction has already passed, so the pin does not abort
//     it, and the reader never re-reads the Head.
//
// The reader then returns bytes of a version that was never visible in
// the file's view during the request (before the pin the newer version
// was uncommitted; after the pin the visible view is the pinned one).
//
// Escalation levels:
//   - Level 0 (TestMC4Level0BlackBoxConcurrentPinPublishRead): pure
//     black-box; three real managers race Checkpoint(v2) / ReadFile /
//     SetHead(v1) hundreds of times with no timing help.
//   - Level 1 (TestMC4Level1DelayedStatementWindows): the same real
//     managers, but the reader's and writer's PostgreSQL pools connect
//     through a logging TCP proxy that delays forwarding of exactly two
//     wire messages (the reader's range query and the writer's chunk
//     insert) to widen the two race windows. No system source is
//     modified and no state is injected: every operation still runs
//     through the real public APIs; only statement *timing* is
//     controlled, emulating realistic network latency between the
//     application and its database.

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

// ---------------------------------------------------------------------------
// Logging / delaying PostgreSQL wire proxy (test infrastructure only)
// ---------------------------------------------------------------------------

type mc4Event struct {
	at   time.Time
	conn int
	what string
}

type mc4Proxy struct {
	name     string // role: "writer" / "reader" / "pinner"
	ln       net.Listener
	upstream string

	holdsMu sync.Mutex
	holds   map[string]time.Duration

	holdOnce sync.Once
	holdSeen map[string]chan struct{}

	logMu   sync.Mutex
	log     []mc4Event
	connSeq int
	wg      sync.WaitGroup

	connsMu sync.Mutex
	conns   map[net.Conn]struct{}
}

func mc4NewProxy(t *testing.T, name, upstream string) *mc4Proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err, "proxy listen failed")
	p := &mc4Proxy{
		name:     name,
		ln:       ln,
		upstream: upstream,
		holds:    map[string]time.Duration{},
		holdSeen: map[string]chan struct{}{},
		conns:    map[net.Conn]struct{}{},
	}
	for _, m := range []string{"GetOverlappingChunksWithVersion", "InsertChunk"} {
		p.holdSeen[m] = make(chan struct{}, 1)
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			p.wg.Add(1)
			go p.handle(conn)
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		p.connsMu.Lock()
		for c := range p.conns {
			c.Close()
		}
		p.connsMu.Unlock()
		p.wg.Wait()
	})
	return p
}

// SetHolds installs per-marker forwarding delays (marker = sqlc query
// name comment embedded in the Parse message, e.g. "name: InsertChunk").
func (p *mc4Proxy) SetHolds(rules map[string]time.Duration) {
	p.holdsMu.Lock()
	defer p.holdsMu.Unlock()
	p.holds = rules
}

// WaitForHold blocks until the proxy has put a message with the marker
// on hold (proving the statement reached that point in the real code).
func (p *mc4Proxy) WaitForHold(marker string, timeout time.Duration) error {
	ch, ok := p.holdSeen[marker]
	if !ok {
		return fmt.Errorf("unknown marker %q", marker)
	}
	select {
	case <-ch:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("timeout waiting for %s hold on %s proxy", marker, p.name)
	}
}

func (p *mc4Proxy) record(conn int, format string, args ...any) {
	p.logMu.Lock()
	defer p.logMu.Unlock()
	p.log = append(p.log, mc4Event{at: time.Now(), conn: conn, what: fmt.Sprintf(format, args...)})
}

// Events returns a copy of the proxy log with offsets from the first event.
func (p *mc4Proxy) Events() []mc4Event {
	p.logMu.Lock()
	defer p.logMu.Unlock()
	out := make([]mc4Event, len(p.log))
	copy(out, p.log)
	return out
}

func (p *mc4Proxy) addr() string { return p.ln.Addr().String() }

func (p *mc4Proxy) handle(client net.Conn) {
	defer p.wg.Done()
	p.logMu.Lock()
	p.connSeq++
	connID := p.connSeq
	p.logMu.Unlock()

	server, err := net.Dial("tcp", p.upstream)
	if err != nil {
		p.record(connID, "dial upstream failed: %v", err)
		client.Close()
		return
	}

	// Track both ends so the test cleanup can tear the connection down.
	p.connsMu.Lock()
	p.conns[client] = struct{}{}
	p.conns[server] = struct{}{}
	p.connsMu.Unlock()
	defer func() {
		p.connsMu.Lock()
		delete(p.conns, client)
		delete(p.conns, server)
		p.connsMu.Unlock()
	}()

	// client -> server: parse PostgreSQL v3 messages, log sqlc query
	// names, delay messages whose query matches an installed hold.
	go func() {
		defer client.Close()
		defer server.Close()
		var pending []byte
		inStartup := true
		for {
			buf := make([]byte, 32*1024)
			n, rerr := client.Read(buf)
			if n > 0 {
				pending = append(pending, buf[:n]...)
				for len(pending) > 0 {
					var msg []byte
					if inStartup {
						if len(pending) < 8 {
							break
						}
						code := binary.BigEndian.Uint32(pending[4:8])
						if code >= 80877102 && code <= 80877104 {
							// SSLRequest / CancelRequest / GSSAPI: fixed 8 bytes.
							msg = pending[:8]
							pending = pending[8:]
							p.record(connID, "startup special (8 bytes)")
						} else {
							total := int(binary.BigEndian.Uint32(pending[0:4]))
							if total < 8 || total > len(pending) {
								break
							}
							msg = pending[:total]
							pending = pending[total:]
							inStartup = false
							p.record(connID, "startup (%d bytes)", total)
						}
					} else {
						if len(pending) < 5 {
							break
						}
						length := int(binary.BigEndian.Uint32(pending[1:5]))
						total := 1 + length
						if length < 4 || total > len(pending) {
							break
						}
						msg = pending[:total]
						pending = pending[total:]
						typ := msg[0]
						p.onMessage(connID, typ, msg)
					}
					_, werr := server.Write(msg)
					if werr != nil {
						p.record(connID, "server write error: %v", werr)
						return
					}
				}
			}
			if rerr != nil {
				if rerr != io.EOF {
					p.record(connID, "client read error: %v", rerr)
				}
				return
			}
		}
	}()

	// server -> client: plain passthrough.
	_, _ = io.Copy(client, server)
}

// onMessage logs interesting messages and applies holds. The message is
// returned to the caller for immediate forwarding unless delayed here.
func (p *mc4Proxy) onMessage(connID int, typ byte, msg []byte) {
	body := msg[5:]
	desc := ""
	switch typ {
	case 'Q': // simple query
		desc = printable(body)
	case 'P': // parse: statement name + SQL
		desc = printable(body)
	default:
		return // don't log bind/execute/etc.
	}

	name := ""
	for _, m := range []string{"GetFileIDByName", "GetHeadVersion", "GetLayerIDByFileAndVersionID",
		"GetVersionIDByFileAndTag", "FindCheckpointUploadReservation", "ReserveCheckpointUpload",
		"InsertVersion", "InsertLayer", "AttachLayerToFile", "InsertChunk", "DeleteCheckpointUploadReservation",
		"GetOverlappingChunksWithVersion", "SetHead", "DeleteHead", "GetObjectKey", "CalcFileSize"} {
		if contains(desc, m) {
			name = m
			break
		}
	}
	switch {
	case contains(desc, "BEGIN"):
		p.record(connID, "BEGIN")
	case contains(desc, "COMMIT"):
		p.record(connID, "COMMIT")
	case contains(desc, "ROLLBACK"):
		p.record(connID, "ROLLBACK")
	case contains(desc, "SET TRANSACTION"):
		p.record(connID, "SET TRANSACTION (read-only tx)")
	case name != "":
		p.record(connID, "query %s", name)
	default:
		return
	}

	p.holdsMu.Lock()
	delay, has := p.holds[name]
	p.holdsMu.Unlock()
	if has {
		select {
		case p.holdSeen[name] <- struct{}{}:
		default:
		}
		p.record(connID, "HOLD %s for %s (widening race window)", name, delay)
		time.Sleep(delay)
		p.record(connID, "RELEASE %s after %s", name, delay)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

func printable(b []byte) string {
	out := make([]byte, 0, len(b))
	for _, c := range b {
		if c >= 0x20 && c < 0x7f {
			out = append(out, c)
		}
	}
	return string(out)
}

// ---------------------------------------------------------------------------
// Shared scenario helpers
// ---------------------------------------------------------------------------

type mc4Managers struct {
	writer *storage.Manager
	reader *storage.Manager
	pinner *storage.Manager

	writerProxy *mc4Proxy
	readerProxy *mc4Proxy
	pinnerProxy *mc4Proxy
}

// mc4Setup creates three real storage managers (writer, reader, pinner)
// over the same PostgreSQL and S3 test services. Each manager's database
// pool connects through its own logging proxy so the statement schedule
// is attributable per role. Distinct managers are required: ReadFile
// takes the manager's RLock while Checkpoint/SetHead take its Lock, so
// a single manager would serialize the operations.
func mc4Setup(t *testing.T) *mc4Managers {
	t.Helper()

	base := os.Getenv("POSTGRES_TEST_CONN")
	if base == "" {
		t.Fatal("POSTGRES_TEST_CONN not set (run inside the dev container via make test)")
	}
	u, err := url.Parse(base)
	require.NoError(t, err)
	host := u.Host
	if u.Port() == "" {
		if host == "" {
			host = "localhost:5432"
		} else {
			host = net.JoinHostPort(host, "5432")
		}
	}

	proxies := map[string]*mc4Proxy{}
	for _, role := range []string{"writer", "reader", "pinner"} {
		proxies[role] = mc4NewProxy(t, role, host)
	}

	mkConn := func(role string) string {
		pu := *u
		pu.Host = proxies[role].addr()
		return pu.String()
	}

	mkManager := func(role string) (*storage.Manager, *sql.DB) {
		db, err := sql.Open("postgres", mkConn(role))
		require.NoError(t, err, "%s: open db", role)
		store := quackfstest.NewTestObjectStore(t)
		log := logger.New(os.Stderr)
		t.Cleanup(func() { db.Close() })
		return storage.NewManager(db, store, log), db
	}

	m := &mc4Managers{
		writerProxy: proxies["writer"],
		readerProxy: proxies["reader"],
		pinnerProxy: proxies["pinner"],
	}
	m.writer, _ = mkManager("writer")
	m.reader, _ = mkManager("reader")
	m.pinner, _ = mkManager("pinner")

	// Clean the shared tables once at the end (same order as quackfstest).
	t.Cleanup(func() {
		ctx := context.Background()
		db, err := sql.Open("postgres", base)
		if err == nil {
			for _, table := range []string{"heads", "file_snapshot_layers", "chunks", "snapshot_layers",
				"versions", "checkpoint_upload_reservations", "files"} {
				_, _ = db.ExecContext(ctx, "DELETE FROM "+table)
			}
			db.Close()
		}
	})

	// Verify the isolation level precondition of the mechanism.
	var iso string
	db, err := sql.Open("postgres", base)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	require.NoError(t, db.QueryRow("SHOW default_transaction_isolation").Scan(&iso))
	require.Equal(t, "read committed", iso, "mechanism requires READ COMMITTED statement snapshots")

	return m
}

// mc4PrepareFile creates the file via the writer manager, publishes v1
// ("A") and appends "B" to the active layer, leaving v2 ready to publish.
func mc4PrepareFile(t *testing.T, m *mc4Managers, filename string) {
	t.Helper()
	ctx := context.Background()
	_, err := m.writer.InsertFile(ctx, filename)
	require.NoError(t, err, "insert file")
	require.NoError(t, m.writer.WriteFile(ctx, filename, []byte("AAAA"), 0), "write v1 data")
	require.NoError(t, m.writer.Checkpoint(ctx, filename, "v1"), "publish v1")
	require.NoError(t, m.writer.WriteFile(ctx, filename, []byte("BBBB"), 4), "append v2 data")
}

// dumpSchedule prints the per-proxy statement timeline with a common
// t0 so the interleaving is human-verifiable.
func dumpSchedule(t *testing.T, m *mc4Managers) {
	t.Helper()
	var t0 time.Time
	events := map[string][]mc4Event{}
	for role, p := range map[string]*mc4Proxy{"writer": m.writerProxy, "reader": m.readerProxy, "pinner": m.pinnerProxy} {
		events[role] = p.Events()
		if len(events[role]) > 0 && t0.IsZero() {
			t0 = events[role][0].at
		}
	}
	for _, role := range []string{"writer", "pinner", "reader"} {
		for _, e := range events[role] {
			t.Logf("[%-6s +%-7.1fms conn%d] %s", role, float64(e.at.Sub(t0).Microseconds())/1000.0, e.conn, e.what)
		}
	}
}

// ---------------------------------------------------------------------------
// Level 0: pure black-box race, no timing assistance
// ---------------------------------------------------------------------------

func TestMC4Level0BlackBoxConcurrentPinPublishRead(t *testing.T) {
	m := mc4Setup(t)
	ctx := context.Background()

	const iterations = 300
	type outcome struct {
		iter        int
		readResult  string
		publishErr  string
		orderInfo   string
		violating   bool
	}
	outcomes := make([]outcome, 0, iterations)

	for i := 0; i < iterations; i++ {
		filename := fmt.Sprintf("mc4_l0_%03d.duckdb", i)
		mc4PrepareFile(t, m, filename)

		// Snapshot proxy logs to slice this iteration's events later.
		startWriter := len(m.writerProxy.Events())
		startReader := len(m.readerProxy.Events())
		startPinner := len(m.pinnerProxy.Events())

		var readData []byte
		var readErr, pubErr, pinErr error
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); pubErr = m.writer.Checkpoint(ctx, filename, "v2") }()
		go func() { defer wg.Done(); readData, readErr = m.reader.ReadFile(ctx, filename, 0, 16) }()
		// Stagger the pin across iterations to probe the reader's tiny
		// head-resolution -> range-query window.
		stagger := time.Duration(i%8) * 250 * time.Microsecond
		go func() {
			defer wg.Done()
			time.Sleep(stagger)
			pinErr = m.pinner.SetHead(ctx, filename, "v1")
		}()
		wg.Wait()

		readStr := ""
		if readErr == nil {
			readStr = string(readData)
		}

		// Reconstruct this iteration's schedule from the proxy logs.
		sched := func(evts []mc4Event) string {
			s := ""
			for _, e := range evts {
				s += e.what + "; "
			}
			return s
		}
		writerLog := sched(m.writerProxy.Events()[startWriter:])
		readerLog := sched(m.readerProxy.Events()[startReader:])
		pinnerLog := sched(m.pinnerProxy.Events()[startPinner:])

		// The violation requires, in order: reader head-resolution
		// (unpinned cutoff 0) -> pin commit -> publication commit ->
		// reader range query. The proxies log message forwarding times,
		// a faithful stand-in for server execution order at this
		// latency scale.
		violating := false
		if readStr == "AAAABBBB" {
			// reader must have resolved head before the pin...
			// pin must have committed before the writer's publication
			// commit, and the reader's range query after it.
			// Approximate with forwarding order of: reader GetHeadVersion,
			// pinner COMMIT, writer COMMIT (after InsertChunk), reader
			// GetOverlappingChunksWithVersion.
			rLog := m.readerProxy.Events()[startReader:]
			wLog := m.writerProxy.Events()[startWriter:]
			pLog := m.pinnerProxy.Events()[startPinner:]
			var headAt, queryAt int64 = -1, -1
			for _, e := range rLog {
				if e.what == "query GetHeadVersion" && headAt < 0 {
					headAt = e.at.UnixNano()
				}
				if e.what == "query GetOverlappingChunksWithVersion" {
					queryAt = e.at.UnixNano()
				}
			}
			var pinCommitAt int64 = -1
			for _, e := range pLog {
				if e.what == "COMMIT" {
					pinCommitAt = e.at.UnixNano()
				}
			}
			// writer's LAST commit (publication) — after InsertChunk.
			var pubCommitAt int64 = -1
			for _, e := range wLog {
				if e.what == "query InsertChunk" {
					pubCommitAt = -1 // reset: next COMMIT is the publication
				}
				if e.what == "COMMIT" {
					pubCommitAt = e.at.UnixNano()
				}
			}
			violating = headAt >= 0 && pinCommitAt >= 0 && pubCommitAt >= 0 && queryAt >= 0 &&
				headAt < pinCommitAt && pinCommitAt < pubCommitAt && pubCommitAt < queryAt
		}

		pubErrStr := ""
		if pubErr != nil {
			pubErrStr = pubErr.Error()
		}
		pinErrStr := ""
		if pinErr != nil {
			pinErrStr = pinErr.Error()
		}
		outcomes = append(outcomes, outcome{
			iter:       i,
			readResult: readStr,
			publishErr: pubErrStr,
			orderInfo:  fmt.Sprintf("pinErr=%q w=[%s] r=[%s] p=[%s]", pinErrStr, writerLog, readerLog, pinnerLog),
			violating:  violating,
		})

		// Restore unpinned state so per-iteration tables stay small.
		_ = m.pinner.DeleteHead(ctx, filename)
	}

	counts := map[string]int{}
	violations := 0
	for _, o := range outcomes {
		counts[o.readResult]++
		if o.violating {
			violations++
			t.Logf("VIOLATION iteration %d: read=%q order: %s", o.iter, o.readResult, o.orderInfo)
		}
	}
	pubAborts := 0
	for _, o := range outcomes {
		if o.publishErr != "" {
			pubAborts++
		}
	}
	t.Logf("Level 0 summary: %d iterations; read results %v; publication errors %d; pin-order violations %d",
		iterations, counts, pubAborts, violations)

	// Level 0 documents the honest attempt; it does not assert the bug.
	// The deterministic trigger is the Level 1 test below.
	if violations == 0 {
		t.Logf("Level 0 did not trigger the violation: the reader's head-resolution -> range-query " +
			"gap is a few microseconds on a localhost database while the pin and the publication " +
			"commit each need several round trips (milliseconds) to land inside it.")
	}
}

// ---------------------------------------------------------------------------
// Level 1: widen the two race windows via statement-forwarding delays
// ---------------------------------------------------------------------------

func TestMC4Level1DelayedStatementWindows(t *testing.T) {
	m := mc4Setup(t)
	ctx := context.Background()
	filename := "mc4_l1_torn_read.duckdb"
	mc4PrepareFile(t, m, filename)

	// Widen the two windows that the counterexample interleaves:
	//  - writer: delay InsertChunk (inside the publication commit tx,
	//    after the head guard and the S3 upload) by 500ms;
	//  - reader: delay GetOverlappingChunksWithVersion (the range query,
	//    after the head resolution) by 1500ms.
	// Everything else flows at full speed. This is timing assistance
	// only: real network latency between the app and its database has
	// exactly this effect, and no system logic is touched.
	m.writerProxy.SetHolds(map[string]time.Duration{"InsertChunk": 500 * time.Millisecond})
	m.readerProxy.SetHolds(map[string]time.Duration{"GetOverlappingChunksWithVersion": 1500 * time.Millisecond})

	var readData []byte
	var readErr, pubErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); pubErr = m.writer.Checkpoint(ctx, filename, "v2") }()
	go func() { defer wg.Done(); readData, readErr = m.reader.ReadFile(ctx, filename, 0, 16) }()

	// Wait until the real code has reached both widening points:
	//  - the writer is inside its publication commit transaction, past
	//    the head guard (guard -> ... -> InsertChunk ordering in
	//    publication.publishTransaction), holding the chunk insert;
	//  - the reader has already resolved the Head (GetHeadVersion was
	//    forwarded before the range query) and is holding the range query.
	require.NoError(t, m.writerProxy.WaitForHold("InsertChunk", 30*time.Second),
		"writer never reached InsertChunk (guard passed)")
	require.NoError(t, m.readerProxy.WaitForHold("GetOverlappingChunksWithVersion", 30*time.Second),
		"reader never reached its range query")

	// The reader resolved the head while the file was unpinned (it is
	// sitting at its range query with a zero cutoff). The writer has
	// passed its guard. Pin v1 now — the exact counterexample order:
	// head-resolution(unpinned) -> pin v1 -> publication commit -> range query.
	require.NoError(t, m.pinner.SetHead(ctx, filename, "v1"), "pin v1")

	wg.Wait()
	require.NoError(t, pubErr, "publication of v2 must succeed (its guard passed before the pin)")
	require.NoError(t, readErr, "read must succeed")

	dumpSchedule(t, m)

	got := string(readData)
	t.Logf("reader ReadFile(0,16) returned %d bytes: %q (expected at the pinned view: \"AAAA\", 4 bytes)", len(readData), got)

	// The bug: the read includes v2's byte even though the file was
	// pinned to v1 before the pin-and-commit window and v2's data was
	// never visible in the file's view during the request.
	require.Equal(t, "AAAABBBB", got,
		"MC-4 not reproduced: read should have returned v2's byte through the stale zero cutoff")

	// Contrast with the correct behavior after the fact: the file is
	// pinned to v1, and every fresh read returns only v1's byte.
	fresh, err := m.pinner.ReadFile(ctx, filename, 0, 16)
	require.NoError(t, err)
	assert.Equal(t, "AAAA", string(fresh), "fresh read after the pin must return the pinned view only")

	// And the file's authoritative size under the pin is 1 byte.
	size, err := m.pinner.SizeOf(ctx, filename)
	require.NoError(t, err)
	assert.EqualValues(t, 4, size, "pinned size must be v1's size")

	t.Logf("MC-4 REPRODUCED: reader returned %d bytes (%q) for a file pinned at v1 whose visible "+
		"content during the whole request was \"AAAA\"; the extra bytes come from v2, a layer that was "+
		"never visible in the file's view during the request.", len(readData), got)
}
