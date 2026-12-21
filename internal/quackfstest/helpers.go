package quackfstest

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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
	return SetupStorageManagerWithObjectStore(t, nil)
}

// SetupStorageManagerWithObjectStore creates a storage manager backed by the
// provided object store. When store is nil, the test S3 object store is used.
func SetupStorageManagerWithObjectStore(t *testing.T, store ObjectStore) (*storage.Manager, func()) {
	connStr := GetTestConnectionString(t)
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
			"file_snapshot_layers",
			"chunks",
			"snapshot_layers",
			"versions",
			"checkpoint_upload_reservations",
			"files",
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

	// Load AWS SDK configuration with static credentials for LocalStack
	cfg, err := config.LoadDefaultConfig(context.Background(),
		config.WithRegion(s3Region),
		// Use static credentials for LocalStack
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			"test", "test", "test")),
	)
	if err != nil {
		t.Fatalf("Failed to configure AWS client: %v", err)
	}

	// Create S3 client with LocalStack endpoint
	s3Client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(s3Endpoint)
		o.UsePathStyle = true // Required for LocalStack
		o.DisableLogOutputChecksumValidationSkipped = true
	})

	return object.NewS3(s3Client, s3BucketName)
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
