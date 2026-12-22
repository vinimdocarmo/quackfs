// Command reprocrd6 reproduces finding CR-D-6:
// "The S3 adapter rejects one-byte chunk ranges, failing reads of a committed
// version."
//
// Mechanism under test: S3Store.GetObject (internal/storage/object/s3store.go:67)
// guards the range with `dataRange[0] < dataRange[1]` (strict), so a one-byte
// inclusive range {X, X} — which the objectStore interface documents as valid
// ("Range is inclusive of the start and the end", internal/storage/storage.go:26)
// — is rejected client-side with "invalid data range" before any HTTP request.
// getChunkData (internal/storage/storage.go:563) derives that exact {X, X} range
// for any one-byte chunk (LayerRange [X, X+1)), so after a version containing a
// one-byte chunk is published, every read whose range overlaps that byte fails.
//
// Escalation level: 0 (pure black-box). Only public storage.Manager APIs
// (InsertFile, WriteFile, Checkpoint, ReadFile, SetHead — the same calls the
// FUSE layer forwards at internal/fsx/fsx.go:451,464,252) are used, against the
// real S3Store adapter (LocalStack) and a real PostgreSQL database. No
// failpoints, no timing tricks, no injected state, no source patches.
//
// Environment (all optional; defaults match the repo Dev Container):
//
//	POSTGRES_TEST_CONN  Postgres DSN (default postgres://postgres:password@localhost/quackfs_test)
//	AWS_ENDPOINT_URL    S3 endpoint  (default http://localhost:4566)
//	AWS_REGION          S3 region    (default us-east-1)
//	S3_BUCKET_NAME      S3 bucket    (default quackfs-bucket-test)
package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"strings"

	_ "github.com/lib/pq"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/vinimdocarmo/quackfs/internal/storage"
	objectstore "github.com/vinimdocarmo/quackfs/internal/storage/object"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

var failures int

func check(name string, ok bool, detail string) {
	status := "PASS"
	if !ok {
		status = "FAIL"
		failures++
	}
	fmt.Printf("[%s] %s\n", status, name)
	if detail != "" {
		fmt.Printf("       %s\n", detail)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func must(err error, what string) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "fatal: %s: %v\n", what, err)
		os.Exit(2)
	}
}

func must2(_ uint64, err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		os.Exit(2)
	}
}

func main() {
	// Keep charmbracelet logs to warnings/errors only; program output on stdout.
	_ = os.Setenv("LOG_LEVEL", "warn")

	ctx := context.Background()

	connStr := envOr("POSTGRES_TEST_CONN", "postgres://postgres:password@localhost/quackfs_test?sslmode=disable")
	endpoint := envOr("AWS_ENDPOINT_URL", "http://localhost:4566")
	region := envOr("AWS_REGION", "us-east-1")
	bucket := envOr("S3_BUCKET_NAME", "quackfs-bucket-test")

	db, err := sql.Open("postgres", connStr)
	must(err, "open postgres")
	must(db.Ping(), "ping postgres")
	defer db.Close()

	// Start from a clean metadata store (same order as quackfstest cleanup).
	for _, table := range []string{"heads", "file_snapshot_layers", "chunks", "snapshot_layers", "versions", "checkpoint_upload_reservations", "files"} {
		_, err := db.Exec("DELETE FROM " + table)
		must(err, "clean table "+table)
	}

	// The real production adapter: LocalStack-backed S3Store (wiring.go:33).
	store, err := objectstore.NewLocalStack(endpoint, region, bucket)
	must(err, "build S3 object store")
	mgr := storage.NewManager(db, store, logger.New(os.Stderr))

	fmt.Println("=== CR-D-6 reproduction: S3 adapter rejects one-byte chunk ranges ===")
	fmt.Printf("postgres=%s endpoint=%s bucket=%s\n\n", connStr, endpoint, bucket)

	// ------------------------------------------------------------------
	// Scenario A (control): a multi-byte chunk publishes and reads back
	// fine through the real S3 adapter. Proves the harness is sound.
	// ------------------------------------------------------------------
	must2(mgr.InsertFile(ctx, "ctrl.bin"))
	must(mgr.WriteFile(ctx, "ctrl.bin", []byte("AB"), 0), "write ctrl.bin")
	must(mgr.Checkpoint(ctx, "ctrl.bin", "ctrl-v1"), "checkpoint ctrl.bin")
	data, err := mgr.ReadFile(ctx, "ctrl.bin", 0, 2)
	check("A: control — 2-byte chunk version reads back through the S3 adapter",
		err == nil && string(data) == "AB", fmt.Sprintf("data=%q err=%v", data, err))

	// ------------------------------------------------------------------
	// Scenario B (the finding): a one-byte write publishes fine, then every
	// read of the committed version fails.
	// ------------------------------------------------------------------
	must2(mgr.InsertFile(ctx, "tiny.bin"))
	must(mgr.WriteFile(ctx, "tiny.bin", []byte("A"), 0), "write tiny.bin (1 byte)")

	// Before checkpoint the chunk is served from the in-memory active layer.
	data, err = mgr.ReadFile(ctx, "tiny.bin", 0, 1)
	check("B0: one-byte chunk reads fine from the active layer before publication",
		err == nil && string(data) == "A", fmt.Sprintf("data=%q err=%v", data, err))

	must(mgr.Checkpoint(ctx, "tiny.bin", "tiny-v1"), "checkpoint tiny.bin")

	_, err = mgr.ReadFile(ctx, "tiny.bin", 0, 1)
	check("B1: BUG — 1-byte read of the published one-byte chunk fails",
		err != nil && strings.Contains(err.Error(), "invalid data range"),
		fmt.Sprintf("err=%v", err))

	_, err = mgr.ReadFile(ctx, "tiny.bin", 0, 64)
	check("B2: BUG — a larger read of the same version also fails",
		err != nil && strings.Contains(err.Error(), "invalid data range"),
		fmt.Sprintf("err=%v", err))

	// ------------------------------------------------------------------
	// Scenario B3: a sparse write (offset past EOF) creates a one-byte
	// zero-fill chunk — another normal API path to a one-byte chunk.
	// ------------------------------------------------------------------
	must2(mgr.InsertFile(ctx, "gap.bin"))
	must(mgr.WriteFile(ctx, "gap.bin", []byte("B"), 1), "write gap.bin sparse (1 zero byte + 1 data byte)")
	must(mgr.Checkpoint(ctx, "gap.bin", "gap-v1"), "checkpoint gap.bin")
	_, err = mgr.ReadFile(ctx, "gap.bin", 0, 2)
	check("B3: BUG — sparse write with a 1-byte zero-fill chunk also fails to read",
		err != nil && strings.Contains(err.Error(), "invalid data range"),
		fmt.Sprintf("err=%v", err))

	// ------------------------------------------------------------------
	// Scenario C: one one-byte chunk among several chunks poisons every
	// read that overlaps it, while disjoint reads still work.
	// ------------------------------------------------------------------
	must2(mgr.InsertFile(ctx, "mixed.bin"))
	must(mgr.WriteFile(ctx, "mixed.bin", []byte("hello"), 0), "write mixed.bin 5 bytes")
	must(mgr.WriteFile(ctx, "mixed.bin", []byte("Z"), 5), "write mixed.bin 1 byte")
	must(mgr.Checkpoint(ctx, "mixed.bin", "mixed-v1"), "checkpoint mixed.bin v1")

	_, err = mgr.ReadFile(ctx, "mixed.bin", 0, 6)
	check("C1: BUG — full-range read over a version containing one 1-byte chunk fails",
		err != nil && strings.Contains(err.Error(), "invalid data range"),
		fmt.Sprintf("err=%v", err))

	data, err = mgr.ReadFile(ctx, "mixed.bin", 0, 5)
	check("C2: disjoint read (not overlapping the 1-byte chunk) still succeeds",
		err == nil && string(data) == "hello", fmt.Sprintf("data=%q err=%v", data, err))

	// ------------------------------------------------------------------
	// Scenario D: the failure persists across later versions and through
	// time-travel reads pinned to any version at or after the chunk's layer
	// (GetOverlappingChunksWithVersion fetches every overlapping chunk from
	// every visible layer — there is no topmost-layer filter).
	// ------------------------------------------------------------------
	must(mgr.WriteFile(ctx, "mixed.bin", []byte("ABCD"), 2), "write mixed.bin v2")
	must(mgr.Checkpoint(ctx, "mixed.bin", "mixed-v2"), "checkpoint mixed.bin v2")

	_, err = mgr.ReadFile(ctx, "mixed.bin", 0, 6)
	check("D1: BUG — after publishing v2, a read still fails on v1's 1-byte chunk",
		err != nil && strings.Contains(err.Error(), "invalid data range"),
		fmt.Sprintf("err=%v", err))

	must(mgr.SetHead(ctx, "mixed.bin", "mixed-v2"), "pin head to mixed-v2")
	_, err = mgr.ReadFile(ctx, "mixed.bin", 0, 6)
	check("D2: BUG — time-travel read pinned to v2 still fails",
		err != nil && strings.Contains(err.Error(), "invalid data range"),
		fmt.Sprintf("err=%v", err))

	must(mgr.SetHead(ctx, "mixed.bin", "mixed-v1"), "pin head to mixed-v1")
	_, err = mgr.ReadFile(ctx, "mixed.bin", 0, 6)
	check("D3: BUG — time-travel read pinned to v1 still fails",
		err != nil && strings.Contains(err.Error(), "invalid data range"),
		fmt.Sprintf("err=%v", err))

	data, err = mgr.ReadFile(ctx, "mixed.bin", 0, 5)
	check("D4: disjoint read under a pinned head still succeeds",
		err == nil && string(data) == "hello", fmt.Sprintf("data=%q err=%v", data, err))

	// ------------------------------------------------------------------
	// Scenario E: prove the rejection is client-side. A raw S3 client
	// (same construction as NewLocalStack) issues `bytes=0-0` GETs for the
	// exact objects the publisher uploaded; a real S3 endpoint serves a
	// one-byte range with 206 Partial Content.
	// ------------------------------------------------------------------
	cfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion(region),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test", "test", "test")),
	)
	must(err, "load aws config")
	client := awss3.NewFromConfig(cfg, func(o *awss3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = true
		o.DisableLogOutputChecksumValidationSkipped = true
	})

	rows, err := db.Query("SELECT object_key FROM snapshot_layers ORDER BY id")
	must(err, "list object keys")
	var keys []string
	for rows.Next() {
		var k string
		must(rows.Scan(&k), "scan object key")
		keys = append(keys, k)
	}
	must(rows.Err(), "iterate object keys")

	allOneByteOK := len(keys) > 0
	for _, key := range keys {
		resp, err := client.GetObject(ctx, &awss3.GetObjectInput{
			Bucket: aws.String(bucket),
			Key:    aws.String(key),
			Range:  aws.String("bytes=0-0"),
		})
		if err != nil {
			check(fmt.Sprintf("E: raw GET bytes=0-0 for %s", key), false, fmt.Sprintf("err=%v", err))
			allOneByteOK = false
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		check(fmt.Sprintf("E: raw GET bytes=0-0 for %s served by the S3 endpoint", key),
			len(body) == 1,
			fmt.Sprintf("contentRange=%q body=%q", aws.ToString(resp.ContentRange), body))
		if len(body) != 1 {
			allOneByteOK = false
		}
	}
	check("E: every published object serves the one-byte range the adapter refuses to ask for",
		allOneByteOK, "S3 itself accepts bytes=0-0; s3store.go:67 rejects it before issuing the GET")

	fmt.Println()
	if failures == 0 {
		fmt.Println("RESULT: BUG REPRODUCED — published versions containing a one-byte chunk are unreadable")
		fmt.Println("through the real S3 adapter (Level 0, public APIs only).")
		os.Exit(0)
	}
	fmt.Printf("RESULT: reproduction incomplete — %d check(s) did not behave as expected.\n", failures)
	os.Exit(1)
}
