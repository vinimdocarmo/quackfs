package storage_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/internal/storage/wal"
)

func TestIsValidDatabaseFilename(t *testing.T) {
	maxBoundary := strings.Repeat("a", storage.MaxCloneTargetBytes-len(".duckdb")) + ".duckdb"
	overBoundary := strings.Repeat("a", storage.MaxCloneTargetBytes-len(".duckdb")+1) + ".duckdb"

	tests := []struct {
		name     string
		filename string
		want     bool
	}{
		{"simple database", "clone.duckdb", true},
		{"nested dots", "my.clone.duckdb", true},
		{"leading space", " leading.duckdb", true},
		{"max boundary 251 bytes", maxBoundary, true},
		{"over boundary 252 bytes", overBoundary, false},
		{"multibyte within limit", strings.Repeat("é", 122) + ".duckdb", true},
		{"multibyte over limit by bytes", strings.Repeat("é", 123) + ".duckdb", false},
		{"truly overlong", strings.Repeat("a", 1024) + ".duckdb", false},
		{"empty", "", false},
		{"trailing whitespace", "clone.duckdb ", false},
		{"wal suffix", "clone.duckdb.wal", false},
		{"legacy wal name", "duckdb.wal", false},
		{"legacy bare tmp name", "tmp", false},
		{"legacy bare duckdb name", "duckdb", false},
		{"forward slash", "dir/clone.duckdb", false},
		{"backslash", `dir\clone.duckdb`, false},
		{"nul byte", "bad\x00.duckdb", false},
		{"hidden", ".clone.duckdb", false},
		{"hidden suffix only", ".duckdb", false},
		{"wrong extension", "clone.txt", false},
		{"no extension", "clone", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, storage.IsValidDatabaseFilename(tc.filename))
		})
	}
}

func TestCloneTargetCompanionWALAndLegacyFUSENames(t *testing.T) {
	const target = " leading.duckdb"
	assert.True(t, storage.IsValidDatabaseFilename(target))

	walName := target + ".wal"
	assert.True(t, storage.IsValidFileName(walName))
	assert.True(t, wal.IsWALFile(walName))

	// The general FUSE whitelist remains unchanged for legacy files.
	for _, legacyName := range []string{"tmp", "duckdb", "duckdb.wal"} {
		assert.True(t, storage.IsValidFileName(legacyName), legacyName)
		assert.False(t, storage.IsValidDatabaseFilename(legacyName), legacyName)
	}
}
