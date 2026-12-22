#!/usr/bin/env bash
# =============================================================================
# CR-D-8 reproduction: "The legacy duckdb.wal companion is treated as a
# database file, blocking publication"
#
# Mechanism under test (worktree @ .specular-output/confirmation/CR-D-8/worktree):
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
# Escalation level: 0 (pure black-box).
#   Real quackfs FUSE server binary + real kernel FUSE mount (Linux container
#   with /dev/fuse) + real DuckDB CLI client + real PostgreSQL metadata store
#   + real LocalStack S3 object store. No source modification, no state
#   injection, no test doubles. The host is macOS where bazil.org/fuse cannot
#   build (no darwin mount implementation), so the Linux target environment is
#   provided by a privileged Docker container — the same Linux + fuse3 +
#   fusermount3 setup the project's Dev Container / CI uses.
#
# Scenario (exactly what a user of an existing legacy-named database does):
#   A (bug):     DuckDB opens /mnt/quackfs/duckdb  -> companion duckdb.wal
#   B (control): DuckDB opens /mnt/quackfs/modern.duckdb -> companion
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
# and survives the restart.
# =============================================================================
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORKTREE="$(cd "$SCRIPT_DIR/../confirmation/CR-D-8/worktree" && pwd)"

NET=crd8net
PG=crd8-postgres
LS=crd8-localstack
GOIMG=golang:1.24-bookworm
DUCKDB_VERSION=1.2.0

echo "== CR-D-8 reproduction =="
echo "worktree: $WORKTREE"

# --- 1. infrastructure (idempotent) ------------------------------------------
docker network inspect "$NET" >/dev/null 2>&1 || docker network create "$NET"

if ! docker inspect "$PG" >/dev/null 2>&1; then
  docker run -d --name "$PG" -e POSTGRES_PASSWORD=postgres -p 127.0.0.1:5543:5432 postgres:16
fi
docker inspect "$PG" >/dev/null 2>&1 || { echo "FATAL: cannot find/start $PG"; exit 1; }
docker network connect "$NET" "$PG" 2>/dev/null || true

if ! docker inspect "$LS" >/dev/null 2>&1; then
  docker run -d --name "$LS" -e SERVICES=s3 -e DEFAULT_REGION=us-east-1 \
    -e AWS_DEFAULT_REGION=us-east-1 -e HOSTNAME_EXTERNAL=localhost \
    -p 127.0.0.1:4590:4566 localstack/localstack:4.14.0
fi
docker network connect "$NET" "$LS" 2>/dev/null || true

# wait for services
for i in $(seq 1 30); do
  docker exec "$PG" pg_isready -U postgres >/dev/null 2>&1 && break
  sleep 1
done
docker exec "$PG" pg_isready -U postgres >/dev/null 2>&1 || { echo "FATAL: postgres not ready"; exit 1; }

echo "== initializing metadata database (schema + clean state) =="
docker exec "$PG" psql -U postgres -c "CREATE DATABASE quackfs;" >/dev/null 2>&1 || true
docker exec -i "$PG" psql -U postgres -d quackfs -q < "$WORKTREE/db/schema.sql" >/dev/null
docker exec "$PG" psql -U postgres -d quackfs -q -c \
  "DELETE FROM heads; DELETE FROM file_snapshot_layers; DELETE FROM chunks; DELETE FROM snapshot_layers; DELETE FROM versions; DELETE FROM checkpoint_upload_reservations; DELETE FROM files;"
docker exec "$LS" awslocal s3 mb "s3://quackfs-bucket" >/dev/null 2>&1 || true
echo "== infrastructure ready ($PG, $LS on network $NET) =="

# --- 2. run the scenario inside the Linux/FUSE container --------------------
docker run --rm -i --privileged --device /dev/fuse \
  --network "$NET" \
  -v "$WORKTREE":/src:ro \
  -v crd8-gocache:/go \
  -e DEBIAN_FRONTEND=noninteractive \
  "$GOIMG" bash -s <<'INNER'
set -uo pipefail
FAIL=0
note()   { echo; echo "### $*"; }
phase()  { echo; echo "=================================================================="; echo "== $*"; echo "=================================================================="; }

export POSTGRES_HOST=crd8-postgres POSTGRES_PORT=5432 POSTGRES_USER=postgres \
       POSTGRES_PASSWORD=postgres POSTGRES_DB=quackfs \
       AWS_ENDPOINT_URL=http://crd8-localstack:4566 AWS_REGION=us-east-1 \
       S3_BUCKET_NAME=quackfs-bucket
export PGPASSWORD=postgres
PSQL() { psql -h crd8-postgres -U postgres -d quackfs -tAc "$1"; }

apt-get update -qq >/dev/null 2>&1
apt-get install -y -qq fuse3 unzip postgresql-client >/dev/null 2>&1
echo "fusermount3: $(fusermount3 --version 2>&1 | head -1)"

ARCH=$(uname -m)
case "$ARCH" in
  aarch64) DDB=duckdb_cli-linux-aarch64.zip ;;
  x86_64)  DDB=duckdb_cli-linux-amd64.zip ;;
  *) echo "FATAL arch $ARCH"; exit 1 ;;
esac
curl -fsSL -o /tmp/duckdb.zip "https://github.com/duckdb/duckdb/releases/download/v1.2.0/$DDB"
unzip -o -q /tmp/duckdb.zip -d /usr/local/bin
echo "duckdb: $(duckdb --version)"

cd /src
GOEXPERIMENT=synctest CGO_ENABLED=0 go build -o /tmp/quackfs ./cmd/quackfs || { echo "FATAL: build quackfs"; exit 1; }
GOEXPERIMENT=synctest CGO_ENABLED=0 go build -o /tmp/op ./cmd/op || { echo "FATAL: build op"; exit 1; }
echo "built quackfs + op from $(git -C /src rev-parse --short HEAD 2>/dev/null || echo worktree)"

mkdir -p /mnt/quackfs /waldir
MNT=/mnt/quackfs

wait_mounted() {
  for _ in $(seq 1 80); do
    grep -q " $MNT fuse" /proc/mounts && return 0
    sleep 0.25
  done
  return 1
}
wait_unmounted() {
  for _ in $(seq 1 80); do
    grep -q " $MNT fuse" /proc/mounts || return 0
    sleep 0.25
  done
  return 1
}

start_fs() {
  /tmp/quackfs -mount $MNT -wal-path /waldir >/tmp/quackfs.log 2>&1 &
  echo $! > /tmp/quackfs.pid
  wait_mounted || { echo "FATAL: mount timeout"; tail -5 /tmp/quackfs.log; return 1; }
  echo "quackfs mounted (pid $(cat /tmp/quackfs.pid)): $(grep " $MNT fuse" /proc/mounts)"
  return 0
}
stop_fs() {
  local pid; pid=$(cat /tmp/quackfs.pid)
  kill "$pid" 2>/dev/null
  for _ in $(seq 1 40); do kill -0 "$pid" 2>/dev/null || break; sleep 0.25; done
  kill -9 "$pid" 2>/dev/null
  fusermount3 -u $MNT 2>/dev/null || umount -l $MNT 2>/dev/null || true
  wait_unmounted || true
  sleep 0.5
}

start_fs || exit 1

# =============================================================================
phase "PHASE A (bug): legacy-named database 'duckdb' via real DuckDB client"

note "A1: create table + insert rows (WAL left on disk via disable_checkpoint_on_shutdown)"
duckdb /mnt/quackfs/duckdb -c "PRAGMA disable_checkpoint_on_shutdown; CREATE TABLE t(id INTEGER, v VARCHAR); INSERT INTO t VALUES (1,'one'),(2,'two');"
echo "A1 exit code: $?"

note "A1-obs: mount listing / WAL dir listing / files table"
ls -la /mnt/quackfs/
echo "-- waldir:"; ls -la /waldir/
echo "-- files table:"; PSQL "SELECT id, name FROM files ORDER BY id;"

note "A2: DuckDB CHECKPOINT (flushes pages to the main file, then unlinks its WAL companion)"
A2_OUT="$(duckdb /mnt/quackfs/duckdb -c "CHECKPOINT;" 2>&1)"; A2_RC=$?
echo "A2 exit code: $A2_RC"
echo "A2 output: $A2_OUT"

note "A2-obs: mount listing / WAL dir / files table"
ls -la /mnt/quackfs/
echo "-- waldir:"; ls -la /waldir/

note "A3: remove the legacy companion through the mount (rm duckdb.wal)"
rm -f /mnt/quackfs/duckdb.wal
echo "A3 exit code: $?"

note "A4: time-travel consumer: op log -file duckdb (version publication check)"
/tmp/op log -file duckdb -plain
echo "A4 exit code: $?"

note "A4-obs: published versions in metadata (join files->layers->versions)"
PSQL "SELECT f.name, v.tag FROM files f JOIN file_snapshot_layers fsl ON fsl.file_id=f.id JOIN snapshot_layers sl ON sl.id=fsl.snapshot_layer_id JOIN versions v ON v.id=sl.version_id ORDER BY f.name;"

note "A5-pre: read data back through the live mount (active layer has it while quackfs is up)"
duckdb /mnt/quackfs/duckdb -readonly -noheader -csv -c "SELECT count(*) FROM t;"
echo "A5-pre exit code: $?"

note "A5: restart quackfs, then read the legacy-named database again (published-version durability)"
stop_fs
start_fs || exit 1
echo "-- mount listing after restart:"; ls -la /mnt/quackfs/
echo "-- read-only open:"; duckdb /mnt/quackfs/duckdb -readonly -noheader -csv -c "SELECT count(*) FROM t;"; echo "rc=$?"
echo "-- read-write open:"; duckdb /mnt/quackfs/duckdb -noheader -csv -c "SELECT count(*) FROM t;"; echo "rc=$?"
A5_OUT="$(duckdb /mnt/quackfs/duckdb -readonly -noheader -csv -c "SELECT count(*) FROM t;" 2>&1; duckdb /mnt/quackfs/duckdb -noheader -csv -c "SELECT count(*) FROM t;" 2>&1)"

# =============================================================================
phase "PHASE B (control): modern-named database 'modern.duckdb' — identical operations"

note "B1: create table + insert rows"
duckdb /mnt/quackfs/modern.duckdb -c "PRAGMA disable_checkpoint_on_shutdown; CREATE TABLE t(id INTEGER, v VARCHAR); INSERT INTO t VALUES (1,'one'),(2,'two');"
echo "B1 exit code: $?"
echo "-- waldir:"; ls -la /waldir/

note "B2: DuckDB CHECKPOINT"
duckdb /mnt/quackfs/modern.duckdb -c "CHECKPOINT;"
echo "B2 exit code: $?"
echo "-- mount:"; ls -la /mnt/quackfs/
echo "-- waldir:"; ls -la /waldir/

note "B3: op log -file modern.duckdb"
/tmp/op log -file modern.duckdb -plain
echo "B3 exit code: $?"
PSQL "SELECT f.name, v.tag FROM files f JOIN file_snapshot_layers fsl ON fsl.file_id=f.id JOIN snapshot_layers sl ON sl.id=fsl.snapshot_layer_id JOIN versions v ON v.id=sl.version_id ORDER BY f.name;"

note "B4: restart quackfs, then read the modern-named database"
stop_fs
start_fs || exit 1
echo "-- mount listing after restart:"; ls -la /mnt/quackfs/
B4_OUT="$(duckdb /mnt/quackfs/modern.duckdb -readonly -noheader -csv -c "SELECT count(*) FROM t;" 2>&1)"
B4_RC=$?
echo "B4 output: $B4_OUT"
echo "B4 exit code: $B4_RC"

# =============================================================================
phase "VERDICT"

WALDIR_LEGACY=$(ls /waldir/ 2>/dev/null | grep -c '^duckdb\.wal$' || true)
FILES_LEGACY=$(PSQL "SELECT count(*) FROM files WHERE name='duckdb.wal';")
FILES_MAIN=$(PSQL "SELECT count(*) FROM files WHERE name='duckdb';")
RM_OUT=$(rm -f /mnt/quackfs/duckdb.wal 2>&1); RM_RC=$?
OP_OUT=$(/tmp/op log -file duckdb -plain 2>&1); OP_RC=$?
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
INNER

RC=$?

# --- 3. teardown -------------------------------------------------------------
if [ "${KEEP:-0}" != "1" ]; then
  docker rm -f "$PG" "$LS" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
  echo "== teardown done =="
else
  echo "== KEEP=1: left $PG and $LS running =="
fi

exit $RC
