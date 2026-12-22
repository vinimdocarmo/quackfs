#!/usr/bin/env bash
# Reproduction runner for finding CR-D-10:
# "A failed file-ID lookup is misreported as file not found"
#
# Runs the Go reproduction test (test_bugCR-D-10_readfile_misreport_test.go,
# kept next to this script) inside the repo Dev Container against its standard
# PostgreSQL (localhost:5432, dedicated database quackfs_crd10 with the repo
# schema), copied temporarily into internal/storage/ where the test compiles.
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
#
# The test PASSES when the bug is present (it asserts the misreported error).
# Run INSIDE the repo Dev Container.
set -euo pipefail

REPRO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
LOG="${CRD10_LOG:-$(mktemp /tmp/crd10-readfile-misreport.XXXXXXXX.log)}"

REPO_ROOT="${REPO_ROOT:-}"
if [ -z "$REPO_ROOT" ]; then
  d="$REPRO_DIR"
  while [ "$d" != "/" ]; do
    [ -f "$d/go.mod" ] && REPO_ROOT="$d" && break
    d="$(dirname "$d")"
  done
fi
[ -n "$REPO_ROOT" ] || { echo "FATAL: cannot locate the quackfs checkout (go.mod) above $REPRO_DIR; set REPO_ROOT"; exit 2; }

DB="${CRD10_DB:-quackfs_crd10}"
TEST_SRC="$REPRO_DIR/test_bugCR-D-10_readfile_misreport_test.go"
TEST_DST="$REPO_ROOT/internal/storage/test_bugCR-D-10_readfile_misreport_test.go"
export PGPASSWORD=password

# --- 1. Dedicated database in the Dev Container's PostgreSQL -----------------
psql -h localhost -U postgres -tAc "SELECT 1 FROM pg_database WHERE datname='$DB'" | grep -q 1 || \
  psql -h localhost -U postgres -c "CREATE DATABASE $DB;"
if [ "$(psql -h localhost -U postgres -d "$DB" -tAc "SELECT to_regclass('files')")" = "" ]; then
  psql -h localhost -U postgres -d "$DB" -v ON_ERROR_STOP=1 -q -f "$REPO_ROOT/db/schema.sql"
fi

# --- 2. Copy the repro test into the worktree package and run it ------------
cleanup() { rm -f "$TEST_DST"; }
trap cleanup EXIT
cp "$TEST_SRC" "$TEST_DST"

cd "$REPO_ROOT"
echo "[run] go test -run 'TestReproCRD10' -v -timeout 120s -count=1 ./internal/storage"
set +e
POSTGRES_TEST_CONN="postgres://postgres:password@localhost/$DB?sslmode=disable" \
  go test -run 'TestReproCRD10' -v -timeout 120s -count=1 ./internal/storage 2>&1 | tee "$LOG"
rc=${PIPESTATUS[0]}
set -e
echo "[done] exit code: $rc (log saved to $LOG)"
exit $rc
