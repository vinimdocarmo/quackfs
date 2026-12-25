package quackfstest

import (
	"context"
	"database/sql"
	"os"
	"sync"
	"testing"

	_ "github.com/lib/pq"

	"github.com/vinimdocarmo/quackfs/internal/storage"
	object "github.com/vinimdocarmo/quackfs/internal/storage/object"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

// ObjectStore is the subset of object storage used by storage.Manager.
type ObjectStore interface {
	PutObject(ctx context.Context, key string, data []byte) error
	GetObject(ctx context.Context, key string, dataRange [2]uint64) ([]byte, error)
}

func SetupStorageManager(t *testing.T) (*storage.Manager, func()) {
	return setupStorageManager(t, GetTestConnectionString(t), nil)
}

// SetupStorageManagerWithObjectStore creates a storage manager backed by the
// provided object store. When store is nil, the test S3 object store is used.
func SetupStorageManagerWithObjectStore(t *testing.T, store ObjectStore) (*storage.Manager, func()) {
	return setupStorageManager(t, GetTestConnectionString(t), store)
}

// SetupStorageManagerWithProxy creates a storage manager whose database pool
// connects through proxy.
func SetupStorageManagerWithProxy(t *testing.T, proxy *PGProxy) (*storage.Manager, func()) {
	return setupStorageManager(t, proxy.ConnString(), nil)
}

func setupStorageManager(t *testing.T, connStr string, store ObjectStore) (*storage.Manager, func()) {
	db, err := sql.Open("postgres", connStr)
	if err != nil {
		t.Fatalf("Failed to open database connection: %v", err)
	}

	// Create a test log
	log := logger.New(os.Stderr)

	if store == nil {
		store = NewTestObjectStore(t)
	}

	sm := storage.NewManager(db, store, log)

	cleanup := func() {
		t.Helper()
		// Delete all rows in foreign-key-safe order so shuffled test runs
		// always start from a clean database state.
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
			if _, err := db.Exec("DELETE FROM " + table); err != nil {
				t.Fatalf("Failed to clean %s table: %v", table, err)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatalf("Failed to close database connection: %v", err)
		}
	}

	return sm, cleanup
}

// WaitForDone waits for wg until ctx is done.
func WaitForDone(ctx context.Context, wg *sync.WaitGroup) error {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// NewTestObjectStore creates the LocalStack-backed S3 object store used by
// tests, allowing callers to wrap or inspect it before constructing a Manager.
func NewTestObjectStore(t *testing.T) ObjectStore {
	t.Helper()

	s3Endpoint := os.Getenv("AWS_ENDPOINT_URL")
	if s3Endpoint == "" {
		s3Endpoint = "http://localhost:4566"
	}

	s3Region := os.Getenv("AWS_REGION")
	if s3Region == "" {
		s3Region = "us-east-1"
	}

	s3BucketName := os.Getenv("S3_BUCKET_NAME")
	if s3BucketName == "" {
		s3BucketName = "quackfs-bucket-test"
	}

	store, err := object.NewLocalStack(s3Endpoint, s3Region, s3BucketName)
	if err != nil {
		t.Fatalf("Failed to configure AWS client: %v", err)
	}
	return store
}

// GetTestConnectionString returns the PostgreSQL connection string for tests
func GetTestConnectionString(t *testing.T) string {
	connStr := os.Getenv("POSTGRES_TEST_CONN")
	if connStr == "" {
		t.Fatal("PostgreSQL connection string not provided. Set POSTGRES_TEST_CONN environment variable")
	}
	return connStr
}

func SetupDB(t *testing.T) *sql.DB {
	connStr := GetTestConnectionString(t)
	db, err := sql.Open("postgres", connStr)
	if err != nil {
		t.Fatalf("Failed to open database connection: %v", err)
	}
	return db
}
