#!/usr/bin/env bash
# Runner for CR-D-14: "op log combines version history with a Head absent
# from it (torn read across two uncoordinated queries)".
#
# Creates the dedicated database (quackfs_crd14) and bucket in the Dev
# Container's standard services, copies the test into cmd/op/ with a _test.go
# suffix, and runs it. Level 1 (timing assistance through the CLI's own
# storageOpener seam) deterministically reproduces the torn listing; Level 0
# is the pure black-box lottery documented in the test.
#
# The Level-1 test PASSES when the bug is present.
# Run INSIDE the repo Dev Container.
set -euo pipefail

REPRO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
LOG="${CRD14_LOG:-$(mktemp /tmp/crd14-log-head-skew.XXXXXXXX.log)}"

REPO_ROOT="${REPO_ROOT:-}"
if [ -z "$REPO_ROOT" ]; then
  d="$REPRO_DIR"
  while [ "$d" != "/" ]; do
    [ -f "$d/go.mod" ] && REPO_ROOT="$d" && break
    d="$(dirname "$d")"
  done
fi
[ -n "$REPO_ROOT" ] || { echo "FATAL: cannot locate the quackfs checkout (go.mod) above $REPRO_DIR; set REPO_ROOT"; exit 2; }

DB="${CRD14_DB:-quackfs_crd14}"
TEST_SRC="$REPRO_DIR/test_bugCR-D-14_log_head_skew.go"
TEST_DST="$REPO_ROOT/cmd/op/repro_crd14_test.go"
export PGPASSWORD=password

# --- 1. Dedicated database + bucket in the Dev Container's services ----------
psql -h localhost -U postgres -tAc "SELECT 1 FROM pg_database WHERE datname='$DB'" | grep -q 1 || \
  psql -h localhost -U postgres -c "CREATE DATABASE $DB;"
if [ "$(psql -h localhost -U postgres -d "$DB" -tAc "SELECT to_regclass('files')")" = "" ]; then
  psql -h localhost -U postgres -d "$DB" -v ON_ERROR_STOP=1 -q -f "$REPO_ROOT/db/schema.sql"
fi
docker exec localstack awslocal s3 mb "s3://quackfs-crd14-bucket" >/dev/null 2>&1 || true

# --- 2. Copy the repro test into cmd/op and run it ---------------------------
cleanup() { rm -f "$TEST_DST"; }
trap cleanup EXIT
cp "$TEST_SRC" "$TEST_DST"

cd "$REPO_ROOT"
set +e
timeout 10m env \
  CRD14_PG_CONN="host=localhost port=5432 user=postgres password=password dbname=$DB sslmode=disable" \
  CRD14_S3_ENDPOINT="http://localhost:4566" \
  CRD14_S3_BUCKET="quackfs-crd14-bucket" \
  go test ./cmd/op -run 'TestCRD14' -v -count 1 -timeout 9m 2>&1 | tee "$LOG"
rc=${PIPESTATUS[0]}
set -e
echo "== go test exit code: $rc (log saved to $LOG) =="
exit $rc
