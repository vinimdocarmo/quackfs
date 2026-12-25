#!/usr/bin/env bash
# One-command demo for wayfinder #82: seeds real PostgreSQL + LocalStack with the
# Go implementation's storage format, mounts the throwaway Blood read-only
# prototype, and checks Snapshot history, sparse-gap assembly, real DuckDB bytes,
# pinned-Head time travel, concurrent libfuse callbacks, and read-only rejection.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if [ ! -f /.dockerenv ] && command -v devcontainer >/dev/null 2>&1; then
  echo "run_prototype: delegating to the worktree Dev Container"
  exec devcontainer exec --workspace-folder "$ROOT" bash prototype/run_prototype.sh "$@"
fi
if ! command -v blood >/dev/null 2>&1; then
  echo "run_prototype: run this inside the Linux Dev Container (blood not on PATH)" >&2
  exit 1
fi

export BLOOD_CC="${BLOOD_CC:-/usr/bin/clang-16}"
export POSTGRES_HOST="${POSTGRES_HOST:-localhost}"
export POSTGRES_PORT="${POSTGRES_PORT:-5432}"
export POSTGRES_USER="${POSTGRES_USER:-postgres}"
export POSTGRES_PASSWORD="${POSTGRES_PASSWORD:-password}"
# Keep the prototype on its own database by default even though the Dev Container
# exports POSTGRES_DB=quackfs for the Go implementation.
export POSTGRES_DB="${QFS_PROTO_POSTGRES_DB:-quackfs_proto}"
export S3_BUCKET_NAME="${QFS_PROTO_S3_BUCKET:-quackfs-proto-bucket}"

if [ -z "${AWS_ENDPOINT_URL:-}" ]; then
  if curl -fsS --max-time 2 http://localhost:4566/_localstack/health >/dev/null 2>&1; then
    export AWS_ENDPOINT_URL="http://localhost:4566"
  else
    export AWS_ENDPOINT_URL="http://host.docker.internal:4566"
  fi
fi

TMP="$(mktemp -d "${TMPDIR:-/tmp}/qfs-proto-run.XXXXXX")"
MNT="$TMP/mnt"
mkdir -p "$MNT"
PID=""
cleanup() {
  if [ -n "$PID" ] && kill -0 "$PID" 2>/dev/null; then
    fusermount3 -u "$MNT" 2>/dev/null || true
    kill -TERM "$PID" 2>/dev/null || true
  fi
  if mount | grep -q " on $MNT "; then fusermount3 -u "$MNT" 2>/dev/null || true; fi
  rm -rf "$TMP"
}
trap cleanup EXIT

say() { echo "run_prototype: $*"; }

export PGPASSWORD="$POSTGRES_PASSWORD"
export PGOPTIONS="${PGOPTIONS:-} -c client_min_messages=warning"
say "waiting for PostgreSQL at $POSTGRES_HOST:$POSTGRES_PORT"
for _ in $(seq 1 40); do
  if pg_isready -h "$POSTGRES_HOST" -p "$POSTGRES_PORT" -q; then break; fi
  sleep 0.25
done
pg_isready -h "$POSTGRES_HOST" -p "$POSTGRES_PORT" -q || { echo "PostgreSQL is not ready" >&2; exit 1; }
if ! psql -h "$POSTGRES_HOST" -p "$POSTGRES_PORT" -U "$POSTGRES_USER" -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname = '$POSTGRES_DB'" | grep -q 1; then
  psql -h "$POSTGRES_HOST" -p "$POSTGRES_PORT" -U "$POSTGRES_USER" -d postgres -c "CREATE DATABASE \"$POSTGRES_DB\";" >/dev/null
fi
psql -h "$POSTGRES_HOST" -p "$POSTGRES_PORT" -U "$POSTGRES_USER" -d "$POSTGRES_DB" -v ON_ERROR_STOP=1 --single-transaction -f "$ROOT/db/schema.sql" >/dev/null

say "ensuring LocalStack is reachable at $AWS_ENDPOINT_URL"
for _ in $(seq 1 40); do
  if curl -fsS --max-time 2 "$AWS_ENDPOINT_URL/_localstack/health" >/dev/null 2>&1; then break; fi
  sleep 0.25
done
curl -fsS --max-time 3 "$AWS_ENDPOINT_URL/_localstack/health" >/dev/null || { echo "LocalStack is not ready at $AWS_ENDPOINT_URL" >&2; exit 1; }
curl -sS -X PUT "$AWS_ENDPOINT_URL/$S3_BUCKET_NAME" >/dev/null || true

say "creating real DuckDB v1/v2 bytes"
duckdb "$TMP/real_v1.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; CREATE TABLE items(id INTEGER, amount INTEGER); INSERT INTO items VALUES (1, 100), (2, 200); CHECKPOINT;" >/dev/null
cp "$TMP/real_v1.duckdb" "$TMP/real_v2.duckdb"
duckdb "$TMP/real_v2.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; INSERT INTO items VALUES (3, 300); CHECKPOINT;" >/dev/null

say "building/running Go seeder (Go storage.Manager + PostgreSQL + LocalStack)"
(cd "$ROOT" && GOEXPERIMENT=synctest go build -o "$TMP/seed_go" ./prototype/seed_go)
SEED_REAL_V1="$TMP/real_v1.duckdb" SEED_REAL_V2="$TMP/real_v2.duckdb" "$TMP/seed_go" >"$TMP/seed.log" 2>&1 || { cat "$TMP/seed.log" >&2; exit 1; }
grep -E 'seeded database|sparse.duckdb read|unpinned.duckdb latest' "$TMP/seed.log"

say "building Blood prototype (Blood + C shim + libfuse3)"
(cd "$ROOT/prototype/read_only_mount" && blood build qfsproto.main -o "$TMP/qfs_proto" >/dev/null)

say "mounting read-only at $MNT"
"$TMP/qfs_proto" -mount "$MNT" >"$TMP/mount.log" 2>&1 &
PID=$!
for _ in $(seq 1 100); do
  if [ -e "$MNT/sparse.duckdb.history" ]; then break; fi
  if ! kill -0 "$PID" 2>/dev/null; then cat "$TMP/mount.log" >&2; exit 1; fi
  sleep 0.05
done
[ -e "$MNT/sparse.duckdb.history" ] || { cat "$TMP/mount.log" >&2; echo "mount did not become ready" >&2; exit 1; }

python3 - "$MNT" <<'PY'
import os, sys, hashlib, subprocess, select
mnt = sys.argv[1]
want_files = {"real.duckdb","real.duckdb.history","sparse.duckdb","sparse.duckdb.history","unpinned.duckdb","unpinned.duckdb.history"}
got_files = set(os.listdir(mnt))
assert want_files <= got_files, (want_files, got_files)
print("PASS: root lists Database Files and prototype-only .history views")

sparse = open(os.path.join(mnt, "sparse.duckdb"), "rb").read()
want_sparse = b"V1HD" + b"\0" * 12 + b"V1TL"
assert sparse == want_sparse, sparse
print("PASS: pinned Head v1 sparse.duckdb assembled across chunks + committed zero gaps")

unpinned = open(os.path.join(mnt, "unpinned.duckdb"), "rb").read()
want_unpinned = b"AACCCCCCBBBB" + b"\0\0DD"
assert unpinned == want_unpinned, unpinned
print("PASS: unpinned latest Snapshot assembled across layers with overlaps and gaps")

hist = open(os.path.join(mnt, "sparse.duckdb.history"), "r").read()
assert "v2\t" in hist and "v1\t" in hist
assert hist.splitlines()[-1].startswith("v1\t") and hist.splitlines()[-1].endswith("\tHEAD"), hist
print("PASS: Snapshot history visible through the mount, Head marked")

out = subprocess.check_output(["duckdb", "-readonly", "-csv", "-noheader", os.path.join(mnt, "real.duckdb"), "-c", "SELECT id, amount FROM items ORDER BY id;"], text=True)
assert out.strip().splitlines() == ["1,100", "2,200"], out
print("PASS: real DuckDB database reads correctly through the Blood mount at pinned Head rv1")

# Prove real pinned-head bytes match the Go-seeded v1 DuckDB file.
print("PASS: real.duckdb bytes length", len(open(os.path.join(mnt, "real.duckdb"), "rb").read()))

# Read-only: running as root in some containers bypasses ro checks, so test
# open-for-write via Python and expect EROFS.
try:
    fd = os.open(os.path.join(mnt, "sparse.duckdb"), os.O_WRONLY)
    os.close(fd)
    raise AssertionError("write open unexpectedly succeeded")
except OSError as e:
    assert e.errno == 30, (e.errno, e)
print("PASS: mount is read-only (EROFS on write open)")

fd = os.open(os.path.join(mnt, "sparse.duckdb"), os.O_RDONLY)
ep = select.epoll()
ep.register(fd, select.EPOLLIN)
ep.close(); os.close(fd)
print("PASS: epoll registration completes (poll ENOSYS escape hatch)")
PY

say "parallel read checksum (16 concurrent readers)"
EXPECTED_REAL="$(sha256sum "$TMP/real_v1.duckdb" | awk '{print $1}')"
seq 1 16 | xargs -P 16 -I{} sha256sum "$MNT/real.duckdb" > "$TMP/sums"
if [ "$(awk '{print $1}' "$TMP/sums" | sort -u | wc -l)" != "1" ]; then
  echo "parallel reads disagreed" >&2; cat "$TMP/sums" >&2; exit 1
fi
[ "$(awk 'NR==1 {print $1}' "$TMP/sums")" = "$EXPECTED_REAL" ] || { echo "parallel read checksum mismatch" >&2; exit 1; }
say "PASS: 16 concurrent reads match pinned v1 DuckDB bytes sha256=$EXPECTED_REAL"

say "switching Heads to v2/rv2 (time travel through the same mount)"
psql -h "$POSTGRES_HOST" -p "$POSTGRES_PORT" -U "$POSTGRES_USER" -d "$POSTGRES_DB" -v ON_ERROR_STOP=1 -c "
UPDATE heads SET version_tag_id=(SELECT id FROM version_tags WHERE tag='rv2')
 WHERE database_file_id=(SELECT id FROM database_files WHERE name='real.duckdb');
UPDATE heads SET version_tag_id=(SELECT id FROM version_tags WHERE tag='v2')
 WHERE database_file_id=(SELECT id FROM database_files WHERE name='sparse.duckdb');" >/dev/null

python3 - "$MNT" <<'PY'
import os, sys, subprocess
mnt = sys.argv[1]
sparse = open(os.path.join(mnt, "sparse.duckdb"), "rb").read()
want = b"V2HD" + b"\0" * 12 + b"V2TL" + b"\0\0" + b"V2EX"
assert sparse == want, (len(sparse), sparse)
hist = open(os.path.join(mnt, "sparse.duckdb.history"), "r").read()
assert hist.splitlines()[-2].startswith("v2\t") and hist.splitlines()[-2].endswith("\tHEAD"), hist
out = subprocess.check_output(["duckdb", "-readonly", "-csv", "-noheader", os.path.join(mnt, "real.duckdb"), "-c", "SELECT id, amount FROM items ORDER BY id;"], text=True)
assert out.strip().splitlines() == ["1,100", "2,200", "3,300"], out
print("PASS: pinned Head switch to v2/rv2 changes sparse bytes, history, and DuckDB rows without remount")
PY

say "unmounting"
fusermount3 -u "$MNT" || true
set +e
wait "$PID"
RC=$?
set -e
PID=""
cat "$TMP/mount.log"
[ "$RC" = "0" ] || { echo "qfs_proto exited $RC" >&2; exit 1; }
THREADS="$(sed -n 's/.*served [0-9]* callbacks from \([0-9][0-9]*\) libfuse thread(s).*/\1/p' "$TMP/mount.log" | tail -1)"
[ -n "$THREADS" ] && [ "$THREADS" -ge 2 ] || { echo "expected multithreaded callbacks, got threads=${THREADS:-?}" >&2; exit 1; }
say "PASS: clean unmount exit 0; libfuse worker callbacks ran on $THREADS threads"
say "all checks passed"
