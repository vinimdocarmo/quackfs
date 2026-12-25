// Throwaway Go seeder for wayfinder #82. Uses the existing Go storage.Manager
// and real PostgreSQL + LocalStack to create Snapshot history, sparse chunks,
// pinned Heads, and (optionally) real DuckDB bytes in the Go storage format.
package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"

	_ "github.com/lib/pq"

	"github.com/vinimdocarmo/quackfs/internal/storage"
	objectstore "github.com/vinimdocarmo/quackfs/internal/storage/object"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

func envOr(k, d string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return d
}

func must(err error, what string) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "seed_go: %s: %v\n", what, err)
		os.Exit(1)
	}
}

func writeSplit(ctx context.Context, mgr *storage.Manager, name string, data []byte, parts int) error {
	n := len(data)
	if n == 0 {
		return mgr.WriteFile(ctx, name, nil, 0)
	}
	step := (n + parts - 1) / parts
	for off := 0; off < n; off += step {
		end := off + step
		if end > n {
			end = n
		}
		if err := mgr.WriteFile(ctx, name, data[off:end], uint64(off)); err != nil {
			return err
		}
	}
	return nil
}

func main() {
	host := envOr("POSTGRES_HOST", "localhost")
	port := envOr("POSTGRES_PORT", "5432")
	user := envOr("POSTGRES_USER", "postgres")
	password := envOr("POSTGRES_PASSWORD", "password")
	dbname := envOr("POSTGRES_DB", "quackfs_proto")
	endpoint := envOr("AWS_ENDPOINT_URL", "http://localhost:4566")
	region := envOr("AWS_REGION", "us-east-1")
	bucket := envOr("S3_BUCKET_NAME", "quackfs-proto-bucket")

	conn := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable", host, port, user, password, dbname)
	db, err := sql.Open("postgres", conn)
	must(err, "open postgres")
	defer db.Close()
	must(db.Ping(), "ping postgres")
	for _, table := range []string{"heads", "layer_references", "chunks", "snapshot_layers", "version_tags", "reservations", "database_files"} {
		_, err := db.Exec("DELETE FROM " + table)
		must(err, "clean "+table)
	}

	store, err := objectstore.NewLocalStack(endpoint, region, bucket)
	must(err, "localstack object store")
	log := logger.New(os.Stderr)
	mgr := storage.NewManager(db, store, log)

	ctx := context.Background()

	// sparse.duckdb: two Snapshot Commits, multiple chunks, committed sparse zero gaps.
	// v1 = "V1HD" + 12 zero bytes + "V1TL" (20 bytes).
	// v2 = "V2HD" at 0, "V2TL" at 16, gap at [20,22), "V2EX" at 22 (26 bytes).
	_, err = mgr.InsertDatabaseFile(ctx, "sparse.duckdb")
	must(err, "insert sparse.duckdb")
	must(mgr.WriteFile(ctx, "sparse.duckdb", []byte("V1HD"), 0), "sparse v1 head")
	must(mgr.WriteFile(ctx, "sparse.duckdb", []byte("V1TL"), 16), "sparse v1 tail")
	must(mgr.Checkpoint(ctx, "sparse.duckdb", "v1"), "sparse checkpoint v1")
	must(mgr.WriteFile(ctx, "sparse.duckdb", []byte("V2HD"), 0), "sparse v2 head")
	must(mgr.WriteFile(ctx, "sparse.duckdb", []byte("V2TL"), 16), "sparse v2 tail")
	must(mgr.WriteFile(ctx, "sparse.duckdb", []byte("V2EX"), 22), "sparse v2 ext")
	must(mgr.Checkpoint(ctx, "sparse.duckdb", "v2"), "sparse checkpoint v2")
	must(mgr.SetHead(ctx, "sparse.duckdb", "v1"), "pin sparse.duckdb to v1")

	// unpinned.duckdb: latest Snapshot visible without a Head, overlapping layers and gaps.
	// v1 = "AAAA" + 4 zeros + "BBBB" (12 bytes).
	// v2 = write "CCCCCC" at 2, extend with gap [12,14) and "DD" at 14 (16 bytes).
	_, err = mgr.InsertDatabaseFile(ctx, "unpinned.duckdb")
	must(err, "insert unpinned.duckdb")
	must(mgr.WriteFile(ctx, "unpinned.duckdb", []byte("AAAA"), 0), "unpinned v1 a")
	must(mgr.WriteFile(ctx, "unpinned.duckdb", []byte("BBBB"), 8), "unpinned v1 b")
	must(mgr.Checkpoint(ctx, "unpinned.duckdb", "u1"), "unpinned checkpoint u1")
	must(mgr.WriteFile(ctx, "unpinned.duckdb", []byte("CCCCCC"), 2), "unpinned v2 c")
	must(mgr.WriteFile(ctx, "unpinned.duckdb", []byte("DD"), 14), "unpinned v2 d")
	must(mgr.Checkpoint(ctx, "unpinned.duckdb", "u2"), "unpinned checkpoint u2")

	// Optional real DuckDB database bytes: rv1/rv2 files produced by the duckdb CLI.
	v1Path := os.Getenv("SEED_REAL_V1")
	v2Path := os.Getenv("SEED_REAL_V2")
	if v1Path != "" && v2Path != "" {
		v1, err := os.ReadFile(v1Path)
		must(err, "read seed v1")
		v2, err := os.ReadFile(v2Path)
		must(err, "read seed v2")
		if len(v2) < len(v1) {
			padded := make([]byte, len(v1))
			copy(padded, v2)
			v2 = padded
		}
		_, err = mgr.InsertDatabaseFile(ctx, "real.duckdb")
		must(err, "insert real.duckdb")
		must(writeSplit(ctx, mgr, "real.duckdb", v1, 3), "real v1 write")
		must(mgr.Checkpoint(ctx, "real.duckdb", "rv1"), "real checkpoint rv1")
		must(writeSplit(ctx, mgr, "real.duckdb", v2, 3), "real v2 write")
		must(mgr.Checkpoint(ctx, "real.duckdb", "rv2"), "real checkpoint rv2")
		must(mgr.SetHead(ctx, "real.duckdb", "rv1"), "pin real.duckdb to rv1")
		fmt.Printf("real.duckdb: v1=%d bytes, v2=%d bytes\n", len(v1), len(v2))
	}

	fmt.Printf("seeded database %s and bucket %s (endpoint %s)\n", dbname, bucket, endpoint)
	fmt.Printf("sparse.duckdb read under head v1: %q\n", mustRead(ctx, mgr, "sparse.duckdb"))
	fmt.Printf("unpinned.duckdb latest read: %q\n", mustRead(ctx, mgr, "unpinned.duckdb"))
}

func mustRead(ctx context.Context, mgr *storage.Manager, name string) string {
	size, err := mgr.SizeOf(ctx, name)
	must(err, "size "+name)
	data, err := mgr.ReadFile(ctx, name, 0, size)
	must(err, "read "+name)
	return string(data)
}
