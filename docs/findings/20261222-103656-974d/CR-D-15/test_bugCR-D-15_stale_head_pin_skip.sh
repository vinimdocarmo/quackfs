#!/usr/bin/env bash
# test_bugCR-D-15_stale_head_pin_skip.sh — bootstrap + run the CR-D-15 reproduction.
#
# Starts a dedicated PostgreSQL (docker, port 5515), loads the quackfs schema,
# seeds one file with two versions exactly as the publication path would
# (files / versions / snapshot_layers / file_snapshot_layers rows), builds the
# real `op` binary from the finding's worktree, and executes the Go driver
# test_bugCR-D-15_stale_head_pin_skip.go, which drives the interactive `op log`
# UI through a pseudo-terminal with real keystrokes.
#
# The head pointer itself is only ever set/cleared through the real public CLI
# (`op head set` / `op head clear`); the staleness trigger is produced purely by
# real API calls from a second process while the UI is open.
set -euo pipefail

WORKTREE="/Users/viniciusdocarmo/.specular/runs/20261222-103656-974d/quackfs/.specular-output/confirmation/CR-D-15/worktree"
REPRO_DIR="/Users/viniciusdocarmo/.specular/runs/20261222-103656-974d/quackfs/.specular-output/repro"
CONTAINER="quackfs-crd15-pg"
PORT="5515"

cd "$REPRO_DIR"

echo "--- [bootstrap] postgres container ---"
if ! docker inspect "$CONTAINER" >/dev/null 2>&1; then
  docker run -d --name "$CONTAINER" -e POSTGRES_PASSWORD=password -p 127.0.0.1:${PORT}:5432 postgres:16 >/dev/null
fi
for i in $(seq 1 30); do
  docker exec "$CONTAINER" pg_isready -U postgres >/dev/null 2>&1 && break
  sleep 1
done
docker exec "$CONTAINER" pg_isready -U postgres >/dev/null

if ! docker exec "$CONTAINER" psql -U postgres -tAc "SELECT 1 FROM pg_database WHERE datname='quackfs'" | grep -q 1; then
  docker exec "$CONTAINER" psql -U postgres -c "CREATE DATABASE quackfs;" >/dev/null
fi
docker exec -i "$CONTAINER" psql -U postgres -d quackfs -q < "$WORKTREE/db/schema.sql"

echo "--- [bootstrap] seed one file with two versions (publication-shaped rows) ---"
docker exec "$CONTAINER" psql -U postgres -d quackfs -q -c "
DELETE FROM heads;
DELETE FROM file_snapshot_layers; DELETE FROM snapshot_layers; DELETE FROM versions; DELETE FROM files;
INSERT INTO files (name) VALUES ('repro.duckdb');
INSERT INTO versions (tag) VALUES ('aaa15b2d-0000-4000-8000-000000000001');
INSERT INTO snapshot_layers (version_id, object_key) SELECT id, 'repro/layer/'||id FROM versions WHERE tag='aaa15b2d-0000-4000-8000-000000000001';
INSERT INTO versions (tag) VALUES ('aaa15b2d-0000-4000-8000-000000000002');
INSERT INTO snapshot_layers (version_id, object_key) SELECT id, 'repro/layer/'||id FROM versions WHERE tag='aaa15b2d-0000-4000-8000-000000000002';
INSERT INTO file_snapshot_layers (file_id, snapshot_layer_id) SELECT f.id, sl.id FROM files f, snapshot_layers sl WHERE f.name='repro.duckdb';
"

echo "--- [bootstrap] build the real op binary from the finding worktree ---"
(cd "$WORKTREE" && go build -o "$REPRO_DIR/crd15_op" ./cmd/op)

echo "--- [run] reproduction driver ---"
export OP_BIN="$REPRO_DIR/crd15_op"
export PSQL="docker exec -i $CONTAINER psql -U postgres -d quackfs -X"
cd "$REPRO_DIR" && go run ./test_bugCR-D-15_stale_head_pin_skip.go
