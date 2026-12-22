#!/usr/bin/env bash
# =============================================================================
# Runner for CR-D-7 reproduction: "A committed-chunk read can wait
# indefinitely on a saturated SQL pool"
#
# Stages the Go test (test_bugCR-D-7_pool_reentry_deadlock.go, kept next to
# this script) into the pinned worktree as its own package, then runs it
# against real PostgreSQL (postgres:16) and real LocalStack S3, both started
# by this script on dedicated ports (PG 5441, S3 4580).
#
# Escalation level: 0 through the storage package's public API
# (NewManager/InsertFile/WriteFile/Checkpoint/ReadFile) on unmodified source.
# The trigger pre-condition - a caller-provided capped pool
# (db.SetMaxOpenConns) - is exactly the caller-side configuration that
# storage.NewManager's public contract accepts; the shipped wiring sets no
# cap, which is why the controls also run the shipped configuration.
# =============================================================================
set -euo pipefail

REPRO_DIR="$(cd "$(dirname "$0")" && pwd)"
WORKTREE="/Users/viniciusdocarmo/.specular/runs/20261222-103656-974d/quackfs/.specular-output/confirmation/CR-D-7/worktree"
LOG="$REPRO_DIR/CR-D-7-pool-reentry.log"

PG_CONTAINER=crd7-postgres
S3_CONTAINER=crd7-localstack
PG_PORT=5441
S3_PORT=4580
SCHEMA="$WORKTREE/db/schema.sql"

echo "== infrastructure =="
if ! docker inspect "$PG_CONTAINER" >/dev/null 2>&1; then
  docker run --rm -d --name "$PG_CONTAINER" -e POSTGRES_PASSWORD=postgres -e POSTGRES_USER=postgres -p 127.0.0.1:$PG_PORT:5432 postgres:16
fi
for i in $(seq 1 30); do docker exec "$PG_CONTAINER" pg_isready -U postgres >/dev/null 2>&1 && break; sleep 1; done
docker exec "$PG_CONTAINER" psql -U postgres -tc "SELECT 1 FROM pg_database WHERE datname='quackfs_test'" | grep -q 1 || \
  docker exec "$PG_CONTAINER" psql -U postgres -c "CREATE DATABASE quackfs_test;"
docker exec -i "$PG_CONTAINER" psql -U postgres -d quackfs_test -v ON_ERROR_STOP=1 -f - < "$SCHEMA"

if ! docker inspect "$S3_CONTAINER" >/dev/null 2>&1; then
  docker run --rm -d --name "$S3_CONTAINER" -p 127.0.0.1:$S3_PORT:4566 localstack/localstack:4.14.0
fi
for i in $(seq 1 60); do docker exec "$S3_CONTAINER" awslocal s3 ls >/dev/null 2>&1 && break; sleep 1; done
docker exec "$S3_CONTAINER" awslocal s3 mb "s3://crd7-bucket" >/dev/null 2>&1 || true

echo "== stage test into worktree =="
rm -rf "$WORKTREE/repro_crd7"
mkdir -p "$WORKTREE/repro_crd7"
cp "$REPRO_DIR/test_bugCR-D-7_pool_reentry_deadlock.go" "$WORKTREE/repro_crd7/pool_reentry_test.go"

echo "== run (go test, outer timeout 5m) =="
cd "$WORKTREE"
set +e
timeout 5m go test -v -count=1 -timeout 120s ./repro_crd7 2>&1 | tee "$LOG"
rc=${PIPESTATUS[0]}
set -e
echo "== go test exit code: $rc (log saved to $LOG) =="
exit $rc
