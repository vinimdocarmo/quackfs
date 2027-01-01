package wal

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/log"
)

type databaseStore interface {
	CheckpointWALWithFingerprint(ctx context.Context, dbFilename string, fingerprint *[sha256.Size]byte) error
	ClearWALGeneration(ctx context.Context, dbFilename string) error
	CheckWALWritable(ctx context.Context, dbFilename string) error
	WithWritableWAL(ctx context.Context, dbFilename string, mutate func() error) error
}

// WALManager handles operations for DuckDB WAL (Write-Ahead Log) Files.
// It provides functionality to read, write, and manage WAL Files on the filesystem.
type WALManager struct {
	walPath string        // Path where WAL Files are stored
	log     *log.Logger   // Logger for WAL operations
	mgr     databaseStore // Storage for the associated Database File
	mu      sync.RWMutex  // Mutex to protect concurrent operations

	// A nil fingerprint means the WAL File could not be read after the failed removal.
	failedRemovals map[string]*[sha256.Size]byte
}

func NewWALManager(walPath string, mgr databaseStore, logger *log.Logger) *WALManager {
	walLog := logger.With()
	walLog.SetPrefix("📝 WAL")

	return &WALManager{
		walPath:        walPath,
		log:            walLog,
		mgr:            mgr,
		failedRemovals: make(map[string]*[sha256.Size]byte),
	}
}

func IsLegacyDatabaseFile(filename string) bool {
	return filename == "duckdb" || filename == "tmp"
}

func IsWALFile(filename string) bool {
	if strings.HasSuffix(filename, ".duckdb.wal") {
		return true
	}
	return strings.HasSuffix(filename, ".wal") && IsLegacyDatabaseFile(strings.TrimSuffix(filename, ".wal"))
}

func (wm *WALManager) GetDatabaseFilename(walFilename string) string {
	return strings.TrimSuffix(walFilename, ".wal")
}

func (wm *WALManager) CheckWritable(ctx context.Context, walFilename string) error {
	return wm.mgr.CheckWALWritable(ctx, wm.GetDatabaseFilename(walFilename))
}

func (wm *WALManager) GetFilePath(filename string) string {
	return filepath.Join(wm.walPath, filename)
}

func (wm *WALManager) GetFileSize(filename string) (uint64, error) {
	wm.mu.RLock()
	defer wm.mu.RUnlock()

	filePath := wm.GetFilePath(filename)

	fileInfo, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}

	return uint64(fileInfo.Size()), nil
}

func (wm *WALManager) GetModTime(filename string) (time.Time, error) {
	wm.mu.RLock()
	defer wm.mu.RUnlock()

	filePath := wm.GetFilePath(filename)

	fileInfo, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return time.Time{}, nil
		}
		return time.Time{}, err
	}

	return fileInfo.ModTime(), nil
}

func (wm *WALManager) Create(ctx context.Context, filename string) error {
	wm.mu.Lock()
	defer wm.mu.Unlock()

	if !IsWALFile(filename) {
		return fmt.Errorf("invalid WAL File name: %s", filename)
	}

	filePath := wm.GetFilePath(filename)

	return wm.mgr.WithWritableWAL(ctx, wm.GetDatabaseFilename(filename), func() error {
		dir := filepath.Dir(filePath)
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create directory for WAL File: %w", err)
		}

		file, err := os.OpenFile(filePath, os.O_RDWR|os.O_CREATE, 0644)
		if err != nil {
			return fmt.Errorf("failed to create WAL File: %w", err)
		}
		defer file.Close()

		wm.log.Debug("Created WAL File", "filename", filename)
		return nil
	})
}

func (wm *WALManager) Exists(filename string) (bool, error) {
	wm.mu.RLock()
	defer wm.mu.RUnlock()

	filePath := wm.GetFilePath(filename)

	_, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}

	return true, nil
}

func (wm *WALManager) ListWALFiles() ([]string, error) {
	wm.mu.RLock()
	defer wm.mu.RUnlock()

	// Ensure the directory exists
	if err := os.MkdirAll(wm.walPath, 0755); err != nil {
		return nil, fmt.Errorf("failed to ensure WAL directory exists: %w", err)
	}

	entries, err := os.ReadDir(wm.walPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read WAL directory: %w", err)
	}

	var walFiles []string
	for _, entry := range entries {
		if !entry.IsDir() && IsWALFile(entry.Name()) {
			walFiles = append(walFiles, entry.Name())
		}
	}

	return walFiles, nil
}

func (wm *WALManager) Read(filename string, offset uint64, size uint64) ([]byte, error) {
	wm.mu.RLock()
	defer wm.mu.RUnlock()

	if !IsWALFile(filename) {
		return nil, fmt.Errorf("invalid WAL File name: %s", filename)
	}

	filePath := wm.GetFilePath(filename)

	file, err := os.Open(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return []byte{}, nil
		}
		return nil, fmt.Errorf("failed to open WAL File: %w", err)
	}
	defer file.Close()

	data := make([]byte, size)

	_, err = file.Seek(int64(offset), 0)
	if err != nil {
		return nil, fmt.Errorf("failed to seek in WAL File: %w", err)
	}

	n, err := file.Read(data)
	if err != nil && err.Error() != "EOF" {
		return nil, fmt.Errorf("failed to read from WAL File: %w", err)
	}

	wm.log.Debug("Read from WAL File", "filename", filename, "offset", offset, "bytesRead", n)
	return data[:n], nil
}

// Write writes data to a WAL File at the specified offset
func (wm *WALManager) Write(ctx context.Context, filename string, data []byte, offset uint64) (int, error) {
	wm.mu.Lock()
	defer wm.mu.Unlock()

	if !IsWALFile(filename) {
		return 0, fmt.Errorf("invalid WAL File name: %s", filename)
	}

	filePath := wm.GetFilePath(filename)

	var written int
	err := wm.mgr.WithWritableWAL(ctx, wm.GetDatabaseFilename(filename), func() error {
		file, err := os.OpenFile(filePath, os.O_RDWR|os.O_CREATE, 0644)
		if err != nil {
			return fmt.Errorf("failed to open WAL File for writing: %w", err)
		}
		defer file.Close()

		if _, err := file.Seek(int64(offset), 0); err != nil {
			return fmt.Errorf("failed to seek in WAL File: %w", err)
		}

		n, err := file.Write(data)
		if err != nil {
			return fmt.Errorf("failed to write to WAL File: %w", err)
		}
		written = n
		return nil
	})
	if err != nil {
		return 0, err
	}

	wm.log.Debug("Wrote to WAL File", "filename", filename, "offset", offset, "bytesWritten", written)
	return written, nil
}

// Remove removes a WAL File and Checkpoints its associated Database File.
func (wm *WALManager) Remove(ctx context.Context, filename string) error {
	wm.mu.Lock()
	defer wm.mu.Unlock()

	if !IsWALFile(filename) {
		return fmt.Errorf("invalid WAL File name: %s", filename)
	}
	databaseFilename := wm.GetDatabaseFilename(filename)
	if err := wm.mgr.CheckWALWritable(ctx, databaseFilename); err != nil {
		return err
	}

	filePath := wm.GetFilePath(filename)
	baseline, retry := wm.failedRemovals[filePath]
	fingerprint, fingerprintErr := fingerprintWAL(filePath)
	if retry {
		if baseline == nil {
			return fmt.Errorf("cannot retry removal of WAL File %s: contents at first failure are unknown", filename)
		}
		if fingerprintErr != nil {
			return fmt.Errorf("cannot read WAL File %s for removal retry: %w", filename, fingerprintErr)
		}
		if *fingerprint != *baseline {
			return fmt.Errorf("cannot retry removal of WAL File %s: contents changed after failed removal", filename)
		}
	} else if fingerprintErr != nil && !os.IsNotExist(fingerprintErr) {
		return fmt.Errorf("cannot read WAL File %s for removal: %w", filename, fingerprintErr)
	}

	if err := wm.mgr.CheckpointWALWithFingerprint(ctx, databaseFilename, fingerprint); err != nil {
		if !retry {
			wm.recordFailedRemoval(filePath)
		}
		wm.log.Error("Failed to Checkpoint Database File", "databaseFilename", databaseFilename, "error", err)
		return fmt.Errorf("failed to Checkpoint Database File: %w", err)
	}

	if err := os.Remove(filePath); err != nil {
		if !retry && !os.IsNotExist(err) {
			wm.recordFailedRemoval(filePath)
		}
		wm.log.Error("Failed to delete WAL File", "filename", filename, "error", err)
		return err
	}
	delete(wm.failedRemovals, filePath)

	if err := wm.mgr.ClearWALGeneration(ctx, databaseFilename); err != nil {
		wm.log.Error("Failed to clear WAL Generation", "databaseFilename", databaseFilename, "error", err)
		return fmt.Errorf("failed to clear WAL Generation: %w", err)
	}

	wm.log.Info("WAL File removed successfully", "filename", filename)
	return nil
}

// recordFailedRemoval captures the first failure's contents with wm.mu held.
func (wm *WALManager) recordFailedRemoval(filePath string) {
	baseline, err := fingerprintWAL(filePath)
	if !os.IsNotExist(err) {
		wm.failedRemovals[filePath] = baseline
	}
}

func fingerprintWAL(filePath string) (*[sha256.Size]byte, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return nil, err
	}
	fingerprint := [sha256.Size]byte(hash.Sum(nil))
	return &fingerprint, nil
}

func (wm *WALManager) Sync(filename string) error {
	wm.mu.Lock()
	defer wm.mu.Unlock()

	if !IsWALFile(filename) {
		return fmt.Errorf("invalid WAL File name: %s", filename)
	}

	filePath := wm.GetFilePath(filename)

	file, err := os.OpenFile(filePath, os.O_RDWR, 0644)
	if err != nil {
		return fmt.Errorf("failed to open WAL File for syncing: %w", err)
	}
	defer file.Close()

	if err := file.Sync(); err != nil {
		return fmt.Errorf("failed to sync WAL File: %w", err)
	}

	wm.log.Debug("Synced WAL File", "filename", filename)
	return nil
}
