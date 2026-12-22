#!/usr/bin/env bash
# =============================================================================
# Runner for CR-D-7 reproduction: "A committed-chunk read can wait
# indefinitely on a saturated SQL pool"
#
# Stages the Go test (test_bugCR-D-7_pool_reentry_deadlock.go, kept next to
# this script) into the checkout as its own package and runs it inside the
# repo Dev Container against its standard services: PostgreSQL on localhost:5432
# (a dedicated database quackfs_crd7, schema applied) and LocalStack S3 on
# http://localhost:4566 (bucket quackfs-bucket-test).
#
# Escalation level: 0 through the storage package's public API
# (NewManager/InsertFile/WriteFile/Checkpoint/ReadFile) on unmodified source.
# The trigger pre-condition - a caller-provided capped pool
# (db.SetMaxOpenConns) - is exactly the caller-side configuration that
# storage.NewManager's public contract accepts; the shipped wiring sets no
# cap, which is why the controls also run the shipped configuration.
#
# Run INSIDE the repo Dev Container (see the issue's Reproduce section).
# =============================================================================
set -euo pipefail

REPRO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
LOG="${CRD7_LOG:-$(mktemp /tmp/crd7-pool-reentry.XXXXXXXX.log)}"

REPO_ROOT="${REPO_ROOT:-}"
if [ -z "$REPO_ROOT" ]; then
  d="$REPRO_DIR"
  while [ "$d" != "/" ]; do
    [ -f "$d/go.mod" ] && REPO_ROOT="$d" && break
    d="$(dirname "$d")"
  done
fi
[ -n "$REPO_ROOT" ] || { echo "FATAL: cannot locate the quackfs checkout (go.mod) above $REPRO_DIR; set REPO_ROOT"; exit 2; }

DB="${CRD7_DB:-quackfs_crd7}"
export PGPASSWORD=password

echo "== infrastructure (Dev Container services, dedicated database $DB) =="
psql -h localhost -U postgres -tAc "SELECT 1 FROM pg_database WHERE datname='$DB'" | grep -q 1 || \
  psql -h localhost -U postgres -c "CREATE DATABASE $DB;"
psql -h localhost -U postgres -d "$DB" -v ON_ERROR_STOP=1 -f "$REPO_ROOT/db/schema.sql" >/dev/null
docker exec localstack awslocal s3 mb "s3://quackfs-bucket-test" >/dev/null 2>&1 || true

echo "== stage test into checkout =="
rm -rf "$REPO_ROOT/repro_crd7"
mkdir -p "$REPO_ROOT/repro_crd7"
cp "$REPRO_DIR/test_bugCR-D-7_pool_reentry_deadlock.go" "$REPO_ROOT/repro_crd7/pool_reentry_test.go"

echo "== run (go test, outer timeout 5m) =="
cd "$REPO_ROOT"
set +e
timeout 5m env \
  POSTGRES_TEST_CONN="postgres://postgres:password@localhost/$DB?sslmode=disable" \
  AWS_ENDPOINT_URL=http://localhost:4566 AWS_REGION=us-east-1 \
  S3_BUCKET_NAME=quackfs-bucket-test \
  go test -v -count=1 -timeout 120s ./repro_crd7 2>&1 | tee "$LOG"
rc=${PIPESTATUS[0]}
set -e
echo "== go test exit code: $rc (log saved to $LOG) =="
exit $rc
