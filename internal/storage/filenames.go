package storage

import (
	"fmt"
	"strings"
)

const (
	// maxFilenameComponentBytes is the filename component limit used by the
	// Linux filesystems in the Dev Container and production environments.
	maxFilenameComponentBytes = 255
	// walSuffixBytes is the byte length of DuckDB's companion ".wal" suffix.
	walSuffixBytes = len(".wal")

	// MaxCloneTargetBytes is the maximum byte length of a clone target.
	// DuckDB opens a companion WAL file named <target>.wal, so the target must
	// fit both itself and the 4-byte ".wal" suffix within the 255-byte
	// filesystem filename component limit (255 - 4 = 251).
	MaxCloneTargetBytes = maxFilenameComponentBytes - walSuffixBytes
)

// IsValidFileName reports whether filename follows the legacy FUSE filesystem
// naming rules for database and WAL files. This intentionally keeps accepting
// bare names like "tmp", "duckdb", and "duckdb.wal" for existing files.
func IsValidFileName(filename string) bool {
	return filename == "duckdb.wal" || filename == "duckdb" || filename == "tmp" ||
		(len(filename) > 0 && filename[0] != '.' && (strings.HasSuffix(filename, ".duckdb") ||
			strings.HasSuffix(filename, ".duckdb.wal")))
}

// IsValidDatabaseFilename reports whether filename can be used as the target
// of a writable database clone. It is stricter than IsValidFileName: the target
// must be a non-hidden .duckdb basename whose companion .wal fits within the
// filesystem filename component limit, and must not contain path separators or
// NUL bytes. Spaces, including leading spaces, are preserved verbatim.
func IsValidDatabaseFilename(filename string) bool {
	if len(filename) == 0 || len(filename) > MaxCloneTargetBytes {
		return false
	}
	if strings.ContainsRune(filename, '\x00') {
		return false
	}
	if strings.ContainsAny(filename, `/\`) {
		return false
	}
	if strings.HasPrefix(filename, ".") || !strings.HasSuffix(filename, ".duckdb") {
		return false
	}
	return IsValidFileName(filename)
}

// ValidateDatabaseFilename returns a descriptive error when filename cannot be
// used as a writable clone target.
func ValidateDatabaseFilename(filename string) error {
	if IsValidDatabaseFilename(filename) {
		return nil
	}
	return fmt.Errorf(
		"Invalid target filename %q: must be a non-hidden .duckdb filename of at most %d bytes without path separators or NUL bytes",
		filename,
		MaxCloneTargetBytes,
	)
}
