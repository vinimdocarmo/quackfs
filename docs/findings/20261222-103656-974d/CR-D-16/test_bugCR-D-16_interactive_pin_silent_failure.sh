#!/bin/bash
# =============================================================================
# Reproduction test for finding CR-D-16
# "Interactive pin and clear failures are silently ignored"
#   cmd/op/main.go:528 (enter -> SetHead) and cmd/op/main.go:538 (d -> DeleteHead)
#
# What it does (all through the REAL public interface — the op binary itself,
# driven through a real pseudo-terminal, against a real PostgreSQL):
#
#  CONTROL A  : healthy storage, TUI pin (down+enter)  -> pin applies, UI moves
#  BASELINE B : direct `op head set` / `op head clear` on a file deleted
#               concurrently -> "Error: failed to get file ID" + exit 1
#  BUG C      : TUI pin (down+enter) on a file deleted concurrently
#               -> storage fails; what does the user see? exit code?
#  BUG D      : TUI clear ('d') on a file deleted concurrently
#  BUG E      : TUI pin while PostgreSQL is down (outage trigger)
#  BUG F      : TUI clear while PostgreSQL is down (outage trigger)
#
# The failure triggers are real-world events (concurrent file deletion by
# another client / database outage), induced while the interactive session is
# open, exactly as the trigger scenario in investigation.md describes.
# No source code of the system under test is modified; no failpoints are used.
#
# All waits are bounded (batch-mode safe). No timers, no schedulers.
# =============================================================================
set -u

# Runs INSIDE the repo Dev Container (which has the docker CLI and python3).
# The outage scenarios must stop/restart PostgreSQL, so this script runs its
# own ephemeral postgres container (created and removed here) instead of
# stopping the Dev Container's shared instance; everything else is standard.
REPRO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="${CRD16_WORKTREE:-}"
if [ -z "$REPO_ROOT" ]; then
  d="$REPRO_DIR"
  while [ "$d" != "/" ]; do
    [ -f "$d/go.mod" ] && REPO_ROOT="$d" && break
    d="$(dirname "$d")"
  done
fi
[ -n "$REPO_ROOT" ] || { echo "FATAL: cannot locate the quackfs checkout (go.mod) above $REPRO_DIR; set CRD16_WORKTREE"; exit 2; }
CONTAINER="${CRD16_CONTAINER:-quackfs-crd16-pg}"
PG_PORT="${CRD16_PG_PORT:-5577}"
WORK="$(mktemp -d /tmp/quackfs-crd16.XXXXXXXX)"
OP_BIN="$WORK/crd16-op"
DUMPDIR="${CRD16_DUMPDIR:-$WORK/pty}"
mkdir -p "$DUMPDIR"

echo "== CR-D-16 reproduction =="
echo "repo     : $REPO_ROOT"
echo "container: $CONTAINER (127.0.0.1:$PG_PORT)"
echo

mkdir -p "$WORK"

# ---------------------------------------------------------------------------
# 1. PostgreSQL (metadata store used by the op tool)
# ---------------------------------------------------------------------------
if ! docker inspect "$CONTAINER" >/dev/null 2>&1; then
  echo "starting postgres container $CONTAINER..."
  docker run -d --name "$CONTAINER" \
    -e POSTGRES_USER=postgres -e POSTGRES_PASSWORD=password -e POSTGRES_DB=quackfs \
    -p 127.0.0.1:"$PG_PORT":5432 postgres:16 >/dev/null || { echo "FATAL: cannot start container"; exit 2; }
fi
if [ "$(docker inspect --format '{{.State.Running}}' "$CONTAINER")" != "true" ]; then
  docker start "$CONTAINER" >/dev/null || { echo "FATAL: cannot start container"; exit 2; }
fi
ready=0
for i in $(seq 1 60); do
  if docker exec "$CONTAINER" pg_isready -U postgres >/dev/null 2>&1; then ready=1; break; fi
  sleep 0.5
done
[ "$ready" = "1" ] || { echo "FATAL: postgres not ready"; exit 2; }
echo "postgres: ready"

# schema
docker exec -i "$CONTAINER" psql -U postgres -d quackfs -v ON_ERROR_STOP=1 -q < "$REPO_ROOT/db/schema.sql" \
  || { echo "FATAL: schema apply failed"; exit 2; }
echo "schema  : applied"

# ---------------------------------------------------------------------------
# 2. Build the op binary from the worktree under test
# ---------------------------------------------------------------------------
if [ ! -x "$OP_BIN" ] || [ "${CRD16_FORCE_BUILD:-0}" = "1" ]; then
  (cd "$REPO_ROOT" && go build -o "$OP_BIN" ./cmd/op) || { echo "FATAL: build failed"; exit 2; }
fi
echo "op bin  : $OP_BIN"
echo

# ---------------------------------------------------------------------------
# 3. Run the pty driver with all scenarios
# ---------------------------------------------------------------------------
export CRD16_PG_CONTAINER="$CONTAINER" CRD16_PG_PORT="$PG_PORT" CRD16_OP_BIN="$OP_BIN" CRD16_DUMPDIR="$DUMPDIR"
python3 - "$@" <<'PYEOF'
import fcntl, os, pty, re, select, signal, struct, subprocess, sys, termios, time

CONTAINER = os.environ["CRD16_PG_CONTAINER"]
PG_PORT   = os.environ["CRD16_PG_PORT"]
OP_BIN    = os.environ["CRD16_OP_BIN"]
FILE      = "travel.duckdb"
NEW_TAG   = "323e4567-e89b-12d3-a456-426614174222"   # newest, head at open
OLD_TAG   = "223e4567-e89b-12d3-a456-426614174111"   # older, pin target

ANSI = re.compile(rb'\x1b\[[0-9;?]*[a-zA-Z]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[()][A-Z0-9]')

def psql(sql, check=True):
    r = subprocess.run(
        ["docker", "exec", "-i", CONTAINER, "psql", "-U", "postgres", "-d", "quackfs",
         "-v", "ON_ERROR_STOP=1", "-Atq", "-c", sql],
        capture_output=True, text=True, timeout=30)
    if check and r.returncode != 0:
        raise RuntimeError("psql failed: %s" % r.stderr.strip())
    return r.stdout.strip()

def reset_fixture():
    psql(f"""
TRUNCATE heads, file_snapshot_layers, chunks, snapshot_layers,
      checkpoint_upload_reservations, versions, files RESTART IDENTITY CASCADE;
INSERT INTO files (name) VALUES ('{FILE}');
INSERT INTO versions (tag) VALUES ('{OLD_TAG}');   -- id 1
INSERT INTO versions (tag) VALUES ('{NEW_TAG}');   -- id 2
INSERT INTO snapshot_layers (version_id, object_key) VALUES (1, 'obj-older');  -- sl id 1
INSERT INTO snapshot_layers (version_id, object_key) VALUES (2, 'obj-newest'); -- sl id 2
INSERT INTO file_snapshot_layers (file_id, snapshot_layer_id) VALUES (1,1),(1,2);
INSERT INTO heads (file_id, version_id) VALUES (1,2);  -- head = NEW_TAG
""")

def delete_file():
    # what a concurrent client deleting the file does to metadata
    psql("DELETE FROM heads WHERE file_id=1;"
         "DELETE FROM file_snapshot_layers WHERE file_id=1;"
         "DELETE FROM files WHERE id=1;")

def stop_db():
    subprocess.run(["docker", "stop", "-t", "2", CONTAINER],
                   capture_output=True, timeout=90)

def start_db():
    subprocess.run(["docker", "start", CONTAINER], capture_output=True, timeout=90)
    for _ in range(120):
        r = subprocess.run(["docker", "exec", CONTAINER, "pg_isready", "-U", "postgres"],
                           capture_output=True)
        if r.returncode == 0:
            return
        time.sleep(0.5)
    raise RuntimeError("postgres did not come back after restart")

def head_tag():
    return psql("SELECT v.tag FROM heads h JOIN versions v ON h.version_id=v.id WHERE h.file_id=1")

def file_count():
    return psql("SELECT count(*) FROM files WHERE name='%s'" % FILE)

class TUI:
    """Runs `op log -file travel.duckdb` in a real 120x40 pty."""
    def __init__(self):
        master, slave = pty.openpty()
        fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack('HHHH', 40, 120, 0, 0))
        pid = os.fork()
        if pid == 0:  # child: new session, pty as controlling terminal
            os.setsid()
            fcntl.ioctl(slave, termios.TIOCSCTTY, 0)
            os.dup2(slave, 0); os.dup2(slave, 1); os.dup2(slave, 2)
            if slave > 2:
                os.close(slave)
            os.close(master)
            env = {
                "PATH": "/usr/bin:/bin:/usr/sbin:/sbin",
                "TERM": "xterm-256color",
                "POSTGRES_HOST": "127.0.0.1",
                "POSTGRES_PORT": PG_PORT,
                "POSTGRES_USER": "postgres",
                "POSTGRES_PASSWORD": "password",
                "POSTGRES_DB": "quackfs",
            }
            os.execve(OP_BIN, [OP_BIN, "log", "-file", FILE], env)
        os.close(slave)
        self.pid, self.master = pid, master
        self.out = bytearray()

    def _pump(self, timeout):
        r, _, _ = select.select([self.master], [], [], timeout)
        if r:
            try:
                chunk = os.read(self.master, 65536)
            except OSError:            # EIO: child exited
                return
            if chunk:
                self.out += chunk

    def wait_render(self, timeout=25):
        deadline = time.time() + timeout
        while time.time() < deadline:
            if OLD_TAG.encode() in self.out and NEW_TAG.encode() in self.out:
                self._pump(0.3)
                return True
            self._pump(0.2)
        return False

    def send(self, data):
        os.write(self.master, data)

    def settle(self, secs):
        deadline = time.time() + secs
        while time.time() < deadline:
            self._pump(0.2)

    def quit(self, timeout=10):
        self.send(b"q")
        deadline = time.time() + timeout
        status = None
        while time.time() < deadline:
            self._pump(0.2)
            pid, st = os.waitpid(self.pid, os.WNOHANG)
            if pid == self.pid:
                status = st
                break
        if status is None:
            print("  !! TUI did not exit after 'q'; killing")
            os.kill(self.pid, signal.SIGKILL)
            os.waitpid(self.pid, 0)
            return None
        self.settle(0.3)
        # os.waitstatus_to_exitcode is 3.9+; the Dev Container has Python 3.8
        if os.WIFEXITED(status):
            return os.WEXITSTATUS(status)
        return -os.WTERMSIG(status)

    def text(self):
        return ANSI.sub(b"", bytes(self.out)).decode("utf-8", "replace")

    def dump(self, path):
        with open(path, "wb") as f:
            f.write(bytes(self.out))

    def diag_lines(self):
        """Storage-layer ERR diagnostics that hit stderr mid-session."""
        return [l.strip() for l in self.text().splitlines() if " ERRO" in l or " ERR " in l]

    def post_exit_text(self):
        """Text the terminal shows after the alternate screen is left."""
        raw = bytes(self.out)
        idx = raw.rfind(b"\x1b[?1049l")
        if idx == -1:
            return "(no alt-screen exit seen)"
        return ANSI.sub(b"", raw[idx:]).decode("utf-8", "replace")

def has_row_with(tag, mark):
    return any(tag in line and mark in line for line in tui.text().splitlines())

def cli_error_seen(tui):
    txt = tui.text()
    return ("Error:" in txt) or ("Error: " in tui.post_exit_text())

def storage_diagnostic_seen(tui, needle):
    return needle in tui.text()

# ---------------------------------------------------------------- scenarios --

def scenario(name):
    print("=" * 78)
    print(name)
    print("=" * 78)

print("fixture: travel.duckdb, 2 versions, head = NEW_TAG =", NEW_TAG)
print("         pin target (older)                 =", OLD_TAG)

# --- CONTROL A: healthy storage, TUI pin applies -----------------------------
scenario("CONTROL A — TUI pin on healthy storage (down + enter)")
reset_fixture()
tui = TUI()
ok = tui.wait_render()
print("  render           : %s" % ("OK" if ok else "TIMEOUT"))
tui.send(b"\x1b[B"); tui.settle(0.4)          # down -> older row
tui.send(b"\r");  tui.settle(2.0)              # enter -> pin older
code = tui.quit()
moved = has_row_with(OLD_TAG, "\u2713")
print("  exit code        : %s" % code)
print("  UI check-mark    : %s" % ("moved to OLDER row (visible success feedback)" if moved else "did NOT move"))
print("  head in postgres : %s" % head_tag())
print("  verdict          : %s" % ("pin APPLIED (control behaves as documented)"
                                    if code == 0 and moved and head_tag() == OLD_TAG
                                    else "CONTROL FAILED — repro environment problem"))
tui_out_a = tui.text()
tui.dump(os.path.join(os.environ.get("CRD16_DUMPDIR", "/tmp"), "scenario_A_pin_ok.pty.bin"))

# --- BASELINE B: direct commands on the same broken state --------------------
scenario("BASELINE B — direct `op head set` / `op head clear` after concurrent file deletion")
reset_fixture()
delete_file()
env = {"PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "TERM": "xterm-256color",
       "POSTGRES_HOST": "127.0.0.1", "POSTGRES_PORT": PG_PORT,
       "POSTGRES_USER": "postgres", "POSTGRES_PASSWORD": "password",
       "POSTGRES_DB": "quackfs"}
for args in (["head", "set", "-file", FILE, "-version", OLD_TAG],
            ["head", "clear", "-file", FILE]):
    r = subprocess.run([OP_BIN] + args, capture_output=True, text=True, env=env, timeout=30)
    print("  $ op %s" % " ".join(args))
    print("    exit code : %d" % r.returncode)
    print("    stderr    : %s" % (r.stderr.strip().splitlines()[-1] if r.stderr.strip() else "(empty)"))

# --- BUG C: TUI pin on concurrently deleted file ------------------------------
scenario("BUG C — interactive pin (down + enter) after concurrent file deletion")
reset_fixture()
tui = TUI()
ok = tui.wait_render()
print("  render           : %s" % ("OK" if ok else "TIMEOUT"))
delete_file()                                   # the world changes under the open session
tui.send(b"\x1b[B"); tui.settle(0.4)
tui.send(b"\r");  tui.settle(2.0)
code = tui.quit()
moved = has_row_with(OLD_TAG, "\u2713")
print("  exit code        : %s" % code)
print("  pin applied (UI) : %s" % ("check-mark moved to older row" if moved else "NO (check-mark stayed on head row)"))
print("  pin applied (DB) : %s" % ("file rows present" if file_count() != "0" else "NO — file deleted, nothing pinned"))
print("  'Error:' shown by CLI (UI or post-exit): %s" % ("YES" if cli_error_seen(tui) else "NO"))
print("  storage ERR diagnostic in pty stream   : %s" % ("YES (transient, garbled into the alt screen)"
                                                         if storage_diagnostic_seen(tui, "Failed to get file ID") else "no"))
print("  post-exit terminal shows              : %r" % tui.post_exit_text()[:120])
tui.dump(os.path.join(os.environ.get("CRD16_DUMPDIR", "/tmp"), "scenario_C_pin_deleted.pty.bin"))
for dl in tui.diag_lines():
    print("    [pty stream line] %s" % dl)
print("  verdict          : %s" % ("SILENT FAILURE — user told nothing, exit code 0"
                                    if code == 0 and not moved and not cli_error_seen(tui)
                                    else "failure was surfaced (finding not reproduced here)"))

# --- BUG D: TUI clear on concurrently deleted file ----------------------------
scenario("BUG D — interactive clear ('d') after concurrent file deletion")
reset_fixture()
tui = TUI()
ok = tui.wait_render()
print("  render           : %s" % ("OK" if ok else "TIMEOUT"))
delete_file()
tui.send(b"d"); tui.settle(2.0)
code = tui.quit()
print("  exit code        : %s" % code)
print("  'Error:' shown by CLI (UI or post-exit): %s" % ("YES" if cli_error_seen(tui) else "NO"))
print("  storage ERR diagnostic in pty stream   : %s" % ("YES (transient, garbled into the alt screen)"
                                                         if storage_diagnostic_seen(tui, "Failed to get file ID") else "no"))
print("  post-exit terminal shows              : %r" % tui.post_exit_text()[:120])
tui.dump(os.path.join(os.environ.get("CRD16_DUMPDIR", "/tmp"), "scenario_D_clear_deleted.pty.bin"))
for dl in tui.diag_lines():
    print("    [pty stream line] %s" % dl)
print("  verdict          : %s" % ("SILENT FAILURE — user told nothing, exit code 0"
                                    if code == 0 and not cli_error_seen(tui)
                                    else "failure was surfaced (finding not reproduced here)"))

# --- BUG E: TUI pin while PostgreSQL is down ----------------------------------
scenario("BUG E — interactive pin (down + enter) during a PostgreSQL outage")
reset_fixture()
tui = TUI()
ok = tui.wait_render()
print("  render           : %s" % ("OK" if ok else "TIMEOUT"))
stop_db()
print("  postgres         : STOPPED (outage begins while session is open)")
tui.send(b"\x1b[B"); tui.settle(0.4)
tui.send(b"\r");  tui.settle(2.0)
code = tui.quit()
start_db()
print("  postgres         : restarted")
print("  exit code        : %s" % code)
print("  pin applied (DB) : %s" % ("YES" if head_tag() == OLD_TAG else "NO — head still %s" % head_tag()))
print("  'Error:' shown by CLI (UI or post-exit): %s" % ("YES" if cli_error_seen(tui) else "NO"))
print("  post-exit terminal shows              : %r" % tui.post_exit_text()[:120])
tui.dump(os.path.join(os.environ.get("CRD16_DUMPDIR", "/tmp"), "scenario_E_pin_dbdown.pty.bin"))
for dl in tui.diag_lines():
    print("    [pty stream line] %s" % dl)
print("  verdict          : %s" % ("SILENT FAILURE — user told nothing, exit code 0"
                                    if code == 0 and head_tag() == NEW_TAG and not cli_error_seen(tui)
                                    else "failure was surfaced (finding not reproduced here)"))

# --- BUG F: TUI clear while PostgreSQL is down --------------------------------
scenario("BUG F — interactive clear ('d') during a PostgreSQL outage")
reset_fixture()
tui = TUI()
ok = tui.wait_render()
print("  render           : %s" % ("OK" if ok else "TIMEOUT"))
stop_db()
print("  postgres         : STOPPED (outage begins while session is open)")
tui.send(b"d"); tui.settle(2.0)
code = tui.quit()
start_db()
print("  postgres         : restarted")
print("  exit code        : %s" % code)
print("  clear applied(DB) : %s" % ("YES" if head_tag() == "" else "NO — head still %s" % head_tag()))
print("  'Error:' shown by CLI (UI or post-exit): %s" % ("YES" if cli_error_seen(tui) else "NO"))
print("  post-exit terminal shows              : %r" % tui.post_exit_text()[:120])
tui.dump(os.path.join(os.environ.get("CRD16_DUMPDIR", "/tmp"), "scenario_F_clear_dbdown.pty.bin"))
for dl in tui.diag_lines():
    print("    [pty stream line] %s" % dl)
print("  verdict          : %s" % ("SILENT FAILURE — user told nothing, exit code 0"
                                    if code == 0 and head_tag() == NEW_TAG and not cli_error_seen(tui)
                                    else "failure was surfaced (finding not reproduced here)"))

print()
print("=" * 78)
print("Raw evidence appendix — CONTROL A (success path) sample of TUI output:")
print("=" * 78)
lines = [l for l in tui_out_a.splitlines() if NEW_TAG in l or OLD_TAG in l][:6]
for l in lines:
    print("  | " + l.strip())
print()
print("Raw pty streams saved to: %s/scenario_[ACDEF]_*.pty.bin" % os.environ.get("CRD16_DUMPDIR", "/tmp"))
PYEOF
RC=$?
echo
echo "== driver finished (rc=$RC) =="
if [ "${KEEP:-0}" != "1" ]; then
  docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
  rm -rf "$WORK"
  echo "== teardown done (set KEEP=1 to keep $CONTAINER for inspection) =="
fi
exit $RC
