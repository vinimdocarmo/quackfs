package main

// Reproduction test for finding CR-D-14 (ledger row D-14): the `op log` command
// reads the version history (cmd/op/main.go:438, READ #1) and the head
// (cmd/op/main.go:449, READ #2) in two independent, uncoordinated database
// transactions. A concurrent writer that publishes AND pins a new version inside
// that gap makes the command combine a version history with a Head that is
// absent from that list.
//
// This file must live in cmd/op (package main) of the quackfs module to compile.
// Copy it there with a _test.go suffix (e.g. cmd/op/repro_crd14_test.go) and run
// inside the repo Dev Container, from the repository root (the runner script
// next to this file does the setup):
//
//	CRD14_PG_CONN='host=localhost port=5432 user=postgres password=password dbname=quackfs_crd14 sslmode=disable' \
//	CRD14_S3_ENDPOINT='http://localhost:4566' CRD14_S3_BUCKET='quackfs-crd14-bucket' \
//	go test ./cmd/op -run 'TestCRD14' -v -count 1 -timeout 10m
//
// (database quackfs_crd14 = db/schema.sql applied in the Dev Container's
// PostgreSQL; bucket quackfs-crd14-bucket created in its LocalStack)
//
// Both levels drive only real, public interfaces against real PostgreSQL +
// LocalStack S3. No mocks, no fabricated state, no modification of system source.
//
//	Level 0 (TestCRD14Level0BlackBox) — the compiled `op` binary (the exact
//	  production entry point, built with `go build ./cmd/op`) runs `op log -plain`
//	  in a loop while an independent second storage.Manager — standing in for
//	  another process: its own mutex, its own DB connections — cycles
//	  DeleteHead → WriteFile → Checkpoint → SetHead as fast as it can. Pure
//	  timing lottery; see the test's closing analysis for why the whole
//	  publish+pin span can never fit the reader's inter-query gap here.
//
//	Level 1 (TestCRD14Level1TimingAssistance) — the same real call sequence
//	  through run() (the exact function main() calls), but the concurrent
//	  writer is fired between READ #1 and READ #2 using the CLI's own
//	  storageOpener seam (cmd/op/main.go:48) — the parameter production fills
//	  with openStorageManager and tests inject through. Timing assistance
//	  only: every storage call goes through the real Manager against the real
//	  database; the fired schedule (READ#1 → publish+pin → READ#2) is one the
//	  real two-process system admits.

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	charmlog "github.com/charmbracelet/log"
	_ "github.com/lib/pq"

	"github.com/vinimdocarmo/quackfs/db/sqlc"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	objectstore "github.com/vinimdocarmo/quackfs/internal/storage/object"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

func crd14env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func crd14Suffix() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func crd14OpenDB(t *testing.T) *sql.DB {
	t.Helper()
	conn := crd14env("CRD14_PG_CONN",
		"host=localhost port=5432 user=postgres password=password dbname=quackfs_crd14 sslmode=disable")
	db, err := sql.Open("postgres", conn)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("ping postgres (is the Dev Container's PostgreSQL up?): %v", err)
	}
	return db
}

// crd14WriterManager returns a second, independent storage.Manager with the full
// real stack (PostgreSQL metadata + LocalStack S3), as used by the FUSE daemon
// and by `op` when it opens storage. Independence from the reader manager is
// the cross-process property: separate mutex, separate connections.
func crd14WriterManager(t *testing.T) *storage.Manager {
	t.Helper()
	store, err := objectstore.NewLocalStack(
		crd14env("CRD14_S3_ENDPOINT", "http://localhost:4566"), "us-east-1",
		crd14env("CRD14_S3_BUCKET", "quackfs-crd14-bucket"))
	if err != nil {
		t.Fatalf("configure object store: %v", err)
	}
	return storage.NewManager(crd14OpenDB(t), store, logger.New(os.Stderr))
}

// crd14Setup publishes version v1 of file through the real public writer API
// (InsertFile → WriteFile → Checkpoint) and leaves the head absent, which is
// the state publication requires (publication.go refuses to publish a file
// whose head is set).
func crd14Setup(t *testing.T, mgr *storage.Manager, file, v1 string) {
	t.Helper()
	ctx := context.Background()
	if _, err := mgr.InsertFile(ctx, file); err != nil {
		t.Fatalf("insert file: %v", err)
	}
	if err := mgr.WriteFile(ctx, file, []byte("initial data for v1 "+v1), 0); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := mgr.Checkpoint(ctx, file, v1); err != nil {
		t.Fatalf("checkpoint v1: %v", err)
	}
	head, err := mgr.GetHead(ctx, file)
	if err != nil {
		t.Fatalf("get head after setup: %v", err)
	}
	if head != "" {
		t.Fatalf("expected no head after setup, got %q", head)
	}
}

// crd14InterleavingStore wraps the real reader Manager (metadata-only, exactly
// what wiring.OpenMetadata gives `op log`) and fires the concurrent writer in
// the gap between READ #1 (GetFileVersions) and READ #2 (GetHead). Every call
// delegates to the real Manager; nothing is faked. This is Level 1 timing
// assistance through the CLI's own storageOpener seam.
type crd14InterleavingStore struct {
	inner   *storage.Manager
	fire    func()
	fired   bool
	writerFiredErr error
	read1   []sqlc.Version
	read2   string
}

func (s *crd14InterleavingStore) GetFileVersions(ctx context.Context, filename string) ([]sqlc.Version, error) {
	v, err := s.inner.GetFileVersions(ctx, filename)
	s.read1 = v
	if s.fire != nil && !s.fired {
		s.fired = true
		s.fire() // concurrent writer completes its publish+pin inside the gap
	}
	return v, err
}

func (s *crd14InterleavingStore) GetHead(ctx context.Context, filename string) (string, error) {
	h, err := s.inner.GetHead(ctx, filename)
	s.read2 = h
	return h, err
}

func (s *crd14InterleavingStore) SetHead(ctx context.Context, filename, version string) error {
	return s.inner.SetHead(ctx, filename, version)
}

func (s *crd14InterleavingStore) DeleteHead(ctx context.Context, filename string) error {
	return s.inner.DeleteHead(ctx, filename)
}

func (s *crd14InterleavingStore) Clone(ctx context.Context, source, target, version string) error {
	return s.inner.Clone(ctx, source, target, version)
}

func TestCRD14Level1TimingAssistance(t *testing.T) {
	ctx := context.Background()
	suffix := crd14Suffix()
	file := "crd14-l1-" + suffix + ".duckdb"
	v1 := "v1-" + suffix
	v2 := "v2-" + suffix

	// Concurrent writer: a second real Manager with its own mutex and its own
	// DB connections — the cross-process counterpart of the reader.
	writerMgr := crd14WriterManager(t)
	defer writerMgr.Close()
	crd14Setup(t, writerMgr, file, v1)

	// Reader: metadata-only Manager, exactly what wiring.OpenMetadata builds
	// for `op log` (object store unavailable; `op log` never touches data).
	readerMgr := storage.NewManager(crd14OpenDB(t), objectstore.NewUnavailable(), logger.New(os.Stderr))

	store := &crd14InterleavingStore{inner: readerMgr}
	store.fire = func() {
		// The concurrent writer's real production sequence: write new data,
		// publish a new version (Checkpoint), then pin it (SetHead) — the same
		// operations the FUSE daemon and `op head set` perform.
		if err := writerMgr.WriteFile(ctx, file, []byte("second round of data for v2 "+v2), 0); err != nil {
			store.writerFiredErr = fmt.Errorf("writer WriteFile: %w", err)
			return
		}
		if err := writerMgr.Checkpoint(ctx, file, v2); err != nil {
			store.writerFiredErr = fmt.Errorf("writer Checkpoint: %w", err)
			return
		}
		if err := writerMgr.SetHead(ctx, file, v2); err != nil {
			store.writerFiredErr = fmt.Errorf("writer SetHead: %w", err)
		}
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"log", "-file", file, "-plain"}, &stdout, &stderr, false, 0,
		logger.New(os.Stderr),
		func(*charmlog.Logger) (versionStore, func(), error) {
			return store, func() {}, nil
		})
	out := stdout.String()
	t.Logf("op log exit code: %d", code)
	t.Logf("op log stdout:\n%s", out)
	if stderr.Len() > 0 {
		t.Logf("op log stderr:\n%s", stderr.String())
	}
	if store.writerFiredErr != nil {
		t.Fatalf("concurrent writer failed: %v", store.writerFiredErr)
	}
	if code != 0 {
		t.Fatalf("op log exited %d", code)
	}

	// ---- The finding's state: history combined with a Head absent from it ----
	headInList := false
	for _, v := range store.read1 {
		if v.Tag == store.read2 {
			headInList = true
		}
	}
	t.Logf("READ #1 (GetFileVersions) returned %d versions; READ #2 (GetHead) returned %q",
		len(store.read1), store.read2)
	if store.read2 == "" {
		t.Fatal("READ #2 returned no head — the writer did not pin; setup broken")
	}
	if headInList {
		t.Fatalf("control failed: head %q IS in the history list — no skew happened", store.read2)
	}

	// ---- What the real consumer (stdout of `op log -plain`) observes ----
	if strings.Contains(out, store.read2) {
		t.Fatalf("output unexpectedly lists the head version %q", store.read2)
	}
	if strings.Contains(out, "<---") {
		t.Fatal("output unexpectedly marks a row as head")
	}
	if !strings.Contains(out, v1) {
		t.Fatal("output does not list v1 — wrong test setup or wrong output")
	}

	// ---- Controls: the durable state itself is consistent; only this one
	// invocation's combined read was fractured. A fresh invocation renders the
	// head correctly, proving the system state is fine and the anomaly is the
	// read-skew of the first invocation, not corruption.
	versionsNow, err := readerMgr.GetFileVersions(ctx, file)
	if err != nil {
		t.Fatalf("control GetFileVersions: %v", err)
	}
	headNow, err := readerMgr.GetHead(ctx, file)
	if err != nil {
		t.Fatalf("control GetHead: %v", err)
	}
	t.Logf("control: DB now has %d versions, head=%q", len(versionsNow), headNow)
	if headNow != v2 {
		t.Fatalf("control: expected head %q, got %q", v2, headNow)
	}
	foundV2 := false
	for _, v := range versionsNow {
		if v.Tag == v2 {
			foundV2 = true
		}
	}
	if !foundV2 {
		t.Fatal("control: v2 not in current version list")
	}

	var stdout2 bytes.Buffer
	code2 := run([]string{"log", "-file", file, "-plain"}, &stdout2, &stderr, false, 0,
		logger.New(os.Stderr),
		func(*charmlog.Logger) (versionStore, func(), error) {
			return readerMgr, func() {}, nil
		})
	t.Logf("second op log exit code: %d\nsecond op log stdout:\n%s", code2, stdout2.String())
	if !strings.Contains(stdout2.String(), "<---") {
		t.Fatal("control: a fresh op log invocation does not mark the head either")
	}
	headLine := ""
	for _, line := range strings.Split(stdout2.String(), "\n") {
		if strings.Contains(line, "<---") {
			headLine = line
		}
	}
	if !strings.Contains(headLine, v2) {
		t.Fatalf("control: fresh invocation marks %q as head, want %q: %q", headLine, v2, headLine)
	}

	t.Logf("REPRODUCED: op log combined a history of %d versions with head %q absent from it; "+
		"its output listed only %s with NO head marker, while the file was pinned to %s "+
		"(read-only, blocking new checkpoints). A fresh invocation shows the head correctly.",
		len(store.read1), store.read2, v1, v2)
}

func TestCRD14Level0BlackBox(t *testing.T) {
	ctx := context.Background()
	suffix := crd14Suffix()
	file := "crd14-l0-" + suffix + ".duckdb"
	v1 := "v1-" + suffix

	writerMgr := crd14WriterManager(t)
	defer writerMgr.Close()
	crd14Setup(t, writerMgr, file, v1)

	// Build the exact production binary and run it as a real subprocess.
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "op-crd14")
	build := exec.Command("go", "build", "-o", bin, "./cmd/op")
	build.Dir = crd14RepoRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build op: %v\n%s", err, out)
	}

	pgEnv := []string{
		"POSTGRES_HOST=localhost",
		"POSTGRES_PORT=5432",
		"POSTGRES_USER=postgres",
		"POSTGRES_PASSWORD=password",
		"POSTGRES_DB=quackfs_crd14",
		"LOG_LEVEL=error",
	}

	// Concurrent writer, cycling as fast as the real APIs allow.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	cycles := 0
	var cycleErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			tag := fmt.Sprintf("l0-%s-v%03d", suffix, i)
			_ = writerMgr.DeleteHead(ctx, file)
			if err := writerMgr.WriteFile(ctx, file, []byte(fmt.Sprintf("cycle %03d", i)), 0); err != nil {
				cycleErr = err
				return
			}
			if err := writerMgr.Checkpoint(ctx, file, tag); err != nil {
				cycleErr = err
				return
			}
			if err := writerMgr.SetHead(ctx, file, tag); err != nil {
				cycleErr = err
				return
			}
			cycles++
		}
	}()

	const runs = 40
	noMarker, failed := 0, 0
	for i := 0; i < runs; i++ {
		cmd := exec.Command(bin, "log", "-file", file, "-plain")
		cmd.Env = append(os.Environ(), pgEnv...)
		var out, errBuf bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			failed++
			t.Logf("run %02d: op log exited with error: %v: %s", i, err, errBuf.String())
			continue
		}
		if !strings.Contains(out.String(), "<---") {
			noMarker++
			t.Logf("run %02d: no head marker (ambiguous: could be a legitimate snapshot of the head-absent instant during publication):\n%s", i, out.String())
		}
	}
	close(stop)
	wg.Wait()
	if cycleErr != nil {
		t.Fatalf("writer cycle failed: %v", cycleErr)
	}
	head, err := writerMgr.GetHead(ctx, file)
	if err != nil {
		t.Fatalf("final GetHead: %v", err)
	}
	t.Logf("Level 0: %d op log subprocess runs against %d publish+pin cycles (final head %q); "+
		"%d runs failed, %d runs printed no head marker (each ambiguous between the legit "+
		"head-absent instant and the skew). No run could be certified as the skew from pure "+
		"black-box observation: op log does not print the head tag it resolved when no listed "+
		"row matches it.", runs, cycles, head, failed, noMarker)
}

func crd14RepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}
