#!/usr/bin/env bash
# Reproduction runner for finding CR-D-10:
# "A failed file-ID lookup is misreported as file not found"
#
# Runs the Go reproduction test (test_bugCR-D-10_readfile_misreport_test.go)
# against the worktree's storage package, using an isolated PostgreSQL
# container so no other environment is touched.
#
# Levels exercised:
#   Level 0 — plain ReadFile on an existing file (control, passes fine).
#   Level 1 — user-aborted read: request context cancelled mid-flight,
#             timing assistance only, no fault injected (sweep).
#   Level 2 — state injection through a real-API call sequence on the
#             metadata store: `BEGIN; LOCK TABLE files IN ACCESS EXCLUSIVE
#             MODE;` (what an ALTER TABLE migration does) plus a standard
#             statement_timeout, so the reader's file-ID SELECT fails with
#             SQLSTATE 57014 inside the already-begun read transaction.
set -euo pipefail

ROOT="/Users/viniciusdocarmo/.specular/runs/20261222-103656-974d/quackfs/.specular-output"
WORKTREE="$ROOT/confirmation/CR-D-10/worktree"
REPRO="$ROOT/repro"
TEST_SRC="$REPRO/test_bugCR-D-10_readfile_misreport_test.go"
TEST_DST="$WORKTREE/internal/storage/test_bugCR-D-10_readfile_misreport_test.go"
OUTPUT="$REPRO/test_bugCR-D-10_readfile_misreport.output.txt"

PG_CONTAINER=crd10-postgres
PG_PORT=5440
export POSTGRES_TEST_CONN="postgres://postgres:postgres@127.0.0.1:${PG_PORT}/quackfs_test?sslmode=disable"

# --- 1. Isolated PostgreSQL (own container, own port; nothing shared) -------
if ! docker inspect --type container "$PG_CONTAINER" >/dev/null 2>&1; then
  echo "[setup] starting isolated postgres container on 127.0.0.1:${PG_PORT}"
  docker run --rm -d --name "$PG_CONTAINER" \
    -p 127.0.0.1:${PG_PORT}:5432 -e POSTGRES_PASSWORD=postgres postgres:17 >/dev/null
else
  echo "[setup] reusing existing container $PG_CONTAINER"
fi

for _ in $(seq 1 60); do
  if docker exec "$PG_CONTAINER" pg_isready -U postgres >/dev/null 2>&1; then
    break
  fi
  sleep 1
done
docker exec "$PG_CONTAINER" pg_isready -U postgres >/dev/null

# --- 2. Test database + schema ----------------------------------------------
if ! docker exec "$PG_CONTAINER" psql -U postgres -tAc "SELECT 1 FROM pg_database WHERE datname='quackfs_test'" | grep -q 1; then
  echo "[setup] creating database quackfs_test"
  docker exec "$PG_CONTAINER" psql -U postgres -c "CREATE DATABASE quackfs_test" >/dev/null
fi
docker exec -i "$PG_CONTAINER" psql -U postgres -d quackfs_test -v ON_ERROR_STOP=1 -f - \
  < "$WORKTREE/db/schema.sql" >/dev/null

# --- 3. Copy the repro test into the worktree package and run it ------------
cleanup() { rm -f "$TEST_DST"; }
trap cleanup EXIT
cp "$TEST_SRC" "$TEST_DST"

cd "$WORKTREE"
echo "[run] go test -run 'TestReproCRD10' -v -timeout 120s -count=1 ./internal/storage"
POSTGRES_TEST_CONN="$POSTGRES_TEST_CONN" \
  go test -run 'TestReproCRD10' -v -timeout 120s -count=1 ./internal/storage 2>&1 | tee "$OUTPUT"
