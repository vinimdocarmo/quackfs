package publication_test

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
	"github.com/vinimdocarmo/quackfs/internal/storage/publication"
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
			"file_snapshot_layers",
			"chunks",
			"snapshot_layers",
			"versions",
			"checkpoint_upload_reservations",
			"files",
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
	fileID, err := sqlc.New(db).InsertFile(context.Background(), name)
	require.NoError(t, err)
	return fileID
}

// candidateFor builds a Candidate whose chunk list is derived from the data,
// so equal data always produces an equal digest.
func candidateFor(fileID uint64, tag string, data string, fromWAL bool) publication.Candidate {
	return publication.Candidate{
		FileID:  fileID,
		Tag:     tag,
		FromWAL: fromWAL,
		Data:    []byte(data),
		Chunks: []metadata.Chunk{{
			LayerRange: [2]uint64{0, uint64(len(data))},
			FileRange:  [2]uint64{0, uint64(len(data))},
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
	inner publication.Committer

	// failCommitOn makes the Nth Commit (1-based) fail without committing.
	failCommitOn int
	// loseReplyOn makes the Nth Commit (1-based) commit for real, then
	// return an error.
	loseReplyOn int

	begins  int
	commits int
}

func newFakeCommitter(inner publication.Committer) *fakeCommitter {
	return &fakeCommitter{inner: inner}
}

func (c *fakeCommitter) Begin(ctx context.Context) (publication.Tx, error) {
	c.begins++
	real, err := c.inner.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &fakeTx{Tx: real, committer: c}, nil
}

type fakeTx struct {
	publication.Tx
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

// TestPublishReservesThenPublishesAcrossTwoTransactions covers the happy
// path: the reservation commits in one transaction, and the upload plus the
// version/layer/chunk metadata commit in a second one.
func TestPublishReservesThenPublishesAcrossTwoTransactions(t *testing.T) {
	db, metaStore := setup(t)
	store := newMemObjectStore()
	committer := newFakeCommitter(publication.NewDBCommitter(db))
	pub := publication.New(committer, metaStore, store, logger.New(os.Stderr))

	ctx := context.Background()
	fileID := insertFile(t, db, "happy_path.duckdb")

	result, err := pub.Publish(ctx, candidateFor(fileID, "v1", "first", false))
	require.NoError(t, err)
	published := result.Publication
	require.NotNil(t, published)
	require.Equal(t, "v1", published.Tag)
	require.NotZero(t, published.LayerID)
	require.Equal(t, 2, committer.begins, "the protocol runs in a reservation transaction followed by a publication transaction")

	versionID, err := metaStore.WithTx(queryTx(t, db)).GetVersionIDByFileAndTag(ctx, fileID, "v1")
	require.NoError(t, err)
	require.Equal(t, published.VersionID, versionID)

	layerID, err := metaStore.WithTx(queryTx(t, db)).GetLayerIDByFileAndVersionID(ctx, fileID, published.VersionID)
	require.NoError(t, err)
	require.Equal(t, published.LayerID, layerID)

	require.Equal(t, 1, store.objectCount())
	for key := range store.objects {
		require.True(t, len(key) > len("layers/"), "object key should be layers/<uploadID>")
		require.Equal(t, "layers/", key[:len("layers/")], "object keys live under layers/")
		require.Equal(t, "first", store.object(key))
	}

	var chunks int
	require.NoError(t, queryTx(t, db).QueryRowContext(ctx, "SELECT count(*) FROM chunks WHERE snapshot_layer_id = $1", published.LayerID).Scan(&chunks))
	require.Equal(t, 1, chunks, "the candidate's chunk metadata landed")

	var reservations int
	require.NoError(t, queryTx(t, db).QueryRowContext(ctx, "SELECT count(*) FROM checkpoint_upload_reservations WHERE file_id = $1", fileID).Scan(&reservations))
	require.Equal(t, 0, reservations, "a successful publication consumes its reservation")

	require.False(t, pub.HasUncertainCommit(fileID))
}

// TestPublishRetryAfterReplacementReusesReservation covers the commit-failure
// path the old driver-hack scenario exercised: the publication commit fails,
// the uncertain commit is recorded as pending, another publisher publishes a
// replacement, and retrying the original request reuses the reservation from
// the failed attempt instead of allocating a new one.
func TestPublishRetryAfterReplacementReusesReservation(t *testing.T) {
	db, metaStore := setup(t)
	store := newMemObjectStore()
	real := publication.NewDBCommitter(db)
	failing := newFakeCommitter(real)
	failing.failCommitOn = 2 // reservation tx commits; publication tx fails

	a := publication.New(failing, metaStore, store, logger.New(os.Stderr))
	b := publication.New(real, metaStore, store, logger.New(os.Stderr))

	ctx := context.Background()
	fileID := insertFile(t, db, "retry_after_replacement.duckdb")

	candidateV1 := candidateFor(fileID, "v1", "first", false)
	_, err := a.Publish(ctx, candidateV1)
	require.Error(t, err)
	require.True(t, a.HasUncertainCommit(fileID), "a failed publication commit records an uncertain commit")
	require.Equal(t, 1, store.objectCount(), "the first upload happened before the commit failed")
	firstKey := onlyObjectKey(t, store)

	// Another publisher publishes different data under another tag.
	_, err = b.Publish(ctx, candidateFor(fileID, "v2", "other", false))
	require.NoError(t, err)
	require.False(t, b.HasUncertainCommit(fileID))

	// Retrying the original request publishes v1, reusing the reservation
	// (and therefore the object key) from the failed attempt.
	result, err := a.Publish(ctx, candidateV1)
	require.NoError(t, err)
	published := result.Publication
	require.Equal(t, "v1", published.Tag)
	require.False(t, a.HasUncertainCommit(fileID), "the retry resolved the uncertain commit")
	require.Equal(t, 2, store.objectCount(), "retry allocated another object after an intervening publication")

	var objectKey string
	require.NoError(t, queryTx(t, db).QueryRowContext(ctx, "SELECT object_key FROM snapshot_layers WHERE id = $1", published.LayerID).Scan(&objectKey))
	require.Equal(t, firstKey, objectKey, "an intervening publication consumed v1's reservation")

	var versions int
	require.NoError(t, queryTx(t, db).QueryRowContext(ctx, "SELECT count(*) FROM file_snapshot_layers WHERE file_id = $1", fileID).Scan(&versions))
	require.Equal(t, 2, versions)
}

// TestReconcileConfirmsLostReplyCommit covers the lost-reply path: the
// publication transaction commits for real but the reply is lost, the
// uncertain commit is recorded as pending, and retrying the same request is a
// no-op success that reconciles it. The exported Reconcile resolves an
// uncertain commit on its own.
func TestReconcileConfirmsLostReplyCommit(t *testing.T) {
	db, metaStore := setup(t)
	store := newMemObjectStore()
	failing := newFakeCommitter(publication.NewDBCommitter(db))
	pub := publication.New(failing, metaStore, store, logger.New(os.Stderr))

	ctx := context.Background()
	fileID := insertFile(t, db, "lost_reply.duckdb")

	// A first publication succeeds normally: commits #1 (reservation) and
	// #2 (publication).
	_, err := pub.Publish(ctx, candidateFor(fileID, "v1", "first", false))
	require.NoError(t, err)

	// The second publication's commit (#4) commits for real, then the reply
	// is lost.
	failing.loseReplyOn = 4
	_, err = pub.Publish(ctx, candidateFor(fileID, "v2", "second", false))
	require.Error(t, err)
	require.True(t, pub.HasUncertainCommit(fileID), "the lost reply left an uncertain commit")

	// PostgreSQL committed before the reply was lost.
	landedVersionID, err := metaStore.WithTx(queryTx(t, db)).GetVersionIDByFileAndTag(ctx, fileID, "v2")
	require.NoError(t, err)

	// Retrying the same request reconciles the uncertain commit inside
	// Publish and is a no-op success returning the confirmed publication.
	result, err := pub.Publish(ctx, candidateFor(fileID, "v2", "second", false))
	require.NoError(t, err)
	published := result.Publication
	require.NotNil(t, published)
	require.Equal(t, "v2", published.Tag)
	require.Equal(t, landedVersionID, published.VersionID)
	require.False(t, pub.HasUncertainCommit(fileID))
	require.Equal(t, 2, store.objectCount(), "the no-op retry uploaded nothing")

	// A third publication also loses its reply; Reconcile confirms it.
	failing.loseReplyOn = 6
	_, err = pub.Publish(ctx, candidateFor(fileID, "v3", "third", false))
	require.Error(t, err)
	require.True(t, pub.HasUncertainCommit(fileID))

	confirmed, err := pub.Reconcile(ctx, fileID)
	require.NoError(t, err)
	require.NotNil(t, confirmed)
	require.Equal(t, "v3", confirmed.Tag)
	require.False(t, pub.HasUncertainCommit(fileID))
	require.Equal(t, 3, store.objectCount())

	var layers int
	require.NoError(t, queryTx(t, db).QueryRowContext(ctx, "SELECT count(*) FROM file_snapshot_layers WHERE file_id = $1", fileID).Scan(&layers))
	require.Equal(t, 3, layers)
}

func TestWALPublicationRetryMatchesCandidate(t *testing.T) {
	db, metaStore := setup(t)
	store := newMemObjectStore()
	committer := newFakeCommitter(publication.NewDBCommitter(db))
	pub := publication.New(committer, metaStore, store, logger.New(os.Stderr))
	ctx := context.Background()
	fileID := insertFile(t, db, "wal_candidate_retry.duckdb")

	committer.loseReplyOn = 2
	_, err := pub.Publish(ctx, candidateFor(fileID, "wal-v1", "first", true))
	require.ErrorContains(t, err, "commit reply lost")

	result, err := pub.Publish(ctx, candidateFor(fileID, "wal-v1-retry", "first", true))
	require.NoError(t, err)
	require.Equal(t, "wal-v1", result.Publication.Tag)
	require.Equal(t, 1, store.objectCount())

	committer.loseReplyOn = 4
	_, err = pub.Publish(ctx, candidateFor(fileID, "wal-v2", "second", true))
	require.ErrorContains(t, err, "commit reply lost")

	result, err = pub.Publish(ctx, candidateFor(fileID, "wal-v3", "third", true))
	require.NoError(t, err)
	require.Equal(t, "wal-v3", result.Publication.Tag)
	require.False(t, result.CandidateCommitReconciled)
	require.Equal(t, 3, store.objectCount())
}

// TestPublishAfterReconciledUncertainCommitRepublishesUnderNewTag pins the
// deliberate divergence from the pre-extraction Manager recorded in
// ADR-0001: once an uncertain commit under one tag is confirmed, a
// subsequent Publish under a different tag with unchanged data publishes a
// new version under that tag. The pre-extraction code silently no-op'd here
// (reconciliation dropped the memtable entry, so the next checkpoint found
// no active layer), which was a latent bug: the caller asked for the new
// version and it never materialized.
func TestPublishAfterReconciledUncertainCommitRepublishesUnderNewTag(t *testing.T) {
	db, metaStore := setup(t)
	store := newMemObjectStore()
	failing := newFakeCommitter(publication.NewDBCommitter(db))
	pub := publication.New(failing, metaStore, store, logger.New(os.Stderr))

	ctx := context.Background()
	fileID := insertFile(t, db, "republish_after_reconcile.duckdb")

	// Tag A's publication commits for real, but the reply is lost.
	failing.loseReplyOn = 2
	_, err := pub.Publish(ctx, candidateFor(fileID, "v1", "same data", false))
	require.Error(t, err)

	landedVersionID, err := metaStore.GetVersionIDByFileAndTag(ctx, fileID, "v1")
	require.NoError(t, err)

	// A checkpoint under tag B with the same unchanged data publishes a new
	// version under B, not a silent no-op.
	result, err := pub.Publish(ctx, candidateFor(fileID, "v2", "same data", false))
	require.NoError(t, err)
	require.True(t, result.CandidateCommitReconciled)
	published := result.Publication
	require.NotNil(t, published, "the unchanged data republishes under the new tag")
	require.Equal(t, "v2", published.Tag)
	require.NotEqual(t, landedVersionID, published.VersionID)

	var layers int
	require.NoError(t, queryTx(t, db).QueryRowContext(ctx, "SELECT count(*) FROM file_snapshot_layers WHERE file_id = $1", fileID).Scan(&layers))
	require.Equal(t, 2, layers, "tag B got its own version of the unchanged data")
}

func TestPublishReportsCandidateConfirmationAfterReservationRetryFails(t *testing.T) {
	db, metaStore := setup(t)
	committer := newFakeCommitter(publication.NewDBCommitter(db))
	store := newMemObjectStore()
	pub := publication.New(committer, metaStore, store, logger.New(os.Stderr))
	ctx := context.Background()
	fileID := insertFile(t, db, "reconcile_then_fail.duckdb")

	empty, err := pub.Publish(ctx, publication.Candidate{FileID: fileID, Tag: "empty"})
	require.NoError(t, err)
	require.Nil(t, empty.Publication)

	committer.loseReplyOn = 2
	_, err = pub.Publish(ctx, candidateFor(fileID, "v1", "same data", false))
	require.ErrorContains(t, err, "commit reply lost")

	// Commit #3 reserves a fresh upload for v2; commit #4 fails after upload.
	committer.failCommitOn = 4
	result, err := pub.Publish(ctx, candidateFor(fileID, "v2", "same data", false))
	require.ErrorContains(t, err, "synthetic commit failure")
	require.Nil(t, result.Publication)
	require.True(t, result.CandidateCommitReconciled)

	wal, err := pub.Publish(ctx, publication.Candidate{FileID: fileID, Tag: "wal", FromWAL: true})
	require.NoError(t, err)
	require.Nil(t, wal.Publication)

	// With the reconciled Active Layer gone, the retry tags the committed data.
	// Lose that commit reply too, then verify the same tag is recovered.
	committer.loseReplyOn = 5
	retry := publication.Candidate{FileID: fileID, Tag: "v2"}
	_, err = pub.Publish(ctx, retry)
	require.ErrorContains(t, err, "commit reply lost")
	versionID, err := metaStore.GetVersionIDByFileAndTag(ctx, fileID, "v2")
	require.NoError(t, err)

	recovered, err := pub.Publish(ctx, retry)
	require.NoError(t, err)
	require.NotNil(t, recovered.Publication)
	require.Equal(t, versionID, recovered.Publication.VersionID)
	require.Equal(t, 2, store.objectCount(), "tagging committed data must not upload another object")

	empty, err = pub.Publish(ctx, publication.Candidate{FileID: fileID, Tag: "after"})
	require.NoError(t, err)
	require.Nil(t, empty.Publication)
}

// TestPublishRejectsHeadPinnedFile covers the read-only head precondition.
func TestPublishRejectsHeadPinnedFile(t *testing.T) {
	db, metaStore := setup(t)
	pub := publication.New(publication.NewDBCommitter(db), metaStore, newMemObjectStore(), logger.New(os.Stderr))

	ctx := context.Background()
	fileID := insertFile(t, db, "head_pinned.duckdb")

	result, err := pub.Publish(ctx, candidateFor(fileID, "v1", "first", false))
	require.NoError(t, err)
	require.NoError(t, metaStore.SetHead(ctx, fileID, result.Publication.VersionID))

	candidate := candidateFor(fileID, "v2", "more", false)
	candidate.Filename = "head_pinned.duckdb"
	_, err = pub.Publish(ctx, candidate)
	var readOnlyErr *types.ReadOnlyError
	require.ErrorAs(t, err, &readOnlyErr, "publishing a head-pinned file returns the typed read-only error")
	require.Equal(t, "head_pinned.duckdb", readOnlyErr.Filename)
	require.Equal(t, "v1", readOnlyErr.Head)
	require.ErrorContains(t, err, "use DeleteHead first")
}

// TestPublishRejectsDuplicateTag covers the duplicate-tag precondition.
func TestPublishRejectsDuplicateTag(t *testing.T) {
	db, metaStore := setup(t)
	pub := publication.New(publication.NewDBCommitter(db), metaStore, newMemObjectStore(), logger.New(os.Stderr))

	ctx := context.Background()
	fileID := insertFile(t, db, "duplicate_tag.duckdb")

	_, err := pub.Publish(ctx, candidateFor(fileID, "v1", "first", false))
	require.NoError(t, err)

	duplicate := candidateFor(fileID, "v1", "first again", false)
	duplicate.Filename = "duplicate_tag.duckdb"
	_, err = pub.Publish(ctx, duplicate)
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
	real := publication.NewDBCommitter(db)
	failing := newFakeCommitter(real)
	failing.failCommitOn = 2 // leave the first reservation behind, unpublished

	a := publication.New(failing, metaStore, store, logger.New(os.Stderr))
	restarted := publication.New(real, metaStore, store, logger.New(os.Stderr))

	ctx := context.Background()
	fileID := insertFile(t, db, "digest_identity.duckdb")

	walCandidate := func(data string) publication.Candidate {
		return candidateFor(fileID, uuid.NewString(), data, true)
	}

	// A failed WAL publication leaves its reservation (and object) behind.
	_, err := a.Publish(ctx, walCandidate("first"))
	require.Error(t, err)
	require.Equal(t, 1, store.objectCount())
	firstKey := onlyObjectKey(t, store)

	// A restarted publisher publishing the same candidate — same bytes and
	// chunks under a fresh WAL tag — reuses the reservation and object key.
	_, err = restarted.Publish(ctx, walCandidate("first"))
	require.NoError(t, err)
	require.Equal(t, 1, store.objectCount(), "the same candidate reused the original reservation")
	require.Equal(t, firstKey, onlyObjectKey(t, store))

	// A different candidate gets a new reservation and a new object.
	_, err = restarted.Publish(ctx, walCandidate("second"))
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
