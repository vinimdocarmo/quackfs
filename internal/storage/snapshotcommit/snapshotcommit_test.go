package snapshotcommit_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/db/sqlc"
	"github.com/vinimdocarmo/quackfs/db/types"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage/metadata"
	"github.com/vinimdocarmo/quackfs/internal/storage/snapshotcommit"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

// setup opens the test database and a metadata store against it, cleaning
// all tables when the test finishes.
func setup(t *testing.T) (*sql.DB, *metadata.MetadataStore) {
	t.Helper()
	db := quackfstest.SetupDB(t)
	t.Cleanup(func() {
		tables := []string{
			"heads",
			"layer_references",
			"chunks",
			"wal_generations",
			"snapshot_layers",
			"version_tags",
			"reservations",
			"database_files",
		}
		for _, table := range tables {
			_, err := db.Exec("DELETE FROM " + table)
			require.NoError(t, err)
		}
		require.NoError(t, db.Close())
	})
	return db, metadata.NewMetadataStore(db)
}

func insertFile(t *testing.T, db *sql.DB, name string) uint64 {
	t.Helper()
	databaseFileID, err := sqlc.New(db).InsertDatabaseFile(context.Background(), name)
	require.NoError(t, err)
	return databaseFileID
}

// candidateFor builds a Candidate whose chunk list is derived from the data,
// so equal data always produces an equal digest.
func candidateFor(databaseFileID uint64, tag string, data string, fromWAL bool) snapshotcommit.Candidate {
	return snapshotcommit.Candidate{
		DatabaseFileID: databaseFileID,
		Tag:            tag,
		FromWAL:        fromWAL,
		Data:           []byte(data),
		Chunks: []metadata.Chunk{{
			SnapshotLayerRange: [2]uint64{0, uint64(len(data))},
			DatabaseFileRange:  [2]uint64{0, uint64(len(data))},
		}},
	}
}

// memObjectStore is an in-memory ObjectStore recording puts by key.
type memObjectStore struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newMemObjectStore() *memObjectStore {
	return &memObjectStore{objects: make(map[string][]byte)}
}

func (s *memObjectStore) PutObject(_ context.Context, key string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = append([]byte(nil), data...)
	return nil
}

func (s *memObjectStore) GetObject(_ context.Context, key string, dataRange [2]uint64) ([]byte, error) {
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

func (s *memObjectStore) objectCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.objects)
}

func (s *memObjectStore) object(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.objects[key])
}

// fakeCommitter wraps the real adapter to inject commit failures: the Nth
// Commit either fails synthetically (nothing lands) or performs the real
// commit and then returns an error (lost reply).
type fakeCommitter struct {
	inner snapshotcommit.Committer

	// failCommitOn makes the Nth Commit (1-based) fail without committing.
	failCommitOn int
	// loseReplyOn makes the Nth Commit (1-based) commit for real, then
	// return an error.
	loseReplyOn int

	begins  int
	commits int
}

func newFakeCommitter(inner snapshotcommit.Committer) *fakeCommitter {
	return &fakeCommitter{inner: inner}
}

func (c *fakeCommitter) Begin(ctx context.Context) (snapshotcommit.Tx, error) {
	c.begins++
	real, err := c.inner.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &fakeTx{Tx: real, committer: c}, nil
}

type fakeTx struct {
	snapshotcommit.Tx
	committer *fakeCommitter
}

func (t *fakeTx) Commit() error {
	c := t.committer
	c.commits++
	if c.failCommitOn == c.commits {
		return errors.New("synthetic commit failure")
	}
	if c.loseReplyOn == c.commits {
		if err := t.Tx.Commit(); err != nil {
			return err
		}
		return errors.New("commit reply lost")
	}
	return t.Tx.Commit()
}

// queryTx begins a read-only transaction for direct metadata inspection.
func queryTx(t *testing.T, db *sql.DB) *sql.Tx {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

// TestSnapshotCommitReservesAndCommitsInSeparateTransactions verifies that
// the Reservation is committed before the transaction that uploads the object
// and commits the Version Tag, Snapshot Layer, and chunks.
func TestSnapshotCommitReservesAndCommitsInSeparateTransactions(t *testing.T) {
	db, metaStore := setup(t)
	store := newMemObjectStore()
	committer := newFakeCommitter(snapshotcommit.NewDBCommitter(db))
	writer := snapshotcommit.New(committer, metaStore, store, logger.New(os.Stderr))

	ctx := context.Background()
	databaseFileID := insertFile(t, db, "happy_path.duckdb")

	result, err := writer.Commit(ctx, candidateFor(databaseFileID, "v1", "first", false))
	require.NoError(t, err)
	commit := result.SnapshotCommit
	require.NotNil(t, commit)
	require.Equal(t, "v1", commit.Tag)
	require.NotZero(t, commit.SnapshotLayerID)
	require.Equal(t, 2, committer.begins, "the Reservation and Snapshot Commit use separate transactions")

	versionTagID, err := metaStore.WithTx(queryTx(t, db)).GetVersionTagIDByDatabaseFileAndTag(ctx, databaseFileID, "v1")
	require.NoError(t, err)
	require.Equal(t, commit.VersionTagID, versionTagID)

	snapshotLayerID, err := metaStore.WithTx(queryTx(t, db)).GetSnapshotLayerIDByDatabaseFileAndVersionTagID(ctx, databaseFileID, commit.VersionTagID)
	require.NoError(t, err)
	require.Equal(t, commit.SnapshotLayerID, snapshotLayerID)

	require.Equal(t, 1, store.objectCount())
	for key := range store.objects {
		require.True(t, len(key) > len("snapshot_layers/"), "object key should be snapshot_layers/<reservationID>")
		require.Equal(t, "snapshot_layers/", key[:len("snapshot_layers/")], "object keys live under snapshot_layers/")
		require.Equal(t, "first", store.object(key))
	}

	var chunks int
	require.NoError(t, queryTx(t, db).QueryRowContext(ctx, "SELECT count(*) FROM chunks WHERE snapshot_layer_id = $1", commit.SnapshotLayerID).Scan(&chunks))
	require.Equal(t, 1, chunks, "the candidate's chunk metadata landed")

	var reservations int
	require.NoError(t, queryTx(t, db).QueryRowContext(ctx, "SELECT count(*) FROM reservations WHERE database_file_id = $1", databaseFileID).Scan(&reservations))
	require.Equal(t, 0, reservations, "a successful Snapshot Commit consumes its Reservation")

	require.False(t, writer.HasUncertainCommit(databaseFileID))
}

// TestSnapshotCommitRetryAfterInterveningCommitReusesReservation verifies
// that an intervening Snapshot Commit leaves the first attempt's Reservation
// available for its retry.
func TestSnapshotCommitRetryAfterInterveningCommitReusesReservation(t *testing.T) {
	db, metaStore := setup(t)
	store := newMemObjectStore()
	real := snapshotcommit.NewDBCommitter(db)
	failing := newFakeCommitter(real)
	failing.failCommitOn = 2 // Reservation transaction succeeds; Snapshot Commit transaction fails.

	a := snapshotcommit.New(failing, metaStore, store, logger.New(os.Stderr))
	b := snapshotcommit.New(real, metaStore, store, logger.New(os.Stderr))

	ctx := context.Background()
	databaseFileID := insertFile(t, db, "retry_after_replacement.duckdb")

	candidateV1 := candidateFor(databaseFileID, "v1", "first", false)
	_, err := a.Commit(ctx, candidateV1)
	require.Error(t, err)
	require.True(t, a.HasUncertainCommit(databaseFileID), "an error from the database commit records an Uncertain Commit")
	require.Equal(t, 1, store.objectCount(), "the first upload happened before the commit failed")
	firstKey := onlyObjectKey(t, store)

	// Another Writer commits different data under another Version Tag.
	_, err = b.Commit(ctx, candidateFor(databaseFileID, "v2", "other", false))
	require.NoError(t, err)
	require.False(t, b.HasUncertainCommit(databaseFileID))

	// Retrying the original request creates v1, reusing the Reservation
	// (and therefore the object key) from the failed attempt.
	result, err := a.Commit(ctx, candidateV1)
	require.NoError(t, err)
	commit := result.SnapshotCommit
	require.Equal(t, "v1", commit.Tag)
	require.False(t, a.HasUncertainCommit(databaseFileID), "the retry resolved the Uncertain Commit")
	require.Equal(t, 2, store.objectCount(), "the retry must reuse its original object")

	var objectKey string
	require.NoError(t, queryTx(t, db).QueryRowContext(ctx, "SELECT object_key FROM snapshot_layers WHERE id = $1", commit.SnapshotLayerID).Scan(&objectKey))
	require.Equal(t, firstKey, objectKey, "v1 must retain the object key from its Reservation")

	var layerReferences int
	require.NoError(t, queryTx(t, db).QueryRowContext(ctx, "SELECT count(*) FROM layer_references WHERE database_file_id = $1", databaseFileID).Scan(&layerReferences))
	require.Equal(t, 2, layerReferences)
}

// TestReconcileConfirmsLostReplyCommit covers the lost-reply path: the
// Snapshot Commit lands but the database commit reply is lost, the
// Uncertain Commit is recorded as pending, and retrying the same request is a
// no-op success that reconciles it. The exported Reconcile resolves an
// Uncertain Commit on its own.
func TestReconcileConfirmsLostReplyCommit(t *testing.T) {
	db, metaStore := setup(t)
	store := newMemObjectStore()
	failing := newFakeCommitter(snapshotcommit.NewDBCommitter(db))
	writer := snapshotcommit.New(failing, metaStore, store, logger.New(os.Stderr))

	ctx := context.Background()
	databaseFileID := insertFile(t, db, "lost_reply.duckdb")

	// The first Checkpoint succeeds normally: transaction #1 records the
	// Reservation and #2 creates the Snapshot Commit.
	_, err := writer.Commit(ctx, candidateFor(databaseFileID, "v1", "first", false))
	require.NoError(t, err)

	// Transaction #4 creates the second Snapshot Commit, but loses its reply.
	failing.loseReplyOn = 4
	_, err = writer.Commit(ctx, candidateFor(databaseFileID, "v2", "second", false))
	require.Error(t, err)
	require.True(t, writer.HasUncertainCommit(databaseFileID), "the lost reply left an Uncertain Commit")

	// PostgreSQL committed before the reply was lost.
	landedVersionTagID, err := metaStore.WithTx(queryTx(t, db)).GetVersionTagIDByDatabaseFileAndTag(ctx, databaseFileID, "v2")
	require.NoError(t, err)

	// Retrying the same request returns the confirmed Snapshot Commit without
	// creating another.
	result, err := writer.Commit(ctx, candidateFor(databaseFileID, "v2", "second", false))
	require.NoError(t, err)
	commit := result.SnapshotCommit
	require.NotNil(t, commit)
	require.Equal(t, "v2", commit.Tag)
	require.Equal(t, landedVersionTagID, commit.VersionTagID)
	require.False(t, writer.HasUncertainCommit(databaseFileID))
	require.Equal(t, 2, store.objectCount(), "the no-op retry uploaded nothing")

	// Reconcile confirms a third Snapshot Commit after another lost reply.
	failing.loseReplyOn = 6
	_, err = writer.Commit(ctx, candidateFor(databaseFileID, "v3", "third", false))
	require.Error(t, err)
	require.True(t, writer.HasUncertainCommit(databaseFileID))

	confirmed, err := writer.Reconcile(ctx, databaseFileID)
	require.NoError(t, err)
	require.NotNil(t, confirmed)
	require.Equal(t, "v3", confirmed.Tag)
	require.False(t, writer.HasUncertainCommit(databaseFileID))
	require.Equal(t, 3, store.objectCount())

	var snapshotLayers int
	require.NoError(t, queryTx(t, db).QueryRowContext(ctx, "SELECT count(*) FROM layer_references WHERE database_file_id = $1", databaseFileID).Scan(&snapshotLayers))
	require.Equal(t, 3, snapshotLayers)
}

func TestWALCheckpointRetryMatchesCandidate(t *testing.T) {
	db, metaStore := setup(t)
	store := newMemObjectStore()
	committer := newFakeCommitter(snapshotcommit.NewDBCommitter(db))
	writer := snapshotcommit.New(committer, metaStore, store, logger.New(os.Stderr))
	ctx := context.Background()
	databaseFileID := insertFile(t, db, "wal_candidate_retry.duckdb")

	committer.loseReplyOn = 2
	_, err := writer.Commit(ctx, candidateFor(databaseFileID, "wal-v1", "first", true))
	require.ErrorContains(t, err, "commit reply lost")

	result, err := writer.Commit(ctx, candidateFor(databaseFileID, "wal-v1-retry", "first", true))
	require.NoError(t, err)
	require.Equal(t, "wal-v1", result.SnapshotCommit.Tag)
	require.Equal(t, 1, store.objectCount())

	committer.loseReplyOn = 4
	_, err = writer.Commit(ctx, candidateFor(databaseFileID, "wal-v2", "second", true))
	require.ErrorContains(t, err, "commit reply lost")

	result, err = writer.Commit(ctx, candidateFor(databaseFileID, "wal-v3", "third", true))
	require.NoError(t, err)
	require.Equal(t, "wal-v3", result.SnapshotCommit.Tag)
	require.False(t, result.CandidateCommitReconciled)
	require.Equal(t, 3, store.objectCount())
}

// TestCheckpointWithNewTagCreatesSnapshotCommitAfterReconciliation pins the
// deliberate divergence from the pre-extraction Manager recorded in
// ADR-0001: once an Uncertain Commit under one tag is confirmed, a
// subsequent Checkpoint with unchanged data creates a Snapshot Commit under
// the new Version Tag. The pre-extraction code silently did nothing here
// (Reconciliation dropped the Active Snapshot Layer, so the next Checkpoint
// found no Active Snapshot Layer), which was a latent bug: the caller asked
// for the new Version Tag and its Snapshot never materialized.
func TestCheckpointWithNewTagCreatesSnapshotCommitAfterReconciliation(t *testing.T) {
	db, metaStore := setup(t)
	store := newMemObjectStore()
	failing := newFakeCommitter(snapshotcommit.NewDBCommitter(db))
	writer := snapshotcommit.New(failing, metaStore, store, logger.New(os.Stderr))

	ctx := context.Background()
	databaseFileID := insertFile(t, db, "checkpoint_after_reconcile.duckdb")

	// The first Snapshot Commit lands, but the database commit reply is lost.
	failing.loseReplyOn = 2
	_, err := writer.Commit(ctx, candidateFor(databaseFileID, "v1", "same data", false))
	require.Error(t, err)

	landedVersionTagID, err := metaStore.GetVersionTagIDByDatabaseFileAndTag(ctx, databaseFileID, "v1")
	require.NoError(t, err)

	// A Checkpoint with the same data and a new Version Tag creates a distinct
	// Snapshot Commit.
	result, err := writer.Commit(ctx, candidateFor(databaseFileID, "v2", "same data", false))
	require.NoError(t, err)
	require.True(t, result.CandidateCommitReconciled)
	commit := result.SnapshotCommit
	require.NotNil(t, commit, "the new Version Tag must have its own Snapshot Commit")
	require.Equal(t, "v2", commit.Tag)
	require.NotEqual(t, landedVersionTagID, commit.VersionTagID)

	var snapshotLayers int
	require.NoError(t, queryTx(t, db).QueryRowContext(ctx, "SELECT count(*) FROM layer_references WHERE database_file_id = $1", databaseFileID).Scan(&snapshotLayers))
	require.Equal(t, 2, snapshotLayers, "Version Tag B got its own Snapshot of the unchanged data")
}

func TestCommitReportsCandidateConfirmationAfterReservationRetryFails(t *testing.T) {
	db, metaStore := setup(t)
	committer := newFakeCommitter(snapshotcommit.NewDBCommitter(db))
	store := newMemObjectStore()
	writer := snapshotcommit.New(committer, metaStore, store, logger.New(os.Stderr))
	ctx := context.Background()
	databaseFileID := insertFile(t, db, "reconcile_then_fail.duckdb")

	empty, err := writer.Commit(ctx, snapshotcommit.Candidate{DatabaseFileID: databaseFileID, Tag: "empty"})
	require.NoError(t, err)
	require.Nil(t, empty.SnapshotCommit)

	committer.loseReplyOn = 2
	_, err = writer.Commit(ctx, candidateFor(databaseFileID, "v1", "same data", false))
	require.ErrorContains(t, err, "commit reply lost")

	// Commit #3 reserves a fresh upload for v2; commit #4 fails after upload.
	committer.failCommitOn = 4
	result, err := writer.Commit(ctx, candidateFor(databaseFileID, "v2", "same data", false))
	require.ErrorContains(t, err, "synthetic commit failure")
	require.Nil(t, result.SnapshotCommit)
	require.True(t, result.CandidateCommitReconciled)

	wal, err := writer.Commit(ctx, snapshotcommit.Candidate{DatabaseFileID: databaseFileID, Tag: "wal", FromWAL: true})
	require.NoError(t, err)
	require.Nil(t, wal.SnapshotCommit)

	// With the reconciled Active Snapshot Layer gone, the retry tags the committed data.
	// Lose that commit reply too, then verify the same tag is recovered.
	committer.loseReplyOn = 5
	retry := snapshotcommit.Candidate{DatabaseFileID: databaseFileID, Tag: "v2"}
	_, err = writer.Commit(ctx, retry)
	require.ErrorContains(t, err, "commit reply lost")
	versionTagID, err := metaStore.GetVersionTagIDByDatabaseFileAndTag(ctx, databaseFileID, "v2")
	require.NoError(t, err)

	recovered, err := writer.Commit(ctx, retry)
	require.NoError(t, err)
	require.NotNil(t, recovered.SnapshotCommit)
	require.Equal(t, versionTagID, recovered.SnapshotCommit.VersionTagID)
	require.Equal(t, 2, store.objectCount(), "tagging committed data must not upload another object")

	empty, err = writer.Commit(ctx, snapshotcommit.Candidate{DatabaseFileID: databaseFileID, Tag: "after"})
	require.NoError(t, err)
	require.Nil(t, empty.SnapshotCommit)
}

func TestCommitRejectsHeadPinnedFile(t *testing.T) {
	db, metaStore := setup(t)
	writer := snapshotcommit.New(snapshotcommit.NewDBCommitter(db), metaStore, newMemObjectStore(), logger.New(os.Stderr))

	ctx := context.Background()
	databaseFileID := insertFile(t, db, "head_pinned.duckdb")

	result, err := writer.Commit(ctx, candidateFor(databaseFileID, "v1", "first", false))
	require.NoError(t, err)
	require.NoError(t, metaStore.SetHead(ctx, databaseFileID, result.SnapshotCommit.VersionTagID))

	candidate := candidateFor(databaseFileID, "v2", "more", false)
	candidate.Filename = "head_pinned.duckdb"
	_, err = writer.Commit(ctx, candidate)
	var readOnlyErr *types.ReadOnlyError
	require.ErrorAs(t, err, &readOnlyErr, "checkpointing a Database File with a Head returns the typed read-only error")
	require.Equal(t, "head_pinned.duckdb", readOnlyErr.Filename)
	require.Equal(t, "v1", readOnlyErr.Head)
	require.ErrorContains(t, err, "use DeleteHead first")
}

func TestCommitRejectsDuplicateVersionTag(t *testing.T) {
	db, metaStore := setup(t)
	writer := snapshotcommit.New(snapshotcommit.NewDBCommitter(db), metaStore, newMemObjectStore(), logger.New(os.Stderr))

	ctx := context.Background()
	databaseFileID := insertFile(t, db, "duplicate_tag.duckdb")

	_, err := writer.Commit(ctx, candidateFor(databaseFileID, "v1", "first", false))
	require.NoError(t, err)

	duplicate := candidateFor(databaseFileID, "v1", "first again", false)
	duplicate.Filename = "duplicate_tag.duckdb"
	_, err = writer.Commit(ctx, duplicate)
	require.ErrorContains(t, err, "already exists")
	require.ErrorContains(t, err, "duplicate_tag.duckdb", "the duplicate-tag error names the file")
}

// TestCandidateDigestIdentifiesReservationReuse covers digest identity: the
// same candidate reuses an existing reservation (and its object key), while a
// different candidate gets a new reservation. WAL candidates share one
// reservation key namespace, so the digest is what distinguishes them.
func TestCandidateDigestIdentifiesReservationReuse(t *testing.T) {
	db, metaStore := setup(t)
	store := newMemObjectStore()
	real := snapshotcommit.NewDBCommitter(db)
	failing := newFakeCommitter(real)
	failing.failCommitOn = 2 // Leave the Reservation behind without a Snapshot Commit.

	a := snapshotcommit.New(failing, metaStore, store, logger.New(os.Stderr))
	restarted := snapshotcommit.New(real, metaStore, store, logger.New(os.Stderr))

	ctx := context.Background()
	databaseFileID := insertFile(t, db, "digest_identity.duckdb")

	walCandidate := func(data string) snapshotcommit.Candidate {
		return candidateFor(databaseFileID, uuid.NewString(), data, true)
	}

	// A failed WAL Checkpoint leaves its Reservation and object behind.
	_, err := a.Commit(ctx, walCandidate("first"))
	require.Error(t, err)
	require.Equal(t, 1, store.objectCount())
	firstKey := onlyObjectKey(t, store)

	// After restart, committing the same Candidate under a fresh WAL tag
	// reuses the Reservation and object key.
	_, err = restarted.Commit(ctx, walCandidate("first"))
	require.NoError(t, err)
	require.Equal(t, 1, store.objectCount(), "the same candidate reused the original reservation")
	require.Equal(t, firstKey, onlyObjectKey(t, store))

	// A different candidate gets a new reservation and a new object.
	_, err = restarted.Commit(ctx, walCandidate("second"))
	require.NoError(t, err)
	require.Equal(t, 2, store.objectCount(), "a different candidate allocated a new reservation")
}

func onlyObjectKey(t *testing.T, store *memObjectStore) string {
	t.Helper()
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.objects, 1)
	for key := range store.objects {
		return key
	}
	return ""
}
