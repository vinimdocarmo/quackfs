package storage_test

// Reproduction test for finding CR-D-9:
// "Range reads allocate and download whole large chunks"
//
// Canonical copy: .specular-output/repro/test_bugCR-D-9_range_read_whole_chunk.go
// Executed as:    internal/storage/crd9_repro_test.go (identical content)
// Run:            POSTGRES_TEST_CONN="host=localhost port=5433 user=postgres \
//                 password=password dbname=quackfs_test sslmode=disable" \
//                 AWS_ENDPOINT_URL=http://localhost:4567 AWS_REGION=us-east-1 \
//                 S3_BUCKET_NAME=quackfs-bucket-test \
//                 GOEXPERIMENT=synctest go test -v \
//                 -run TestCRD9RangeReadDownloadsWholeChunk ./internal/storage/ \
//                 (run from the worktree root; Postgres + LocalStack must be up)
//
// Escalation level 0: pure public API (Manager.ReadFile) on the real stack
// (PostgreSQL metadata + LocalStack S3 behind the repo's own quackfstest
// helpers). No failpoints, no timing tricks, no state injection. The
// object-store wrapper only OBSERVES the range GETs the read path issues and
// the bytes they return; it does not alter any behavior.
//
// Scenario (the normal sparse-write shape): a 22-byte marker is written at
// offset 64 MiB. WriteFile materializes the entire [0, 64 MiB) gap as ONE
// zero-filled chunk (internal/storage/storage.go:114-126). Checkpoint
// publishes it to S3. Then one page-sized (4 KiB) read at offset 0 is issued,
// exactly the shape the FUSE kernel sends (internal/fsx/fsx.go:448-460
// dbFile.Read -> Manager.ReadFile).
//
// The finding:
//   - storage.go:249-259: ReadFile sizes its output buffer to the END of the
//     farthest overlapping chunk before clipping to the request size.
//   - storage.go:562-564: getChunkData issues an S3 range GET covering the
//     ENTIRE chunk, never clipped to the request.
//   - s3store.go:79: io.ReadAll materializes that whole body in memory.
//
// Correct behavior for a 4 KiB read: one ~4 KiB range GET, ~4 KiB allocated.
// Buggy behavior: allocation and downloaded bytes scale with the CHUNK.

import (
	"context"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
)

const (
	crd9GapSize  = 64 << 20 // 64 MiB gap materialized as one chunk by WriteFile
	crd9ReadSize = 4096     // page-sized read, as the FUSE kernel issues
)

// crd9Get records one object-store range GET: the inclusive span as issued
// and the number of bytes the store actually returned (i.e. downloaded).
type crd9Get struct {
	start, end uint64
	bytes      int
}

// crd9MeasuringStore wraps the REAL LocalStack-backed S3 store. It only
// observes the range requests ReadFile makes and the bytes they return.
type crd9MeasuringStore struct {
	inner quackfstest.ObjectStore
	mu    sync.Mutex
	gets  []crd9Get
}

func (s *crd9MeasuringStore) PutObject(ctx context.Context, key string, data []byte) error {
	return s.inner.PutObject(ctx, key, data)
}

func (s *crd9MeasuringStore) GetObject(ctx context.Context, key string, dataRange [2]uint64) ([]byte, error) {
	data, err := s.inner.GetObject(ctx, key, dataRange)
	if err == nil {
		s.mu.Lock()
		s.gets = append(s.gets, crd9Get{start: dataRange[0], end: dataRange[1], bytes: len(data)})
		s.mu.Unlock()
	}
	return data, err
}

func (s *crd9MeasuringStore) reset() {
	s.mu.Lock()
	s.gets = nil
	s.mu.Unlock()
}

func (s *crd9MeasuringStore) snapshot() []crd9Get {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]crd9Get, len(s.gets))
	copy(out, s.gets)
	return out
}

func crd9TotalBytes(gets []crd9Get) uint64 {
	var n uint64
	for _, g := range gets {
		n += uint64(g.bytes)
	}
	return n
}

func TestCRD9RangeReadDownloadsWholeChunk(t *testing.T) {
	store := &crd9MeasuringStore{inner: quackfstest.NewTestObjectStore(t)}
	mgr, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	defer cleanup()
	ctx := context.Background()

	filename := "crd9_range_read.duckdb"
	_, err := mgr.InsertFile(ctx, filename)
	require.NoError(t, err, "insert file")

	// 22-byte marker at offset 64 MiB: WriteFile materializes the whole
	// [0, 64 MiB) gap as ONE zero-filled chunk (storage.go:114-126).
	marker := []byte("crd9-marker-after-gap")
	require.NoError(t, mgr.WriteFile(ctx, filename, marker, crd9GapSize))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "crd9-v1"))

	// Control: file size is the committed 64 MiB + 22 bytes.
	size, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, uint64(crd9GapSize)+uint64(len(marker)), size)

	// ---------- Phase A: ONE page-sized read at offset 0 (Level 0) ----------

	store.reset()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	data, err := mgr.ReadFile(ctx, filename, 0, crd9ReadSize)
	require.NoError(t, err, "small range read")
	runtime.ReadMemStats(&after)
	alloc := after.TotalAlloc - before.TotalAlloc

	// Content control: the 4096 returned bytes are the gap's zeros — the
	// read is byte-correct; the defect is the resource profile.
	require.Len(t, data, crd9ReadSize)
	for i, b := range data {
		if b != 0 {
			t.Fatalf("byte %d of gap read not zero: %d", i, b)
		}
	}

	gets := store.snapshot()
	require.Len(t, gets, 1, "expected exactly one S3 range GET for one small read")
	g := gets[0]
	span := g.end - g.start + 1

	t.Logf("CR-D-9 phase A: read request = %d bytes at offset 0", crd9ReadSize)
	t.Logf("CR-D-9 phase A: S3 range GET span = %d bytes (bytes=%d-%d), bytes returned = %d",
		span, g.start, g.end, g.bytes)
	t.Logf("CR-D-9 phase A: heap allocated during the read = %d bytes (%.1f MiB)",
		alloc, float64(alloc)/(1<<20))
	t.Logf("CR-D-9 phase A: returned slice len=%d cap=%d (%.1f MiB backing array handed to the caller)",
		len(data), cap(data), float64(cap(data))/(1<<20))

	// Download amplification: the GET spans the WHOLE 64 MiB chunk.
	assert.GreaterOrEqual(t, span, uint64(crd9GapSize),
		"range GET must cover only the requested intersection, not the whole chunk")
	assert.GreaterOrEqual(t, uint64(g.bytes), uint64(crd9GapSize),
		"a 4 KiB read must not download the whole 64 MiB chunk")
	t.Logf("CR-D-9 phase A: download amplification = %.0fx (got %d bytes for %d requested)",
		float64(g.bytes)/float64(crd9ReadSize), g.bytes, crd9ReadSize)

	// Allocation amplification: output buffer sized to the chunk end
	// (storage.go:256-259) plus the io.ReadAll materialization (s3store.go:79).
	assert.GreaterOrEqual(t, cap(data), crd9GapSize,
		"output buffer must be sized to the request, not the farthest chunk end")
	assert.GreaterOrEqual(t, alloc, uint64(2*crd9GapSize),
		"a 4 KiB read must not allocate chunk-sized buffers")

	// ---------- Control: a SMALL chunk read is efficient by contrast ----------
	// Reading the 22-byte marker chunk issues a 22-byte range GET: the GET
	// span scales with the CHUNK size, not with the request size.
	store.reset()
	tail, err := mgr.ReadFile(ctx, filename, crd9GapSize, uint64(len(marker)))
	require.NoError(t, err)
	assert.Equal(t, marker, tail, "marker content must read back correctly")
	tailGets := store.snapshot()
	require.Len(t, tailGets, 1)
	tailSpan := tailGets[0].end - tailGets[0].start + 1
	t.Logf("CR-D-9 control: read of the 22-byte chunk issued a %d-byte range GET (small chunk, small GET)",
		tailSpan)
	assert.LessOrEqual(t, tailSpan, uint64(len(marker))+16,
		"small chunk: the GET span tracks the chunk, proving span scales with chunk size")

	// ---------- Phase B: 8 concurrent page-sized readers ----------
	// ReadFile holds a READ lock (storage.go:190-191), so concurrent small
	// reads of the same large chunk each download and materialize the whole
	// chunk again: memory and bandwidth scale with readers x chunk size.
	const readers = 8
	store.reset()
	runtime.GC()
	var beforeB, afterB runtime.MemStats
	runtime.ReadMemStats(&beforeB)

	results := make([][]byte, readers)
	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			d, err := mgr.ReadFile(ctx, filename, uint64(i)*crd9ReadSize, crd9ReadSize)
			if err != nil {
				t.Errorf("concurrent read %d failed: %v", i, err)
				return
			}
			results[i] = d
		}(i)
	}
	wg.Wait()
	runtime.ReadMemStats(&afterB)

	allocB := afterB.TotalAlloc - beforeB.TotalAlloc
	getsB := store.snapshot()
	downloadedB := crd9TotalBytes(getsB)
	requested := uint64(readers) * crd9ReadSize

	t.Logf("CR-D-9 phase B: %d concurrent readers requested %d bytes total; S3 GETs issued = %d",
		readers, requested, len(getsB))
	t.Logf("CR-D-9 phase B: downloaded = %d bytes (%.1f MiB) for %d bytes requested",
		downloadedB, float64(downloadedB)/(1<<20), requested)
	t.Logf("CR-D-9 phase B: heap allocated = %d bytes (%.1f MiB) for %d bytes requested",
		allocB, float64(allocB)/(1<<20), requested)

	assert.Len(t, getsB, readers, "each reader re-downloads the chunk; nothing caches or coalesces")
	assert.GreaterOrEqual(t, downloadedB, uint64(readers)*uint64(crd9GapSize),
		"each small read downloads the whole chunk again")
	assert.GreaterOrEqual(t, allocB, uint64(readers)*uint64(2*crd9GapSize),
		"per-read allocation scales with the chunk, compounding across readers")

	// The 8 results (32 KiB of requested data) pin ~8 chunk-sized backing
	// arrays alive via their capacity.
	var pinned uint64
	for _, r := range results {
		require.Len(t, r, crd9ReadSize)
		pinned += uint64(cap(r))
	}
	t.Logf("CR-D-9 phase B: %d bytes of requested data pin %d bytes (%.1f MiB) of backing arrays via slice capacity",
		requested, pinned, float64(pinned)/(1<<20))
	assert.GreaterOrEqual(t, pinned, uint64(readers)*(crd9GapSize-crd9GapSize/16),
		"small read results pin chunk-sized allocations via cap()")
}
