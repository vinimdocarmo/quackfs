package quackfstest

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"
)

// PGProxy is a TCP proxy in front of PostgreSQL that can delay forwarding of
// selected SQL statements. Tests use it to widen race windows between
// statements without changing the system's logic; the delay stands in for
// network latency between the application and its database.
type PGProxy struct {
	baseConnStr string
	ln          net.Listener

	mu       sync.Mutex
	holds    map[string]time.Duration
	holdSeen map[string]chan struct{}

	wg      sync.WaitGroup
	connsMu sync.Mutex
	conns   map[net.Conn]struct{}
}

// NewPGProxy starts a proxy in front of the PostgreSQL server named by
// baseConnStr. The proxy stops accepting and closes its connections when the
// test finishes.
func NewPGProxy(t *testing.T, baseConnStr string) *PGProxy {
	t.Helper()

	u, err := url.Parse(baseConnStr)
	if err != nil {
		t.Fatalf("parse PostgreSQL connection string: %v", err)
	}
	host := u.Host
	if u.Port() == "" {
		if host == "" {
			host = "localhost"
		}
		host = net.JoinHostPort(host, "5432")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen failed: %v", err)
	}

	p := &PGProxy{
		baseConnStr: baseConnStr,
		ln:          ln,
		holds:       map[string]time.Duration{},
		holdSeen:    map[string]chan struct{}{},
		conns:       map[net.Conn]struct{}{},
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
			go p.handle(conn, host)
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

// ConnString returns baseConnStr rewritten to connect through the proxy.
func (p *PGProxy) ConnString() string {
	u, err := url.Parse(p.baseConnStr)
	if err != nil {
		return p.baseConnStr
	}
	u.Host = p.Addr()
	return u.String()
}

func (p *PGProxy) Addr() string { return p.ln.Addr().String() }

// SetHolds installs per-marker forwarding delays. A marker is a query name
// embedded in the sqlc-generated SQL comment, such as "InsertChunk".
func (p *PGProxy) SetHolds(rules map[string]time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.holds = make(map[string]time.Duration, len(rules))
	for marker, delay := range rules {
		p.holds[marker] = delay
	}
}

func (p *PGProxy) holdChannel(marker string) chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	ch, ok := p.holdSeen[marker]
	if !ok {
		ch = make(chan struct{}, 1)
		p.holdSeen[marker] = ch
	}
	return ch
}

// WaitForHold blocks until the proxy has started holding a message for marker.
// It proves the real code reached that statement.
func (p *PGProxy) WaitForHold(marker string, timeout time.Duration) error {
	ch := p.holdChannel(marker)
	select {
	case <-ch:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("timeout waiting for %s hold on PostgreSQL proxy", marker)
	}
}

func (p *PGProxy) handle(client net.Conn, upstream string) {
	defer p.wg.Done()

	server, err := net.Dial("tcp", upstream)
	if err != nil {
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

	done := make(chan struct{})
	go func() {
		defer close(done)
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
						p.onMessage(msg[0], msg)
					}
					if _, werr := server.Write(msg); werr != nil {
						return
					}
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	_, _ = io.Copy(client, server)
	client.Close()
	server.Close()
	<-done
}

func (p *PGProxy) onMessage(typ byte, msg []byte) {
	if typ != 'Q' && typ != 'P' {
		return
	}
	desc := printable(msg[5:])

	p.mu.Lock()
	var (
		delay   time.Duration
		markers []string
		chans   []chan struct{}
	)
	for marker, ruleDelay := range p.holds {
		if !contains(desc, marker) {
			continue
		}
		markers = append(markers, marker)
		delay = max(delay, ruleDelay)
		ch, ok := p.holdSeen[marker]
		if !ok {
			ch = make(chan struct{}, 1)
			p.holdSeen[marker] = ch
		}
		chans = append(chans, ch)
	}
	p.mu.Unlock()
	if len(markers) == 0 {
		return
	}

	for _, ch := range chans {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	time.Sleep(delay)
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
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
