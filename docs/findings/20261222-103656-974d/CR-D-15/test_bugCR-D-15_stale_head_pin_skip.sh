#!/usr/bin/env bash
# test_bugCR-D-15_stale_head_pin_skip.sh — bootstrap + run the CR-D-15 reproduction.
#
# Runs INSIDE the repo Dev Container (PostgreSQL on localhost:5432, Go
# toolchain): loads a dedicated database (quackfs_crd15) with the quackfs
# schema, seeds one file with two versions exactly as the publication path
# would (files / versions / snapshot_layers / file_snapshot_layers rows),
# builds the real `op` binary from the checkout this script lives in, and
# executes the Go driver test_bugCR-D-15_stale_head_pin_skip.go, which drives
# the interactive `op log` UI through a pseudo-terminal with real keystrokes.
#
# The head pointer itself is only ever set/cleared through the real public CLI
# (`op head set` / `op head clear`); the staleness trigger is produced purely by
# real API calls from a second process while the UI is open.
set -euo pipefail

REPRO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

REPO_ROOT="${REPO_ROOT:-}"
if [ -z "$REPO_ROOT" ]; then
  d="$REPRO_DIR"
  while [ "$d" != "/" ]; do
    [ -f "$d/go.mod" ] && REPO_ROOT="$d" && break
    d="$(dirname "$d")"
  done
fi
[ -n "$REPO_ROOT" ] || { echo "FATAL: cannot locate the quackfs checkout (go.mod) above $REPRO_DIR; set REPO_ROOT"; exit 2; }

DB="${CRD15_DB:-quackfs_crd15}"
WORK="$(mktemp -d /tmp/quackfs-crd15.XXXXXXXX)"
OP_BIN="$WORK/crd15_op"
export PGPASSWORD=password

cleanup() { rm -rf "$WORK"; }
trap cleanup EXIT

echo "--- [bootstrap] dedicated database $DB (Dev Container PostgreSQL) ---"
psql -h localhost -U postgres -tAc "SELECT 1 FROM pg_database WHERE datname='$DB'" | grep -q 1 || \
  psql -h localhost -U postgres -c "CREATE DATABASE $DB;"
if [ "$(psql -h localhost -U postgres -d "$DB" -tAc "SELECT to_regclass('files')")" = "" ]; then
  psql -h localhost -U postgres -d "$DB" -v ON_ERROR_STOP=1 -q -f "$REPO_ROOT/db/schema.sql"
fi

echo "--- [bootstrap] seed one file with two versions (publication-shaped rows) ---"
psql -h localhost -U postgres -d "$DB" -q -c "
DELETE FROM heads;
DELETE FROM file_snapshot_layers; DELETE FROM snapshot_layers; DELETE FROM versions; DELETE FROM files;
INSERT INTO files (name) VALUES ('repro.duckdb');
INSERT INTO versions (tag) VALUES ('aaa15b2d-0000-4000-8000-000000000001');
INSERT INTO snapshot_layers (version_id, object_key) SELECT id, 'repro/layer/'||id FROM versions WHERE tag='aaa15b2d-0000-4000-8000-000000000001';
INSERT INTO versions (tag) VALUES ('aaa15b2d-0000-4000-8000-000000000002');
INSERT INTO snapshot_layers (version_id, object_key) SELECT id, 'repro/layer/'||id FROM versions WHERE tag='aaa15b2d-0000-4000-8000-000000000002';
INSERT INTO file_snapshot_layers (file_id, snapshot_layer_id) SELECT f.id, sl.id FROM files f, snapshot_layers sl WHERE f.name='repro.duckdb';
"

echo "--- [bootstrap] build the real op binary from $REPO_ROOT ---"
(cd "$REPO_ROOT" && go build -o "$OP_BIN" ./cmd/op)

echo "--- [run] reproduction driver ---"
export OP_BIN
export PSQL="psql -h localhost -U postgres -d $DB -X"
export POSTGRES_HOST=localhost POSTGRES_PORT=5432 POSTGRES_USER=postgres \
       POSTGRES_PASSWORD=password POSTGRES_DB="$DB"
cd "$REPO_ROOT"
go run "$REPRO_DIR/test_bugCR-D-15_stale_head_pin_skip.go"
