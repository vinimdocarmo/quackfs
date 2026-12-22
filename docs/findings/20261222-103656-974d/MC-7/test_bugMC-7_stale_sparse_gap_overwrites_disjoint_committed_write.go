package storage_test

// Reproduction test for Specular finding MC-7:
// "A stale sparse gap overwrites a disjoint committed write"
// (invariant DisjointExplicitWritesPreserved, MC_hunt_3_reconciliation_and_overlays).
//
// Mechanism under test (see the finding and internal/storage code):
//
//   - Manager.WriteFile (internal/storage/storage.go:62) computes the file's
//     EOF from committed chunks PLUS its own active layer (storage.go:108 ->
//     calcSizeOf, storage.go:467-486). When offset > EOF it stages zero bytes
//     for the gap as an ordinary chunk in the caller's active layer
//     (storage.go:114-121). The staged gap carries no provenance and is never
//     rebased against later commits.
//   - Manager.checkpoint (storage.go:498) hands a snapshot of the active
//     layer to publisher.Publish (storage.go:512). Publication
//     (internal/storage/publication/publication.go:188-301) reconciles only
//     the publishing manager's OWN uncertain commits, rejects pinned heads
//     and duplicate tags, then uploads the candidate bytes and inserts every
//     candidate chunk — gap zeros included — as ordinary chunks of a NEW
//     snapshot layer (publication.go:280-286). It never compares the
//     candidate's content with intervening committed history.
//   - Reads merge all layers ordered by snapshot_layer_id ASC
//     (db/queries/chunks.sql:37) and copy chunks into one buffer in that
//     order (storage.go:261-295), so a newer layer's chunk silently
//     overwrites an older layer's chunk on overlapping file ranges.
//
// Scenario (the TLC counterexample states 2->47 of
// trace-DisjointExplicitWritesPreserved.out, all sequential, no races; byte
// counts are scaled 2x vs the CE because the object store rejects exactly
// 1-byte chunk reads — s3store.go GetObject requires start < end for the
// inclusive range — which is an unrelated pre-existing quirk, not MC-7):
//
//   state 2-4 : Manager A WriteFile(main, 0101, offset=4) on the empty file:
//              A sees EOF=0, stages gap zeros [0,4) + explicit write [4,6).
//   state 5-7 : Manager B WriteFile(main, 0202, offset=0) on the same file:
//              B also sees EOF=0 (nothing committed yet), stages explicit
//              write [0,2) only — no gap needed at offset 0.
//   ...-26    : Manager B Checkpoint(main, "v1") — publishes v1 (object
//              <02 02>, chunk [0,2)). B's write is now committed+acked.
//   ...-47    : Manager A Checkpoint(main, "v2") — publishes A's ORIGINAL
//              staged layer (object <00 00 00 00 01 01>, chunks gap [0,4) +
//              write [4,6)) WITHOUT rebasing on v1: the stale gap zeros land
//              in a newer snapshot layer than v1 and overwrite B's committed
//              bytes at [0,2) in every unversioned read.
//
// Two real storage.Manager instances over the same PostgreSQL + S3 are the
// production cross-process shape: ADR-0001 ("any two managers in a
// deployment"), the FUSE daemon and the `op` CLI being separate processes.
// The real consumer of the corrupted latest view is the FUSE read path
// (internal/fsx/fsx.go dbFile.Read -> sm.ReadFile), which serves the DuckDB
// database file to the mounting client.
//
// Success criterion (the DisjointExplicitWritesPreserved violation):
//   - both checkpoints return nil (no crash, no partial publication), AND
//   - a fresh Manager's unversioned ReadFile(main, 0, 3) returns
//     00 00 01 instead of 02 00 01: B's acknowledged, committed, explicit
//     write at [0,1) was erased by A's stale gap zeros, AND
//   - pinning the head to v1 still reads 02, proving B's write was durably
//     committed and then clobbered in the latest view (permanent, unmasked).
//
// Level 0 (pure black box): only public API calls, in the counterexample's
// own order, no timing tricks, no state injection, no source modification.
// PASS means the MC-7 violation was observed (assertions describe the
// anomalous state). If disjoint explicit writes were preserved, the
// "BUG NOT REPRODUCED" Fatal fires instead.
//
// HOW TO RUN — this file must sit inside the module (internal/storage/)
// because it imports internal test helpers. The canonical copy lives at
// .specular-output/repro/test_bugMC-7_stale_sparse_gap_overwrites_disjoint_committed_write.go;
// copy it into internal/storage/ (keeping the _test.go suffix) and run from
// the repository root:
//
//	# 1. Test PostgreSQL + LocalStack S3 (one-time):
//	docker run --rm -d --name mc7-postgres -p 127.0.0.1:5437:5432 \
//	  -e POSTGRES_USER=postgres -e POSTGRES_PASSWORD=password postgres:16
//	docker run --rm -d --name mc7-localstack -p 127.0.0.1:4568:4566 \
//	  localstack/localstack:4.14.0
//	docker exec mc7-postgres psql -U postgres -c 'CREATE DATABASE quackfs_test;'
//	docker exec -i mc7-postgres psql -U postgres -d quackfs_test < db/schema.sql
//	docker exec mc7-localstack awslocal s3 mb s3://quackfs-bucket-mc7
//
//	# 2. Run the reproduction:
//	cp .specular-output/repro/test_bugMC-7_stale_sparse_gap_overwrites_disjoint_committed_write.go \
//	   internal/storage/test_bugMC7_stale_sparse_gap_test.go
//	POSTGRES_TEST_CONN='postgres://postgres:password@127.0.0.1:5437/quackfs_test?sslmode=disable' \
//	AWS_ENDPOINT_URL='http://127.0.0.1:4568' S3_BUCKET_NAME='quackfs-bucket-mc7' \
//	go test ./internal/storage/ -run 'TestMC7' -v -count=1

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

func TestMC7StaleSparseGapOverwritesDisjointCommittedWrite(t *testing.T) {
	// Manager A — one mount/process over the shared Postgres + S3.
	mgrA, cleanupA := quackfstest.SetupStorageManager(t)
	defer cleanupA()

	ctx := context.Background()
	filename := "main"

	// Manager B — an independent Manager (its own DB connection and object
	// store client) over the SAME Postgres + S3: the cross-manager shape
	// production uses (separate FUSE/op processes, ADR-0001).
	dbB := quackfstest.SetupDB(t)
	defer dbB.Close()
	storeB := quackfstest.NewTestObjectStore(t)
	mgrB := storage.NewManager(dbB, storeB, logger.New(os.Stderr))

	// Manager C — a fresh reader: a newly started mount/process that staged
	// nothing and observes only committed state (no writer-local overlay).
	dbC := quackfstest.SetupDB(t)
	defer dbC.Close()
	storeC := quackfstest.NewTestObjectStore(t)
	mgrC := storage.NewManager(dbC, storeC, logger.New(os.Stderr))

	// --- Counterexample states 2-4: A writes past EOF on the empty file. ---
	_, err := mgrA.InsertFile(ctx, filename)
	require.NoError(t, err, "failed to insert file")

	err = mgrA.WriteFile(ctx, filename, []byte{0x01, 0x01}, 4)
	require.NoError(t, err, "A's write at offset 4 must be acknowledged")
	// A's active layer now holds gap zeros [0,4) + explicit 0101 at [4,6).

	// --- Counterexample states 5-7: B writes at offset 0 of the same file. ---
	err = mgrB.WriteFile(ctx, filename, []byte{0x02, 0x02}, 0)
	require.NoError(t, err, "B's write at offset 0 must be acknowledged")
	// B also saw EOF=0 (nothing committed yet), so it staged only the
	// explicit write [0,2) — disjoint from A's explicit write [4,6).

	// --- B publishes v1 (counterexample states up to 26). ---
	err = mgrB.Checkpoint(ctx, filename, "v1")
	require.NoError(t, err, "B's checkpoint of v1 must succeed")

	// --- A publishes its STALE layer as v2 (counterexample states up to 47). ---
	err = mgrA.Checkpoint(ctx, filename, "v2")
	require.NoError(t, err, "A's checkpoint of v2 must succeed")

	// --- Fresh reader observes the latest (unversioned) view. ---
	size, err := mgrC.SizeOf(ctx, filename)
	require.NoError(t, err)
	data, err := mgrC.ReadFile(ctx, filename, 0, 6)
	require.NoError(t, err, "fresh read of the latest view must not error")

	t.Logf("after both checkpoints: SizeOf=%d, latest view = % x", size, data)

	expected := []byte{0x02, 0x02, 0x00, 0x00, 0x01, 0x01} // both disjoint explicit writes preserved
	if bytes.Equal(data, expected) {
		t.Fatalf("BUG NOT REPRODUCED: latest view preserved B's committed write (% x)", data)
	}

	// The DisjointExplicitWritesPreserved violation: A's stale gap zeros
	// [0,4) landed in a newer snapshot layer than B's committed [0,2) chunk
	// and clobbered B's acknowledged write.
	require.Equal(t, []byte{0x00, 0x00, 0x00, 0x00, 0x01, 0x01}, data,
		"MC-7: A's stale gap zeros overwrote B's committed explicit write at [0,2)")
	require.Equal(t, uint64(6), size, "latest view size should cover both writes")

	// --- Prove B's write was durably committed in v1 (time travel intact). ---
	require.NoError(t, mgrC.SetHead(ctx, filename, "v1"), "pinning head to v1")
	pinned, err := mgrC.ReadFile(ctx, filename, 0, 8)
	require.NoError(t, err)
	require.Equal(t, []byte{0x02, 0x02}, pinned,
		"v1 must still contain B's write — it was committed, then clobbered only in the latest view")
	require.NoError(t, mgrC.DeleteHead(ctx, filename), "unpinning head")

	// Back on the latest view the corruption persists — nothing masks it.
	latest, err := mgrC.ReadFile(ctx, filename, 0, 6)
	require.NoError(t, err)
	require.Equal(t, []byte{0x00, 0x00, 0x00, 0x00, 0x01, 0x01}, latest,
		"the clobbered latest view is permanent until another explicit write")

	t.Logf("BUG MC-7 REPRODUCED: B's acknowledged committed write 0202 at [0,2) is erased from the latest view (% x); only the v1 pin still exposes it", latest)

	// Byte-level attribution: A's explicit write survived, B's did not.
	at4, err := mgrC.ReadFile(ctx, filename, 4, 2)
	require.NoError(t, err)
	require.Equal(t, []byte{0x01, 0x01}, at4, "A's own explicit write must be intact")
}

// TestMC7ControlNoStaleGapPreservesDisjointWrite is the negative control: the
// same single-manager sequence with A staging its gap AFTER v1 is already
// committed. calcSizeOf then sees committed EOF=1, the gap shrinks to [1,2)
// (not [0,2)), and B's committed byte survives. This isolates the stale
// active-layer overlay as the cause — only the staging ORDER differs.
func TestMC7ControlNoStaleGapPreservesDisjointWrite(t *testing.T) {
	mgrA, cleanupA := quackfstest.SetupStorageManager(t)
	defer cleanupA()

	ctx := context.Background()
	filename := "main"

	_, err := mgrA.InsertFile(ctx, filename)
	require.NoError(t, err)

	dbB := quackfstest.SetupDB(t)
	defer dbB.Close()
	mgrB := storage.NewManager(dbB, quackfstest.NewTestObjectStore(t), logger.New(os.Stderr))

	require.NoError(t, mgrB.WriteFile(ctx, filename, []byte{0x02, 0x02}, 0))
	require.NoError(t, mgrB.Checkpoint(ctx, filename, "v1"))

	// A writes only AFTER v1 is committed: the gap is computed against the
	// real committed EOF (2), so it covers [2,4) only.
	require.NoError(t, mgrA.WriteFile(ctx, filename, []byte{0x01, 0x01}, 4))
	require.NoError(t, mgrA.Checkpoint(ctx, filename, "v2"))

	dbC := quackfstest.SetupDB(t)
	defer dbC.Close()
	mgrC := storage.NewManager(dbC, quackfstest.NewTestObjectStore(t), logger.New(os.Stderr))

	data, err := mgrC.ReadFile(ctx, filename, 0, 6)
	require.NoError(t, err)
	require.Equal(t, []byte{0x02, 0x02, 0x00, 0x00, 0x01, 0x01}, data,
		"control: without the stale staged gap, the disjoint committed write is preserved")
	fmt.Fprintf(os.Stderr, "control: latest view = % x (no anomaly)\n", data)
}
