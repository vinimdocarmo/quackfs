#!/usr/bin/env bash
# =============================================================================
# CR-D-8 reproduction: "The legacy duckdb.wal companion is treated as a
# database file, blocking publication"
#
# Mechanism under test (against the checkout this script lives in):
#   - storage.IsValidFileName ("internal/storage/filenames.go:25") explicitly
#     whitelists the legacy names "duckdb" and "duckdb.wal".
#   - wal.IsWALFile ("internal/storage/wal/wal.go:41") only accepts names
#     ending in ".duckdb.wal" — "duckdb.wal" does NOT match.
#   - fsx routing ("internal/fsx/fsx.go") checks IsValidFileName first, then
#     IsWALFile: Create/Lookup/Remove for "duckdb.wal" all fall through to the
#     Database-File path. Dir.Remove (fsx.go:206) rejects it with ENOSYS
#     before wal.WALManager.Remove can run, so the checkpoint-on-removal
#     publication flow (wm.Remove -> CheckpointWAL -> Publisher.Publish) never
#     fires for a legacy-named database.
#
# Escalation level: 0 (pure black-box). Real quackfs FUSE server binary +
# real kernel FUSE mount (the repo Dev Container's /dev/fuse) + real DuckDB
# CLI client + the Dev Container's real PostgreSQL and LocalStack S3, with a
# throwaway database and bucket for isolation. No source modification, no
# state injection, no test doubles.
#
# Run from the HOST (the same way tests are driven per the repo README):
#   bash docs/findings/20261222-103656-974d/CR-D-8/test_bugCR-D-8_legacy_wal_publication.sh
# It starts (or reuses) the repo Dev Container, stages the checkout's
# committed source inside it, and runs the scenario there.
#
# Scenario (exactly what a user of an existing legacy-named database does):
#   A (bug):     DuckDB opens <mount>/duckdb          -> companion duckdb.wal
#   B (control): DuckDB opens <mount>/modern.duckdb    -> companion
#                modern.duckdb.wal (IsWALFile: true)
# For each: create table + insert rows (leaves WAL on disk via
# PRAGMA disable_checkpoint_on_shutdown), then CHECKPOINT (DuckDB flushes
# pages to the main file and unlinks its WAL companion), then check:
#   - where the companion lives (files table vs WAL dir),
#   - whether the companion can be removed,
#   - whether a version was PUBLISHED (op log) — the only production
#     publication trigger is WAL-companion removal,
#   - whether committed data survives a quackfs restart (durability of
#     published versions).
#
# Success criterion (bug observed): for the legacy name the companion is
# created as a Database File (files-table row, not in the WAL dir), its
# removal returns ENOSYS, NO version is published, and the committed data is
# lost after a restart — while the modern-named control publishes a version
# and survives the restart. Exit 0 == bug demonstrated.
# =============================================================================
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

REPO_ROOT="${REPO_ROOT:-}"
if [ -z "$REPO_ROOT" ]; then
  d="$SCRIPT_DIR"
  while [ "$d" != "/" ]; do
    [ -f "$d/go.mod" ] && REPO_ROOT="$d" && break
    d="$(dirname "$d")"
  done
fi
[ -n "$REPO_ROOT" ] || { echo "FATAL: cannot locate the quackfs checkout (go.mod) above $SCRIPT_DIR; set REPO_ROOT"; exit 1; }

echo "== CR-D-8 reproduction =="
echo "repo: $REPO_ROOT @ $(git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null || echo '?')"

# --- 1. Start (or reuse) the repo Dev Container --------------------------------
cd "$REPO_ROOT" || exit 1
echo "--- devcontainer up (timeout 240s) ---"
started=$(timeout 240 env TMPDIR="$(mktemp -d)" devcontainer up --workspace-folder .)
cid=$(python3 -c 'import json,sys; print(json.loads(sys.stdin.read().splitlines()[-1])["containerId"])' <<<"$started")
echo "container: $cid"

stage=$(docker exec -u codespace "$cid" mktemp -d /var/tmp/quackfs-crd8.XXXXXXXX)
cleanup_stage() { docker exec -u codespace "$cid" rm -r -- "$stage" || true; }
trap cleanup_stage EXIT
docker exec -u codespace "$cid" mkdir "$stage/artifact"
(git -C "$REPO_ROOT" archive HEAD | docker exec -i -u codespace "$cid" tar -xf - -C "$stage/artifact") || exit 1
echo "staged committed source at $(git -C "$REPO_ROOT" rev-parse --short HEAD)"

# --- 2. Run the scenario inside the container ----------------------------------
DB="crd8_repro_$(date +%s)_$$"
BUCKET="crd8-repro-$(date +%s)-$$"
docker exec -i -u codespace -w "$stage" \
    -e STAGE="$stage" -e DB="$DB" -e BUCKET="$BUCKET" \
    "$cid" bash -s <<'CONTAINER'
set -uo pipefail
cd "$STAGE"
note()   { echo; echo "### $*"; }
phase()  { echo; echo "=================================================================="; echo "== $*"; echo "=================================================================="; }

echo "duckdb: $(duckdb --version)"

echo "=== [setup] Dev Container services: isolated PostgreSQL DB + S3 bucket ==="
export PGPASSWORD=password
for i in $(seq 1 60); do pg_isready -h localhost -U postgres >/dev/null 2>&1 && break; sleep 1; done
pg_isready -h localhost -U postgres >/dev/null 2>&1 || { echo "SETUP-FAIL postgres not ready"; exit 3; }
createdb -h localhost -U postgres "$DB" || { echo "SETUP-FAIL createdb"; exit 3; }
psql -h localhost -U postgres -d "$DB" -v ON_ERROR_STOP=1 -f "$STAGE/artifact/db/schema.sql" >/dev/null || { echo "SETUP-FAIL schema"; exit 3; }
curl -sf -o /dev/null http://localhost:4566/_localstack/health || { echo "SETUP-FAIL localstack not ready"; exit 3; }
docker exec localstack awslocal s3 mb "s3://$BUCKET" >/dev/null || { echo "SETUP-FAIL bucket"; exit 3; }

echo "=== [setup] build shipped binaries (cmd/quackfs, cmd/op) ==="
(cd artifact && timeout 300 env GOEXPERIMENT=synctest go build -o "$STAGE/quackfs.bin" ./cmd/quackfs) || { echo "SETUP-FAIL build quackfs"; exit 3; }
(cd artifact && timeout 300 env GOEXPERIMENT=synctest go build -o "$STAGE/op.bin" ./cmd/op) || { echo "SETUP-FAIL build op"; exit 3; }

echo "=== [setup] start the real quackfs mount (public entry point) ==="
MNT="$STAGE/mnt"; WALDIR="$STAGE/waldir"
mkdir -p "$MNT" "$WALDIR"
env POSTGRES_HOST=localhost POSTGRES_PORT=5432 POSTGRES_USER=postgres \
    POSTGRES_PASSWORD=password POSTGRES_DB="$DB" \
    AWS_ENDPOINT_URL=http://localhost:4566 AWS_REGION=us-east-1 \
    S3_BUCKET_NAME="$BUCKET" \
    "$STAGE/quackfs.bin" -mount "$MNT" -wal-path "$WALDIR" > "$STAGE/quackfs.log" 2>&1 &
QPID=$!
echo "$QPID" > "$STAGE/quackfs.pid"
cleanup_mount() {
    fusermount3 -u "$MNT" 2>/dev/null || fusermount -u "$MNT" 2>/dev/null || true
    kill "$QPID" 2>/dev/null || true
    PGPASSWORD=password dropdb -h localhost -U postgres "$DB" >/dev/null 2>&1 || true
    docker exec localstack awslocal s3 rb "s3://$BUCKET" --force >/dev/null 2>&1 || true
}
trap cleanup_mount EXIT
for i in $(seq 1 120); do ls "$MNT" >/dev/null 2>&1 && break; sleep 0.5; done
if ! ls "$MNT" >/dev/null 2>&1; then echo "SETUP-FAIL mount never answered"; exit 3; fi
echo "mount ready: $MNT (quackfs pid $QPID)"

OP() { env POSTGRES_HOST=localhost POSTGRES_PORT=5432 POSTGRES_USER=postgres \
        POSTGRES_PASSWORD=password POSTGRES_DB="$DB" \
        AWS_ENDPOINT_URL=http://localhost:4566 AWS_REGION=us-east-1 \
        S3_BUCKET_NAME="$BUCKET" "$STAGE/op.bin" "$@"; }
PSQL() { psql -h localhost -U postgres -d "$DB" -tAc "$1"; }

wait_unmounted() {
  for _ in $(seq 1 80); do
    grep -q " $MNT fuse" /proc/mounts || return 0
    sleep 0.25
  done
  return 1
}
start_fs() {
  env POSTGRES_HOST=localhost POSTGRES_PORT=5432 POSTGRES_USER=postgres \
      POSTGRES_PASSWORD=password POSTGRES_DB="$DB" \
      AWS_ENDPOINT_URL=http://localhost:4566 AWS_REGION=us-east-1 \
      S3_BUCKET_NAME="$BUCKET" \
      "$STAGE/quackfs.bin" -mount "$MNT" -wal-path "$WALDIR" >> "$STAGE/quackfs.log" 2>&1 &
  QPID=$!
  echo "$QPID" > "$STAGE/quackfs.pid"
  for _ in $(seq 1 120); do ls "$MNT" >/dev/null 2>&1 && return 0; sleep 0.5; done
  echo "FATAL: mount timeout"; tail -5 "$STAGE/quackfs.log"; return 1
}
stop_fs() {
  local pid; pid=$(cat "$STAGE/quackfs.pid")
  kill "$pid" 2>/dev/null || true
  for _ in $(seq 1 40); do kill -0 "$pid" 2>/dev/null || break; sleep 0.25; done
  kill -9 "$pid" 2>/dev/null || true
  fusermount3 -u "$MNT" 2>/dev/null || umount -l "$MNT" 2>/dev/null || true
  wait_unmounted || true
  sleep 0.5
}

# =============================================================================
phase "PHASE A (bug): legacy-named database 'duckdb' via real DuckDB client"

note "A1: create table + insert rows (WAL left on disk via disable_checkpoint_on_shutdown)"
duckdb "$MNT/duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; CREATE TABLE t(id INTEGER, v VARCHAR); INSERT INTO t VALUES (1,'one'),(2,'two');"
echo "A1 exit code: $?"

note "A1-obs: mount listing / WAL dir listing / files table"
ls -la "$MNT/"
echo "-- waldir:"; ls -la "$WALDIR/"
echo "-- files table:"; PSQL "SELECT id, name FROM files ORDER BY id;"

note "A2: DuckDB CHECKPOINT (flushes pages to the main file, then unlinks its WAL companion)"
A2_OUT="$(duckdb "$MNT/duckdb" -c "CHECKPOINT;" 2>&1)"; A2_RC=$?
echo "A2 exit code: $A2_RC"
echo "A2 output: $A2_OUT"

note "A2-obs: mount listing / WAL dir / files table"
ls -la "$MNT/"
echo "-- waldir:"; ls -la "$WALDIR/"

note "A3: remove the legacy companion through the mount (rm duckdb.wal)"
rm -f "$MNT/duckdb.wal"
echo "A3 exit code: $?"

note "A4: time-travel consumer: op log -file duckdb (version publication check)"
OP log -file duckdb -plain
echo "A4 exit code: $?"

note "A4-obs: published versions in metadata (join files->layers->versions)"
PSQL "SELECT f.name, v.tag FROM files f JOIN file_snapshot_layers fsl ON fsl.file_id=f.id JOIN snapshot_layers sl ON sl.id=fsl.snapshot_layer_id JOIN versions v ON v.id=sl.version_id ORDER BY f.name;"

note "A5-pre: read data back through the live mount (active layer has it while quackfs is up)"
duckdb "$MNT/duckdb" -readonly -noheader -csv -c "SELECT count(*) FROM t;"
echo "A5-pre exit code: $?"

note "A5: restart quackfs, then read the legacy-named database again (published-version durability)"
stop_fs
start_fs || exit 1
echo "-- mount listing after restart:"; ls -la "$MNT/"
echo "-- read-only open:"; duckdb "$MNT/duckdb" -readonly -noheader -csv -c "SELECT count(*) FROM t;"; echo "rc=$?"
echo "-- read-write open:"; duckdb "$MNT/duckdb" -noheader -csv -c "SELECT count(*) FROM t;"; echo "rc=$?"
A5_OUT="$(duckdb "$MNT/duckdb" -readonly -noheader -csv -c "SELECT count(*) FROM t;" 2>&1; duckdb "$MNT/duckdb" -noheader -csv -c "SELECT count(*) FROM t;" 2>&1)"

# =============================================================================
phase "PHASE B (control): modern-named database 'modern.duckdb' — identical operations"

note "B1: create table + insert rows"
duckdb "$MNT/modern.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; CREATE TABLE t(id INTEGER, v VARCHAR); INSERT INTO t VALUES (1,'one'),(2,'two');"
echo "B1 exit code: $?"
echo "-- waldir:"; ls -la "$WALDIR/"

note "B2: DuckDB CHECKPOINT"
duckdb "$MNT/modern.duckdb" -c "CHECKPOINT;"
echo "B2 exit code: $?"
echo "-- mount:"; ls -la "$MNT/"
echo "-- waldir:"; ls -la "$WALDIR/"

note "B3: op log -file modern.duckdb"
OP log -file modern.duckdb -plain
echo "B3 exit code: $?"
PSQL "SELECT f.name, v.tag FROM files f JOIN file_snapshot_layers fsl ON fsl.file_id=f.id JOIN snapshot_layers sl ON sl.id=fsl.snapshot_layer_id JOIN versions v ON v.id=sl.version_id ORDER BY f.name;"

note "B4: restart quackfs, then read the modern-named database"
stop_fs
start_fs || exit 1
echo "-- mount listing after restart:"; ls -la "$MNT/"
B4_OUT="$(duckdb "$MNT/modern.duckdb" -readonly -noheader -csv -c "SELECT count(*) FROM t;" 2>&1)"
B4_RC=$?
echo "B4 output: $B4_OUT"
echo "B4 exit code: $B4_RC"

# =============================================================================
phase "VERDICT"

WALDIR_LEGACY=$(ls "$WALDIR/" 2>/dev/null | grep -c '^duckdb\.wal$' || true)
FILES_LEGACY=$(PSQL "SELECT count(*) FROM files WHERE name='duckdb.wal';")
FILES_MAIN=$(PSQL "SELECT count(*) FROM files WHERE name='duckdb';")
RM_OUT=$(rm -f "$MNT/duckdb.wal" 2>&1); RM_RC=$?
OP_OUT=$(OP log -file duckdb -plain 2>&1); OP_RC=$?
LEGACY_VERCOUNT=$(PSQL "SELECT count(*) FROM files f JOIN file_snapshot_layers fsl ON fsl.file_id=f.id JOIN snapshot_layers sl ON sl.id=fsl.snapshot_layer_id JOIN versions v ON v.id=sl.version_id WHERE f.name='duckdb';")
MODERN_VERCOUNT=$(PSQL "SELECT count(*) FROM files f JOIN file_snapshot_layers fsl ON fsl.file_id=f.id JOIN snapshot_layers sl ON sl.id=fsl.snapshot_layer_id JOIN versions v ON v.id=sl.version_id WHERE f.name='modern.duckdb';")

echo "bug-1: legacy companion 'duckdb.wal' present in WAL dir (expected 0 -> it was routed to the files table): $WALDIR_LEGACY"
echo "bug-2: legacy companion 'duckdb.wal' created as a Database File row (expected 1): $FILES_LEGACY"
echo "bug-3: 'rm duckdb.wal' exit code (expected non-zero ENOSYS): $RM_RC  (msg: $RM_OUT)"
echo "bug-4: 'op log -file duckdb' rc=$OP_RC output: $OP_OUT"
echo "bug-5: published versions for 'duckdb' (expected 0): $LEGACY_VERCOUNT"
echo "bug-6: A2 DuckDB re-open+CHECKPOINT of the legacy db failed with ENOSYS surfacing to the client: [$(echo "$A2_OUT" | tr '\n' ' ')]"
echo "bug-7: A5 after restart the legacy db does not read back its 2 rows (expected != 2): [$(echo "$A5_OUT" | tr '\n' ' ')]"
echo "ctl-1: published versions for 'modern.duckdb' (expected >=1): $MODERN_VERCOUNT"
echo "ctl-2: B4 after restart the modern db reads back its rows (expected exactly 2, rc 0): [$(echo "$B4_OUT" | tr '\n' ' ')] rc=$B4_RC"

OP_NOVERSIONS=0
{ [ "$OP_RC" -ne 0 ] || echo "$OP_OUT" | grep -q "No versions found"; } && OP_NOVERSIONS=1

OK=1
[ "$WALDIR_LEGACY" = "0" ] && [ "$FILES_LEGACY" = "1" ] || OK=0
[ "$RM_RC" -ne 0 ] || OK=0
[ "$OP_NOVERSIONS" = "1" ] || OK=0
[ "$LEGACY_VERCOUNT" = "0" ] || OK=0
echo "$A2_OUT" | grep -q "Could not remove file" || OK=0
[ "$(echo "$A5_OUT" | tr -d '[:space:]')" != "2" ] || OK=0
[ "$MODERN_VERCOUNT" -ge 1 ] || OK=0
[ "$B4_RC" -eq 0 ] && [ "$(echo "$B4_OUT" | tr -d '[:space:]')" = "2" ] || OK=0

if [ "$OK" = "1" ]; then
  echo
  echo "REPRODUCTION CONFIRMED (CR-D-8): the legacy 'duckdb.wal' companion is"
  echo "admitted by the filename whitelist but not detected by wal.IsWALFile, so"
  echo "fsx routes it to the Database-File path: it is created as a files-table"
  echo "row instead of an on-disk WAL file, its removal returns ENOSYS instead of"
  echo "triggering CheckpointWAL, and no version is ever published for the"
  echo "legacy-named database (checkpoint-on-removal publication unreachable),"
  echo "while the identical modern-named control publishes a version."
  echo "PASS: bug demonstrated (exit 0)"
  exit 0
else
  echo
  echo "REPRODUCTION NOT CONFIRMED - see markers above."
  echo "FAIL: bug not demonstrated (exit 1)"
  exit 1
fi
CONTAINER
rc=$?
echo
echo "inner script exit code: $rc"
sleep 2
exit "$rc"
