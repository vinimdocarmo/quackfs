#!/usr/bin/env python3
"""Fixture-backed Blood-only mount, write, op, and acceptance suite.

Runs the proven read/write/op behaviors against a real FUSE mount, PostgreSQL,
LocalStack, and DuckDB without building a Go oracle. Oracle pins and the final
Go-vs-Blood comparison evidence remain as provenance in oracle.lock, slices,
allowlists, and docs/bfuser-integration-spike.md.
"""
from __future__ import annotations

import argparse
import errno
import hashlib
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
REPO_ROOT = SCRIPT_DIR.parent.parent
sys.path.insert(0, str(SCRIPT_DIR))
import acceptance  # noqa: E402
import parity  # noqa: E402
import write_slice  # noqa: E402

OP_TUI = REPO_ROOT / ".agents" / "skills" / "verify-quackfs" / "scripts" / "op_tui.py"
TAG_RE = re.compile(r"^([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\s", re.M)
CLI_EXPECTED = {
    "no_args": {"returncode": 1, "stdout_empty": True, "usage_present": True, "help_mount_present": True, "help_wal_present": False},
    "help": {"returncode": 0, "stdout_empty": True, "usage_present": False, "help_mount_present": True, "help_wal_present": True},
    "unknown": {"returncode": 2, "stdout_empty": True, "usage_present": False, "help_mount_present": True, "help_wal_present": True, "unknown_flag_present": True},
    "missing_flag_arg": {"returncode": 2, "stdout_empty": True, "usage_present": False, "help_mount_present": True, "help_wal_present": True, "missing_arg_present": True},
}


def run_blood_op(env: parity.Env, op_bin: Path, db: str, args, *, extra_env=None, timeout: int = 30):
    merged = os.environ.copy()
    merged.update(env.pg_env(db))
    merged.update({
        "AWS_ENDPOINT_URL": "http://127.0.0.1:1",
        "AWS_ACCESS_KEY_ID": "",
        "AWS_SECRET_ACCESS_KEY": "",
        "AWS_SESSION_TOKEN": "",
    })
    if extra_env:
        merged.update(extra_env)
    return subprocess.run([str(op_bin), *args], env=merged, capture_output=True, text=True, timeout=timeout)


def parse_plain_tags(text: str):
    rows = []
    for line in text.splitlines():
        m = TAG_RE.match(line)
        if m:
            rows.append({"tag": m.group(1), "head": line.rstrip().endswith("<---")})
    return rows


def object_inventory(env: parity.Env, bucket: str):
    out = {}
    for obj in parity._list_bucket_objects(env, bucket):
        status, content = parity.s3_http(env, "GET", f"/{bucket}/{obj['Key']}")
        assert status == 200 and len(content) == obj["Size"], (status, obj)
        out[obj["Key"]] = {"size": len(content), "sha256": hashlib.sha256(content).hexdigest()}
    return out


def scenario_read_mount(env, blood_bin: Path, artifact: Path, fixture_manifest, real_bytes):
    suffix = f"read_{time.strftime('%Y%m%d%H%M%S', time.gmtime())}_{os.getpid()}"
    db = f"quackfs_suite_{suffix}"
    bucket = f"quackfs-suite-{suffix.replace('_', '-')}"
    try:
        parity.seed_implementation_fixture(env, db, bucket, real_bytes)
        # Mount CLI behavior without opening a database.
        for name, args in (("no_args", []), ("help", ["-h"]), ("unknown", ["-bogus"]), ("missing_flag_arg", ["-mount"])):
            cp = parity.run([str(blood_bin), *args], env=env.pg_env("quackfs_test"), timeout=10)
            got = {
                "returncode": cp.returncode,
                "stdout_empty": cp.stdout == "",
                "usage_present": "Usage: ./quackfs -mount <mountpoint>" in cp.stderr,
                "help_mount_present": "-mount" in cp.stderr,
                "help_wal_present": "-wal-path" in cp.stderr,
            }
            if name == "unknown":
                got["unknown_flag_present"] = "flag provided but not defined: -bogus" in cp.stderr
            if name == "missing_flag_arg":
                got["missing_arg_present"] = "flag needs an argument: -mount" in cp.stderr
            assert got == CLI_EXPECTED[name], (name, got, CLI_EXPECTED[name])

        mount = parity.Mount(env, blood_bin, artifact, "suite-read", db, bucket)
        try:
            mount.start()
            assert parity.parse_mount_options(mount.mountpoint) == {"source": "quackfs", "fstype": "fuse", "read_only": False}
            time.sleep(0.15)
            banner = mount.stdout_path.read_bytes()
            assert len(banner) == 74 and hashlib.sha256(banner).hexdigest() == "3f9edceaf493c215fe15269cd3200a268f696a81be881bc5472de0530bb45c3e"
            mnt = mount.mountpoint
            assert sorted(os.listdir(mnt)) == ["duckdb", "onebyte.duckdb", "real.duckdb", "sparse.duckdb", "tmp", "unpinned.duckdb"]
            root_stat = parity.stat_info(mnt)
            assert root_stat == {"ok": True, "type": 16384, "mode": 493, "nlink": 1, "size": 0}, root_stat
            expected_stats = {
                "duckdb": 13, "onebyte.duckdb": 5, "real.duckdb": 536576,
                "sparse.duckdb": 20, "tmp": 10, "unpinned.duckdb": 16,
            }
            for name, size in expected_stats.items():
                info = parity.stat_info(mnt / name)
                assert info == {"ok": True, "type": 32768, "mode": 420, "nlink": 1, "size": size}, (name, info)
            for name in ("missing.duckdb", "bad.txt", ".hidden.duckdb", "ghost.duckdb.wal"):
                info = parity.stat_info(mnt / name)
                assert info == {"errno": 2, "errno_name": "ENOENT"}, (name, info)

            def read_hex(path, offset, length):
                r = parity.read_window(path, offset, length)
                assert r["ok"], r
                return r["hex"]

            assert read_hex(mnt / "sparse.duckdb", 0, 64) == "563148440000000000000000000000005631544c"
            assert read_hex(mnt / "sparse.duckdb", 0, 1) == "56"
            assert read_hex(mnt / "sparse.duckdb", 3, 1) == "44"
            assert read_hex(mnt / "sparse.duckdb", 4, 8) == "0000000000000000"
            assert read_hex(mnt / "sparse.duckdb", 15, 2) == "0056"
            assert read_hex(mnt / "sparse.duckdb", 16, 4) == "5631544c"
            assert read_hex(mnt / "sparse.duckdb", 19, 4) == "4c"
            assert read_hex(mnt / "sparse.duckdb", 20, 4) == ""
            assert read_hex(mnt / "sparse.duckdb", 0, 0) == ""
            assert read_hex(mnt / "unpinned.duckdb", 0, 64) == "41414343434343434242424200004444"
            assert read_hex(mnt / "unpinned.duckdb", 0, 4) == "41414343"
            assert read_hex(mnt / "unpinned.duckdb", 2, 6) == "434343434343"
            assert read_hex(mnt / "unpinned.duckdb", 12, 4) == "00004444"
            assert read_hex(mnt / "onebyte.duckdb", 0, 16) == "4100420043"
            assert read_hex(mnt / "onebyte.duckdb", 1, 1) == "00"
            assert read_hex(mnt / "onebyte.duckdb", 2, 1) == "42"
            assert read_hex(mnt / "onebyte.duckdb", 3, 1) == "00"
            assert read_hex(mnt / "onebyte.duckdb", 4, 1) == "43"
            assert read_hex(mnt / "duckdb", 0, 32) == b"LEGACY-DUCKDB".hex()
            assert read_hex(mnt / "tmp", 0, 32) == b"LEGACY-TMP".hex()
            real = parity.read_full(mnt / "real.duckdb")
            assert real["len"] == 536576 and real["sha256"] == "ce8742daa05320e338e0f20ddbb70ba98102cc0aa030116c047f5b0630c45567"
            assert parity.duckdb_query(env, mnt / "real.duckdb") == {"returncode": 0, "lines": ["1,100", "2,200"]}

            fd_sparse = os.open(str(mnt / "sparse.duckdb"), os.O_RDONLY)
            fd_real = os.open(str(mnt / "real.duckdb"), os.O_RDONLY)
            try:
                fdw = os.open(str(mnt / "sparse.duckdb"), os.O_RDWR)
                try:
                    os.write(fdw, b"x")
                    raise AssertionError("Head-pinned write unexpectedly succeeded")
                except OSError as exc:
                    assert exc.errno == errno.EROFS, exc
                finally:
                    os.close(fdw)
                try:
                    os.unlink(str(mnt / "sparse.duckdb"))
                    raise AssertionError("unlink unexpectedly succeeded")
                except OSError as exc:
                    assert exc.errno == errno.ENOSYS, exc
                try:
                    os.unlink(str(mnt / "bad.txt"))
                    raise AssertionError("invalid unlink unexpectedly succeeded")
                except OSError as exc:
                    assert exc.errno == errno.ENOENT, exc
                os.chmod(str(mnt / "sparse.duckdb"), 0o600)
                os.truncate(str(mnt / "sparse.duckdb"), 4)
                assert parity.stat_info(mnt / "sparse.duckdb") == {"ok": True, "type": 32768, "mode": 420, "nlink": 1, "size": 20}
                parity.psql(env, db, sql=(
                    "UPDATE heads SET version_tag_id = 2 WHERE database_file_id = 1;"
                    "UPDATE heads SET version_tag_id = 6 WHERE database_file_id = 3;"
                ))
                # Existing direct-I/O descriptors observe the new Head without remounting.
                assert parity.read_fd_window(fd_sparse, 0, 64)["hex"] == "563248440000000000000000000000005632544c000056324558"
                assert read_hex(mnt / "sparse.duckdb", 0, 64) == "563248440000000000000000000000005632544c000056324558"
                assert read_hex(mnt / "onebyte.duckdb", 0, 16) == "4100420043"
                assert read_hex(mnt / "sparse.duckdb", 0, 1) == "56"
                real_v2 = parity.read_full(mnt / "real.duckdb")
                assert real_v2["len"] == 798720 and real_v2["sha256"] == "f09a22b7a8b2e18cd99c6778bfbd423e47829c5accf38a29f571c68323978243"
                assert parity.duckdb_query(env, mnt / "real.duckdb") == {"returncode": 0, "lines": ["1,100", "2,200", "3,300"]}
                assert parity.stat_info(mnt / "sparse.duckdb")["size"] == 26
                assert parity.stat_info(mnt / "real.duckdb")["size"] == 798720
            finally:
                os.close(fd_sparse)
                os.close(fd_real)
            assert mount.unmount() == {"unmount_rc": 0, "process_rc": 0, "still_mounted": False}
            db_state = parity.canonical_db_state(env, db)
            assert db_state["heads"] == ["1|2", "3|6", "4|7"], db_state["heads"]
            assert len(db_state["database_files"]) == 7 and len(db_state["snapshot_layers"]) == 9
            assert len(parity.bucket_state(env, bucket)["objects"]) == 9
        finally:
            mount.stop()
        return {"pass": True}
    finally:
        parity.drop_db(env, db)
        parity.delete_bucket(env, bucket)


def scenario_strict_range(env, blood_bin: Path, artifact: Path):
    suffix = f"range_{time.strftime('%Y%m%d%H%M%S', time.gmtime())}_{os.getpid()}"
    db = f"quackfs_suite_{suffix}"
    bucket = f"quackfs-suite-{suffix.replace('_', '-')}"
    try:
        parity.create_db(env, db, "schema.sql")
        parity.psql(env, db, file=parity.READ_FIXTURES / "seed.sql")
        objects = {}
        for f in sorted((parity.READ_FIXTURES / "objects" / "snapshot_layers").iterdir()):
            objects[f"snapshot_layers/{f.name}"] = f.read_bytes()
        s3p = parity.proxy.S3Proxy(objects, bucket, mode="ignore_range_200")
        port = s3p.start()
        mount = parity.Mount(env, blood_bin, artifact, "suite-strict", db, bucket, endpoint=f"http://127.0.0.1:{port}")
        try:
            mount.start()
            for name in ("sparse.duckdb", "unpinned.duckdb"):
                r = parity.read_window(mount.mountpoint / name, 0, 64)
                assert r.get("ok") is not True and r.get("errno") == errno.EIO, (name, r)
            assert mount.unmount() == {"unmount_rc": 0, "process_rc": 0, "still_mounted": False}
        finally:
            s3p.stop()
            mount.stop()
        return {"strict_ranged_206": "EIO"}
    finally:
        parity.drop_db(env, db)
        parity.delete_bucket(env, bucket)


def scenario_signal_shutdown(env, blood_bin: Path, artifact: Path):
    suffix = f"sig_{time.strftime('%Y%m%d%H%M%S', time.gmtime())}_{os.getpid()}"
    db = f"quackfs_suite_{suffix}"
    bucket = f"quackfs-suite-{suffix.replace('_', '-')}"
    try:
        parity.create_db(env, db, "db/schema.sql")
        parity.create_bucket(env, bucket)
        results = {}
        for name, sig in (("SIGTERM", signal.SIGTERM), ("SIGINT", signal.SIGINT)):
            mount = parity.Mount(env, blood_bin, artifact, f"suite-{name}", db, bucket)
            try:
                mount.start()
                t0 = time.time()
                mount.proc.send_signal(sig)
                try:
                    rc = mount.proc.wait(timeout=5.0)
                    elapsed = time.time() - t0
                except subprocess.TimeoutExpired:
                    mount.proc.kill()
                    rc = mount.proc.wait(timeout=2)
                    raise AssertionError(f"{name} did not exit within 5s")
                assert rc == 0, (name, rc)
                assert elapsed <= 5.0, (name, elapsed)
                assert not parity.parse_mount_options(mount.mountpoint), f"{name} left mount behind"
                results[name] = {"rc": rc, "seconds": round(elapsed, 3)}
            finally:
                mount.stop()
        return results
    finally:
        parity.drop_db(env, db)
        parity.delete_bucket(env, bucket)


def scenario_write(env, blood_bin: Path, artifact: Path, keep_state: bool):
    scenarios = {
        "write-core": write_slice.write_core,
        "duckdb-checkpoint": write_slice.duckdb_checkpoint,
        "lost-replies": write_slice.lost_replies,
        "reservation-reuse": write_slice.reservation_reuse,
        "mutation-saturation": write_slice.mutation_saturation,
        "head-wal-serialization": write_slice.head_wal_serialization,
    }
    results = {}
    for name, fn in scenarios.items():
        with write_slice.dataset(env, "db/schema.sql", keep_state) as (db, bucket):
            results[name] = fn(env, blood_bin, artifact, f"suite-{name}", db, bucket)
            (artifact / f"{name}.json").write_text(json.dumps(results[name], indent=2, sort_keys=True) + "\n")
    # Restart handoff between two Blood processes over the same persisted state.
    with write_slice.dataset(env, "db/schema.sql", keep_state) as (db, bucket):
        results["blood-to-blood-handoff"] = write_slice.handoff(
            env, (blood_bin, blood_bin), artifact, "suite-handoff", db, bucket,
        )
    return {"scenarios": sorted(results.keys())}


def scenario_op(env, blood_bin: Path, op_bin: Path, artifact: Path, keep_state: bool):
    opts = "PRAGMA disable_checkpoint_on_shutdown;"
    with write_slice.dataset(env, "db/schema.sql", keep_state) as (db, bucket):
        source = "source.duckdb"
        with write_slice.mounted(env, blood_bin, artifact, "suite-op-seed", db, bucket) as mount:
            mnt = mount.mountpoint
            write_slice.duckdb(env, mnt / source, opts + "CREATE TABLE items(id INTEGER, amount INTEGER);"
                               "INSERT INTO items VALUES (1, 100), (2, 200); CHECKPOINT;", artifact, "op-seed-v1")
            write_slice.duckdb(env, mnt / source, opts + "INSERT INTO items VALUES (3, 300); CHECKPOINT;",
                               artifact, "op-seed-v2")
            with (mnt / source).open("rb+", buffering=0) as f:
                f.seek(0, os.SEEK_END)
                f.write(b"UNCOMMITTED")
                os.fsync(f.fileno())
            (mnt / f"{source}.wal").write_bytes(b"uncommitted-wal")

            cp = run_blood_op(env, op_bin, db, ["log", "-file", source, "-plain"])
            assert cp.returncode == 0 and cp.stderr == "", (cp.returncode, cp.stderr)
            tags = parse_plain_tags(cp.stdout)
            assert len(tags) == 2 and not any(t["head"] for t in tags), tags
            newer, older = tags[0]["tag"], tags[1]["tag"]
            cp = run_blood_op(env, op_bin, db, ["head", "set", "-file", source, "-version-tag", newer])
            assert cp.returncode == 0 and cp.stdout == f"Set Head for {source} to the Snapshot at Version Tag {newer}\n"
            inv_before = object_inventory(env, bucket)
            cp = run_blood_op(env, op_bin, db, ["clone", f"--source={source}", "--target=clone.duckdb", f"--version-tag={older}"])
            assert cp.returncode == 0, cp.stderr
            assert cp.stdout == f"Cloned {source} at Version Tag {older} to clone.duckdb\n"
            assert object_inventory(env, bucket) == inv_before
            assert not (mnt / "clone.duckdb.wal").exists()
            cp = run_blood_op(env, op_bin, db, ["log", "-file", "clone.duckdb", "-plain"])
            assert parse_plain_tags(cp.stdout) == [{"tag": older, "head": False}], cp.stdout
            cp = run_blood_op(env, op_bin, db, ["log", "-file", source, "-plain"])
            assert parse_plain_tags(cp.stdout) == [{"tag": newer, "head": True}, {"tag": older, "head": False}]

        # Open the Clone through the Blood mount and write independently of the pinned source.
        with write_slice.mounted(env, blood_bin, artifact, "suite-op-clone", db, bucket) as mount:
            file = mount.mountpoint / "clone.duckdb"
            assert not (mount.wal_dir / "clone.duckdb.wal").exists()
            assert parity.duckdb_query(env, file) == {"returncode": 0, "lines": ["1,100", "2,200"]}
            write_slice.duckdb(env, file, opts + "INSERT INTO items VALUES (5, 500); CHECKPOINT;", artifact, "op-clone-write")
            assert parity.duckdb_query(env, file) == {"returncode": 0, "lines": ["1,100", "2,200", "5,500"]}
            cp = run_blood_op(env, op_bin, db, ["head", "set", "-file", "clone.duckdb", "-version-tag", older])
            assert cp.returncode == 0
            assert parity.duckdb_query(env, file) == {"returncode": 0, "lines": ["1,100", "2,200"]}
            cp = run_blood_op(env, op_bin, db, ["head", "clear", "-file", "clone.duckdb"])
            assert cp.returncode == 0 and cp.stdout == "Cleared Head for clone.duckdb\n"
            assert parity.duckdb_query(env, file) == {"returncode": 0, "lines": ["1,100", "2,200", "5,500"]}

        # Reject invalid requests without changing state or object inventory.
        inv = object_inventory(env, bucket)
        for args, needle in (
            (["clone", "-source", source, "-target", "clone.duckdb", "-version-tag", older], "already exists"),
            (["clone", "-source", "ghost.duckdb", "-target", "ghost-clone.duckdb", "-version-tag", older], "not found"),
            (["clone", "-source", source, "-target", "bad.txt", "-version-tag", older], "Invalid target filename"),
            (["head", "set", "-file", source, "-version-tag", "00000000-0000-0000-0000-000000000000"], "Version Tag"),
        ):
            cp = run_blood_op(env, op_bin, db, args)
            assert cp.returncode == 1 and cp.stdout == "" and needle in cp.stderr, (args, cp.returncode, cp.stderr)
        assert object_inventory(env, bucket) == inv
        cp = run_blood_op(env, op_bin, db, ["log", "-file", source, "-plain"])
        assert parse_plain_tags(cp.stdout) == [{"tag": newer, "head": True}, {"tag": older, "head": False}]
        cp = run_blood_op(env, op_bin, db, ["log", "-file", "clone.duckdb", "-plain"])
        assert len(parse_plain_tags(cp.stdout)) == 2
        return {"interactive_and_clone": True}


def seed_op_tui_fixture(env, db):
    parity.psql(env, db, sql="""
        DELETE FROM heads;
        DELETE FROM layer_references;
        DELETE FROM chunks;
        DELETE FROM snapshot_layers;
        DELETE FROM version_tags;
        DELETE FROM database_files;
        INSERT INTO database_files (id, name) VALUES (1, 'demo.duckdb');
        INSERT INTO version_tags (id, tag, created_at) VALUES
            (10, '123e4567-e89b-12d3-a456-426614174000', TIMESTAMP '2026-12-20 10:11:12.345678'),
            (11, '223e4567-e89b-12d3-a456-426614174111', TIMESTAMP '2026-12-21 09:00:00');
        INSERT INTO snapshot_layers (id, version_tag_id, object_key) VALUES
            (100, 10, 'snapshot_layers/a'), (101, 11, 'snapshot_layers/b');
        INSERT INTO layer_references (database_file_id, snapshot_layer_id) VALUES (1, 100), (1, 101);
    """)
    parity.psql(env, db, sql="""
        SELECT setval(pg_get_serial_sequence('database_files','id'), 100);
        SELECT setval(pg_get_serial_sequence('version_tags','id'), 100);
        SELECT setval(pg_get_serial_sequence('snapshot_layers','id'), 100);
    """)


def run_pty(env, op_bin: Path, db: str, artifact: Path, name: str, keys: str):
    out = artifact / f"pty-{name}.txt"
    raw = artifact / f"pty-{name}.raw"
    merged = os.environ.copy()
    merged.update(env.pg_env(db))
    argv = [
        sys.executable, str(OP_TUI), "--output", str(out), "--raw", str(raw),
        "--file=demo.duckdb", "--op", str(op_bin),
        "--feature", "blood-suite", "--entry", "tui", "--name", name, "--run-id", "blood-suite",
    ]
    if keys == "--plain":
        argv.append("--plain")
    else:
        argv += ["--keys", keys]
    cp = subprocess.run(argv, env=merged, capture_output=True, text=True, timeout=30)
    return cp, out, raw


def scenario_op_tui(env, op_bin: Path, artifact: Path):
    db = "quackfs_suite_op_tui"
    parity.drop_db(env, db)
    parity.create_db(env, db, "db/schema.sql")
    try:
        seed_op_tui_fixture(env, db)
        parity.psql(env, db, sql="INSERT INTO heads (database_file_id, version_tag_id) VALUES (1, 10);")
        cp, out, _ = run_pty(env, op_bin, db, artifact, "success", "up,enter,d,q")
        assert cp.returncode == 0, (cp.stderr, out.read_text() if out.exists() else "")
        text = out.read_text()
        assert "sent_keys: up,enter,d,q" in text and "exit_code: 0" in text
        cp = run_blood_op(env, op_bin, db, ["log", "-file", "demo.duckdb", "-plain"])
        assert not any(t["head"] for t in parse_plain_tags(cp.stdout))

        seed_op_tui_fixture(env, db)
        cp, out, raw = run_pty(env, op_bin, db, artifact, "narrow", "--plain")
        assert cp.returncode == 0
        assert "pty_size: 60x40" in out.read_text()
        assert b"Snapshot history for Database File:" in raw.read_bytes()
        assert b"\x1b[?1049h" not in raw.read_bytes()

        cp, out, raw = run_pty(env, op_bin, db, artifact, "resize-narrow", "narrow")
        assert cp.returncode == 0, (cp.stderr, out.read_text() if out.exists() else "")
        assert "sent_keys: narrow" in out.read_text()
        assert "Snapshot history for Database File:" in raw.read_bytes().decode("utf-8", errors="replace")

        seed_op_tui_fixture(env, db)
        parity.psql(env, db, sql="""
            CREATE OR REPLACE FUNCTION reject_head() RETURNS trigger LANGUAGE plpgsql AS $$
            BEGIN RAISE EXCEPTION 'injected Head mutation failure'; END $$;
            CREATE TRIGGER reject_head BEFORE INSERT OR UPDATE OR DELETE ON heads
            FOR EACH ROW EXECUTE PROCEDURE reject_head();
        """)
        cp, out, _ = run_pty(env, op_bin, db, artifact, "set-failure", "enter!,q")
        assert cp.returncode == 1, (cp.returncode, cp.stderr)
        text = out.read_text()
        assert "sent_keys: enter!,q" in text and "exit_code: 1" in text and "Error:" in text
        parity.psql(env, db, sql="DROP TRIGGER reject_head ON heads; INSERT INTO heads (database_file_id, version_tag_id) VALUES (1, 10); CREATE TRIGGER reject_head BEFORE INSERT OR UPDATE OR DELETE ON heads FOR EACH ROW EXECUTE PROCEDURE reject_head();")
        cp, out, _ = run_pty(env, op_bin, db, artifact, "clear-failure", "d!,q")
        assert cp.returncode == 1, (cp.returncode, cp.stderr)
        text = out.read_text()
        assert "sent_keys: d!,q" in text and "exit_code: 1" in text and "Error:" in text
        return {"tui": True}
    finally:
        parity.drop_db(env, db)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", default=str(REPO_ROOT / "quackfs.exe"))
    parser.add_argument("--op", default=str(REPO_ROOT / "op.exe"))
    parser.add_argument("--keep-state", action="store_true")
    parser.add_argument("--only", default="")
    args = parser.parse_args()
    blood_bin = Path(args.binary).resolve()
    op_bin = Path(args.op).resolve()
    env = parity.Env()
    artifact = REPO_ROOT / ".parity-artifacts" / f"blood-suite-{time.strftime('%Y%m%d-%H%M%S', time.gmtime())}-{os.getpid()}"
    artifact.mkdir(parents=True, exist_ok=True)
    fixture_manifest = parity.verify_fixture_manifest()
    real_bytes = parity.generate_real_duckdb(env, fixture_manifest, artifact / "generated")
    only = {item for item in args.only.split(",") if item}
    summary = {"artifact_dir": str(artifact), "scenarios": {}}
    runners = [
        ("read-mount", lambda: scenario_read_mount(env, blood_bin, artifact, fixture_manifest, real_bytes)),
        ("strict-range", lambda: scenario_strict_range(env, blood_bin, artifact)),
        ("signal-shutdown", lambda: scenario_signal_shutdown(env, blood_bin, artifact)),
        ("write", lambda: scenario_write(env, blood_bin, artifact, args.keep_state)),
        ("op", lambda: scenario_op(env, blood_bin, op_bin, artifact, args.keep_state)),
        ("op-tui", lambda: scenario_op_tui(env, op_bin, artifact)),
        ("acceptance", lambda: acceptance.run_acceptance(env, blood_bin, artifact, fixture_manifest, real_bytes)),
    ]
    for name, fn in runners:
        if only and name not in only:
            continue
        print(f"blood-suite scenario={name} start", flush=True)
        try:
            with parity.scenario_guard(180):
                observed = fn()
            if name == "acceptance" and not observed.get("passed"):
                raise AssertionError(f"acceptance failed: {[a['name'] for a in observed['assertions'] if not a['passed']]}")
            summary["scenarios"][name] = {"passed": True, "observed": observed}
            print(f"blood-suite scenario={name} PASS", flush=True)
        except Exception as error:
            import traceback
            tb = traceback.format_exc()
            summary["scenarios"][name] = {"passed": False, "error": str(error), "traceback": tb}
            print(f"blood-suite scenario={name} FAIL: {error}\n{tb}", flush=True)
    summary["passed"] = all(s["passed"] for s in summary["scenarios"].values())
    (artifact / "blood-suite-summary.json").write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n")
    print(f"blood-suite artifacts={artifact} passed={summary['passed']}")
    return 0 if summary["passed"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
