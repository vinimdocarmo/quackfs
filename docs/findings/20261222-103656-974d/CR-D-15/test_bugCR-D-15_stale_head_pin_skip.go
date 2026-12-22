// test_bugCR-D-15_stale_head_pin_skip.go — reproduction driver for finding CR-D-15.
//
// Bug under test (cmd/op/main.go:524-526): the interactive `op log` UI caches the
// head version when it opens (cmd/op/main.go:449) and the Enter handler compares
// the selected tag against that cache (`if selectedVersion != m.headVersion`).
// If another process clears or re-points the head while the UI is open, pressing
// Enter on the row the UI still shows as head (✓, where the cursor starts) skips
// SetHead entirely — the user's requested pin is silently dropped.
//
// This driver exercises ONLY real public interfaces: the built `op` binary, a
// real PostgreSQL store, real keystrokes delivered through a pseudo-terminal
// (macOS `script`), and the public `op head set` / `op head clear` commands as
// the "other process". No source patch, no mock store, no injected state.
//
// Phases:
//
//	A (bug, clear variant): head=v2 -> open UI -> external `op head clear` ->
//	   Enter on the v2 row the UI still shows as head -> quit. Correct: head=v2.
//	   Bug: head stays cleared.
//	B (bug, change variant): head=v2 -> open UI -> external `op head set v1` ->
//	   Enter on the v2 row -> quit. Correct: head=v2. Bug: head stays v1.
//	C (harness control): head=v2 -> open UI -> Down arrow + Enter on the v1 row
//	   (a row that is NOT the cached head) -> quit. Expected: head=v1, proving
//	   the pin path and keystrokes work; the skip is specific to the stale-cache
//	   comparison.
//
// Environment:
//
//	OP_BIN  path to the built op binary (default ./crd15_op)
//	PSQL    command prefix for psql access to the store (default:
//	        "psql -h localhost -U postgres -d quackfs -X")
//	POSTGRES_* / LOG_LEVEL / TERM are passed through to every op subprocess.
//	Defaults match the repo Dev Container (PostgreSQL on localhost:5432); the
//	companion runner script points them at a dedicated database.
//
// Exit codes: 0 = bug reproduced (phase A or B showed the skipped pin);
// 2 = NOT reproduced (store behaved correctly); 1 = harness failure.
package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// syscallSetpgid puts each UI process tree in its own process group so a
// timeout can kill the whole tree (script -> bash -> op).
var syscallSetpgid = syscall.SysProcAttr{Setpgid: true}

func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		syscall.Kill(cmd.Process.Pid, syscall.SIGKILL)
	}
}

const (
	fileName = "repro.duckdb"
	v2       = "aaa15b2d-0000-4000-8000-000000000002" // the version the UI shows as head
	v1       = "aaa15b2d-0000-4000-8000-000000000001" // the older version
)

var opEnv []string

func opBin() string {
	if v := os.Getenv("OP_BIN"); v != "" {
		return v
	}
	return "./crd15_op"
}

func init() {
	opEnv = os.Environ()
	setDefault := func(k, v string) {
		if os.Getenv(k) == "" {
			opEnv = append(opEnv, k+"="+v)
		}
	}
	setDefault("POSTGRES_HOST", "localhost")
	setDefault("POSTGRES_PORT", "5432")
	setDefault("POSTGRES_USER", "postgres")
	setDefault("POSTGRES_PASSWORD", "password")
	setDefault("POSTGRES_DB", "quackfs")
	setDefault("LOG_LEVEL", "error")
	setDefault("TERM", "xterm-256color")
}

func runOp(args ...string) (string, error) {
	cmd := exec.Command(opBin(), args...)
	cmd.Env = opEnv
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

func runOpChecked(label string, args ...string) string {
	out, err := runOp(args...)
	if err != nil {
		fatal("harness: op %s failed: %v\n%s", label, err, out)
	}
	fmt.Printf("    [op] %s -> %s", label, firstLine(out))
	return out
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

func psql(sql string) (string, error) {
	prefix := os.Getenv("PSQL")
	if prefix == "" {
		prefix = "psql -h localhost -U postgres -d quackfs -X"
	}
	parts := strings.Fields(prefix)
	args := append(append([]string{}, parts[1:]...), "-tA", "-c", sql)
	cmd := exec.Command(parts[0], args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

// storeHeadSQL returns the head tag recorded in PostgreSQL, or "" when absent.
func storeHeadSQL() string {
	out, err := psql(`SELECT coalesce((SELECT v.tag FROM heads h JOIN versions v ON v.id = h.version_id JOIN files f ON f.id = h.file_id WHERE f.name = '` + fileName + `'), '') AS head;`)
	if err != nil {
		fatal("harness: psql head query failed: %v\n%s", err, out)
	}
	if out == "" {
		return ""
	}
	return out
}

// storeHeadPlain asks the real CLI which version is marked head.
func storeHeadPlain() string {
	out, err := runOp("log", "-file", fileName, "-plain")
	if err != nil {
		fatal("harness: op log -plain failed: %v\n%s", err, out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "<---") {
			if strings.Contains(line, v2) {
				return v2
			}
			if strings.Contains(line, v1) {
				return v1
			}
		}
	}
	return ""
}

func headLabel(tag string) string {
	switch tag {
	case "":
		return "<no head (cleared)>"
	case v2:
		return "v2"
	case v1:
		return "v1"
	default:
		return tag
	}
}

// uiSession wraps `op log` running under a pseudo-terminal (macOS script).
type uiSession struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	mu     sync.Mutex
	out    bytes.Buffer
	closed bool
}

func startUI() (*uiSession, error) {
	// script allocates a pty; bash sizes it (stty) before exec'ing op, so op
	// sees a 120x40 TTY and starts the interactive bubbletea UI.
	inner := `stty rows 40 cols 120 2>/dev/null; exec "$OP_BIN_PATH" log -file "$FILE_NAME"`
	cmd := exec.Command("script", "-q", "/dev/null", "bash", "-c", inner)
	cmd.Env = append(append([]string{}, opEnv...),
		"OP_BIN_PATH="+opBin(), "FILE_NAME="+fileName)
	cmd.SysProcAttr = &syscallSetpgid
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = os.Stderr
	s := &uiSession{cmd: cmd, stdin: stdin}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		io.Copy(&atomicWriter{s: s}, stdout)
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
	}()
	// Wait until the interactive UI has really rendered: the alternate screen
	// was entered, the help line is up, and our head tag is in the table.
	deadline := time.Now().Add(20 * time.Second)
	for {
		b := s.snapshot()
		if bytes.Contains(b, []byte("\x1b[?1049h")) &&
			bytes.Contains(b, []byte("Navigate")) &&
			bytes.Contains(b, []byte(v2)) {
			time.Sleep(300 * time.Millisecond) // let the render settle
			return s, nil
		}
		if time.Now().After(deadline) {
			s.kill()
			return nil, fmt.Errorf("interactive UI did not render (plain fallback?); pty output so far:\n%.1500s", string(b))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type atomicWriter struct{ s *uiSession }

func (w *atomicWriter) Write(p []byte) (int, error) {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	return w.s.out.Write(p)
}

func (s *uiSession) snapshot() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.out.Bytes()...)
}

func (s *uiSession) send(keys string) {
	s.stdin.Write([]byte(keys))
}

// quit sends q and waits for the program to exit.
func (s *uiSession) quit() {
	s.send("q")
	done := make(chan error, 1)
	go func() { done <- s.cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		fmt.Println("    [harness] WARNING: UI did not exit after 'q'; killing")
		s.kill()
	}
}

func (s *uiSession) kill() {
	killGroup(s.cmd)
	s.cmd.Wait()
}

// uiPhase runs one reproduction scenario. external (may be nil) runs while the
// UI is open. keystrokes are typed after the external mutation.
type uiPhase struct {
	name        string
	initHead    string // head before the UI opens (set via real API)
	external    func() // mutation performed by the other process while UI is open
	keystrokes  func(ui *uiSession)
	correctHead string // what the store MUST contain if Enter honored the pin
}

func (p uiPhase) run() (storeHead string, uiTail string, err error) {
	runOpChecked("head set (initial)", "head", "set", "-file", fileName, "-version", p.initHead)
	if h := storeHeadPlain(); h != p.initHead {
		return "", "", fmt.Errorf("precondition failed: store head = %q, want %q", h, p.initHead)
	}
	fmt.Printf("  [phase %s] store head before UI: %s\n", p.name, headLabel(storeHeadPlain()))

	ui, err := startUI()
	if err != nil {
		return "", "", err
	}
	defer ui.kill()

	if p.external != nil {
		p.external()
		after := storeHeadPlain()
		fmt.Printf("  [phase %s] store head after external mutation: %s\n", p.name, headLabel(after))
	}

	p.keystrokes(ui)

	ui.quit()
	time.Sleep(200 * time.Millisecond)

	head := storeHeadPlain()
	sqlHead := storeHeadSQL()
	if head != sqlHead {
		return "", "", fmt.Errorf("harness inconsistency: CLI head = %q but SQL head = %q", head, sqlHead)
	}
	tail := string(ui.snapshot())
	if i := bytes.LastIndex([]byte(tail), []byte("\x1b[?1049h")); i >= 0 {
		tail = tail[i:]
	}
	return head, clipANSI(tail), nil
}

func clipANSI(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == '\x1b' {
			b.WriteString("<ESC>")
			continue
		}
		if r >= 32 && r != 127 {
			b.WriteRune(r)
		}
	}
	out := b.String()
	out = strings.ReplaceAll(out, "\r", "")
	lines := strings.Split(out, "\n")
	if len(lines) > 40 {
		lines = lines[len(lines)-40:]
	}
	return strings.Join(lines, "\n")
}

func main() {
	fmt.Println("=== CR-D-15 reproduction: interactive pin skipped against stale cached Head ===")
	fmt.Println("op binary:", opBin())
	fmt.Println("store head (SQL) at start:", headLabel(storeHeadSQL()))

	reproduced := 0

	// ---------------- Phase A: external `op head clear` while the UI is open ----------------
	headA, tailA, err := uiPhase{
		name:     "A (external head clear)",
		initHead: v2,
		external: func() {
			runOpChecked("head clear (external process)", "head", "clear", "-file", fileName)
		},
		keystrokes: func(ui *uiSession) {
			fmt.Println("  [phase A] user presses Enter on the v2 row (the row the UI still shows as head)")
			ui.send("\r")
			time.Sleep(800 * time.Millisecond)
		},
		correctHead: v2,
	}.run()
	if err != nil {
		fatal("phase A harness error: %v", err)
	}
	fmt.Printf("  [phase A] store head after Enter+quit: %s\n", headLabel(headA))
	switch headA {
	case "":
		fmt.Println("  [phase A] RESULT: BUG REPRODUCED - the requested pin was silently skipped; the head is still cleared")
		reproduced++
	case v2:
		fmt.Println("  [phase A] RESULT: NOT reproduced - pin was applied (head = v2)")
	default:
		fmt.Printf("  [phase A] RESULT: UNEXPECTED head %q\n", headA)
	}
	fmt.Printf("  [phase A] final UI frame (user's view):\n%s\n", tailA)

	// ---------------- Phase B: external `op head set v1` while the UI is open ----------------
	headB, tailB, err := uiPhase{
		name:     "B (external head change to v1)",
		initHead: v2,
		external: func() {
			runOpChecked("head set v1 (external process)", "head", "set", "-file", fileName, "-version", v1)
		},
		keystrokes: func(ui *uiSession) {
			fmt.Println("  [phase B] user presses Enter on the v2 row (the row the UI still shows as head)")
			ui.send("\r")
			time.Sleep(800 * time.Millisecond)
		},
		correctHead: v2,
	}.run()
	if err != nil {
		fatal("phase B harness error: %v", err)
	}
	fmt.Printf("  [phase B] store head after Enter+quit: %s\n", headLabel(headB))
	switch headB {
	case v1:
		fmt.Println("  [phase B] RESULT: BUG REPRODUCED - user pinned v2 but the store kept the other process's v1")
		reproduced++
	case v2:
		fmt.Println("  [phase B] RESULT: NOT reproduced - pin was applied (head = v2)")
	default:
		fmt.Printf("  [phase B] RESULT: UNEXPECTED head %q\n", headB)
	}
	fmt.Printf("  [phase B] final UI frame (user's view):\n%s\n", tailB)

	// ---------------- Phase C: control - Enter on a row that is NOT the cached head ----------------
	headC, _, err := uiPhase{
		name:     "C (control: pin a different row)",
		initHead: v2,
		external: nil,
		keystrokes: func(ui *uiSession) {
			fmt.Println("  [phase C] user moves down to the v1 row and presses Enter there")
			ui.send("\x1b[B") // Down arrow: cursor moves from the v2 row to the v1 row
			time.Sleep(400 * time.Millisecond)
			ui.send("\r")
			time.Sleep(800 * time.Millisecond)
		},
		correctHead: v1,
	}.run()
	if err != nil {
		fatal("phase C harness error: %v", err)
	}
	fmt.Printf("  [phase C] store head after Enter+quit: %s (expected v1: the UI pin path works)\n", headLabel(headC))
	if headC != v1 {
		fmt.Println("  [phase C] RESULT: CONTROL FAILED - the harness pin path did not work; phases A/B are inconclusive")
		os.Exit(1)
	}
	fmt.Println("  [phase C] RESULT: control OK - Enter on a non-cached-head row pinned it correctly")

	fmt.Println()
	fmt.Printf("=== SUMMARY: %d of 2 bug variants reproduced ===\n", reproduced)
	if reproduced > 0 {
		fmt.Println("VERDICT_INPUT: BUG REPRODUCED (skipped pin against stale cached head confirmed at Level 0: real CLI, real store, real keystrokes)")
		os.Exit(0)
	}
	fmt.Println("VERDICT_INPUT: NOT REPRODUCED (store honored every pin)")
	os.Exit(2)
}

func fatal(format string, args ...interface{}) {
	fmt.Printf("FATAL: "+format+"\n", args...)
	os.Exit(1)
}
