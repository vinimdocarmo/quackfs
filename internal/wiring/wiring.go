// Package wiring owns the process boot knowledge for QuackFS storage: which
// environment variables configure PostgreSQL and the LocalStack S3 object
// store, and how they are assembled into a storage.Manager. Commands fully
// delegate here; tests reuse parts of it (e.g. quackfstest builds the S3
// client the same way, with its own env handling and test defaults).
package wiring

import (
	"database/sql"
	"fmt"
	"os"

	log "github.com/charmbracelet/log"
	_ "github.com/lib/pq"

	"github.com/vinimdocarmo/quackfs/internal/storage"
	objectstore "github.com/vinimdocarmo/quackfs/internal/storage/object"
)

// Open wires the full storage stack: PostgreSQL metadata plus the LocalStack
// S3 object store. The returned cleanup function closes the database
// connection.
func Open(log *log.Logger) (*storage.Manager, func(), error) {
	db, err := openDB(log)
	if err != nil {
		return nil, func() {}, err
	}

	s3Endpoint := envOrDefault("AWS_ENDPOINT_URL", "http://localhost:4566")
	s3Region := envOrDefault("AWS_REGION", "us-east-1")
	s3BucketName := envOrDefault("S3_BUCKET_NAME", "quackfs-bucket")

	store, err := objectstore.NewLocalStack(s3Endpoint, s3Region, s3BucketName)
	if err != nil {
		db.Close()
		return nil, func() {}, fmt.Errorf("failed to configure object store: %w", err)
	}

	log.Info("Using S3 for data storage", "endpoint", s3Endpoint, "bucket", s3BucketName, "region", s3Region)

	sm := storage.NewManager(db, store, log)
	return sm, func() { db.Close() }, nil
}

// OpenMetadata wires PostgreSQL metadata only, for processes that never touch
// object storage (e.g. the op tool). The returned Manager is backed by an
// object store that fails loudly on any data access, so accidental misuse is
// caught instead of silently uploading or downloading.
func OpenMetadata(log *log.Logger) (*storage.Manager, func(), error) {
	db, err := openDB(log)
	if err != nil {
		return nil, func() {}, err
	}

	sm := storage.NewManager(db, objectstore.NewUnavailable(), log)
	return sm, func() { db.Close() }, nil
}

// openDB opens the PostgreSQL connection described by the POSTGRES_* environment
// variables and pings it so boot fails fast on an unreachable database.
func openDB(log *log.Logger) (*sql.DB, error) {
	host := envOrDefault("POSTGRES_HOST", "localhost")
	port := envOrDefault("POSTGRES_PORT", "5432")
	user := envOrDefault("POSTGRES_USER", "postgres")
	password := envOrDefault("POSTGRES_PASSWORD", "password")
	dbname := envOrDefault("POSTGRES_DB", "quackfs")

	log.Debug("Using env vars", "host", host, "port", port, "user", user, "dbname", dbname)

	// Construct the connection string
	conn := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable",
		host, port, user, password, dbname)

	db, err := sql.Open("postgres", conn)
	if err != nil {
		return nil, fmt.Errorf("failed to create database connection: %w", err)
	}

	// Test the connection
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}

	log.Info("Using PostgreSQL for metadata", "host", host)
	return db, nil
}

// envOrDefault returns the environment variable value or a default if not set
func envOrDefault(key, defaultValue string) string {
	if value, exists := os.LookupEnv(key); exists {
		return value
	}
	return defaultValue
}
