package storage_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/db/sqlc"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
	"github.com/vinimdocarmo/quackfs/internal/storage"
)

type recordingObjectStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	puts    int
	gets    int
}

func newRecordingObjectStore() *recordingObjectStore {
	return &recordingObjectStore{objects: make(map[string][]byte)}
}

func (s *recordingObjectStore) PutObject(_ context.Context, key string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.puts++
	copied := append([]byte(nil), data...)
	s.objects[key] = copied
	return nil
}

func (s *recordingObjectStore) GetObject(_ context.Context, key string, dataRange [2]uint64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets++
	data, ok := s.objects[key]
	if !ok {
		return nil, fmt.Errorf("object %s not found", key)
	}
	if dataRange[0] > dataRange[1] || dataRange[1] >= uint64(len(data)) {
		return nil, fmt.Errorf("invalid range %v for object of size %d", dataRange, len(data))
	}
	return append([]byte(nil), data[dataRange[0]:dataRange[1]+1]...), nil
}

func (s *recordingObjectStore) putCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.puts
}

func (s *recordingObjectStore) getCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets
}

func (s *recordingObjectStore) objectCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.objects)
}

type countingObjectStore struct {
	inner      quackfstest.ObjectStore
	mu         sync.Mutex
	puts       int
	gets       int
	downloaded int
}

func (s *countingObjectStore) PutObject(ctx context.Context, key string, data []byte) error {
	s.mu.Lock()
	s.puts++
	s.mu.Unlock()
	return s.inner.PutObject(ctx, key, data)
}

func (s *countingObjectStore) GetObject(ctx context.Context, key string, dataRange [2]uint64) ([]byte, error) {
	data, err := s.inner.GetObject(ctx, key, dataRange)
	s.mu.Lock()
	s.gets++
	s.downloaded += len(data)
	s.mu.Unlock()
	return data, err
}

// downloadedBytes is the total number of bytes GetObject has returned.
func (s *countingObjectStore) downloadedBytes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.downloaded
}

func (s *countingObjectStore) counts() (puts, gets int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.puts, s.gets
}

func readFull(t *testing.T, mgr *storage.Manager, filename string) []byte {
	t.Helper()
	ctx := context.Background()
	size, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err)
	data, err := mgr.ReadFile(ctx, filename, 0, size)
	require.NoError(t, err)
	return data
}

func TestCloneSharesCommittedSnapshotLayersWithZeroCopy(t *testing.T) {
	store := newRecordingObjectStore()
	mgr, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	defer cleanup()

	ctx := context.Background()
	source := "clone_zero_copy_source.duckdb"
	target := "clone_zero_copy_target.duckdb"

	databaseFileID, err := mgr.InsertDatabaseFile(ctx, source)
	require.NoError(t, err)

	v1 := []byte("version-one-data")
	require.NoError(t, mgr.WriteFile(ctx, source, v1, 0))
	require.NoError(t, mgr.Checkpoint(ctx, source, "v1"))

	v2 := []byte("version-two-data-longer")
	require.NoError(t, mgr.WriteFile(ctx, source, v2, 0))
	require.NoError(t, mgr.Checkpoint(ctx, source, "v2"))

	// Uncommitted Active Snapshot Layer data must not be included in the clone.
	active := []byte("uncommitted-active-snapshot-layer")
	require.NoError(t, mgr.WriteFile(ctx, source, active, 0))

	snapshotLayersBefore, err := mgr.LoadSnapshotLayersByDatabaseFileID(ctx, databaseFileID)
	require.NoError(t, err)
	require.Len(t, snapshotLayersBefore, 2)
	v1SnapshotLayerID := snapshotLayersBefore[0].ID

	putsBefore := store.putCount()
	getsBefore := store.getCount()
	objectsBefore := store.objectCount()

	require.NoError(t, mgr.Clone(ctx, source, target, "v1"))

	assert.Equal(t, putsBefore, store.putCount(), "clone must not upload any S3 objects")
	assert.Equal(t, getsBefore, store.getCount(), "clone must not read any S3 objects")
	assert.Equal(t, objectsBefore, store.objectCount(), "clone must not create any S3 objects")

	targetVersionTags, err := mgr.GetVersionTags(ctx, target)
	require.NoError(t, err)
	require.Len(t, targetVersionTags, 1, "clone must only include Version Tags up to the requested tag")
	assert.Equal(t, "v1", targetVersionTags[0].Tag)

	assert.Equal(t, v1, readFull(t, mgr, target), "clone must read the requested committed Snapshot")
	assert.Equal(t, active, readFull(t, mgr, source), "reads of the unpinned source must include the Active Snapshot Layer")

	head, err := mgr.GetHead(ctx, target)
	require.NoError(t, err)
	assert.Empty(t, head, "clone must start writable without a Head")

	targetID := databaseFileIDByName(t, mgr, target)
	targetSnapshotLayers, err := mgr.LoadSnapshotLayersByDatabaseFileID(ctx, targetID)
	require.NoError(t, err)
	require.Len(t, targetSnapshotLayers, 1)
	assert.Equal(t, v1SnapshotLayerID, targetSnapshotLayers[0].ID, "clone must share the source Snapshot Layer")
	assert.Equal(t, snapshotLayersBefore[0].ObjectKey, targetSnapshotLayers[0].ObjectKey, "clone must share the source object key")
	assert.NotEqual(t, databaseFileID, targetID)
}

func TestCloneAgainstLocalStackMakesNoObjectStoreRequests(t *testing.T) {
	store := &countingObjectStore{inner: quackfstest.NewTestObjectStore(t)}
	mgr, cleanup := quackfstest.SetupStorageManagerWithObjectStore(t, store)
	defer cleanup()

	ctx := context.Background()
	source := "clone_localstack_source.duckdb"
	target := "clone_localstack_target.duckdb"

	_, err := mgr.InsertDatabaseFile(ctx, source)
	require.NoError(t, err)
	v1 := []byte("localstack-version-tag-one")
	require.NoError(t, mgr.WriteFile(ctx, source, v1, 0))
	require.NoError(t, mgr.Checkpoint(ctx, source, "v1"))

	putsBefore, getsBefore := store.counts()
	require.NoError(t, mgr.Clone(ctx, source, target, "v1"))
	putsAfter, getsAfter := store.counts()

	assert.Equal(t, putsBefore, putsAfter, "clone must not upload through the real S3 adapter")
	assert.Equal(t, getsBefore, getsAfter, "clone must not download through the real S3 adapter")

	assert.Equal(t, v1, readFull(t, mgr, target))
	_, getsAfterRead := store.counts()
	assert.Greater(t, getsAfterRead, getsAfter, "reading the clone through the real S3 adapter should issue a GetObject")
}

func TestCloneIndependentPostForkWritesAndCheckpoints(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	source := "clone_independent_source.duckdb"
	target := "clone_independent_target.duckdb"

	base := []byte("shared-base-data")
	require.NoError(t, func() error {
		_, err := mgr.InsertDatabaseFile(ctx, source)
		return err
	}())
	require.NoError(t, mgr.WriteFile(ctx, source, base, 0))
	require.NoError(t, mgr.Checkpoint(ctx, source, "v1"))

	require.NoError(t, mgr.Clone(ctx, source, target, "v1"))

	sourceData := []byte("SOURCE")
	require.NoError(t, mgr.WriteFile(ctx, source, sourceData, 0))
	require.NoError(t, mgr.Checkpoint(ctx, source, "source-v2"))

	cloneData := []byte("CLONE!")
	require.NoError(t, mgr.WriteFile(ctx, target, cloneData, 0))
	require.NoError(t, mgr.Checkpoint(ctx, target, "clone-v2"))

	expectedSource := append([]byte(nil), base...)
	copy(expectedSource, sourceData)
	expectedClone := append([]byte(nil), base...)
	copy(expectedClone, cloneData)

	assert.Equal(t, expectedSource, readFull(t, mgr, source), "source must see its own post-fork write")
	assert.Equal(t, expectedClone, readFull(t, mgr, target), "clone must see its own post-fork write")

	sourceVersionTags, err := mgr.GetVersionTags(ctx, source)
	require.NoError(t, err)
	assert.Equal(t, []string{"source-v2", "v1"}, tagValues(sourceVersionTags))

	cloneVersionTags, err := mgr.GetVersionTags(ctx, target)
	require.NoError(t, err)
	assert.Equal(t, []string{"clone-v2", "v1"}, tagValues(cloneVersionTags))

	// Shared pre-fork data remains unchanged and readable by both files.
	require.NoError(t, mgr.SetHead(ctx, source, "v1"))
	assert.Equal(t, base, readFull(t, mgr, source))
	require.NoError(t, mgr.SetHead(ctx, target, "v1"))
	assert.Equal(t, base, readFull(t, mgr, target))

	// Post-fork Snapshots are independently readable via time travel.
	require.NoError(t, mgr.SetHead(ctx, source, "source-v2"))
	assert.Equal(t, expectedSource, readFull(t, mgr, source))
	require.NoError(t, mgr.SetHead(ctx, target, "clone-v2"))
	assert.Equal(t, expectedClone, readFull(t, mgr, target))
}

func TestCloneOfCloneDivergesIndependently(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	source := "clone_of_clone_source.duckdb"
	first := "clone_of_clone_first.duckdb"
	second := "clone_of_clone_second.duckdb"

	_, err := mgr.InsertDatabaseFile(ctx, source)
	require.NoError(t, err)
	require.NoError(t, mgr.WriteFile(ctx, source, []byte("AAAA"), 0))
	require.NoError(t, mgr.Checkpoint(ctx, source, "v1"))

	require.NoError(t, mgr.Clone(ctx, source, first, "v1"))
	require.NoError(t, mgr.WriteFile(ctx, first, []byte("BBBB"), 0))
	require.NoError(t, mgr.Checkpoint(ctx, first, "v2"))

	require.NoError(t, mgr.Clone(ctx, first, second, "v2"))
	require.NoError(t, mgr.WriteFile(ctx, second, []byte("CCCC"), 0))
	require.NoError(t, mgr.Checkpoint(ctx, second, "v3"))

	assert.Equal(t, []byte("AAAA"), readFull(t, mgr, source))
	assert.Equal(t, []byte("BBBB"), readFull(t, mgr, first))
	assert.Equal(t, []byte("CCCC"), readFull(t, mgr, second))

	versionTags, err := mgr.GetVersionTags(ctx, second)
	require.NoError(t, err)
	assert.Equal(t, []string{"v3", "v2", "v1"}, tagValues(versionTags))

	// Time travel across both inherited fork levels works on the clone of a clone.
	require.NoError(t, mgr.SetHead(ctx, second, "v1"))
	assert.Equal(t, []byte("AAAA"), readFull(t, mgr, second))
	require.NoError(t, mgr.SetHead(ctx, second, "v2"))
	assert.Equal(t, []byte("BBBB"), readFull(t, mgr, second))
	require.NoError(t, mgr.DeleteHead(ctx, second))
	assert.Equal(t, []byte("CCCC"), readFull(t, mgr, second))

	// Cloning the middle clone at its pre-fork Version Tag excludes its post-fork Snapshot Layer.
	older := "clone_of_clone_older.duckdb"
	require.NoError(t, mgr.Clone(ctx, first, older, "v1"))
	assert.Equal(t, []byte("AAAA"), readFull(t, mgr, older))
	olderVersionTags, err := mgr.GetVersionTags(ctx, older)
	require.NoError(t, err)
	assert.Equal(t, []string{"v1"}, tagValues(olderVersionTags))
}

func TestCloneHeadsAreIndependentAcrossPreAndPostForkSnapshots(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	source := "clone_heads_source.duckdb"
	target := "clone_heads_target.duckdb"

	_, err := mgr.InsertDatabaseFile(ctx, source)
	require.NoError(t, err)
	v1 := []byte("old-source")
	require.NoError(t, mgr.WriteFile(ctx, source, v1, 0))
	require.NoError(t, mgr.Checkpoint(ctx, source, "v1"))
	v2 := []byte("new-source-longer")
	require.NoError(t, mgr.WriteFile(ctx, source, v2, 0))
	require.NoError(t, mgr.Checkpoint(ctx, source, "v2"))

	require.NoError(t, mgr.Clone(ctx, source, target, "v1"))
	postFork := []byte("post-fork!!")
	require.NoError(t, mgr.WriteFile(ctx, target, postFork, 0))
	require.NoError(t, mgr.Checkpoint(ctx, target, "v3"))

	require.NoError(t, mgr.SetHead(ctx, source, "v2"))
	require.NoError(t, mgr.SetHead(ctx, target, "v1"))
	assert.Equal(t, v2, readFull(t, mgr, source))
	assert.Equal(t, v1, readFull(t, mgr, target))

	sourceHead, err := mgr.GetHead(ctx, source)
	require.NoError(t, err)
	assert.Equal(t, "v2", sourceHead)
	targetHead, err := mgr.GetHead(ctx, target)
	require.NoError(t, err)
	assert.Equal(t, "v1", targetHead)

	require.NoError(t, mgr.SetHead(ctx, target, "v3"))
	assert.Equal(t, postFork, readFull(t, mgr, target))
	assert.Equal(t, v2, readFull(t, mgr, source), "setting clone Head must not affect source")

	require.NoError(t, mgr.DeleteHead(ctx, target))
	targetHead, err = mgr.GetHead(ctx, target)
	require.NoError(t, err)
	assert.Empty(t, targetHead)
	sourceHead, err = mgr.GetHead(ctx, source)
	require.NoError(t, err)
	assert.Equal(t, "v2", sourceHead, "deleting clone Head must not affect source")

	// The cloned file can also time-travel to its own post-fork Snapshot and back.
	require.NoError(t, mgr.SetHead(ctx, target, "v3"))
	assert.Equal(t, postFork, readFull(t, mgr, target))
	require.NoError(t, mgr.SetHead(ctx, target, "v1"))
	assert.Equal(t, v1, readFull(t, mgr, target))
}

func TestCloneFromTimeTraveledSourceStartsWritable(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	source := "clone_time_traveled_source.duckdb"
	target := "clone_time_traveled_target.duckdb"

	_, err := mgr.InsertDatabaseFile(ctx, source)
	require.NoError(t, err)
	v1 := []byte("first-version-tag")
	require.NoError(t, mgr.WriteFile(ctx, source, v1, 0))
	require.NoError(t, mgr.Checkpoint(ctx, source, "v1"))
	v2 := []byte("second-version-tag-longer")
	require.NoError(t, mgr.WriteFile(ctx, source, v2, 0))
	require.NoError(t, mgr.Checkpoint(ctx, source, "v2"))

	require.NoError(t, mgr.SetHead(ctx, source, "v1"))

	require.NoError(t, mgr.Clone(ctx, source, target, "v1"))
	head, err := mgr.GetHead(ctx, target)
	require.NoError(t, err)
	assert.Empty(t, head, "clone of a time-traveled source must not inherit the Head")

	v3 := []byte("clone-after-time-travel")
	require.NoError(t, mgr.WriteFile(ctx, target, v3, 0))
	require.NoError(t, mgr.Checkpoint(ctx, target, "v3"))
	assert.Equal(t, v3, readFull(t, mgr, target))

	sourceHead, err := mgr.GetHead(ctx, source)
	require.NoError(t, err)
	assert.Equal(t, "v1", sourceHead, "source Head must remain unchanged")
	assert.Equal(t, v1, readFull(t, mgr, source))

	// Cloning a source with a Head also works for a newer committed Snapshot.
	newer := "clone_time_traveled_newer_target.duckdb"
	require.NoError(t, mgr.Clone(ctx, source, newer, "v2"))
	assert.Equal(t, v2, readFull(t, mgr, newer))
}

func TestCloneValidationErrors(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	source := "clone_validation_source.duckdb"
	existingTarget := "clone_validation_existing.duckdb"

	_, err := mgr.InsertDatabaseFile(ctx, source)
	require.NoError(t, err)
	require.NoError(t, mgr.WriteFile(ctx, source, []byte("data"), 0))
	require.NoError(t, mgr.Checkpoint(ctx, source, "v1"))

	_, err = mgr.InsertDatabaseFile(ctx, existingTarget)
	require.NoError(t, err)

	tests := []struct {
		name        string
		source      string
		target      string
		version     string
		errContains string
	}{
		{"missing source", "missing_source.duckdb", "new.duckdb", "v1", "not found"},
		{"missing Version Tag", source, "new.duckdb", "missing-version-tag", "not found"},
		{"target exists", source, existingTarget, "v1", "already exists"},
		{"wal target", source, "new.duckdb.wal", "v1", "invalid target filename"},
		{"legacy wal target", source, "duckdb.wal", "v1", "invalid target filename"},
		{"slash target", source, "dir/new.duckdb", "v1", "invalid target filename"},
		{"backslash target", source, `dir\new.duckdb`, "v1", "invalid target filename"},
		{"invalid extension target", source, "new.txt", "v1", "invalid target filename"},
		{"hidden target", source, ".new.duckdb", "v1", "invalid target filename"},
		{"trailing whitespace target", source, " new.duckdb ", "v1", "invalid target filename"},
		{"empty target", source, "", "v1", "invalid target filename"},
		{"bare tmp target", source, "tmp", "v1", "invalid target filename"},
		{"bare duckdb target", source, "duckdb", "v1", "invalid target filename"},
		{
			"target over byte limit",
			source,
			strings.Repeat("a", storage.MaxCloneTargetBytes-len(".duckdb")+1) + ".duckdb",
			"v1",
			"invalid target filename",
		},
		{
			"multibyte target over byte limit",
			source,
			strings.Repeat("é", 123) + ".duckdb",
			"v1",
			"invalid target filename",
		},
		{"overlong target", source, strings.Repeat("a", 1024) + ".duckdb", "v1", "invalid target filename"},
		{"nul target", source, "new\x00.duckdb", "v1", "invalid target filename"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := mgr.Clone(ctx, tc.source, tc.target, tc.version)
			require.Error(t, err)
			assert.Contains(t, strings.ToLower(err.Error()), tc.errContains)
		})
	}

	// The failed existing-target clone must not add Layer References to the existing file.
	existingID := databaseFileIDByName(t, mgr, existingTarget)
	snapshotLayers, err := mgr.LoadSnapshotLayersByDatabaseFileID(ctx, existingID)
	require.NoError(t, err)
	assert.Empty(t, snapshotLayers, "failed clone must not modify an existing target")

	// Only the two explicitly created files should exist.
	files, err := mgr.GetAllDatabaseFiles(ctx)
	require.NoError(t, err)
	assert.Len(t, files, 2)
}

func TestCloneAcceptsLeadingSpaceBoundaryAndMultibyteTargets(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	source := "clone_valid_targets_source.duckdb"
	base := []byte("base-data")
	_, err := mgr.InsertDatabaseFile(ctx, source)
	require.NoError(t, err)
	require.NoError(t, mgr.WriteFile(ctx, source, base, 0))
	require.NoError(t, mgr.Checkpoint(ctx, source, "v1"))

	targets := []struct {
		name   string
		target string
	}{
		{"leading space", " leading.duckdb"},
		{"max byte boundary", strings.Repeat("a", storage.MaxCloneTargetBytes-len(".duckdb")) + ".duckdb"},
		{"multibyte within byte limit", strings.Repeat("é", 122) + ".duckdb"},
	}

	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, mgr.Clone(ctx, source, tc.target, "v1"))
			assert.Equal(t, base, readFull(t, mgr, tc.target))

			postFork := []byte("post-fork")
			require.NoError(t, mgr.WriteFile(ctx, tc.target, postFork, 0))
			require.NoError(t, mgr.Checkpoint(ctx, tc.target, "post-fork"))
			assert.Equal(t, postFork, readFull(t, mgr, tc.target))

			files, err := mgr.GetAllDatabaseFiles(ctx)
			require.NoError(t, err)
			found := false
			for _, file := range files {
				if file.Name == tc.target {
					found = true
					break
				}
			}
			assert.True(t, found, "target name must be stored verbatim")
		})
	}
}

func TestConcurrentCloneTargetCreation(t *testing.T) {
	mgrA, cleanupA := quackfstest.SetupStorageManager(t)
	defer cleanupA()
	mgrB, cleanupB := quackfstest.SetupStorageManager(t)
	defer cleanupB()

	ctx := context.Background()
	source := "clone_concurrent_source.duckdb"
	target := "clone_concurrent_target.duckdb"

	_, err := mgrA.InsertDatabaseFile(ctx, source)
	require.NoError(t, err)
	require.NoError(t, mgrA.WriteFile(ctx, source, []byte("shared"), 0))
	require.NoError(t, mgrA.Checkpoint(ctx, source, "v1"))

	start := make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		<-start
		errs <- mgrA.Clone(ctx, source, target, "v1")
	}()
	go func() {
		<-start
		errs <- mgrB.Clone(ctx, source, target, "v1")
	}()
	close(start)

	firstErr, secondErr := <-errs, <-errs
	var existsErr error
	switch {
	case firstErr == nil && secondErr != nil:
		existsErr = secondErr
	case secondErr == nil && firstErr != nil:
		existsErr = firstErr
	default:
		t.Fatalf("expected exactly one successful clone and one already-exists error, got %v and %v", firstErr, secondErr)
	}
	assert.Contains(t, strings.ToLower(existsErr.Error()), "already exists")

	files, err := mgrA.GetAllDatabaseFiles(ctx)
	require.NoError(t, err)
	assert.Len(t, files, 2)
	assert.Equal(t, []byte("shared"), readFull(t, mgrA, target))
}

func databaseFileIDByName(t *testing.T, mgr *storage.Manager, name string) uint64 {
	t.Helper()
	files, err := mgr.GetAllDatabaseFiles(context.Background())
	require.NoError(t, err)
	for _, file := range files {
		if file.Name == name {
			return file.ID
		}
	}
	t.Fatalf("file %q not found", name)
	return 0
}

func tagValues(versionTags []sqlc.VersionTag) []string {
	tags := make([]string, len(versionTags))
	for i, versionTag := range versionTags {
		tags[i] = versionTag.Tag
	}
	return tags
}
