#!/usr/bin/env python3
"""Blood read-mount interrupt, lease-cleanup, saturation, and shutdown acceptance checks."""
from __future__ import annotations

import errno
import json
import os
import re
import signal
import subprocess
import sys
import tempfile
import time
from pathlib import Path

SCRIPT_DIR = Path(__file__).resolve().parent
sys.path.insert(0, str(SCRIPT_DIR))
import proxy  # noqa: E402
import parity  # noqa: E402


def seed_acceptance_db(env: parity.Env, db: str):
    parity.create_db(env, db, "db/schema.sql")
    sql = """
INSERT INTO database_files (id, name) VALUES
  (1, 'slow.duckdb'), (2, 'slowbody.duckdb'), (3, 'fast.duckdb');
INSERT INTO version_tags (id, tag) VALUES (1, 'a1'), (2, 'a2'), (3, 'a3');
INSERT INTO snapshot_layers (id, version_tag_id, object_key) VALUES
  (1, 1, 'slowheaders'), (2, 2, 'slowbody'), (3, 3, 'fast');
INSERT INTO layer_references (database_file_id, snapshot_layer_id) VALUES
  (1, 1), (2, 2), (3, 3);
INSERT INTO chunks (snapshot_layer_id, snapshot_layer_range, database_file_range) VALUES
  (1, '[0,4)', '[0,4)'), (2, '[0,4)', '[0,4)'), (3, '[0,4)', '[0,4)');
SELECT setval('database_files_id_seq', 3);
SELECT setval('version_tags_id_seq', 3);
SELECT setval('snapshot_layers_id_seq', 3);
SELECT setval('chunks_id_seq', 3);
"""
    parity.psql(env, db, sql=sql)


def build_qfsread(env: parity.Env, artifact_dir: Path) -> Path:
    out = artifact_dir / "qfsread"
    src = SCRIPT_DIR / "qfsread.c"
    cp = parity.run([env.cc, "-O2", "-o", str(out), str(src)], timeout=60)
    if cp.returncode != 0:
        parity.die(f"qfsread build failed: {cp.stderr}")
    return out


def parse_client_output(text: str) -> dict:
    out = {"raw": text.strip(), "lines": text.strip().splitlines()}
    if "CLIENT open-err" in text:
        m = re.search(r"open-err errno=(\d+)", text)
        if m:
            out["open_errno"] = int(m.group(1))
        out["kind"] = "open_err"
    elif "CLIENT pread-err" in text:
        m = re.search(r"pread-err errno=(\d+) eintr=(\d+) sig=(\d+)", text)
        if m:
            out["errno"] = int(m.group(1))
            out["eintr"] = int(m.group(2))
            out["sig"] = int(m.group(3))
        out["kind"] = "pread_err"
    elif "CLIENT pread-ok" in text:
        m = re.search(r"pread-ok n=(-?\d+) sig=(\d+) ms=[^\s]+ data=(.*)", text)
        if m:
            out["n"] = int(m.group(1))
            out["sig"] = int(m.group(2))
            out["data"] = m.group(3)
        out["kind"] = "pread_ok"
    else:
        out["kind"] = "unknown"
    return out


class ReadClient:
    def __init__(self, binary: Path, path: Path, offset: int, length: int):
        self.cp = subprocess.Popen(
            [str(binary), str(path), str(offset), str(length)],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )

    def interrupt(self):
        self.cp.send_signal(signal.SIGINT)

    def finish(self, timeout: float = 5.0) -> dict:
        try:
            stdout, stderr = self.cp.communicate(timeout=timeout)
            out = parse_client_output(stdout + ("\n" + stderr if stderr else ""))
            out["returncode"] = self.cp.returncode
            return out
        except subprocess.TimeoutExpired:
            self.cp.kill()
            stdout, stderr = self.cp.communicate(timeout=2)
            out = parse_client_output(stdout + ("\n" + stderr if stderr else ""))
            out["returncode"] = self.cp.returncode
            out["timed_out"] = True
            return out

    def kill(self):
        if self.cp.poll() is None:
            self.cp.kill()
            self.cp.communicate(timeout=2)


def wait_for_proxy_key(s3p: proxy.S3Proxy, key: str, count: int, timeout: float = 5.0) -> bool:
    deadline = time.time() + timeout
    while time.time() < deadline:
        with s3p.lock:
            n = sum(1 for r in s3p.requests if r["key"] == key and r["method"] == "GET")
        if n >= count:
            return True
        time.sleep(0.02)
    return False


def pg_state_count(env: parity.Env, db: str, where: str) -> int:
    cp = parity.psql(env, db, sql=f"SELECT count(*) FROM pg_stat_activity WHERE datname = '{db}' AND {where};")
    try:
        return int(cp.stdout.strip().splitlines()[-1])
    except Exception:
        return -1


def idle_in_tx_count(env: parity.Env, db: str) -> int:
    return pg_state_count(env, db, "state LIKE 'idle in transaction%'")


def run_acceptance(env: parity.Env, blood_bin: Path, artifact_dir: Path, fixture_manifest: dict,
                   real_bytes: dict[str, bytes]) -> dict:
    qfsread = build_qfsread(env, artifact_dir)
    suffix = f"{time.strftime('%Y%m%d%H%M%S', time.gmtime())}-{os.getpid()}"
    db = f"quackfs_accept_{suffix.replace('-', '_')}"
    result = {"db": db, "checks": {}}
    s3p = None
    mount = None
    clients: list[ReadClient] = []
    psql_holder = None
    try:
        seed_acceptance_db(env, db)
        objects = {
            "slowheaders": b"SLOW",
            "slowbody": b"BODY",
            "fast": b"FAST",
        }
        # ---- 1. HTTP header/body stall, EINTR, unrelated fast read ----
        s3p = proxy.S3Proxy(
            objects, "accept-bucket", mode="range206",
            key_modes={"slowheaders": "stall_headers", "slowbody": "stall_body"},
            stall_seconds=8.0,
        )
        port = s3p.start()
        mount = parity.Mount(
            env, blood_bin, artifact_dir, "accept-http", db, "accept-bucket",
            endpoint=f"http://127.0.0.1:{port}",
            extra_env={"QUACKFS_SLOTS": 16, "QUACKFS_WORKERS": 16, "QUACKFS_READERS": 2},
        )
        mount.start()
        mnt = mount.mountpoint

        slow_h = ReadClient(qfsread, mnt / "slow.duckdb", 0, 4)
        clients.append(slow_h)
        assert wait_for_proxy_key(s3p, "slowheaders", 1), "slow headers request never reached proxy"
        fast_during_h = ReadClient(qfsread, mnt / "fast.duckdb", 0, 4)
        clients.append(fast_during_h)
        fast_during_h_out = fast_during_h.finish(timeout=3.0)
        slow_h.interrupt()
        slow_h_out = slow_h.finish(timeout=3.0)

        slow_b = ReadClient(qfsread, mnt / "slowbody.duckdb", 0, 4)
        clients.append(slow_b)
        assert wait_for_proxy_key(s3p, "slowbody", 1), "slow body request never reached proxy"
        time.sleep(0.1)
        slow_b.interrupt()
        slow_b_out = slow_b.finish(timeout=3.0)

        result["checks"]["http_stall"] = {
            "fast_during_stall": fast_during_h_out,
            "slow_headers": slow_h_out,
            "slow_body": slow_b_out,
            "idle_in_tx": idle_in_tx_count(env, db),
        }
        mount.unmount()
        mount.stop()
        mount = None
        s3p.stop(); s3p = None

        # ---- 2. Withheld PostgreSQL reply via PG proxy ----
        s3p = proxy.S3Proxy(objects, "accept-bucket", mode="range206")
        port = s3p.start()
        pgp = proxy.PGProxy(env.pg_host, int(env.pg_port), b"GetCommittedChunksInRange",
                            mode="withhold_reply", hold_seconds=8.0)
        pg_port = pgp.start()
        mount = parity.Mount(
            env, blood_bin, artifact_dir, "accept-pg-withheld", db, "accept-bucket",
            endpoint=f"http://127.0.0.1:{port}",
            extra_env={
                "POSTGRES_HOST": "127.0.0.1",
                "POSTGRES_PORT": str(pg_port),
                "QUACKFS_SLOTS": 16, "QUACKFS_WORKERS": 16, "QUACKFS_READERS": 2,
            },
        )
        mount.start()
        mnt = mount.mountpoint
        slow_pg = ReadClient(qfsread, mnt / "slow.duckdb", 0, 4)
        clients.append(slow_pg)
        held = pgp.held_once.wait(timeout=5.0)
        fast_during_pg = ReadClient(qfsread, mnt / "fast.duckdb", 0, 4)
        clients.append(fast_during_pg)
        fast_pg_out = fast_during_pg.finish(timeout=3.0)
        slow_pg.interrupt()
        slow_pg_out = slow_pg.finish(timeout=3.0)
        held_closed = pgp.held_closed.wait(timeout=2.0)
        time.sleep(0.1)
        idle_after_withheld = idle_in_tx_count(env, db)
        fresh_after_pg = ReadClient(qfsread, mnt / "slow.duckdb", 0, 4)
        clients.append(fresh_after_pg)
        fresh_pg_out = fresh_after_pg.finish(timeout=3.0)
        result["checks"]["pg_withheld_reply"] = {
            "held": held,
            "fast_during_hold": fast_pg_out,
            "slow_client": slow_pg_out,
            "held_connection_closed": held_closed,
            "idle_in_tx_after_cancel": idle_after_withheld,
            "fresh_read_after_cancel": fresh_pg_out,
        }
        mount.unmount()
        mount.stop()
        mount = None
        pgp.stop()
        s3p.stop(); s3p = None

        # ---- 3. Active PostgreSQL lock wait ----
        s3p = proxy.S3Proxy(objects, "accept-bucket", mode="range206")
        port = s3p.start()
        mount = parity.Mount(
            env, blood_bin, artifact_dir, "accept-pg-active", db, "accept-bucket",
            endpoint=f"http://127.0.0.1:{port}",
            extra_env={"QUACKFS_SLOTS": 16, "QUACKFS_WORKERS": 16, "QUACKFS_READERS": 2},
        )
        mount.start()
        mnt = mount.mountpoint
        psql_holder = subprocess.Popen(
            ["psql", "-h", env.pg_host, "-p", str(env.pg_port), "-U", env.pg_user, "-d", db,
             "-X", "-q", "-A", "-t"],
            env={**os.environ, **env.pg_env(db)},
            stdin=subprocess.PIPE, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, text=True,
        )
        assert psql_holder.stdin is not None
        psql_holder.stdin.write("BEGIN;\nLOCK TABLE snapshot_layers IN ACCESS EXCLUSIVE MODE;\n")
        psql_holder.stdin.flush()
        # Wait until the lock is held.
        deadline = time.time() + 3.0
        locked_ok = False
        while time.time() < deadline:
            cp = parity.psql(
                env, db,
                sql=("SELECT count(*) FROM pg_locks l JOIN pg_class c ON c.oid=l.relation "
                     "WHERE c.relname='snapshot_layers' AND l.mode='AccessExclusiveLock' AND l.granted;"),
                check=False,
            )
            try:
                if int(cp.stdout.strip().splitlines()[-1]) >= 1:
                    locked_ok = True
                    break
            except Exception:
                pass
            time.sleep(0.05)
        slow_lock = ReadClient(qfsread, mnt / "slow.duckdb", 0, 4)
        clients.append(slow_lock)
        # Wait until a backend for this DB is actually waiting on a Lock.
        block_seen = False
        deadline = time.time() + 3.0
        while time.time() < deadline:
            cp = parity.psql(
                env, db,
                sql=f"SELECT count(*) FROM pg_stat_activity WHERE datname='{db}' AND wait_event_type='Lock';",
                check=False,
            )
            try:
                if int(cp.stdout.strip().splitlines()[-1]) >= 1:
                    block_seen = True
                    break
            except Exception:
                pass
            time.sleep(0.05)
        slow_lock.interrupt()
        slow_lock_out = slow_lock.finish(timeout=3.0)
        # Release the lock cleanly through the still-open psql transaction.
        psql_holder.stdin.write("ROLLBACK;\n\\q\n")
        psql_holder.stdin.flush()
        try:
            psql_holder.wait(timeout=3)
        except subprocess.TimeoutExpired:
            psql_holder.kill()
            psql_holder.wait(timeout=2)
        psql_holder = None
        deadline = time.time() + 2.0
        while time.time() < deadline:
            cp = parity.psql(
                env, db,
                sql=("SELECT count(*) FROM pg_locks l JOIN pg_class c ON c.oid=l.relation "
                     "WHERE c.relname='snapshot_layers' AND l.mode='AccessExclusiveLock' AND l.granted;"),
                check=False,
            )
            try:
                if int(cp.stdout.strip().splitlines()[-1]) == 0:
                    break
            except Exception:
                pass
            time.sleep(0.05)
        time.sleep(0.1)
        idle_after_lock = idle_in_tx_count(env, db)
        fresh_after_lock = ReadClient(qfsread, mnt / "slow.duckdb", 0, 4)
        clients.append(fresh_after_lock)
        fresh_lock_out = fresh_after_lock.finish(timeout=3.0)
        result["checks"]["pg_active_lock_wait"] = {
            "lock_held": locked_ok,
            "backend_wait_seen": block_seen,
            "slow_client": slow_lock_out,
            "idle_in_tx_after_cancel": idle_after_lock,
            "fresh_read_after_release": fresh_lock_out,
        }
        mount.unmount()
        mount.stop()
        mount = None
        s3p.stop(); s3p = None

        # ---- 4. Saturation, probe EAGAIN, interrupt at full slots, bounded shutdown ----
        s3p = proxy.S3Proxy(
            objects, "accept-bucket", mode="range206",
            key_modes={"slowheaders": "stall_headers", "slowbody": "stall_body"},
            stall_seconds=10.0,
        )
        port = s3p.start()
        mount = parity.Mount(
            env, blood_bin, artifact_dir, "accept-saturation", db, "accept-bucket",
            endpoint=f"http://127.0.0.1:{port}",
            extra_env={"QUACKFS_SLOTS": 2, "QUACKFS_WORKERS": 2, "QUACKFS_READERS": 1},
        )
        mount.start()
        mnt = mount.mountpoint

        s1 = ReadClient(qfsread, mnt / "slow.duckdb", 0, 4)
        clients.append(s1)
        s2 = ReadClient(qfsread, mnt / "slowbody.duckdb", 0, 4)
        clients.append(s2)
        assert wait_for_proxy_key(s3p, "slowheaders", 1, timeout=3.0), "stalled request 1 never reached proxy"
        assert wait_for_proxy_key(s3p, "slowbody", 1, timeout=3.0), "stalled request 2 never reached proxy"
        time.sleep(0.1)
        probe = ReadClient(qfsread, mnt / "fast.duckdb", 0, 4)
        clients.append(probe)
        probe_out = probe.finish(timeout=2.0)
        # Interrupt admitted work while all data slots are full; watchers must still progress.
        s1.interrupt(); s2.interrupt()
        s1_out = s1.finish(timeout=3.0)
        s2_out = s2.finish(timeout=3.0)
        time.sleep(0.3)
        recovery = ReadClient(qfsread, mnt / "fast.duckdb", 0, 4)
        clients.append(recovery)
        recovery_out = recovery.finish(timeout=3.0)

        # Refill slots and terminate; bounded clean shutdown must cancel admitted work.
        s3 = ReadClient(qfsread, mnt / "slow.duckdb", 0, 4)
        clients.append(s3)
        s4 = ReadClient(qfsread, mnt / "slowbody.duckdb", 0, 4)
        clients.append(s4)
        assert wait_for_proxy_key(s3p, "slowheaders", 2, timeout=3.0), "refilled stalled request 1 never reached proxy"
        assert wait_for_proxy_key(s3p, "slowbody", 2, timeout=3.0), "refilled stalled request 2 never reached proxy"
        time.sleep(0.1)
        t0 = time.time()
        mount.proc.send_signal(signal.SIGTERM)
        try:
            rc = mount.proc.wait(timeout=3.0)
            timed_out = False
        except subprocess.TimeoutExpired:
            timed_out = True
            mount.proc.kill()
            rc = mount.proc.wait(timeout=2.0)
        shutdown_s = round(time.time() - t0, 3)
        still_mounted = bool(parity.parse_mount_options(mnt))
        s3_out = s3.finish(timeout=2.0)
        s4_out = s4.finish(timeout=2.0)
        result["checks"]["saturation"] = {
            "probe": probe_out,
            "probe_eagain": probe_out.get("open_errno") == errno.EAGAIN or probe_out.get("errno") == errno.EAGAIN,
            "stalled_interrupt_1": s1_out,
            "stalled_interrupt_2": s2_out,
            "recovery_after_interrupt": recovery_out,
            "refilled_clients_during_sigterm": [s3_out, s4_out],
            "shutdown_rc": rc,
            "shutdown_timed_out": timed_out,
            "shutdown_within_3s": (not timed_out) and shutdown_s <= 3.0,
            "shutdown_unmounted": not still_mounted,
            "shutdown_seconds": shutdown_s,
        }
        if still_mounted:
            parity.run(["fusermount3", "-uz", str(mnt)], timeout=5)
        mount.stop()
        mount = None
        s3p.stop(); s3p = None

        # Validate all acceptance assertions.
        c = result["checks"]
        checks = [
            ("http fast read during stall", c["http_stall"]["fast_during_stall"].get("kind") == "pread_ok" and c["http_stall"]["fast_during_stall"].get("data") == "FAST"),
            ("http header stall EINTR", c["http_stall"]["slow_headers"].get("errno") == errno.EINTR and c["http_stall"]["slow_headers"].get("eintr") == 1),
            ("http body stall EINTR", c["http_stall"]["slow_body"].get("errno") == errno.EINTR and c["http_stall"]["slow_body"].get("eintr") == 1),
            ("http lease cleanup", c["http_stall"]["idle_in_tx"] == 0),
            ("pg reply withheld after server reply", c["pg_withheld_reply"]["held"] is True),
            ("fast read during withheld PG reply", c["pg_withheld_reply"]["fast_during_hold"].get("kind") == "pread_ok" and c["pg_withheld_reply"]["fast_during_hold"].get("data") == "FAST"),
            ("withheld PG EINTR", c["pg_withheld_reply"]["slow_client"].get("errno") == errno.EINTR and c["pg_withheld_reply"]["slow_client"].get("eintr") == 1),
            ("withheld PG dirty lease discarded", c["pg_withheld_reply"]["held_connection_closed"] is True and c["pg_withheld_reply"]["idle_in_tx_after_cancel"] == 0),
            ("fresh read after withheld cancel", c["pg_withheld_reply"]["fresh_read_after_cancel"].get("kind") == "pread_ok" and c["pg_withheld_reply"]["fresh_read_after_cancel"].get("data") == "SLOW"),
            ("active PG lock held and seen", c["pg_active_lock_wait"]["lock_held"] is True and c["pg_active_lock_wait"]["backend_wait_seen"] is True),
            ("active PG lock EINTR", c["pg_active_lock_wait"]["slow_client"].get("errno") == errno.EINTR and c["pg_active_lock_wait"]["slow_client"].get("eintr") == 1),
            ("active PG lease cleanup", c["pg_active_lock_wait"]["idle_in_tx_after_cancel"] == 0),
            ("fresh read after lock release", c["pg_active_lock_wait"]["fresh_read_after_release"].get("kind") == "pread_ok" and c["pg_active_lock_wait"]["fresh_read_after_release"].get("data") == "SLOW"),
            ("saturation probe EAGAIN", c["saturation"]["probe_eagain"] is True),
            ("saturated interrupt 1 EINTR", c["saturation"]["stalled_interrupt_1"].get("errno") == errno.EINTR),
            ("saturated interrupt 2 EINTR", c["saturation"]["stalled_interrupt_2"].get("errno") == errno.EINTR),
            ("recovery after freeing slots", c["saturation"]["recovery_after_interrupt"].get("kind") == "pread_ok" and c["saturation"]["recovery_after_interrupt"].get("data") == "FAST"),
            ("bounded shutdown at saturation", c["saturation"]["shutdown_rc"] == 0 and c["saturation"]["shutdown_within_3s"] and c["saturation"]["shutdown_unmounted"]),
        ]
        result["assertions"] = [{"name": n, "passed": bool(p)} for n, p in checks]
        result["passed"] = all(p for _, p in checks)
        (artifact_dir / "acceptance.json").write_text(json.dumps(result, indent=2, sort_keys=True) + "\n")
        return result
    finally:
        for cl in clients:
            try:
                cl.kill()
            except Exception:
                pass
        if psql_holder is not None and psql_holder.poll() is None:
            psql_holder.kill()
        if mount is not None:
            try:
                mount.stop()
            except Exception:
                pass
        if s3p is not None:
            s3p.stop()
        if not os.environ.get("PARITY_KEEP_STATE"):
            try:
                parity.drop_db(env, db)
            except Exception:
                pass


if __name__ == "__main__":
    # Standalone invocation for debugging: finds the built Blood binary and latest fixtures.
    env = parity.Env()
    artifact_dir = parity.REPO_ROOT / ".parity-artifacts" / f"acceptance-{time.strftime('%Y%m%d-%H%M%S', time.gmtime())}"
    artifact_dir.mkdir(parents=True, exist_ok=True)
    manifest = parity.verify_fixture_manifest()
    real = parity.generate_real_duckdb(env, manifest, artifact_dir / "generated")
    res = run_acceptance(env, parity.REPO_ROOT / "quackfs.exe", artifact_dir, manifest, real)
    print(json.dumps(res["checks"], indent=2)[:2000])
    for a in res.get("assertions", []):
        print(("PASS " if a["passed"] else "FAIL ") + a["name"])
    raise SystemExit(0 if res.get("passed") else 1)
