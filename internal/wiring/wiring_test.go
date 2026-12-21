package wiring

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/vinimdocarmo/quackfs/db/types"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

// requireTestDB points the production POSTGRES_* environment variables that
// wiring reads at the test database described by POSTGRES_TEST_CONN, the same
// convention as quackfstest.GetTestConnectionString. The schema is already
// applied to quackfs_test by `make test` (db.test.init); the queries below
// are SELECT-only.
func requireTestDB(t *testing.T) {
	t.Helper()

	connStr := os.Getenv("POSTGRES_TEST_CONN")
	if connStr == "" {
		t.Fatal("PostgreSQL connection string not provided. Set POSTGRES_TEST_CONN environment variable")
	}

	u, err := url.Parse(connStr)
	require.NoError(t, err, "parsing POSTGRES_TEST_CONN")

	user := u.User.Username()
	if user == "" {
		user = "postgres"
	}
	password, ok := u.User.Password()
	if !ok || password == "" {
		password = "password"
	}
	host := u.Hostname()
	if host == "" {
		host = "localhost"
	}
	port := u.Port()
	if port == "" {
		port = "5432"
	}
	dbname := strings.TrimPrefix(u.Path, "/")
	if dbname == "" {
		dbname = "quackfs"
	}

	t.Setenv("POSTGRES_USER", user)
	t.Setenv("POSTGRES_PASSWORD", password)
	t.Setenv("POSTGRES_HOST", host)
	t.Setenv("POSTGRES_PORT", port)
	t.Setenv("POSTGRES_DB", dbname)
}

// TestOpenServesReadOnlyMetadataQueries pins that the full wiring (PostgreSQL
// plus the LocalStack S3 object store) boots and can serve a read-only metadata
// query end to end.
func TestOpenServesReadOnlyMetadataQueries(t *testing.T) {
	requireTestDB(t)

	sm, cleanup, err := Open(logger.New(os.Stderr))
	require.NoError(t, err)
	defer cleanup()

	// A nonexistent file must resolve to the not-found sentinel, proving the
	// SELECT reached PostgreSQL. SELECT-only: no rows are written.
	_, err = sm.GetFileVersions(context.Background(), "wiring-no-such-file.duckdb")
	require.ErrorIs(t, err, types.ErrNotFound)
}

// TestOpenMetadataServesQueriesWithoutObjectStorage pins that the
// metadata-only wiring never constructs or contacts S3: even with an
// unroutable AWS endpoint, it must open and serve read-only metadata queries.
func TestOpenMetadataServesQueriesWithoutObjectStorage(t *testing.T) {
	requireTestDB(t)

	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")

	sm, cleanup, err := OpenMetadata(logger.New(os.Stderr))
	require.NoError(t, err)
	defer cleanup()

	_, err = sm.GetFileVersions(context.Background(), "wiring-no-such-file.duckdb")
	require.ErrorIs(t, err, types.ErrNotFound)
}
