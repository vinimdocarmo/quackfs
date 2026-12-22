#!/usr/bin/env bash
# =============================================================================
# Reproduction test for finding MC-2:
#   "A pinned DuckDB reader replays WAL outside the selected version"
#
# Mechanism under test (affected sites):
#   internal/fsx/fsx.go:106      - Dir.Lookup resolves the WAL companion with no head check
#   internal/fsx/fsx.go:342     - walFile.Read serves current companion bytes, unfiltered by head
#   internal/storage/wal/wal.go:230 - failed CheckpointWAL retains the companion on disk
#
# Escalation level: 0 (pure black-box). Every operation goes through shipped
# public interfaces only:
#   - the `quackfs` FUSE mount binary (cmd/quackfs) on a real /dev/fuse mount
#   - the `duckdb` CLI v1.2.1 as the real consumer (fresh process per query)
#   - the `op` CLI (cmd/op) public time-travel commands (`op log`, `op head set`)
#   - unlink(2) of the companion through the mount (what DuckDB CHECKPOINT does)
# No source modification, no state injection, no test hooks, no timing tricks.
#
# Scenario (mirrors the MC_hunt_2 counterexample: publish -> pin head ->
# post-pin WAL write with failed checkpoint -> fresh reader replays companion
# over the pinned version):
#   1. duckdb: CREATE TABLE items, INSERT 1, CHECKPOINT  -> publication V1
#   2. op head set -file travel.duckdb -version <V1>     -> time-travel pin
#   3. duckdb -readonly: SELECT                           -> expect row "1" only
#   4. duckdb (rw): INSERT 2; CHECKPOINT                  -> checkpoint FAILS
#        (main-file write rejected EROFS on the pinned file / publication
#         rejected for pinned file) -> companion RETAINED with row 2
#   5. rm <mount>/travel.duckdb.wal                       -> wal.go:230 route:
#        CheckpointWAL rejects the pinned file -> unlink fails -> companion retained
#   6. duckdb -readonly: SELECT                           -> BUG if row "2" appears:
#        committed history still has only V1 and the head pin never moved.
#
# Expected (correct) behavior: step 6 returns only row 1 — a reader of a pinned
# version must not observe records written after that version was pinned.
# =============================================================================
set -uo pipefail

REPRO_DIR="$(cd "$(dirname "$0")" && pwd)"
LOG="${MC2_LOG:-$REPRO_DIR/MC-2-pinned-wal-replay.log}"

# Repository checkout to reproduce against: defaults to the checkout this
# script lives in (walks up to the directory containing go.mod).
REPO_ROOT="${REPO_ROOT:-}"
if [ -z "$REPO_ROOT" ]; then
    _d="$REPRO_DIR"
    while [ "$_d" != "/" ]; do
        [ -f "$_d/go.mod" ] && REPO_ROOT="$_d" && break
        _d="$(dirname "$_d")"
    done
fi
[ -n "$REPO_ROOT" ] || { echo "FATAL: cannot locate the quackfs checkout (go.mod) above $REPRO_DIR; set REPO_ROOT"; exit 2; }
WORKTREE="${MC2_WORKTREE:-$REPO_ROOT}"
QUACKFS_SOURCE="${QUACKFS_SOURCE:-$REPO_ROOT}"

exec > >(tee "$LOG") 2>&1

echo "=== MC-2 reproduction ==="
echo "worktree: $WORKTREE"
echo "log:      $LOG"

# --- Preflight: report the revision under test --------------------------------
cd "$WORKTREE" || exit 2
echo "reproducing against checkout: $WORKTREE @ $(git rev-parse HEAD)"
echo "(finding confirmed at 61c9c73b247d5ce1f007cc971a166d2a8436ee03; the source staged below is this checkout's committed HEAD)"

# --- Start (or reuse) the QuackFS Dev Container (recipe: harness/run.sh) -----
cd "$QUACKFS_SOURCE" || exit 2
echo "--- devcontainer up (timeout 240s) ---"
started=$(timeout 240 env TMPDIR="$(mktemp -d)" devcontainer up --workspace-folder .)
cid=$(python3 -c 'import json,sys; print(json.loads(sys.stdin.read().splitlines()[-1])["containerId"])' <<<"$started")
echo "container: $cid"

stage=$(docker exec -u codespace "$cid" mktemp -d /var/tmp/quackfs-mc2.XXXXXXXX)
cleanup_stage() { docker exec -u codespace "$cid" rm -r -- "$stage" || true; }
trap cleanup_stage EXIT
echo "stage:    $stage"

docker exec -u codespace "$cid" mkdir "$stage/artifact"

# Stage the checkout's committed source tree (no instrumentation, no local edits).
(git -C "$WORKTREE" archive HEAD | docker exec -i -u codespace "$cid" tar -xf - -C "$stage/artifact") || exit 2
echo "staged committed source at $(git -C "$WORKTREE" rev-parse --short HEAD)"

# --- Run the whole scenario inside the container -----------------------------
DB="mc2_repro_$(date +%s)_$$"
BUCKET="mc2-repro-$(date +%s)-$$"
docker exec -i -u codespace -w "$stage" \
    -e STAGE="$stage" -e DB="$DB" -e BUCKET="$BUCKET" \
    -e MNT="$stage/mnt" -e WALDIR="$stage/waldir" \
    "$cid" bash -s <<'CONTAINER'
set -uo pipefail
cd "$STAGE"

echo "duckdb: $(duckdb --version)"

echo "=== [setup] localstack + isolated PostgreSQL DB + S3 bucket ==="
timeout 120 make -C artifact localstack.start || { echo "SETUP-FAIL localstack"; exit 3; }
export PGPASSWORD=password
createdb -h localhost -U postgres "$DB" || { echo "SETUP-FAIL createdb"; exit 3; }
psql -h localhost -U postgres -d "$DB" -v ON_ERROR_STOP=1 -f artifact/db/schema.sql >/dev/null || { echo "SETUP-FAIL schema"; exit 3; }
docker exec localstack awslocal s3 mb "s3://$BUCKET" >/dev/null || { echo "SETUP-FAIL bucket"; exit 3; }

echo "=== [setup] build shipped binaries (cmd/quackfs, cmd/op) ==="
(cd artifact && timeout 300 env GOEXPERIMENT=synctest go build -o "$STAGE/quackfs.bin" ./cmd/quackfs) || { echo "SETUP-FAIL build quackfs"; exit 3; }
(cd artifact && timeout 300 env GOEXPERIMENT=synctest go build -o "$STAGE/op.bin" ./cmd/op) || { echo "SETUP-FAIL build op"; exit 3; }

echo "=== [setup] start the real quackfs mount (public entry point) ==="
mkdir -p "$MNT" "$WALDIR"
env POSTGRES_HOST=localhost POSTGRES_PORT=5432 POSTGRES_USER=postgres \
    POSTGRES_PASSWORD=password POSTGRES_DB="$DB" \
    AWS_ENDPOINT_URL=http://localhost:4566 AWS_REGION=us-east-1 \
    S3_BUCKET_NAME="$BUCKET" \
    ./quackfs.bin -mount "$MNT" -wal-path "$WALDIR" > "$STAGE/quackfs.log" 2>&1 &
QPID=$!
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

OP=(env POSTGRES_HOST=localhost POSTGRES_PORT=5432 POSTGRES_USER=postgres POSTGRES_PASSWORD=password POSTGRES_DB="$DB" ./op.bin)
DBF="$MNT/travel.duckdb"
WALF="$WALDIR/travel.duckdb.wal"
# version rows in `op log -plain` output: lines after the ---- separator with >=2 fields
count_versions() { printf '%s\n' "$1" | awk '/^-+$/ {sep=NR; next} sep && NR>sep && NF>=2 {n++} END {print n+0}'; }
first_tag()     { printf '%s\n' "$1" | awk '/^-+$/ {sep=NR; next} sep && NR>sep && NF>=2 {print $1; exit}'; }
count_head()    { printf '%s\n' "$1" | awk '/^-+$/ {sep=NR; next} sep && NR>sep && NF>=2 && /<---/ {n++} END {print n+0}'; }

echo
echo "=== STEP 1: seed via public consumer: CREATE TABLE, INSERT 1, CHECKPOINT ==="
out=$(timeout 60 duckdb "$DBF" -c "PRAGMA disable_checkpoint_on_shutdown; CREATE TABLE items(id INTEGER); INSERT INTO items VALUES (1); CHECKPOINT;" 2>&1)
rc=$?
echo "rc=$rc out: $out"
[ $rc -eq 0 ] || { echo "STEP1-FAIL"; exit 4; }

echo
echo "=== STEP 2: public time-travel CLI: inspect committed history ==="
log1=$("${OP[@]}" log -file travel.duckdb -plain 2>&1)
echo "$log1"
TAG=$(first_tag "$log1")
[ -n "$TAG" ] || { echo "STEP2-FAIL no version tag"; exit 4; }
V1_COUNT=$(count_versions "$log1")
echo "versions=$V1_COUNT pin-target-tag=$TAG"
[ "$V1_COUNT" = "1" ] || { echo "STEP2-FAIL expected exactly 1 version"; exit 4; }

echo
echo "=== STEP 3: public time-travel CLI: op head set (pin to the only publication) ==="
out=$("${OP[@]}" head set -file travel.duckdb -version "$TAG" 2>&1)
rc=$?
echo "rc=$rc out: $out"
[ $rc -eq 0 ] || { echo "STEP3-FAIL"; exit 4; }

echo
echo "=== STEP 4: fresh readonly DuckDB reader on the pinned file ==="
before=$(timeout 60 duckdb "$DBF" -readonly -csv -noheader -c "SELECT id FROM items ORDER BY id;" 2>&1)
rc=$?
echo "rc=$rc rows-before=[${before//$'\n'/;}]"
[ $rc -eq 0 ] || { echo "STEP4-FAIL"; exit 4; }
[ "$before" = "1" ] || { echo "STEP4-FAIL pinned read before write not clean: $before"; exit 4; }

echo
echo "=== STEP 5: writer session under the pin: INSERT 2; CHECKPOINT ==="
attempt=$(timeout 60 duckdb "$DBF" -c "PRAGMA disable_checkpoint_on_shutdown; INSERT INTO items VALUES (2); CHECKPOINT;" 2>&1)
rc=$?
echo "rc=$rc out: $attempt"
echo "-- companion after writer session:"
if wal_size=$(stat -c %s "$WALF" 2>/dev/null); then
    echo "companion exists, size=${wal_size}B"
else
    echo "STEP5-FAIL: no companion retained"; exit 4
fi
[ "${wal_size:-0}" -gt 0 ] || { echo "STEP5-FAIL empty companion"; exit 4; }

echo
echo "=== STEP 6: unlink the companion through the mount (wal.go:230 route) ==="
rm_out=$(rm "$MNT/travel.duckdb.wal" 2>&1)
rm_rc=$?
echo "rm rc=$rm_rc out: ${rm_out:-<none>}"
if [ -e "$WALF" ]; then echo "companion retained after failed unlink (size=$(stat -c %s "$WALF")B)"; else echo "STEP6-FAIL companion gone"; fi

echo
echo "=== STEP 7: THE TEST — fresh readonly DuckDB reader on the pinned file ==="
after=$(timeout 60 duckdb "$DBF" -readonly -csv -noheader -c "SELECT id FROM items ORDER BY id;" 2>&1)
rc=$?
echo "rc=$rc rows-after=[${after//$'\n'/;}]"
[ $rc -eq 0 ] || { echo "STEP7-FAIL reader errored: $after"; exit 4; }

echo
echo "=== STEP 8: committed history and head pin unchanged? ==="
log2=$("${OP[@]}" log -file travel.duckdb -plain 2>&1)
echo "$log2"
V2_COUNT=$(count_versions "$log2")
HEAD_SET=$(count_head "$log2")
echo "versions-after=$V2_COUNT head-still-set=$HEAD_SET"

echo
echo "=== quackfs server log (errors visible above are the pinned writes) ==="
grep -E "ERROR|Error|read-only|Cannot" "$STAGE/quackfs.log" | tail -8 || true

echo
echo "=================== MC-2 REPRODUCTION SUMMARY ==================="
echo "pin tag:                 $TAG"
echo "rows before writer:      [$before]"
echo "checkpoint output:       ${attempt//$'\n'/ }"
echo "companion retained:      ${wal_size}B (after writer), $(stat -c %s "$WALF" 2>/dev/null || echo gone)B (final)"
echo "rows after (pinned read): [$after]"
echo "committed versions:      before=$V1_COUNT after=$V2_COUNT  head-still-set=$HEAD_SET"
if [ "$after" = "$(printf '1\n2')" ] && [ "$V2_COUNT" = "1" ] && [ "$HEAD_SET" -ge 1 ]; then
    echo "BUG TRIGGERED: the head-pinned reader observed row 2, which exists in NO"
    echo "publication (committed history = {V1} only, head pin never moved). The"
    echo "retained WAL companion was replayed by the fresh DuckDB engine over the"
    echo "pinned main file (fsx.go:106/342 + wal.go:230)."
    echo "BUG_TRIGGERED=yes"
    exit 0
else
    echo "BUG_TRIGGERED=no (pinned reader returned: [$after])"
    exit 1
fi
echo "================================================================="
CONTAINER
rc=$?
echo
echo "inner script exit code: $rc"
sleep 2
exit "$rc"
