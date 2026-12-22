package fsx

// Reproduction test for finding CR-D-11 (ledger row D-11):
// data race on dbFile.modified — fsx.go:428 (read in dbFile.Attr) vs
// fsx.go:475 (store in dbFile.Write).
//
// Escalation levels:
//
//	Level 0 — real kernel FUSE mount (the repo's own setupFuseMount harness
//	          pattern): fstat(2) hammer racing write(2) through the mounted fs.
//	          Skips with the mount error on hosts without a FUSE kernel
//	          extension (this macOS 15 host has no macFUSE: /dev/fuse and
//	          /dev/osxfuse* absent, no fuse kext loaded).
//	Level 1 — in-process, real code path, timing assistance only: real
//	          storage.Manager (PostgreSQL + LocalStack S3), the production FS
//	          wiring (NewFS -> Root -> Lookup: the same object graph
//	          fs.Serve(conn, NewFS(sm, wm, log)) drives), and dbFile.Attr /
//	          dbFile.Write invoked concurrently, one goroutine per request —
//	          exactly how bazil.org/fuse's Server.Serve dispatches requests
//	          (fs/serve.go:519-523: "s.wg.Add(1); go func() { ... s.serve(req)
//	          }()"). No source modification, no injected state: the node and
//	          every value it holds are produced by the production LOOKUP path.
//
// Run (from the quackfs worktree, with this file copied into internal/fsx/).
// NOTE: bazil.org/fuse v0.0.0-20230120002735 has no darwin build files, so the
// fsx package only compiles on Linux/FreeBSD — run inside a Linux container:
//
//	docker run --rm --privileged --network crd11net \
//	  -v <worktree>:/src -w /src \
//	  -e POSTGRES_TEST_CONN='postgres://postgres:password@quackfs-crd11-pg:5432/quackfs_crd11?sslmode=disable' \
//	  -e AWS_ENDPOINT_URL='http://quackfs-crd11-ls:4566' -e AWS_REGION='us-east-1' \
//	  -e S3_BUCKET_NAME='quackfs-bucket-test' \
//	  golang:1.24-bookworm bash -c \
//	  "cp <repro>/test_bugCR-D-11_mtime_race.go /src/internal/fsx/zz_crd11_repro_test.go; \
//	   apt-get update -qq >/dev/null; apt-get install -y -qq fuse3 >/dev/null; \
//	   mknod /dev/fuse c 10 229 2>/dev/null; \
//	   timeout 8m go test -race -run 'TestCRD11' -v -count 1 -timeout 7m ./internal/fsx/"
//
// (quackfs-crd11-pg = postgres:16 with db/schema.sql applied to database
// quackfs_crd11; quackfs-crd11-ls = localstack/localstack:4.14.0 with bucket
// quackfs-bucket-test; both attached to docker network crd11net.)
//
// Expected (bug present): the race detector reports a DATA RACE with the
// read at internal/fsx/fsx.go:428 and the write at internal/fsx/fsx.go:475
// (or write-vs-write at fsx.go:475), and the test binary exits non-zero.
//
// Reproducibility note: every FRESH test process reports both races on its
// first execution (verified across 5 independent processes). Do NOT use
// -count > 1 to judge stability: ThreadSanitizer deduplicates reports by
// stack pair within one process, so repeat executions in the same process
// stay silent (go's testing.checkRaces only compares race.Errors(), which
// does not grow for a deduplicated report) — the race still occurs.
// The Level-0 kernel-mount test needs --privileged + fuse3 + /dev/fuse
// (mknod c 10 229); without them it skips with the mount error.

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"bazil.org/fuse"
	"bazil.org/fuse/fs"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage/wal"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

// crd11Rounds: rounds of concurrent requests. The Go race detector reports
// unsynchronized cross-goroutine accesses via vector-clock analysis on the
// first overlapping round; the repeats are margin against scheduling.
const crd11Rounds = 200

// crd11NodeViaLookup builds the production object graph the FUSE server
// drives (fsx_test.go's setupFuseMount does fs.Serve(conn, NewFS(sm, wm, log)))
// and obtains the node through the production LOOKUP path (Dir.Lookup is
// what bazil/fuse calls for FUSE_LOOKUP).
func crd11NodeViaLookup(t *testing.T) (fs.Node, fs.HandleWriter) {
	t.Helper()

	sm, smCleanup := quackfstest.SetupStorageManager(t)
	t.Cleanup(smCleanup)

	ctx := context.Background()
	name := "crd11_mtime_race.duckdb"
	if _, err := sm.InsertFile(ctx, name); err != nil {
		t.Fatalf("insert file: %v", err)
	}
	// Seed content so every later concurrent write is a plain successful
	// write (the finding's precondition: "a successful write").
	if err := sm.WriteFile(ctx, name, []byte("crd11-initial"), 0); err != nil {
		t.Fatalf("seed write: %v", err)
	}

	log := logger.New(os.Stderr)
	wm := wal.NewWALManager(t.TempDir(), sm, log)
	fsys := NewFS(sm, wm, log)

	dir, err := fsys.Root()
	if err != nil {
		t.Fatalf("root: %v", err)
	}

	node, err := dir.(fs.NodeStringLookuper).Lookup(ctx, name)
	if err != nil {
		t.Fatalf("lookup (production path for FUSE_LOOKUP): %v", err)
	}

	// dbFile.Open returns the node itself as the handle (fsx.go:438-446),
	// so the FUSE server invokes Write on this same object Attr reads.
	handle, ok := node.(fs.HandleWriter)
	if !ok {
		t.Fatalf("node %T is not a HandleWriter", node)
	}
	return node, handle
}

// crd11Round runs fn and gn concurrently — one goroutine per request,
// mirroring bazil/fuse's dispatch — and waits for both.
func crd11Round(fn, gn func()) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); fn() }()
	go func() { defer wg.Done(); gn() }()
	wg.Wait()
}

// TestCRD11_Level0_KernelMount_AttrVsWrite is the pure black-box attempt:
// a real FUSE mount with fstat(2) racing write(2) through the kernel. On
// hosts without a FUSE kernel extension the mount itself fails; that is an
// environment limit, not evidence about the bug (see Level 1 tests).
func TestCRD11_Level0_KernelMount_AttrVsWrite(t *testing.T) {
	mountDir, err := os.MkdirTemp("", "crd11mnt")
	if err != nil {
		t.Fatalf("tempdir: %v", err)
	}
	defer os.RemoveAll(mountDir)

	conn, err := fuse.Mount(mountDir, fuse.FSName("crd11fs"), fuse.Subtype("crd11fs"))
	if err != nil {
		t.Skipf("Level 0 blocked on this host (no FUSE kernel extension: %v); see Level 1 tests", err)
	}
	t.Cleanup(func() {
		fuse.Unmount(mountDir)
		conn.Close()
	})

	sm, smCleanup := quackfstest.SetupStorageManager(t)
	t.Cleanup(smCleanup)

	ctx := context.Background()
	name := "crd11_level0.duckdb"
	if _, err := sm.InsertFile(ctx, name); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := sm.WriteFile(ctx, name, []byte("seed"), 0); err != nil {
		t.Fatalf("seed: %v", err)
	}

	log := logger.New(os.Stderr)
	wm := wal.NewWALManager(t.TempDir(), sm, log)
	errChan := make(chan error, 1)
	go func() { errChan <- fs.Serve(conn, NewFS(sm, wm, log)) }()
	t.Cleanup(func() {
		select {
		case err := <-errChan:
			if err != nil {
				t.Logf("FUSE server error: %v", err)
			}
		default:
		}
	})

	path := filepath.Join(mountDir, name)
	// Mount readiness via raw syscall (mirrors waitForMount in fsx_test.go).
	deadline := time.Now().Add(10 * time.Second)
	var fd int
	for {
		fd, err = syscall.Open(path, syscall.O_RDWR, 0644)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("mount did not answer a probe: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer syscall.Close(fd)

	payload := []byte("crd11-level0-write")
	done := make(chan struct{})
	go func() { // FUSE_GETATTR hammer: stat while writes are in flight
		defer close(done)
		var st syscall.Stat_t
		for i := 0; i < crd11Rounds; i++ {
			_ = syscall.Fstat(fd, &st)
		}
	}()
	for i := 0; i < crd11Rounds; i++ { // FUSE_WRITE hammer
		if _, err := syscall.Write(fd, payload); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	<-done
}

// TestCRD11_Level1_InProcess_AttrVsWrite drives the real handlers
// (dbFile.Attr / dbFile.Write) concurrently, one goroutine per request —
// the exact dispatch bazil.org/fuse performs (fs/serve.go:519-523).
// This is the finding's primary scenario: an attribute request racing a
// successful write on the same node.
func TestCRD11_Level1_InProcess_AttrVsWrite(t *testing.T) {
	node, handle := crd11NodeViaLookup(t)
	ctx := context.Background()
	payload := []byte("crd11-write-payload")

	for i := 0; i < crd11Rounds; i++ {
		crd11Round(
			func() { // what a FUSE_GETATTR request does
				a := &fuse.Attr{}
				if err := node.Attr(ctx, a); err != nil {
					t.Errorf("attr: %v", err)
					return
				}
				_ = a.Mtime // the value the GETATTR reply reports to the kernel
			},
			func() { // what a FUSE_WRITE request does
				resp := &fuse.WriteResponse{}
				if err := handle.Write(ctx, &fuse.WriteRequest{Data: payload, Offset: 0}, resp); err != nil {
					t.Errorf("write: %v", err)
				}
			},
		)
	}
}

// TestCRD11_Level1_InProcess_WriteVsWrite covers the finding's "or two
// writes" variant: two concurrent successful FUSE_WRITEs both store
// f.modified (fsx.go:475) with no synchronization — write-vs-write race.
func TestCRD11_Level1_InProcess_WriteVsWrite(t *testing.T) {
	_, handle := crd11NodeViaLookup(t)
	ctx := context.Background()

	writeOnce := func(tag byte) {
		resp := &fuse.WriteResponse{}
		req := &fuse.WriteRequest{
			Data:   []byte{tag, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
			Offset: 0,
		}
		if err := handle.Write(ctx, req, resp); err != nil {
			t.Errorf("write %d: %v", tag, err)
		}
	}

	for i := 0; i < crd11Rounds; i++ {
		crd11Round(func() { writeOnce(0xAA) }, func() { writeOnce(0xBB) })
	}
}
