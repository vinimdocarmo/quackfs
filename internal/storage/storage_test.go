package storage_test

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/db/types"
	"github.com/vinimdocarmo/quackfs/internal/quackfstest"
)

func TestWriteReadActiveSnapshotLayer(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	filename := "testfile_write_read" // Unique file name for testing
	ctx := context.Background()

	// Insert the file, which should create an initial Active Snapshot Layer
	databaseFileID, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	require.Equal(t, mgr.GetActiveSnapshotLayerSize(ctx, databaseFileID), uint64(0), "Active Snapshot Layer should be empty")
	require.Nil(t, mgr.GetActiveSnapshotLayerData(ctx, databaseFileID), "Active Snapshot Layer should be nil")

	input := []byte("hello world")
	err = mgr.WriteFile(ctx, filename, input, 0)
	require.NoError(t, err, "Write error")
	require.Equal(t, mgr.GetActiveSnapshotLayerSize(ctx, databaseFileID), uint64(len(input)), "Active Snapshot Layer should be the same size as the input")
	require.Equal(t, string(mgr.GetActiveSnapshotLayerData(ctx, databaseFileID)), string(input), "Active Snapshot Layer should contain the input data")

	// Get the file size to read the entire content
	fileSize, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get file size")
	assert.Equal(t, uint64(len(input)), fileSize, "File size should match input length")

	fullContent, err := mgr.ReadFile(ctx, filename, 0, fileSize)
	require.NoError(t, err, "Failed to get full content")
	assert.Equal(t, len(input), len(fullContent), "Full content length should match input length")

	data, err := mgr.ReadFile(ctx, filename, 0, uint64(len(input)))
	require.NoError(t, err, "GetDataRange error")
	assert.Equal(t, input, data, "Retrieved data should match input")
}

func TestCheckpointingNewActiveSnapshotLayer(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	filename := "testfile_checkpoint_active_snapshot_layer"
	ctx := context.Background()

	// Insert the file, which should create an initial Active Snapshot Layer
	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	input1 := []byte("data1")
	err = mgr.WriteFile(ctx, filename, input1, 0)
	require.NoError(t, err, "Write error")

	err = mgr.Checkpoint(ctx, filename, "v1")
	require.NoError(t, err, "Checkpoint failed")

	db := quackfstest.SetupDB(t)
	defer db.Close()

	input2 := []byte("data2")
	err = mgr.WriteFile(ctx, filename, input2, uint64(len(input1)))
	require.NoError(t, err, "Write error")

	data, err := mgr.ReadFile(ctx, filename, uint64(len(input1)), uint64(len(input2)))
	require.NoError(t, err, "GetDataRange error")
	assert.Equal(t, string(input2), string(data), "Retrieved data should match second input")
}

func TestReadFromActiveSnapshotLayer(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	filename := "testfile_read_active_snapshot_layer"
	ctx := context.Background()

	// Insert the file, which should create an initial Active Snapshot Layer
	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	// Write initial data
	input1 := []byte("hello")
	err = mgr.WriteFile(ctx, filename, input1, 0)
	require.NoError(t, err, "Write error")

	// Publish the Active Snapshot Layer
	err = mgr.Checkpoint(ctx, filename, "v1")
	require.NoError(t, err, "Failed to publish Snapshot Layer")

	// Write more data
	input2 := []byte(" world")
	err = mgr.WriteFile(ctx, filename, input2, uint64(len(input1)))
	require.NoError(t, err, "Write error")

	// Read from first Snapshot Layer
	data1, err := mgr.ReadFile(ctx, filename, 0, uint64(len(input1)))
	require.NoError(t, err, "GetDataRange error")
	assert.Equal(t, input1, data1, "Retrieved data should match first input")

	// Read from second Snapshot Layer
	data2, err := mgr.ReadFile(ctx, filename, uint64(len(input1)), uint64(len(input2)))
	require.NoError(t, err, "GetDataRange error")
	assert.Equal(t, input2, data2, "Retrieved data should match second input")

	// Read across both Snapshot Layers
	combined := append(input1, input2...)
	data3, err := mgr.ReadFile(ctx, filename, 0, uint64(len(combined)))
	require.NoError(t, err, "GetDataRange error")
	assert.Equal(t, combined, data3, "Retrieved data should match combined input")
}

func TestPartialRead(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	filename := "testfile_partial_read"
	ctx := context.Background()

	// Insert the file, which should create an initial Active Snapshot Layer
	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	input := []byte("partial read test")
	err = mgr.WriteFile(ctx, filename, input, 0)
	require.NoError(t, err, "Write error")

	partialSize := uint64(7)
	data, err := mgr.ReadFile(ctx, filename, 0, partialSize)
	require.NoError(t, err, "GetDataRange error")

	assert.Equal(t, int(partialSize), len(data), "Partial read should return requested length")
}

func TestGetDataRangeByFileName(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	filename := "testfile_get_data_range_by_filename"
	ctx := context.Background()

	// Insert the file, which should create an initial Active Snapshot Layer
	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	// Write data to the Active Snapshot Layer
	data := []byte("test data for GetDataRange by filename")
	err = mgr.WriteFile(ctx, filename, data, 0)
	require.NoError(t, err, "Failed to write data")

	// Read the data using GetDataRange with filename
	readData, err := mgr.ReadFile(ctx, filename, 0, uint64(len(data)))
	require.NoError(t, err, "Failed to read data by filename")
	assert.Equal(t, data, readData, "Data read by filename should match what was written")

	// Try reading with a non-existent filename
	_, err = mgr.ReadFile(ctx, "nonexistent_file", 0, 10)
	assert.Error(t, err, "Reading from non-existent file should return an error")
}

func TestStorageManagerPersistence(t *testing.T) {
	mgr, mgrCleanup := quackfstest.SetupStorageManager(t)
	defer mgrCleanup()

	// Create a test file
	filename := "testfile_persistence"
	ctx := context.Background()

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	// Write some data
	data1 := []byte("initial data")
	err = mgr.WriteFile(ctx, filename, data1, 0)
	require.NoError(t, err, "Failed to write initial data")

	// Publish the Snapshot Layer to simulate a checkpoint
	err = mgr.Checkpoint(ctx, filename, "v1")
	require.NoError(t, err, "Failed to publish Snapshot Layer")

	// Write more data to the Active Snapshot Layer
	data2 := []byte("more data")
	err = mgr.WriteFile(ctx, filename, data2, uint64(len(data1)))
	require.NoError(t, err, "Failed to write more data")

	// Checkpoint again to persist the second data
	err = mgr.Checkpoint(ctx, filename, "v2")
	require.NoError(t, err, "Failed to publish second Snapshot Layer")

	// Verify the data is correct
	fileSize, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get file size")
	fullContent, err := mgr.ReadFile(ctx, filename, 0, fileSize)
	require.NoError(t, err, "Failed to get full content")
	expectedContent := append(data1, data2...)
	assert.Equal(t, expectedContent, fullContent, "Full content should match expected")

	// Create a new storage manager to simulate restarting
	mgr2, mgr2Cleanup := quackfstest.SetupStorageManager(t)
	defer mgr2Cleanup()

	// Verify the checkpointed data is still correct (should include data1 and data2)
	fileSize2, err := mgr2.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get file size")
	fullContent2, err := mgr2.ReadFile(ctx, filename, 0, fileSize2)
	require.NoError(t, err, "Failed to get full content")
	assert.Equal(t, expectedContent, fullContent2, "Checkpointed content should persist across storage manager instances")

	// Verify we can still write to the file
	data3 := []byte("even more data")
	err = mgr2.WriteFile(ctx, filename, data3, uint64(len(data1)+len(data2)))
	require.NoError(t, err, "Failed to write additional data")

	// Verify the combined data is correct in memory
	fileSize3, err := mgr2.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get file size")
	fullContent3, err := mgr2.ReadFile(ctx, filename, 0, fileSize3)
	require.NoError(t, err, "Failed to get full content")
	expectedContent3 := append(expectedContent, data3...)
	assert.Equal(t, expectedContent3, fullContent3, "Full content should include all writes")

	// Checkpoint again to persist the third data
	err = mgr2.Checkpoint(ctx, filename, "v3")
	require.NoError(t, err, "Failed to publish third Snapshot Layer")

	// Create yet another storage manager to verify all three checkpoints persist
	mgr3, mgr3Cleanup := quackfstest.SetupStorageManager(t)
	defer mgr3Cleanup()

	// Verify all checkpointed data persists (should include data1, data2, and data3)
	fileSize4, err := mgr3.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get file size")
	fullContent4, err := mgr3.ReadFile(ctx, filename, 0, fileSize4)
	require.NoError(t, err, "Failed to get full content")
	assert.Equal(t, expectedContent3, fullContent4, "All checkpointed content should persist")
}

func TestFuseScenario(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	// Create a test file
	filename := "testfile_fuse_scenario"
	ctx := context.Background()

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	// Write some initial data
	initialData := []byte("initial data for FUSE test")
	err = mgr.WriteFile(ctx, filename, initialData, 0)
	require.NoError(t, err, "Failed to write initial data")

	// Verify the data
	readData, err := mgr.ReadFile(ctx, filename, 0, uint64(len(initialData)))
	require.NoError(t, err, "Failed to read data")
	assert.Equal(t, initialData, readData, "Read data should match written data")

	// Simulate a checkpoint
	err = mgr.Checkpoint(ctx, filename, "v1")
	require.NoError(t, err, "Failed to publish Snapshot Layer")

	// Write more data
	additionalData := []byte(" - additional data")
	err = mgr.WriteFile(ctx, filename, additionalData, uint64(len(initialData)))
	require.NoError(t, err, "Failed to write additional data")

	// Read the combined data
	combinedData := append(initialData, additionalData...)
	readCombined, err := mgr.ReadFile(ctx, filename, 0, uint64(len(combinedData)))
	require.NoError(t, err, "Failed to read combined data")
	assert.Equal(t, combinedData, readCombined, "Combined data should match expected")

	// Verify file size
	size, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get file size")
	assert.Equal(t, uint64(len(combinedData)), size, "File size should match combined data length")

	// Create checkpoint for additional data
	err = mgr.Checkpoint(ctx, filename, "v2")
	require.NoError(t, err, "Failed to publish second Snapshot Layer")

	// Create a new storage manager to simulate restarting
	mgr2, cleanup2 := quackfstest.SetupStorageManager(t)
	defer cleanup2()

	// Verify checkpointed data persists
	readAfterRestart, err := mgr2.ReadFile(ctx, filename, 0, uint64(len(combinedData)))
	require.NoError(t, err, "Failed to read data after restart")
	assert.Equal(t, combinedData, readAfterRestart, "Checkpointed data should persist after restart")

	// Write more data after restart
	finalData := []byte(" (final segment)")
	err = mgr2.WriteFile(ctx, filename, finalData, uint64(len(combinedData)))
	require.NoError(t, err, "Failed to write final data")

	// Read the final combined data
	finalCombinedData := append(combinedData, finalData...)
	readFinalData, err := mgr2.ReadFile(ctx, filename, 0, uint64(len(finalCombinedData)))
	require.NoError(t, err, "Failed to read final combined data")
	assert.Equal(t, finalCombinedData, readFinalData, "Final combined data should match expected")

	// Create a third storage manager without checkpointing the final data
	mgr3, cleanup3 := quackfstest.SetupStorageManager(t)
	defer cleanup3()

	// Verify only the checkpointed data persists (without the final segment)
	persistedData, err := mgr3.ReadFile(ctx, filename, 0, uint64(len(finalCombinedData)))
	require.NoError(t, err, "Failed to read persisted data")
	assert.Equal(t, combinedData, persistedData, "Only checkpointed data should persist across instances")
}

func TestWriteBeyondFileSize(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	// Create a test file
	filename := "testfile_failed_write_beyond_file_size"
	ctx := context.Background()

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	// Write data at different offsets
	err = mgr.WriteFile(ctx, filename, []byte("first"), 0)
	require.NoError(t, err, "Failed to write 'first'")

	err = mgr.WriteFile(ctx, filename, []byte("second"), 10)
	require.NoError(t, err, "Write should fail because it's beyond the file size")

	// check file content
	content, err := mgr.ReadFile(ctx, filename, 0, 16)
	require.NoError(t, err, "Failed to read file content")
	assert.Equal(t, []byte("first\x00\x00\x00\x00\x00second"), content, "File content should match 'firstsecond'")
}

func TestCalculateVirtualFileSize(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	// Create a test file
	filename := "testfile_virtual_size"
	ctx := context.Background()

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	// Write data at different offsets to create gaps
	writes := []struct {
		offset uint64
		data   []byte
	}{
		{0, []byte("start")},  // 0-4
		{5, []byte("middle")}, // 5-10
		{10, []byte("end")},   // 10-13
	}

	// Perform the writes
	for _, w := range writes {
		err = mgr.WriteFile(ctx, filename, w.data, w.offset)
		require.NoError(t, err, "Failed to write at offset %d", w.offset)
	}

	// Get the file size
	size, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get file size")

	// The size should be the highest offset + length of data at that offset
	expectedSize := uint64(10 + len([]byte("end")))
	assert.Equal(t, expectedSize, size, "File size should be based on highest offset + data length")

	// Publish the Snapshot Layer and write more data at a higher offset
	err = mgr.Checkpoint(ctx, filename, "v1")
	require.NoError(t, err, "Failed to publish Snapshot Layer")

	// Write at an even higher offset
	finalData := []byte("final")
	finalOffset := uint64(13)
	err = mgr.WriteFile(ctx, filename, finalData, finalOffset)
	require.NoError(t, err, "Failed to write final data")

	// Get the updated file size
	newSize, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get updated file size")

	// The size should now be the new highest offset + length of data at that offset
	expectedNewSize := finalOffset + uint64(len(finalData))
	assert.Equal(t, expectedNewSize, newSize, "File size should be updated to new highest offset + data length")
}

func TestExampleWorkflow(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	filename := "testfile_example_workflow"
	ctx := context.Background()

	// Insert the file, which should create an initial Active Snapshot Layer
	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	// Write initial data.
	data1 := []byte("Hello, checkpoint!")
	err = mgr.WriteFile(ctx, filename, data1, 0)
	require.NoError(t, err, "Failed to write initial data")

	// Simulate a checkpoint using our test instance.
	err = mgr.Checkpoint(ctx, filename, "v1")
	require.NoError(t, err, "Failed to publish Snapshot Layer")

	// Write additional data.
	data2 := []byte("More data after checkpoint.")
	expectedOffset2 := uint64(len(data1))
	err = mgr.WriteFile(ctx, filename, data2, expectedOffset2)
	require.NoError(t, err, "Failed to write additional data")

	// The full file content should be the concatenation of data1 and data2.
	expectedContent := append(data1, data2...)
	fileSize, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get file size")
	fullContent, err := mgr.ReadFile(ctx, filename, 0, fileSize)
	require.NoError(t, err, "Failed to get full content")
	assert.Equal(t, expectedContent, fullContent, "Full content should be the concatenation of data1 and data2")
}

func TestWriteToSameOffsetTwice(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	// Create a test file
	filename := "testfile_write_same_offset"
	ctx := context.Background()

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	// Write initial data
	initialData := []byte("initial data")
	err = mgr.WriteFile(ctx, filename, initialData, 0)
	require.NoError(t, err, "Failed to write initial data")

	// Verify the initial data was written correctly
	readData, err := mgr.ReadFile(ctx, filename, 0, uint64(len(initialData)))
	require.NoError(t, err, "Failed to read initial data")
	assert.Equal(t, initialData, readData, "Initial data should be read correctly")

	// Write new data to the same offset
	newData := []byte("overwritten!")
	err = mgr.WriteFile(ctx, filename, newData, 0)
	require.NoError(t, err, "Failed to write new data to the same offset")

	// Verify the new data overwrote the initial data
	readNewData, err := mgr.ReadFile(ctx, filename, 0, uint64(len(newData)))
	require.NoError(t, err, "Failed to read new data")
	assert.Equal(t, newData, readNewData, "New data should overwrite initial data at the same offset")

	// Check the full content of the file
	fileSize, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get file size")
	fullContent, err := mgr.ReadFile(ctx, filename, 0, fileSize)
	require.NoError(t, err, "Failed to get full content")
	assert.Equal(t, newData, fullContent, "Full content should match the new data")

	// Now test writing partially overlapping data
	partialData := []byte("partial")
	partialOffset := uint64(5) // This will overlap with part of the existing data
	err = mgr.WriteFile(ctx, filename, partialData, partialOffset)
	require.NoError(t, err, "Failed to write partially overlapping data")

	// Expected content after partial write
	// Start with the new data
	expectedContent := make([]byte, len(newData))
	copy(expectedContent, newData)
	// Overwrite the portion that should be replaced by partialData
	for i := range len(partialData) {
		if int(partialOffset)+i < len(expectedContent) {
			expectedContent[partialOffset+uint64(i)] = partialData[i]
		} else {
			expectedContent = append(expectedContent, partialData[i:]...)
			break
		}
	}

	// Verify the full content matches our expectations
	fullContentAfterPartial, err := mgr.ReadFile(ctx, filename, 0, uint64(len(expectedContent)))
	require.NoError(t, err, "Failed to get full content")
	assert.Equal(t, expectedContent, fullContentAfterPartial, "Full content should reflect partial overwrite")
}

func TestSnapshotLayersPerVersionTag(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	// Create a test file
	filename := "testlayer_references_per_version_tag"
	ctx := context.Background()

	databaseFileID, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	// Write some initial data
	initialData := []byte("initial data")
	err = mgr.WriteFile(ctx, filename, initialData, 0)
	require.NoError(t, err, "Failed to write initial data")

	// Checkpoint with Version Tag "v1"
	versionTag1 := "v1"
	err = mgr.Checkpoint(ctx, filename, versionTag1)
	require.NoError(t, err, "Failed to checkpoint file with Version Tag")

	// Write more data
	additionalData := []byte(" - additional data")
	err = mgr.WriteFile(ctx, filename, additionalData, uint64(len(initialData)))
	require.NoError(t, err, "Failed to write additional data")

	// Checkpoint with Version Tag "v2"
	versionTag2 := "v2"
	err = mgr.Checkpoint(ctx, filename, versionTag2)
	require.NoError(t, err, "Failed to checkpoint file with Version Tag")

	// Load all Snapshot Layers for the Database File
	snapshotLayers, err := mgr.LoadSnapshotLayersByDatabaseFileID(ctx, databaseFileID)
	require.NoError(t, err, "Failed to load Snapshot Layers for file")
	require.Equal(t, 2, len(snapshotLayers), "Expected two Snapshot Layers (v1, v2)")

	db := quackfstest.SetupDB(t)
	defer db.Close()

	// Get version IDs scoped to the file
	versionTagID1 := getVersionTagIDByDatabaseFileAndTag(t, ctx, db, databaseFileID, versionTag1)
	versionTagID2 := getVersionTagIDByDatabaseFileAndTag(t, ctx, db, databaseFileID, versionTag2)

	// Print actual values for debugging
	t.Logf("Snapshot Layer 0 Version ID: %d", snapshotLayers[0].VersionTagID)
	t.Logf("Snapshot Layer 1 Version ID: %d", snapshotLayers[1].VersionTagID)
	t.Logf("Version ID for tag v1: %d", versionTagID1)
	t.Logf("Version ID for tag v2: %d", versionTagID2)

	// Check Snapshot Layer Version Tags based on the actual values
	// First Snapshot Layer has Version Tag v1
	assert.Equal(t, versionTag1, snapshotLayers[0].Tag, "First Snapshot Layer should have Version Tag v1")

	// Second Snapshot Layer has Version Tag v2
	assert.Equal(t, versionTag2, snapshotLayers[1].Tag, "Second Snapshot Layer should have Version Tag v2")

	// Verify that we can retrieve Version Tags by ID
	tag1 := getVersionTagByID(t, ctx, db, versionTagID1)
	assert.Equal(t, versionTag1, tag1, "Retrieved tag should match original tag")

	tag2 := getVersionTagByID(t, ctx, db, versionTagID2)
	assert.Equal(t, versionTag2, tag2, "Retrieved tag should match original tag")
}

func TestGetDataRangeWithHead(t *testing.T) {
	// Skip test if no database connection is available
	connStr := os.Getenv("POSTGRES_TEST_CONN")
	if connStr == "" {
		t.Skip("Skipping test: POSTGRES_TEST_CONN environment variable not set")
	}

	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	// Create a test file
	filename := "testfile_head_read"
	ctx := context.Background()

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	// Write initial content
	initialContent := []byte("***************")
	err = mgr.WriteFile(ctx, filename, initialContent, 0)
	require.NoError(t, err, "Failed to write initial content")

	// Create Snapshot at v1
	v1Tag := "v1"
	err = mgr.Checkpoint(ctx, filename, v1Tag)
	require.NoError(t, err, "Failed to checkpoint with Version Tag v1")

	// Write more content
	updatedContent := []byte("---------------")
	err = mgr.WriteFile(ctx, filename, updatedContent, 0)
	require.NoError(t, err, "Failed to write updated content")

	// Create Snapshot at v2
	v2Tag := "v2"
	err = mgr.Checkpoint(ctx, filename, v2Tag)
	require.NoError(t, err, "Failed to checkpoint with Version Tag v2")

	// Write final content
	finalContent := []byte("@@@@@@@@@@@@@@@")
	err = mgr.WriteFile(ctx, filename, finalContent, 0)
	require.NoError(t, err, "Failed to write final content")

	// Test read-only mode when Head is set
	err = mgr.SetHead(ctx, filename, v1Tag)
	require.NoError(t, err)

	// Test reading the Snapshot at v1
	v1Content, err := mgr.ReadFile(ctx, filename, 0, 100)
	require.NoError(t, err)
	assert.Equal(t, string(v1Content), string(initialContent), "Expected content for Snapshot v1 to be %q, got %q", initialContent, v1Content)

	// Try to write to file with Head set - should fail
	err = mgr.WriteFile(ctx, filename, []byte("this should fail"), 0)
	require.Error(t, err, "Expected error when writing to file with Head set")
	var writeReadOnlyErr *types.ReadOnlyError
	require.ErrorAs(t, err, &writeReadOnlyErr, "Write to Head-pinned file should return a typed read-only error")

	// Try to Checkpoint file with Head set - should fail
	err = mgr.Checkpoint(ctx, filename, "new-version-tag")
	require.Error(t, err, "Expected error when checkpointing file with Head set")
	var checkpointReadOnlyErr *types.ReadOnlyError
	require.ErrorAs(t, err, &checkpointReadOnlyErr, "Checkpoint of Head-pinned file should return a typed read-only error")

	// Change to a different Snapshot
	err = mgr.SetHead(ctx, filename, v2Tag)
	require.NoError(t, err)

	// Test reading the Snapshot at v2
	v2Content, err := mgr.ReadFile(ctx, filename, 0, 100)
	require.NoError(t, err, "Failed to read content at Snapshot v2")
	assert.Equal(t, string(v2Content), string(updatedContent), "Expected content for Snapshot v2 to be %q, got %q", updatedContent, v2Content)

	// Remove the Head to allow modifications again
	err = mgr.DeleteHead(ctx, filename)
	require.NoError(t, err)

	// Now writing should work again
	newContent := []byte("+++++++++++++++")
	err = mgr.WriteFile(ctx, filename, newContent, 0)
	require.NoError(t, err, "Writing should succeed after Head is removed")

	// Test reading latest content (no Version Tag specified)
	latestContent, err := mgr.ReadFile(ctx, filename, 0, 100)
	require.NoError(t, err, "Failed to read latest content")
	assert.Equal(t, string(latestContent), string(newContent), "Expected latest content to be %q, got %q", newContent, latestContent)
}

func TestWithinAndOverlappingWrites(t *testing.T) {
	/**
	[2000, 4000):   	----------
	[1024, 2048):     @@@@@
	[3000, 6000):              %%%%%%%%%
	[0, 4096):   	***************
	*/

	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	filename := "testfile_within_and_overlapping_writes"
	ctx := context.Background()

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	first := make([]byte, 4096)
	for i := range first {
		first[i] = 'a'
	}

	err = mgr.WriteFile(ctx, filename, first, 0)
	require.NoError(t, err, "Failed to write first data")

	{
		// check content
		content, err := mgr.ReadFile(ctx, filename, 0, 4096)
		require.NoError(t, err, "Failed to read first data")
		assert.Equal(t, first, content, "Content should match")
	}

	second := make([]byte, 3000)
	// fill with %
	for i := range second {
		second[i] = '%'
	}

	err = mgr.WriteFile(ctx, filename, second, 3000)
	require.NoError(t, err, "Failed to write second data")

	{
		// check content
		content, err := mgr.ReadFile(ctx, filename, 0, 6000)
		require.NoError(t, err, "Failed to read first data")
		require.Equal(t, len(content), 6000, "Content should be 6000 bytes long")
		assert.Equal(t, string(content[:1024]), string(first[:1024]), "Bytes 0-1024 should match")
	}

	third := make([]byte, 1024)
	// fill with @
	for i := range third {
		third[i] = '@'
	}

	err = mgr.WriteFile(ctx, filename, third, 1024)
	require.NoError(t, err, "Failed to write third data")

	{
		// check content
		content, err := mgr.ReadFile(ctx, filename, 0, 6000)
		require.NoError(t, err, "Failed to read first data")
		require.Equal(t, len(content), 6000, "Content should be 6000 bytes long")
		assert.Equal(t, string(content[:1024]), string(first[:1024]), "Bytes 0-1024 should match")
		assert.Equal(t, string(content[1024:2048]), string(third), "Bytes 1024-2048 should match")
		assert.Equal(t, string(content[2048:3000]), string(first[:952]), "Bytes 2048-3000 should match")
		assert.Equal(t, string(content[3000:6000]), string(second), "Bytes 3000-6000 should match")
	}

	fourth := make([]byte, 2000)
	// fill with -
	for i := range fourth {
		fourth[i] = '-'
	}

	err = mgr.WriteFile(ctx, filename, fourth, 2000)
	require.NoError(t, err, "Failed to write fourth data")

	{
		// check content
		content, err := mgr.ReadFile(ctx, filename, 0, 6000)
		require.NoError(t, err, "Failed to read first data")
		require.Equal(t, len(content), 6000, "Content should be 6000 bytes long")

		// the final expected content should be:
		// [0, 1024): ****...
		// [1024, 2000): @@@@@...
		// [2000, 4000): ----------
		// [4000, 6000): %%%%...

		assert.Equal(t, string(content[:1024]), string(first[:1024]), "Bytes 0-1024 should match")
		assert.Equal(t, string(content[1024:2000]), string(third[:976]), "Bytes 1024-2000 should match")
		assert.Equal(t, string(content[2000:4000]), string(fourth[:2000]), "Bytes 2000-4000 should match")
		assert.Equal(t, string(content[4000:6000]), string(second[:2000]), "Bytes 4000-6000 should match")
	}
}

func TestReadFileStartingMidChunk(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	filename := "testfile_read_with_offset"
	ctx := context.Background()

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	// Write initial data - this will be our first chunk
	initialData := []byte("initial data for the file")
	err = mgr.WriteFile(ctx, filename, initialData, 0)
	require.NoError(t, err, "Failed to write initial data")

	// Create a Checkpoint to publish this Snapshot Layer
	err = mgr.Checkpoint(ctx, filename, "v1")
	require.NoError(t, err, "Failed to checkpoint")

	// Write more data at a later position - this will be our second chunk
	secondData := []byte("second chunk data")
	secondOffset := uint64(50) // Well beyond the first chunk
	err = mgr.WriteFile(ctx, filename, secondData, secondOffset)
	require.NoError(t, err, "Failed to write second data")

	// Now try to read starting from an offset that's in the middle of the first chunk
	// This should trigger the potential integer underflow in the bufferPos calculation
	readOffset := uint64(10) // After the start of the first chunk
	readSize := uint64(100)  // Long enough to include the second chunk

	// This read would potentially cause the out-of-bounds error if not handled correctly
	data, err := mgr.ReadFile(ctx, filename, readOffset, readSize)
	require.NoError(t, err, "ReadFile should not fail with offset in the middle of a chunk")

	// Verify we got the expected data (partial first chunk + second chunk)
	expectedFirstPart := initialData[readOffset:]
	expectedData := make([]byte, secondOffset+uint64(len(secondData))-readOffset)

	// Copy the expected partial first chunk
	copy(expectedData, expectedFirstPart)

	// The second chunk should start at offset 50 relative to the file start
	// But in our expectedData slice, it starts at (50 - readOffset)
	secondChunkStartInSlice := secondOffset - readOffset
	copy(expectedData[secondChunkStartInSlice:], secondData)

	// Verify we got what we expected
	assert.Equal(t, expectedData, data, "Retrieved data should match expected partial chunks")
}

func TestConcurrentWrites(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	filename := "testfile_concurrent_writes"
	ctx := context.Background()

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	wg := sync.WaitGroup{}
	wg.Add(2)

	barrier := sync.WaitGroup{}
	barrier.Add(1)

	go func() {
		defer wg.Done()
		barrier.Wait()
		mgr.WriteFile(ctx, filename, []byte("hello"), 0)
	}()

	go func() {
		defer wg.Done()
		barrier.Wait()
		mgr.WriteFile(ctx, filename, []byte("world"), 0)
	}()

	barrier.Done()
	wg.Wait()

	// Check the final content
	content, err := mgr.ReadFile(ctx, filename, 0, 5)
	require.NoError(t, err, "Failed to read file")

	if string(content) != "hello" && string(content) != "world" {
		t.Errorf("Expected content to be either 'hello' or 'world', got %s", string(content))
	}
}

func TestConcurrentReadWrite(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	filename := "testfile_concurrent_read_write"
	ctx := context.Background()

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	wg := sync.WaitGroup{}
	wg.Add(3)

	barrier := sync.WaitGroup{}
	barrier.Add(1)

	var content []byte

	go func() {
		defer wg.Done()
		barrier.Wait()
		mgr.WriteFile(ctx, filename, []byte("hello"), 0)
	}()

	go func() {
		defer wg.Done()
		barrier.Wait()
		mgr.WriteFile(ctx, filename, []byte("world"), 0)
	}()

	go func() {
		defer wg.Done()
		barrier.Wait()
		content, _ = mgr.ReadFile(ctx, filename, 0, 5)
	}()

	barrier.Done()
	wg.Wait()

	if string(content) != "hello" && string(content) != "world" && string(content) != "" {
		t.Fatalf("Content should be 'hello' or 'world' or '', got %s", string(content))
	}
}

func TestConcurrentCheckpoint(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	filename := "testfile_concurrent_checkpoint"
	ctx := context.Background()

	databaseFileID, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	// Write some data to the file
	err = mgr.WriteFile(ctx, filename, []byte("test data"), 0)
	require.NoError(t, err, "Failed to write data")

	wg := sync.WaitGroup{}
	wg.Add(2)

	barrier := sync.WaitGroup{}
	barrier.Add(1)

	go func() {
		defer wg.Done()
		barrier.Wait()
		assert.NoError(t, mgr.Checkpoint(ctx, filename, "v1"))
	}()

	go func() {
		defer wg.Done()
		barrier.Wait()
		assert.NoError(t, mgr.Checkpoint(ctx, filename, "v2"))
	}()

	barrier.Done()
	wg.Wait()

	// After concurrent checkpoints, we should have exactly one checkpoint
	db := quackfstest.SetupDB(t)
	defer db.Close()

	snapshotLayers, err := mgr.LoadSnapshotLayersByDatabaseFileID(ctx, databaseFileID)
	require.NoError(t, err, "Failed to load Snapshot Layers")
	assert.Equal(t, 1, len(snapshotLayers), "Should have 1 Snapshot Layer")

	// The Version Tag should be either v1 or v2
	assert.Contains(t, []string{"v1", "v2"}, snapshotLayers[0].Tag, "Snapshot Layer Version Tag should be either v1 or v2")
}

func TestPostCheckpointLowThenHighOverwritePreservesCommittedData(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	filename := "testfile_post_checkpoint_low_then_high_overwrite"
	ctx := context.Background()

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	committed := make([]byte, 64)
	for i := range committed {
		committed[i] = byte('a' + i%26)
	}
	require.NoError(t, mgr.WriteFile(ctx, filename, committed, 0), "Failed to write initial data")
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v1"), "Failed to checkpoint initial data")

	lowOffset := uint64(1)
	lowData := []byte("LOW")
	require.NoError(t, mgr.WriteFile(ctx, filename, lowData, lowOffset), "Failed to write low offset data")

	size, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get size after low offset write")
	require.Equal(t, uint64(len(committed)), size, "Size should not shrink after overwriting within committed file")

	highOffset := uint64(40)
	highData := []byte("HIGH")
	require.NoError(t, mgr.WriteFile(ctx, filename, highData, highOffset), "Failed to write high offset data")

	size, err = mgr.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get size after high offset write")
	require.Equal(t, uint64(len(committed)), size, "Size should remain the committed file size")

	expected := make([]byte, len(committed))
	copy(expected, committed)
	copy(expected[lowOffset:], lowData)
	copy(expected[highOffset:], highData)

	content, err := mgr.ReadFile(ctx, filename, 0, size)
	require.NoError(t, err, "Failed to read file content")
	require.Equal(t, expected, content, "Committed data between low and high writes should be preserved")

	require.NoError(t, mgr.Checkpoint(ctx, filename, "v2"), "Failed to checkpoint overwrites")

	contentAfterCheckpoint, err := mgr.ReadFile(ctx, filename, 0, size)
	require.NoError(t, err, "Failed to read content after checkpoint")
	require.Equal(t, expected, contentAfterCheckpoint, "Content should be readable after checkpoint")

	mgr2, cleanup2 := quackfstest.SetupStorageManager(t)
	defer cleanup2()

	sizeAfterRestart, err := mgr2.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get size after restart")
	require.Equal(t, uint64(len(expected)), sizeAfterRestart, "Size should persist after checkpoint")

	contentAfterRestart, err := mgr2.ReadFile(ctx, filename, 0, sizeAfterRestart)
	require.NoError(t, err, "Failed to read content after restart")
	require.Equal(t, expected, contentAfterRestart, "Content should persist after checkpoint")
}

func TestPostCheckpointWritePastEOFAfterNonZeroOffsetActiveWrite(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	filename := "testfile_post_checkpoint_sparse_after_active_write"
	ctx := context.Background()

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	committed := []byte("0123456789abcdef")
	require.NoError(t, mgr.WriteFile(ctx, filename, committed, 0), "Failed to write initial data")
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v1"), "Failed to checkpoint initial data")

	patchOffset := uint64(4)
	patch := []byte("PATCH")
	require.NoError(t, mgr.WriteFile(ctx, filename, patch, patchOffset), "Failed to write non-zero-offset data")

	pastEOFOffset := uint64(30)
	tail := []byte("tail")
	require.NoError(t, mgr.WriteFile(ctx, filename, tail, pastEOFOffset), "Failed to write past EOF")

	expected := make([]byte, pastEOFOffset+uint64(len(tail)))
	copy(expected, committed)
	copy(expected[patchOffset:], patch)
	copy(expected[pastEOFOffset:], tail)

	size, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get file size")
	require.Equal(t, uint64(len(expected)), size, "Size should extend to the end of the past-EOF write")

	content, err := mgr.ReadFile(ctx, filename, 0, size)
	require.NoError(t, err, "Failed to read sparse file content")
	require.Equal(t, expected, content, "Zero-filled gap and surrounded data should match")

	require.NoError(t, mgr.Checkpoint(ctx, filename, "v2"), "Failed to checkpoint sparse active writes")

	contentAfterCheckpoint, err := mgr.ReadFile(ctx, filename, 0, size)
	require.NoError(t, err, "Failed to read content after checkpoint")
	require.Equal(t, expected, contentAfterCheckpoint, "Sparse content should be readable after checkpoint")

	mgr2, cleanup2 := quackfstest.SetupStorageManager(t)
	defer cleanup2()

	sizeAfterRestart, err := mgr2.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get size after restart")
	require.Equal(t, uint64(len(expected)), sizeAfterRestart, "Size should persist after checkpoint")

	contentAfterRestart, err := mgr2.ReadFile(ctx, filename, 0, sizeAfterRestart)
	require.NoError(t, err, "Failed to read content after restart")
	require.Equal(t, expected, contentAfterRestart, "Sparse content should persist after checkpoint")
}

func TestCheckpointWithEmptyChunkAfterNonEmptyWrite(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	filename := "testfile_checkpoint_empty_chunk_after_write"
	ctx := context.Background()

	databaseFileID, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	data := []byte("hello world")
	require.NoError(t, mgr.WriteFile(ctx, filename, data, 0), "Failed to write initial data")
	require.NoError(t, mgr.WriteFile(ctx, filename, []byte{}, 5), "Failed to write empty data within EOF")
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v1"), "Failed to checkpoint data with empty chunk")

	db := quackfstest.SetupDB(t)
	defer db.Close()

	var emptyChunks int
	err = db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM chunks c
		JOIN layer_references fsl ON c.snapshot_layer_id = fsl.snapshot_layer_id
		WHERE fsl.database_file_id = $1 AND isempty(c.database_file_range)`, databaseFileID).Scan(&emptyChunks)
	require.NoError(t, err, "Failed to query persisted empty chunks")
	require.Equal(t, 1, emptyChunks, "Expected an empty file range chunk to be persisted")

	size, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get size after checkpoint with empty chunk")
	require.Equal(t, uint64(len(data)), size, "Empty chunk should not affect committed file size")

	suffix := []byte("!!!")
	require.NoError(t, mgr.WriteFile(ctx, filename, suffix, size), "Failed to write after checkpoint with empty chunk")

	expected := append(append([]byte{}, data...), suffix...)
	newSize, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get updated size")
	require.Equal(t, uint64(len(expected)), newSize, "Size should include data written after empty chunk checkpoint")

	content, err := mgr.ReadFile(ctx, filename, 0, newSize)
	require.NoError(t, err, "Failed to read content after empty chunk checkpoint")
	require.Equal(t, expected, content, "Content should be intact after empty chunk checkpoint")

	require.NoError(t, mgr.Checkpoint(ctx, filename, "v2"), "Failed to checkpoint subsequent write")

	mgr2, cleanup2 := quackfstest.SetupStorageManager(t)
	defer cleanup2()

	sizeAfterRestart, err := mgr2.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get size after restart")
	require.Equal(t, uint64(len(expected)), sizeAfterRestart, "Size should persist after restart")

	contentAfterRestart, err := mgr2.ReadFile(ctx, filename, 0, sizeAfterRestart)
	require.NoError(t, err, "Failed to read content after restart")
	require.Equal(t, expected, contentAfterRestart, "Content should persist after restart")
}

func TestConcurrentSizeOfWriteFileAndCheckpoint(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	filename := "testfile_concurrent_size_write_checkpoint"
	ctx := context.Background()

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	data := []byte("hello")
	require.NoError(t, mgr.WriteFile(ctx, filename, data, 0), "Failed to write initial data")

	errs := make(chan error, 3)
	var wg sync.WaitGroup
	start := make(chan struct{})

	wg.Add(3)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 50; i++ {
			if err := mgr.WriteFile(ctx, filename, data, 0); err != nil {
				errs <- fmt.Errorf("WriteFile: %w", err)
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 20; i++ {
			if err := mgr.Checkpoint(ctx, filename, fmt.Sprintf("v-%d", i)); err != nil {
				errs <- fmt.Errorf("Checkpoint: %w", err)
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 100; i++ {
			size, err := mgr.SizeOf(ctx, filename)
			if err != nil {
				errs <- fmt.Errorf("SizeOf: %w", err)
				return
			}
			if size != uint64(len(data)) {
				errs <- fmt.Errorf("SizeOf returned %d, want %d", size, len(data))
				return
			}
		}
	}()

	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}

	size, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err, "Failed to get final size")
	require.Equal(t, uint64(len(data)), size, "Final size should match written data")

	content, err := mgr.ReadFile(ctx, filename, 0, size)
	require.NoError(t, err, "Failed to read final content")
	require.Equal(t, data, content, "Final content should match written data")
}

func getVersionTagIDByDatabaseFileAndTag(t *testing.T, ctx context.Context, db *sql.DB, databaseFileID uint64, tag string) int64 {
	query := `
SELECT v.id
FROM version_tags v
JOIN snapshot_layers sl ON sl.version_tag_id = v.id
JOIN layer_references fsl ON fsl.snapshot_layer_id = sl.id
WHERE fsl.database_file_id = $1 AND v.tag = $2;`
	var versionTagID int64
	err := db.QueryRowContext(ctx, query, databaseFileID, tag).Scan(&versionTagID)
	if err != nil {
		if err == sql.ErrNoRows {
			return 0
		}
		t.Fatalf("Failed to get version ID for file %d and tag %s: %v", databaseFileID, tag, err)
	}

	return versionTagID
}

func getVersionTagByID(t *testing.T, ctx context.Context, db *sql.DB, id int64) string {
	query := `SELECT tag FROM version_tags WHERE id = $1;`
	var tag string
	err := db.QueryRowContext(ctx, query, id).Scan(&tag)
	if err != nil {
		if err == sql.ErrNoRows {
			return ""
		}
		t.Fatalf("Failed to get Version Tag for ID %d: %v", id, err)
	}

	return tag
}

func TestHeadReadOnlyMode(t *testing.T) {
	// Skip test if no database connection is available
	connStr := os.Getenv("POSTGRES_TEST_CONN")
	if connStr == "" {
		t.Skip("Skipping test: POSTGRES_TEST_CONN environment variable not set")
	}

	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	// Create a test file
	filename := "testfile_readonly_mode"
	ctx := context.Background()

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err, "Failed to insert file")

	// Write some data
	content := []byte("Initial content")
	err = mgr.WriteFile(ctx, filename, content, 0)
	require.NoError(t, err, "Failed to write initial content")

	// Checkpoint
	err = mgr.Checkpoint(ctx, filename, "v1")
	require.NoError(t, err, "Failed to checkpoint")

	// Set Head to a Snapshot
	err = mgr.SetHead(ctx, filename, "v1")
	require.NoError(t, err, "Failed to set Head")

	// Verify we can read the content
	readContent, err := mgr.ReadFile(ctx, filename, 0, 100)
	require.NoError(t, err, "Reading should succeed in read-only mode")
	assert.Equal(t, content, readContent, "Content should match")

	// Try to write - should fail due to read-only mode
	err = mgr.WriteFile(ctx, filename, []byte("New content"), 0)
	require.Error(t, err, "Writing should fail when Head is set")
	var writeReadOnlyErr *types.ReadOnlyError
	require.ErrorAs(t, err, &writeReadOnlyErr, "Write to Head-pinned file should return a typed read-only error")

	// Try to checkpoint - should fail due to read-only mode
	err = mgr.Checkpoint(ctx, filename, "v2")
	require.Error(t, err, "Checkpointing should fail when Head is set")
	var checkpointReadOnlyErr *types.ReadOnlyError
	require.ErrorAs(t, err, &checkpointReadOnlyErr, "Checkpoint of Head-pinned file should return a typed read-only error")

	// Remove Head to restore write access
	err = mgr.DeleteHead(ctx, filename)
	require.NoError(t, err, "Failed to delete Head")

	// Now writing should work
	newContent := []byte("New content after Head removal")
	err = mgr.WriteFile(ctx, filename, newContent, 0)
	require.NoError(t, err, "Writing should succeed after Head is removed")

	// Verify the new content is visible
	readNewContent, err := mgr.ReadFile(ctx, filename, 0, 100)
	require.NoError(t, err, "Reading should succeed after Head is removed")
	assert.Equal(t, newContent, readNewContent, "New content should be visible")
}

func TestCheckpointRejectsDuplicateTagWithinFile(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	filename := "testfile_duplicate_tag.duckdb"

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)

	err = mgr.WriteFile(ctx, filename, []byte("first"), 0)
	require.NoError(t, err)
	err = mgr.Checkpoint(ctx, filename, "v1")
	require.NoError(t, err)

	err = mgr.WriteFile(ctx, filename, []byte("second"), 5)
	require.NoError(t, err)
	err = mgr.Checkpoint(ctx, filename, "v1")
	require.Error(t, err, "duplicate Version Tag within the same Database File should be rejected")
	assert.Contains(t, err.Error(), "already exists")

	versionTags, err := mgr.GetVersionTags(ctx, filename)
	require.NoError(t, err)
	require.Len(t, versionTags, 1)
	assert.Equal(t, "v1", versionTags[0].Tag)

	db := quackfstest.SetupDB(t)
	defer db.Close()

	var snapshotLayerCount, versionCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM snapshot_layers`).Scan(&snapshotLayerCount))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM version_tags`).Scan(&versionCount))
	assert.Equal(t, 1, snapshotLayerCount, "failed Checkpoint must not leave a Snapshot Layer behind")
	assert.Equal(t, 1, versionCount, "failed Checkpoint must not leave a Version Tag behind")
}

func TestDifferentFilesCanReuseVersionTag(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	fileA := "testfile_tag_reuse_a.duckdb"
	fileB := "testfile_tag_reuse_b.duckdb"

	databaseFileID, err := mgr.InsertDatabaseFile(ctx, fileA)
	require.NoError(t, err)
	err = mgr.WriteFile(ctx, fileA, []byte("content a"), 0)
	require.NoError(t, err)
	err = mgr.Checkpoint(ctx, fileA, "v1")
	require.NoError(t, err)

	databaseFileIDB, err := mgr.InsertDatabaseFile(ctx, fileB)
	require.NoError(t, err)
	err = mgr.WriteFile(ctx, fileB, []byte("content b"), 0)
	require.NoError(t, err)
	err = mgr.Checkpoint(ctx, fileB, "v1")
	require.NoError(t, err)

	snapshotLayersA, err := mgr.LoadSnapshotLayersByDatabaseFileID(ctx, databaseFileID)
	require.NoError(t, err)
	require.Len(t, snapshotLayersA, 1)

	snapshotLayersB, err := mgr.LoadSnapshotLayersByDatabaseFileID(ctx, databaseFileIDB)
	require.NoError(t, err)
	require.Len(t, snapshotLayersB, 1)

	assert.Equal(t, "v1", snapshotLayersA[0].Tag)
	assert.Equal(t, "v1", snapshotLayersB[0].Tag)
	assert.NotEqual(t, snapshotLayersA[0].ID, snapshotLayersB[0].ID)
	assert.NotEqual(t, snapshotLayersA[0].VersionTagID, snapshotLayersB[0].VersionTagID)

	db := quackfstest.SetupDB(t)
	defer db.Close()

	for _, tc := range []struct {
		databaseFileID  uint64
		snapshotLayerID uint64
	}{
		{databaseFileID, snapshotLayersA[0].ID},
		{databaseFileIDB, snapshotLayersB[0].ID},
	} {
		var count int
		err := db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM layer_references WHERE database_file_id = $1 AND snapshot_layer_id = $2`,
			tc.databaseFileID, tc.snapshotLayerID,
		).Scan(&count)
		require.NoError(t, err)
		assert.Equal(t, 1, count, "Checkpoint must add the Layer Reference to its Database File")
	}
}

func TestCheckpointObjectKeyIsSnapshotLayerScoped(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	filename := "unique_filename_not_in_key.duckdb"
	databaseFileID, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)

	err = mgr.WriteFile(ctx, filename, []byte("Snapshot Layer data"), 0)
	require.NoError(t, err)
	err = mgr.Checkpoint(ctx, filename, "v1")
	require.NoError(t, err)

	snapshotLayers, err := mgr.LoadSnapshotLayersByDatabaseFileID(ctx, databaseFileID)
	require.NoError(t, err)
	require.Len(t, snapshotLayers, 1)

	objectKey := snapshotLayers[0].ObjectKey
	assert.True(t, strings.HasPrefix(objectKey, "snapshot_layers/"), objectKey)
	_, err = uuid.Parse(strings.TrimPrefix(objectKey, "snapshot_layers/"))
	require.NoError(t, err, "object key must contain the Reservation ID")
	assert.False(t, strings.Contains(objectKey, filename), "object key must not contain the source filename")
	assert.False(t, strings.Contains(objectKey, "unique_filename_not_in_key"))
}

func TestGetVersionTagsNewestFirstSnapshotLayerOrder(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	filename := "testfile_version_order.duckdb"

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)

	for i, tag := range []string{"v1", "v2", "v3"} {
		err = mgr.WriteFile(ctx, filename, []byte(tag), uint64(i*2))
		require.NoError(t, err)
		err = mgr.Checkpoint(ctx, filename, tag)
		require.NoError(t, err)
	}

	// Force identical timestamps to prove ordering comes from Snapshot Layer order.
	db := quackfstest.SetupDB(t)
	defer db.Close()
	_, err = db.ExecContext(ctx, `UPDATE version_tags SET created_at = TIMESTAMP '2020-01-01 00:00:00'`)
	require.NoError(t, err)

	versionTags, err := mgr.GetVersionTags(ctx, filename)
	require.NoError(t, err)
	require.Len(t, versionTags, 3)
	assert.Equal(t, []string{"v3", "v2", "v1"}, []string{versionTags[0].Tag, versionTags[1].Tag, versionTags[2].Tag})
}

func TestSetupStorageManagerCleanupRemovesAllTables(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	cleanupCalled := false
	t.Cleanup(func() {
		if !cleanupCalled {
			cleanup()
		}
	})

	ctx := context.Background()
	filename := "testfile_cleanup.duckdb"

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)
	err = mgr.WriteFile(ctx, filename, []byte("cleanup data"), 0)
	require.NoError(t, err)
	err = mgr.Checkpoint(ctx, filename, "v1")
	require.NoError(t, err)
	err = mgr.SetHead(ctx, filename, "v1")
	require.NoError(t, err)

	cleanupCalled = true
	cleanup()

	db := quackfstest.SetupDB(t)
	defer db.Close()
	for _, table := range []string{"heads", "layer_references", "chunks", "snapshot_layers", "version_tags", "database_files"} {
		var count int
		err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count)
		require.NoError(t, err)
		assert.Equal(t, 0, count, "table %s should be empty after cleanup", table)
	}
}

func TestConcurrentCheckpointRejectsDuplicateTagAcrossManagers(t *testing.T) {
	mgrA, cleanupA := quackfstest.SetupStorageManager(t)
	defer cleanupA()
	mgrB, cleanupB := quackfstest.SetupStorageManager(t)
	defer cleanupB()

	ctx := context.Background()
	filename := "testfile_concurrent_duplicate_tag.duckdb"

	databaseFileID, err := mgrA.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)
	require.NoError(t, mgrA.WriteFile(ctx, filename, []byte("from manager a"), 0))
	require.NoError(t, mgrB.WriteFile(ctx, filename, []byte("from manager b"), 0))

	start := make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		<-start
		errs <- mgrA.Checkpoint(ctx, filename, "v1")
	}()
	go func() {
		<-start
		errs <- mgrB.Checkpoint(ctx, filename, "v1")
	}()
	close(start)

	firstErr, secondErr := <-errs, <-errs
	var duplicateErr error
	switch {
	case firstErr == nil && secondErr != nil:
		duplicateErr = secondErr
	case secondErr == nil && firstErr != nil:
		duplicateErr = firstErr
	default:
		t.Fatalf("expected exactly one successful checkpoint and one duplicate error, got %v and %v", firstErr, secondErr)
	}
	assert.Contains(t, duplicateErr.Error(), "already exists")

	snapshotLayers, err := mgrA.LoadSnapshotLayersByDatabaseFileID(ctx, databaseFileID)
	require.NoError(t, err)
	require.Len(t, snapshotLayers, 1)

	versionTags, err := mgrA.GetVersionTags(ctx, filename)
	require.NoError(t, err)
	require.Len(t, versionTags, 1)

	db := quackfstest.SetupDB(t)
	defer db.Close()
	for _, table := range []string{"snapshot_layers", "version_tags", "layer_references"} {
		var count int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count))
		assert.Equal(t, 1, count, "table %s should contain only the winning checkpoint", table)
	}
}

func TestConcurrentCheckpointAllowsSameTagAcrossFiles(t *testing.T) {
	mgrA, cleanupA := quackfstest.SetupStorageManager(t)
	defer cleanupA()
	mgrB, cleanupB := quackfstest.SetupStorageManager(t)
	defer cleanupB()

	ctx := context.Background()
	fileA := "testfile_concurrent_tag_a.duckdb"
	fileB := "testfile_concurrent_tag_b.duckdb"

	_, err := mgrA.InsertDatabaseFile(ctx, fileA)
	require.NoError(t, err)
	_, err = mgrA.InsertDatabaseFile(ctx, fileB)
	require.NoError(t, err)
	require.NoError(t, mgrA.WriteFile(ctx, fileA, []byte("content a"), 0))
	require.NoError(t, mgrB.WriteFile(ctx, fileB, []byte("content b"), 0))

	start := make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		<-start
		errs <- mgrA.Checkpoint(ctx, fileA, "v1")
	}()
	go func() {
		<-start
		errs <- mgrB.Checkpoint(ctx, fileB, "v1")
	}()
	close(start)

	require.NoError(t, <-errs)
	require.NoError(t, <-errs)

	versionsA, err := mgrA.GetVersionTags(ctx, fileA)
	require.NoError(t, err)
	require.Len(t, versionsA, 1)
	assert.Equal(t, "v1", versionsA[0].Tag)

	versionsB, err := mgrA.GetVersionTags(ctx, fileB)
	require.NoError(t, err)
	require.Len(t, versionsB, 1)
	assert.Equal(t, "v1", versionsB[0].Tag)
	assert.NotEqual(t, versionsA[0].ID, versionsB[0].ID)
}

func TestTimeTravelWithSnapshotLayerIDAboveInt32Max(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	filename := "testfile_high_snapshot_layer_id.duckdb"
	data := []byte("old-data")

	databaseFileID, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)
	require.NoError(t, mgr.WriteFile(ctx, filename, data, 0))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v1"))

	snapshotLayers, err := mgr.LoadSnapshotLayersByDatabaseFileID(ctx, databaseFileID)
	require.NoError(t, err)
	require.Len(t, snapshotLayers, 1)
	oldSnapshotLayerID := snapshotLayers[0].ID

	const highSnapshotLayerID uint64 = 3_000_000_000
	require.Greater(t, highSnapshotLayerID, uint64(1<<31-1))

	db := quackfstest.SetupDB(t)
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `DELETE FROM layer_references WHERE database_file_id = $1 AND snapshot_layer_id = $2`, databaseFileID, oldSnapshotLayerID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `DELETE FROM chunks WHERE snapshot_layer_id = $1`, oldSnapshotLayerID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `UPDATE snapshot_layers SET id = $1 WHERE id = $2`, highSnapshotLayerID, oldSnapshotLayerID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO layer_references (database_file_id, snapshot_layer_id) VALUES ($1, $2)`, databaseFileID, highSnapshotLayerID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx,
		`INSERT INTO chunks (snapshot_layer_id, snapshot_layer_range, database_file_range) VALUES ($1, $2::INT8RANGE, $3::INT8RANGE)`,
		highSnapshotLayerID, fmt.Sprintf("[0,%d)", len(data)), fmt.Sprintf("[0,%d)", len(data)),
	)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	require.NoError(t, mgr.SetHead(ctx, filename, "v1"))
	got, err := mgr.ReadFile(ctx, filename, 0, uint64(len(data)))
	require.NoError(t, err)
	assert.Equal(t, data, got, "time travel should read a Snapshot Layer with ID above INT32_MAX")
}

func TestTimeTravelShrinksSizeToHeadSnapshot(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	filename := "testfile_time_travel_shrink.duckdb"

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)

	v1Data := []byte("short-v1")
	require.NoError(t, mgr.WriteFile(ctx, filename, v1Data, 0))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v1"))

	v2Data := []byte(strings.Repeat("b", 64))
	require.NoError(t, mgr.WriteFile(ctx, filename, v2Data, 0))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v2"))

	size, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, uint64(len(v2Data)), size, "latest size should match v2")

	require.NoError(t, mgr.SetHead(ctx, filename, "v1"))

	size, err = mgr.SizeOf(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, uint64(len(v1Data)), size, "time-traveled size should shrink to v1 size")

	content, err := mgr.ReadFile(ctx, filename, 0, size)
	require.NoError(t, err)
	require.Equal(t, v1Data, content)
}

func TestReadPastTimeTraveledEOFReturnsEmpty(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	filename := "testfile_time_travel_past_eof.duckdb"

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)

	v1Data := []byte("old-version-tag-data")
	require.NoError(t, mgr.WriteFile(ctx, filename, v1Data, 0))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v1"))

	v2Data := []byte(strings.Repeat("n", 128))
	require.NoError(t, mgr.WriteFile(ctx, filename, v2Data, 0))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v2"))

	require.NoError(t, mgr.SetHead(ctx, filename, "v1"))

	atEOF, err := mgr.ReadFile(ctx, filename, uint64(len(v1Data)), 32)
	require.NoError(t, err)
	assert.Empty(t, atEOF, "reading exactly at time-traveled EOF should return empty data")

	pastEOF, err := mgr.ReadFile(ctx, filename, uint64(len(v1Data))+50, 32)
	require.NoError(t, err)
	assert.Empty(t, pastEOF, "reading past time-traveled EOF should return empty data")

	distantEOF, err := mgr.ReadFile(ctx, filename, math.MaxInt64, 1)
	require.NoError(t, err)
	assert.Empty(t, distantEOF)

	wideRead, err := mgr.ReadFile(ctx, filename, 4, math.MaxUint64)
	require.NoError(t, err)
	assert.Equal(t, v1Data[4:], wideRead)

	partial, err := mgr.ReadFile(ctx, filename, 4, 100)
	require.NoError(t, err)
	assert.Equal(t, v1Data[4:], partial, "reading within time-traveled EOF should return remaining bytes")
}

func TestSizeOfWithHeadIgnoresActiveSnapshotLayerAndRestoresAfterDeleteHead(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	filename := "testfile_time_travel_active_snapshot_layer.duckdb"

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)

	v1Data := []byte("v1-data")
	require.NoError(t, mgr.WriteFile(ctx, filename, v1Data, 0))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v1"))

	v2Data := []byte("v2-data-longer")
	require.NoError(t, mgr.WriteFile(ctx, filename, v2Data, 0))
	require.NoError(t, mgr.Checkpoint(ctx, filename, "v2"))

	activeSnapshotLayerData := []byte(strings.Repeat("A", 40))
	require.NoError(t, mgr.WriteFile(ctx, filename, activeSnapshotLayerData, 0))

	size, err := mgr.SizeOf(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, uint64(len(activeSnapshotLayerData)), size, "size should include uncommitted Active Snapshot Layer")

	require.NoError(t, mgr.SetHead(ctx, filename, "v1"))

	size, err = mgr.SizeOf(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, uint64(len(v1Data)), size, "size with Head should ignore newer committed Snapshot Layers and the Active Snapshot Layer")

	content, err := mgr.ReadFile(ctx, filename, 0, size)
	require.NoError(t, err)
	require.Equal(t, v1Data, content)

	require.NoError(t, mgr.DeleteHead(ctx, filename))

	size, err = mgr.SizeOf(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, uint64(len(activeSnapshotLayerData)), size, "deleting Head should restore full file size")

	content, err = mgr.ReadFile(ctx, filename, 0, size)
	require.NoError(t, err)
	require.Equal(t, activeSnapshotLayerData, content)
}

func TestHeadLookupDatabaseErrorsSurfaceOnReadsAndWrites(t *testing.T) {
	mgr, cleanup := quackfstest.SetupStorageManager(t)
	defer cleanup()

	ctx := context.Background()
	filename := "testfile_head_lookup_error.duckdb"

	_, err := mgr.InsertDatabaseFile(ctx, filename)
	require.NoError(t, err)
	require.NoError(t, mgr.WriteFile(ctx, filename, []byte("data"), 0))

	db := quackfstest.SetupDB(t)
	defer db.Close()

	_, err = db.ExecContext(ctx, `ALTER TABLE heads RENAME TO heads_error_test`)
	require.NoError(t, err)
	defer func() {
		_, err := db.ExecContext(ctx, `ALTER TABLE heads_error_test RENAME TO heads`)
		require.NoError(t, err)
	}()

	_, err = mgr.ReadFile(ctx, filename, 0, 4)
	require.Error(t, err, "read should surface Head lookup failures")
	assert.Contains(t, err.Error(), "Head")

	err = mgr.WriteFile(ctx, filename, []byte("new"), 0)
	require.Error(t, err, "write should surface Head lookup failures")
	assert.Contains(t, err.Error(), "Head")

	_, err = mgr.SizeOf(ctx, filename)
	require.Error(t, err, "size lookup should surface Head lookup failures")
	assert.Contains(t, err.Error(), "Head")
}
