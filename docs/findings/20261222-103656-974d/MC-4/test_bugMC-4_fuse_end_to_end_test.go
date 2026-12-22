package fsx

// FUSE end-to-end reproduction of finding MC-4: "A main-file read combines
// a pre-pin cutoff with a post-pin publication".
//
// This test drives the race through the REAL consumer path: a user process
// reads a mounted database file (os.File.ReadAt -> kernel FUSE READ ->
// dbFile.Read [fsx.go:448] -> storage.Manager.ReadFile), while a writer
// checkpoints a new version and another manager pins the file — all against
// the same PostgreSQL + LocalStack services.
//
// Scenario (data chosen so the torn bytes stay INSIDE the pinned file size,
// so kernel read sizing can never hide them):
//
//	writer: InsertFile; WriteFile("AAAAAAAA" @ 0); Checkpoint("v1");
//	        WriteFile("BBBB" @ 0)   // uncommitted v2 overwrites v1's prefix
//	race:   writer.Checkpoint("v2") concurrently with mount ReadAt([0,8)),
//	        then pin v1 from an external manager.
//
// Expected correct result: the read returns "AAAAAAAA" (the pinned view —
// v2 was never visible in the file's view during the request: before the pin
// it was uncommitted, after the pin the visible view is v1).
// Buggy result (MC-4): the read returns "BBBBAAAA" — v2's prefix delivered
// on top of v1's tail.
//
// Timing assistance (escalation Level 1, timing only): the mount's and the
// writer's PostgreSQL pools connect through a logging TCP proxy that delays
// forwarding of exactly two wire messages — the mount reader's
// GetOverlappingChunksWithVersion (the second statement of ReadFile, after
// the head resolution) and the writer's InsertChunk (inside the publication
// commit transaction, after the head guard and the S3 upload). This emulates
// realistic network latency between the application and its database. No
// system source is modified; no state is injected; the pin manager connects
// directly. The pin is issued only after the proxy has confirmed both holds
// are engaged, which proves the reader already resolved the head (unpinned,
// cutoff 0) and the writer already passed its in-transaction head guard.

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
)

// ---------------------------------------------------------------------------
// Logging / delaying PostgreSQL wire proxy (test infrastructure only; the
// same design as internal/storage/mc4_repro_test.go).
// ---------------------------------------------------------------------------

type mc4fEvent struct {
	at   time.Time
	what string
}

type mc4fProxy struct {
	name     string // role: "writer" / "mount"
	ln       net.Listener
	upstream string

	holdsMu sync.Mutex
	holds   map[string]time.Duration

	holdSeen map[string]chan struct{}

	logMu sync.Mutex
	log   []mc4fEvent
	wg    sync.WaitGroup

	connsMu sync.Mutex
	conns   map[net.Conn]struct{}
}

func mc4fNewProxy(t *testing.T, name, upstream string) *mc4fProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err, "proxy listen failed")
	p := &mc4fProxy{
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

// SetHolds installs per-marker forwarding delays (marker = sqlc query name
// embedded in the Parse message, e.g. "name: InsertChunk").
func (p *mc4fProxy) SetHolds(rules map[string]time.Duration) {
	p.holdsMu.Lock()
	defer p.holdsMu.Unlock()
	p.holds = rules
}

// WaitForHold blocks until the proxy has put a message with the marker on
// hold (proving the real code reached that point).
func (p *mc4fProxy) WaitForHold(marker string, timeout time.Duration) error {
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

func (p *mc4fProxy) record(format string, args ...any) {
	p.logMu.Lock()
	defer p.logMu.Unlock()
	p.log = append(p.log, mc4fEvent{at: time.Now(), what: fmt.Sprintf(format, args...)})
}

// Events returns a copy of the proxy log.
func (p *mc4fProxy) Events() []mc4fEvent {
	p.logMu.Lock()
	defer p.logMu.Unlock()
	out := make([]mc4fEvent, len(p.log))
	copy(out, p.log)
	return out
}

func (p *mc4fProxy) addr() string { return p.ln.Addr().String() }

func (p *mc4fProxy) handle(client net.Conn) {
	defer p.wg.Done()

	server, err := net.Dial("tcp", p.upstream)
	if err != nil {
		p.record("dial upstream failed: %v", err)
		client.Close()
		return
	}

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
						} else {
							total := int(binary.BigEndian.Uint32(pending[0:4]))
							if total < 8 || total > len(pending) {
								break
							}
							msg = pending[:total]
							pending = pending[total:]
							inStartup = false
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
						p.onMessage(typ, msg)
					}
					if _, werr := server.Write(msg); werr != nil {
						p.record("server write error: %v", werr)
						return
					}
				}
			}
			if rerr != nil {
				if rerr != io.EOF {
					p.record("client read error: %v", rerr)
				}
				return
			}
		}
	}()

	// server -> client: plain passthrough.
	_, _ = io.Copy(client, server)
}

func (p *mc4fProxy) onMessage(typ byte, msg []byte) {
	body := msg[5:]
	desc := ""
	switch typ {
	case 'Q': // simple query
		desc = mc4fPrintable(body)
	case 'P': // parse: statement name + SQL
		desc = mc4fPrintable(body)
	default:
		return
	}

	name := ""
	for _, m := range []string{"GetHeadVersion", "InsertVersion", "InsertLayer",
		"AttachLayerToFile", "InsertChunk", "DeleteCheckpointUploadReservation",
		"GetOverlappingChunksWithVersion", "SetHead", "GetObjectKey", "CalcFileSize"} {
		if mc4fContains(desc, m) {
			name = m
			break
		}
	}
	switch {
	case mc4fContains(desc, "BEGIN"):
		p.record("BEGIN")
	case mc4fContains(desc, "COMMIT"):
		p.record("COMMIT")
	case name != "":
		p.record("query %s", name)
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
		p.record("HOLD %s for %s (widening race window)", name, delay)
		time.Sleep(delay)
		p.record("RELEASE %s after %s", name, delay)
	}
}

func mc4fContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func mc4fPrintable(b []byte) string {
	out := make([]byte, 0, len(b))
	for _, c := range b {
		if c >= 0x20 && c < 0x7f {
			out = append(out, c)
		}
	}
	return string(out)
}

// ---------------------------------------------------------------------------
// The test
// ---------------------------------------------------------------------------

func mc4fRewriteHost(t *testing.T, base, host string) string {
	t.Helper()
	u, err := url.Parse(base)
	require.NoError(t, err)
	u.Host = host
	return u.String()
}

func TestMC4FUSEEndToEndPinnedReadReturnsPostPinPublicationBytes(t *testing.T) {
	if os.Getenv("TEST_FUSE_SKIP") == "true" {
		t.Skip("Skipping FUSE tests")
	}

	base := os.Getenv("POSTGRES_TEST_CONN")
	if base == "" {
		t.Fatal("POSTGRES_TEST_CONN not set (run inside the dev container)")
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

	writerProxy := mc4fNewProxy(t, "writer", host)
	mountProxy := mc4fNewProxy(t, "mount", host)

	// Writer manager: PG pool through the writer proxy (InsertChunk hold).
	os.Setenv("POSTGRES_TEST_CONN", mc4fRewriteHost(t, base, writerProxy.addr()))
	writer, writerCleanup := quackfstest.SetupStorageManager(t)

	// Pinner manager: direct PG connection (must not be delayed).
	os.Setenv("POSTGRES_TEST_CONN", base)
	pinner, pinnerCleanup := quackfstest.SetupStorageManager(t)

	// Mounted filesystem: its storage manager's PG pool goes through the
	// mount proxy (GetOverlappingChunksWithVersion hold).
	os.Setenv("POSTGRES_TEST_CONN", mc4fRewriteHost(t, base, mountProxy.addr()))
	mountDir, _, mountCleanup, errChan := setupFuseMount(t)
	os.Setenv("POSTGRES_TEST_CONN", base)
	defer mountCleanup()
	defer pinnerCleanup()
	defer writerCleanup()

	ctx := context.Background()
	const name = "mc4_fuse_e2e.duckdb"
	path := filepath.Join(mountDir, name)

	// Prepare: publish v1 ("AAAAAAAA"), then overwrite the prefix with
	// uncommitted v2 data ("BBBB" @ 0).
	_, err = writer.InsertFile(ctx, name)
	require.NoError(t, err, "insert file")
	require.NoError(t, writer.WriteFile(ctx, name, []byte("AAAAAAAA"), 0), "write v1 data")
	require.NoError(t, writer.Checkpoint(ctx, name, "v1"), "publish v1")
	require.NoError(t, writer.WriteFile(ctx, name, []byte("BBBB"), 0), "stage v2 overwrite")

	// The user process's handle: open the mounted database file.
	file, err := os.Open(path)
	require.NoError(t, err, "open mounted file")
	defer file.Close()

	// Control read before the race (proxy passes everything at full speed):
	// the unpinned view is v1 ("AAAAAAAA"); v2 is uncommitted.
	ctrl := make([]byte, 8)
	n, err := file.ReadAt(ctrl, 0)
	require.NoError(t, err)
	require.Equal(t, 8, n)
	require.Equal(t, "AAAAAAAA", string(ctrl), "pre-race control read must return v1's bytes")

	// Arm the timing assistance (Level 1): widen exactly the two windows.
	writerProxy.SetHolds(map[string]time.Duration{"InsertChunk": 500 * time.Millisecond})
	mountProxy.SetHolds(map[string]time.Duration{"GetOverlappingChunksWithVersion": 1500 * time.Millisecond})

	var (
		readN   int
		readErr error
		pubErr  error
	)
	buf := make([]byte, 8)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		pubErr = writer.Checkpoint(ctx, name, "v2")
	}()
	go func() {
		defer wg.Done()
		// The real consumer path: user process read -> kernel -> FUSE READ
		// -> dbFile.Read (fsx.go:448) -> Manager.ReadFile.
		readN, readErr = file.ReadAt(buf, 0)
	}()

	// Wait until the real code reached both widening points: the writer is
	// inside its publication commit transaction past the head guard (guard
	// runs before InsertChunk), and the mount's ReadFile has already
	// resolved the head (GetHeadVersion precedes the range query) and is
	// holding its range query.
	require.NoError(t, writerProxy.WaitForHold("InsertChunk", 30*time.Second),
		"writer never reached InsertChunk (head guard not passed yet)")
	require.NoError(t, mountProxy.WaitForHold("GetOverlappingChunksWithVersion", 30*time.Second),
		"mount read never reached its range query")

	// The exact counterexample order: head-resolution (unpinned, cutoff 0)
	// -> pin v1 -> publication commit -> reader's range query.
	require.NoError(t, pinner.SetHead(ctx, name, "v1"), "pin v1")

	wg.Wait()
	require.NoError(t, pubErr, "publication of v2 must succeed (its head guard passed before the pin)")
	require.True(t, readErr == nil || readErr == io.EOF, "user read must succeed, got %v", readErr)

	// Disarm the holds so the control reads below run at full speed.
	writerProxy.SetHolds(map[string]time.Duration{})
	mountProxy.SetHolds(map[string]time.Duration{})

	// Dump the statement schedule with a common t0 for the evidence log.
	var t0 time.Time
	evts := map[string][]mc4fEvent{
		"writer": writerProxy.Events(),
		"mount":  mountProxy.Events(),
	}
	for _, role := range []string{"writer", "mount"} {
		for _, e := range evts[role] {
			if t0.IsZero() {
				t0 = e.at
			}
		}
	}
	for _, role := range []string{"writer", "mount"} {
		for _, e := range evts[role] {
			t.Logf("[%-6s +%-7.1fms] %s", role, float64(e.at.Sub(t0).Microseconds())/1000.0, e.what)
		}
	}

	t.Logf("user process ReadAt([0,8)) on the mounted file returned %d bytes: %q (correct pinned view: %q)",
		readN, string(buf[:readN]), "AAAAAAAA")

	// The bug: the read delivered v2's never-visible prefix on top of v1.
	require.Equal(t, 8, readN, "the torn read must deliver 8 bytes (the pinned size)")
	require.Equal(t, "BBBBAAAA", string(buf[:readN]),
		"MC-4 not reproduced through FUSE: the read should have returned v2's prefix through the stale zero cutoff")

	// Controls after the fact: the file is pinned at v1 and behaves.
	fresh := make([]byte, 8)
	n, err = file.ReadAt(fresh, 0)
	require.NoError(t, err)
	require.Equal(t, "AAAAAAAA", string(fresh[:n]), "fresh read after the race must return the pinned view only")

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.EqualValues(t, 8, info.Size(), "mounted file size under the pin must be v1's size")

	size, err := pinner.SizeOf(ctx, name)
	require.NoError(t, err)
	require.EqualValues(t, 8, size, "pinned size must be v1's size")

	// No FUSE server error.
	select {
	case err := <-errChan:
		t.Fatalf("FUSE server reported an error: %v", err)
	default:
	}

	t.Logf("MC-4 REPRODUCED end-to-end: a user process reading the mounted file received %q — "+
		"v2's prefix (published only after the pin, never visible in the file's view during the request) "+
		"overwriting v1's bytes, while the file was pinned to v1 for the whole request.",
		string(buf[:readN]))
}
