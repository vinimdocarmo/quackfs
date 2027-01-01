#!/usr/bin/env python3
"""Differential CLI and Clone interoperability checks for Go and Blood `op`."""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import subprocess
import sys
import tempfile
import time
from pathlib import Path

SCRIPT_DIR = Path(__file__).resolve().parent
PARITY_DIR = SCRIPT_DIR.parent
REPO_ROOT = SCRIPT_DIR.parents[2]
sys.path.insert(0, str(PARITY_DIR))
import parity  # noqa: E402
import write_slice  # noqa: E402

OP_TUI = REPO_ROOT / ".agents" / "skills" / "verify-quackfs" / "scripts" / "op_tui.py"
TAG_RE = re.compile(r"^([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\s", re.M)

BOGUS_AWS = {
    "AWS_ENDPOINT_URL": "http://127.0.0.1:1",
    "AWS_REGION": "us-east-1",
    "AWS_ACCESS_KEY_ID": "",
    "AWS_SECRET_ACCESS_KEY": "",
    "AWS_SESSION_TOKEN": "",
}


def run_op(env: parity.Env, binary: Path, db: str, args, *, extra_env=None, timeout: int = 30) -> subprocess.CompletedProcess:
    merged = os.environ.copy()
    merged.update(env.pg_env(db))
    merged.update(BOGUS_AWS)
    if extra_env:
        merged.update(extra_env)
    return subprocess.run([str(binary), *args], env=merged, capture_output=True, text=True, timeout=timeout)


def parse_plain_tags(text: str):
    rows = []
    for line in text.splitlines():
        m = TAG_RE.match(line)
        if m:
            rows.append({"tag": m.group(1), "head": line.rstrip().endswith("<---")})
    return rows


def canonical_head_rows(env: parity.Env, db: str):
    cp = parity.psql(env, db, sql=(
        "SELECT coalesce(json_agg(r), '[]') FROM ("
        "SELECT df.name, vt.tag FROM heads h JOIN database_files df ON df.id = h.database_file_id "
        "JOIN version_tags vt ON vt.id = h.version_tag_id ORDER BY df.name) r;"
    ))
    return json.loads(cp.stdout.strip() or "[]")


def canonical_op_state(env: parity.Env, db: str):
    cp = parity.psql(env, db, sql=(
        "SELECT coalesce(json_agg(r), '[]') FROM ("
        "SELECT df.name, vt.tag FROM layer_references lr "
        "JOIN database_files df ON df.id = lr.database_file_id "
        "JOIN snapshot_layers sl ON sl.id = lr.snapshot_layer_id "
        "JOIN version_tags vt ON vt.id = sl.version_tag_id "
        "ORDER BY df.name, vt.tag) r;"
    ))
    refs = json.loads(cp.stdout.strip() or "[]")
    heads = canonical_head_rows(env, db)
    return {"layer_references": refs, "heads": heads}


def object_inventory(env: parity.Env, bucket: str):
    out = {}
    for obj in parity._list_bucket_objects(env, bucket):
        status, content = parity.s3_http(env, "GET", f"/{bucket}/{obj['Key']}")
        assert status == 200 and len(content) == obj["Size"], (status, obj)
        out[obj["Key"]] = {"size": len(content), "sha256": hashlib.sha256(content).hexdigest()}
    return out


def seed_history_fixture(env: parity.Env, db: str):
    parity.psql(env, db, sql="""
        DELETE FROM heads;
        DELETE FROM layer_references;
        DELETE FROM chunks;
        DELETE FROM snapshot_layers;
        DELETE FROM version_tags;
        DELETE FROM database_files;
        INSERT INTO database_files (id, name) VALUES (1, 'demo.duckdb'), (2, 'empty.duckdb');
        INSERT INTO version_tags (id, tag, created_at) VALUES
            (10, '123e4567-e89b-12d3-a456-426614174000', TIMESTAMP '2026-12-20 10:11:12.345678'),
            (11, '223e4567-e89b-12d3-a456-426614174111', TIMESTAMP '2026-12-21 09:00:00');
        INSERT INTO snapshot_layers (id, version_tag_id, object_key) VALUES
            (100, 10, 'snapshot_layers/a'), (101, 11, 'snapshot_layers/b');
        INSERT INTO layer_references (database_file_id, snapshot_layer_id) VALUES (1, 100), (1, 101);
    """)
    parity.psql(env, db, sql=(
        "SELECT setval(pg_get_serial_sequence('database_files','id'), 100);"
        "SELECT setval(pg_get_serial_sequence('version_tags','id'), 100);"
        "SELECT setval(pg_get_serial_sequence('snapshot_layers','id'), 100);"
    ))


def validation_cases():
    long_target = "a" * 245 + ".duckdb"
    return [
        [], ["-h"], ["--help"], ["help"], ["bogus"],
        ["log"], ["log", "-h"], ["log", "--help"], ["log", "-bogus"], ["log", "-file"],
        ["log", "-file", "db.duckdb", "extra"], ["log", "-file", "-h"], ["log", "-file", "-plain"],
        ["log", "--file", "-plain"], ["log", "--", "-file=db.duckdb"],
        ["clone"], ["clone", "-h"], ["clone", "-bogus"], ["clone", "-source"],
        ["clone", "-source", "-target", "t.duckdb", "-version-tag", "v1"],
        ["clone", "-source", "s.duckdb", "-version-tag", "v1"],
        ["clone", "-source", "s.duckdb", "-target", "t.duckdb"],
        ["clone", "-source", "s.duckdb", "-target", "t.duckdb", "-version-tag", "v1", "extra"],
        ["clone", "-source", "s.duckdb", "-target", "t.duckdb.wal", "-version-tag", "v1"],
        ["clone", "-source", "s.duckdb", "-target", "dir/t.duckdb", "-version-tag", "v1"],
        ["clone", "-source", "s.duckdb", "-target", "t.txt", "-version-tag", "v1"],
        ["clone", "-source", "s.duckdb", "-target", "tmp", "-version-tag", "v1"],
        ["clone", "-source", "s.duckdb", "-target", "duckdb", "-version-tag", "v1"],
        ["clone", "-source", "s.duckdb", "-target", long_target, "-version-tag", "v1"],
        ["head"], ["head", "-h"], ["head", "bogus"], ["head", "help"],
        ["head", "set"], ["head", "set", "-h"], ["head", "set", "-file", "db.duckdb"],
        ["head", "set", "-bogus"], ["head", "set", "-file"],
        ["head", "set", "-file", "-version-tag", "v1"],
        ["head", "set", "-file", "db.duckdb", "-version-tag", "-plain"],
        ["head", "set", "-file", "db.duckdb", "-version-tag", "v1", "extra"],
        ["head", "clear"], ["head", "clear", "-h"], ["head", "clear", "-bogus"],
        ["head", "clear", "-file", "-h"], ["head", "clear", "-file", "db.duckdb", "extra"],
    ]


def scenario_validation(env, binaries, artifact):
    mismatches = []
    for args in validation_cases():
        results = {}
        for impl, binary in binaries.items():
            cp = run_op(env, binary, "quackfs_validation_never_used", args, extra_env={
                "POSTGRES_PORT": "1",
            })
            results[impl] = {
                "rc": cp.returncode,
                "stdout": bool(cp.stdout),
                "stderr": bool(cp.stderr),
            }
        if results["go"] != results["blood"]:
            mismatches.append({"args": args, "go": results["go"], "blood": results["blood"]})
    # Help entry points keep the required command/flag words even if layout changes.
    help_checks = [
        (["-h"], ["Usage: op", "log", "clone", "head"]),
        (["log", "-h"], ["Usage: op log", "-file", "-plain"]),
        (["clone", "-h"], ["Usage: op clone", "-source", "-target", "-version-tag"]),
        (["head", "-h"], ["Usage: op head", "set", "clear"]),
        (["head", "set", "-h"], ["Usage: op head set", "-file", "-version-tag"]),
        (["head", "clear", "-h"], ["Usage: op head clear", "-file"]),
    ]
    for args, needles in help_checks:
        cp = run_op(env, binaries["blood"], "quackfs_validation_never_used", args)
        for needle in needles:
            if needle not in cp.stdout:
                mismatches.append({"args": args, "blood_missing": needle, "stdout": cp.stdout})
    assert not mismatches, json.dumps(mismatches, indent=2)
    return {"cases": len(validation_cases()), "mismatches": 0, "help_checks": len(help_checks)}


def scenario_plain_and_head(env, binaries, artifact):
    db = "quackfs_op_plain"
    parity.drop_db(env, db)
    parity.create_db(env, db, "schema-write-and-checkpoint.sql")
    try:
        seed_history_fixture(env, db)
        old_tag = "123e4567-e89b-12d3-a456-426614174000"
        new_tag = "223e4567-e89b-12d3-a456-426614174111"
        plain_forms = [
            ["log", "-file", "demo.duckdb", "-plain"],
            ["log", "--file=demo.duckdb", "--plain"],
            ["log", "-plain", "-file=demo.duckdb"],
            ["log", "--file", "demo.duckdb", "--plain=true"],
        ]
        outputs = []
        for form in plain_forms:
            go = run_op(env, binaries["go"], db, form)
            bl = run_op(env, binaries["blood"], db, form)
            assert go.returncode == bl.returncode == 0, (form, go, bl)
            assert go.stdout == bl.stdout, (form, go.stdout, bl.stdout)
            outputs.append(bl.stdout)
        assert outputs[0] == outputs[1] == outputs[2], outputs
        # Redirected stdout falls back to plain output without -plain.
        go = run_op(env, binaries["go"], db, ["log", "-file", "demo.duckdb"])
        bl = run_op(env, binaries["blood"], db, ["log", "-file", "demo.duckdb"])
        assert go.returncode == bl.returncode == 0
        assert go.stdout == bl.stdout == outputs[0]
        # Empty history, missing file.
        for args in (["log", "-file", "empty.duckdb", "-plain"],):
            go = run_op(env, binaries["go"], db, args)
            bl = run_op(env, binaries["blood"], db, args)
            assert go.returncode == bl.returncode == 0
            assert go.stdout == bl.stdout
            assert "No Snapshots found for Database File: empty.duckdb" in bl.stdout
        for args in (["log", "-file", "missing.duckdb", "-plain"],):
            go = run_op(env, binaries["go"], db, args)
            bl = run_op(env, binaries["blood"], db, args)
            assert go.returncode == bl.returncode == 1
            assert go.stdout == bl.stdout == ""
            assert go.stderr.strip() and bl.stderr.strip()

        def reset_heads(sql):
            parity.psql(env, db, sql=sql)

        # Head set / clear outputs and state, including -flag=value forms.
        head_runs = []
        reset_heads("DELETE FROM heads;")
        go = run_op(env, binaries["go"], db, ["head", "set", "-file", "demo.duckdb", "-version-tag", old_tag])
        go_state = canonical_head_rows(env, db)
        reset_heads("DELETE FROM heads;")
        bl = run_op(env, binaries["blood"], db, ["head", "set", "--file=demo.duckdb", f"--version-tag={old_tag}"])
        bl_state = canonical_head_rows(env, db)
        assert go.returncode == bl.returncode == 0
        assert go.stdout == bl.stdout
        assert go_state == bl_state == [{"name": "demo.duckdb", "tag": old_tag}]
        head_runs.append({"op": "set", "stdout": bl.stdout, "state": bl_state})

        go = run_op(env, binaries["go"], db, ["head", "clear", "-file", "demo.duckdb"])
        go_state = canonical_head_rows(env, db)
        reset_heads(f"INSERT INTO heads (database_file_id, version_tag_id) VALUES (1, 10);")
        bl = run_op(env, binaries["blood"], db, ["head", "clear", "--file=demo.duckdb"])
        bl_state = canonical_head_rows(env, db)
        assert go.returncode == bl.returncode == 0
        assert go.stdout == bl.stdout
        assert go_state == bl_state == []
        head_runs.append({"op": "clear", "stdout": bl.stdout, "state": bl_state})

        # Rejecting an unknown Version Tag leaves the Head unchanged.
        parity.psql(env, db, sql=f"INSERT INTO heads (database_file_id, version_tag_id) VALUES (1, 10);")
        for args in (
            ["head", "set", "-file", "demo.duckdb", "-version-tag", "00000000-0000-0000-0000-000000000000"],
            ["head", "set", "-file", "missing.duckdb", "-version-tag", old_tag],
            ["head", "clear", "-file", "missing.duckdb"],
            ["head", "set", "-file=-dash.duckdb", "-version-tag", old_tag],
        ):
            go = run_op(env, binaries["go"], db, args)
            bl = run_op(env, binaries["blood"], db, args)
            assert go.returncode == bl.returncode == 1, (args, go, bl)
            assert go.stdout == bl.stdout == ""
            assert go.stderr.strip() and bl.stderr.strip()
        assert canonical_head_rows(env, db) == [{"name": "demo.duckdb", "tag": old_tag}]

        # Verify log marks the Head and remains byte-identical between implementations.
        go = run_op(env, binaries["go"], db, ["log", "-file", "demo.duckdb", "-plain"])
        bl = run_op(env, binaries["blood"], db, ["log", "-file", "demo.duckdb", "-plain"])
        assert go.stdout == bl.stdout
        tags = parse_plain_tags(bl.stdout)
        assert tags == [{"tag": new_tag, "head": False}, {"tag": old_tag, "head": True}], tags
        # Even with broken S3 env, metadata-only op commands work (BOGUS_AWS set on every run).
        return {"plain_forms": len(plain_forms), "head_runs": head_runs, "tags": tags}
    finally:
        parity.drop_db(env, db)


def run_pty(env, binary, db, artifact, name, keys, extra_env=None):
    out = artifact / f"pty-{name}.txt"
    raw = artifact / f"pty-{name}.raw"
    merged = os.environ.copy()
    merged.update(env.pg_env(db))
    merged.update(BOGUS_AWS)
    if extra_env:
        merged.update(extra_env)
    argv = [
        sys.executable, str(OP_TUI), "--output", str(out), "--raw", str(raw),
        "--file=demo.duckdb", "--op", str(binary),
        "--feature", "op-parity", "--entry", "tui", "--name", name, "--run-id", "op-parity",
    ]
    if keys == "--plain":
        argv.append("--plain")
    else:
        argv += ["--keys", keys]
    cp = subprocess.run(argv, env=merged, capture_output=True, text=True, timeout=30)
    return cp, out, raw


def scenario_pty(env, binaries, artifact):
    db = "quackfs_op_pty"
    parity.drop_db(env, db)
    parity.create_db(env, db, "schema-write-and-checkpoint.sql")
    try:
        old_tag = "123e4567-e89b-12d3-a456-426614174000"
        new_tag = "223e4567-e89b-12d3-a456-426614174111"
        results = {}
        for impl, binary in binaries.items():
            seed_history_fixture(env, db)
            parity.psql(env, db, sql="INSERT INTO heads (database_file_id, version_tag_id) VALUES (1, 10);")
            cp, out, raw = run_pty(env, binary, db, artifact, f"{impl}-success", "up,enter,d,q")
            assert cp.returncode == 0, (impl, cp.stderr, out.read_text())
            text = out.read_text()
            assert "sent_keys: up,enter,d,q" in text and "exit_code: 0" in text
            assert canonical_head_rows(env, db) == []

            cp, out, raw = run_pty(env, binary, db, artifact, f"{impl}-narrow", "--plain")
            assert cp.returncode == 0, (impl, cp.stderr)
            text = out.read_text()
            assert "pty_size: 60x40" in text and "exit_code: 0" in text
            assert b"Snapshot history for Database File:" in raw.read_bytes()
            assert b"\x1b[?1049h" not in raw.read_bytes()

            seed_history_fixture(env, db)
            cp, out, raw = run_pty(env, binary, db, artifact, f"{impl}-resize-narrow", "narrow")
            assert cp.returncode == 0, (impl, cp.stderr, out.read_text() if out.exists() else "")
            text = out.read_text()
            assert "sent_keys: narrow" in text and "exit_code: 0" in text
            assert "Snapshot history for Database File:" in raw.read_bytes().decode("utf-8", errors="replace")
            assert canonical_head_rows(env, db) == []

            # Failure while setting a Head stays open, shows Error, then exits 1 on quit.
            seed_history_fixture(env, db)
            parity.psql(env, db, sql="""
                CREATE OR REPLACE FUNCTION reject_head() RETURNS trigger LANGUAGE plpgsql AS $$
                BEGIN RAISE EXCEPTION 'injected Head mutation failure'; END $$;
                CREATE TRIGGER reject_head BEFORE INSERT OR UPDATE OR DELETE ON heads
                FOR EACH ROW EXECUTE PROCEDURE reject_head();
            """)
            cp, out, raw = run_pty(env, binary, db, artifact, f"{impl}-set-failure", "enter!,q")
            assert cp.returncode == 1, (impl, cp.returncode, cp.stderr, out.read_text())
            text = out.read_text()
            assert "sent_keys: enter!,q" in text and "exit_code: 1" in text and "Error:" in text
            assert canonical_head_rows(env, db) == []
            parity.psql(env, db, sql="DROP TRIGGER reject_head ON heads; INSERT INTO heads (database_file_id, version_tag_id) VALUES (1, 10); CREATE TRIGGER reject_head BEFORE INSERT OR UPDATE OR DELETE ON heads FOR EACH ROW EXECUTE PROCEDURE reject_head();")
            cp, out, raw = run_pty(env, binary, db, artifact, f"{impl}-clear-failure", "d!,q")
            assert cp.returncode == 1, (impl, cp.returncode, cp.stderr, out.read_text())
            text = out.read_text()
            assert "sent_keys: d!,q" in text and "exit_code: 1" in text and "Error:" in text
            assert canonical_head_rows(env, db) == [{"name": "demo.duckdb", "tag": old_tag}]
            parity.psql(env, db, sql="DROP TRIGGER IF EXISTS reject_head ON heads; DROP FUNCTION IF EXISTS reject_head(); DELETE FROM heads;")
            results[impl] = {"success": True, "narrow": True, "resize_narrow": True, "set_failure": True, "clear_failure": True}
            assert new_tag != old_tag
        return results
    finally:
        parity.drop_db(env, db)


def scenario_clone_interop(env, binaries, mounts, artifact, keep_state):
    with write_slice.dataset(env, "schema-write-and-checkpoint.sql", keep_state) as (db, bucket):
        opts = "PRAGMA disable_checkpoint_on_shutdown;"
        source = "source.duckdb"
        go_clone = "go-clone.duckdb"
        blood_clone = "blood-clone.duckdb"
        rows_query = "SELECT id, amount FROM items ORDER BY id;"
        with write_slice.mounted(env, mounts["go"], artifact, "op-clone-seed", db, bucket) as mount:
            mnt = mount.mountpoint
            write_slice.duckdb(env, mnt / source, opts + "CREATE TABLE items(id INTEGER, amount INTEGER);"
                               "INSERT INTO items VALUES (1, 100), (2, 200); CHECKPOINT;", artifact, "seed-v1")
            write_slice.duckdb(env, mnt / source, opts + "INSERT INTO items VALUES (3, 300); CHECKPOINT;",
                               artifact, "seed-v2")
            # Uncommitted Active Snapshot Layer write and WAL File that a Clone must ignore.
            with (mnt / source).open("rb+", buffering=0) as f:
                f.seek(0, os.SEEK_END)
                f.write(b"UNCOMMITTED")
                os.fsync(f.fileno())
            (mnt / f"{source}.wal").write_bytes(b"uncommitted-wal")
            assert (mnt / f"{source}.wal").read_bytes() == b"uncommitted-wal"

            go_log = run_op(env, binaries["go"], db, ["log", "-file", source, "-plain"])
            bl_log = run_op(env, binaries["blood"], db, ["log", "-file", source, "-plain"])
            assert go_log.returncode == bl_log.returncode == 0
            assert go_log.stdout == bl_log.stdout
            tags = parse_plain_tags(bl_log.stdout)
            assert len(tags) == 2, tags
            newer, older = tags[0]["tag"], tags[1]["tag"]

            # Pin the source to the newer Snapshot; clones still use the explicit older Version Tag.
            cp = run_op(env, binaries["blood"], db, ["head", "set", "-file", source, "-version-tag", newer])
            assert cp.returncode == 0, cp.stderr
            inv_before = object_inventory(env, bucket)

            go_clone_out = run_op(env, binaries["go"], db, [
                "clone", "-source", source, "-target", go_clone, "-version-tag", older,
            ])
            assert go_clone_out.returncode == 0, go_clone_out.stderr
            assert object_inventory(env, bucket) == inv_before
            assert not (mnt / f"{go_clone}.wal").exists()

            blood_clone_out = run_op(env, binaries["blood"], db, [
                "clone", f"--source={source}", f"--target={blood_clone}", f"--version-tag={older}",
            ])
            assert blood_clone_out.returncode == 0, blood_clone_out.stderr
            assert blood_clone_out.stdout == f"Cloned {source} at Version Tag {older} to {blood_clone}\n"
            assert object_inventory(env, bucket) == inv_before
            assert not (mnt / f"{blood_clone}.wal").exists()

            for clone_name in (go_clone, blood_clone):
                for impl in ("go", "blood"):
                    cp = run_op(env, binaries[impl], db, ["log", "-file", clone_name, "-plain"])
                    assert cp.returncode == 0, (impl, clone_name, cp.stderr)
                    rows = parse_plain_tags(cp.stdout)
                    assert rows == [{"tag": older, "head": False}], (impl, clone_name, rows)
            state = canonical_op_state(env, db)
            refs_by_file = {}
            for row in state["layer_references"]:
                refs_by_file.setdefault(row["name"], []).append(row["tag"])
            assert refs_by_file[source] == sorted([older, newer])
            assert refs_by_file[go_clone] == [older]
            assert refs_by_file[blood_clone] == [older]

        # Open the Go-created Clone with the Blood mount, write, pin, and clear independently.
        with write_slice.mounted(env, mounts["blood"], artifact, "blood-mount-go-clone", db, bucket) as mount:
            file = mount.mountpoint / go_clone
            result = parity.duckdb_query(env, file)
            assert result == {"returncode": 0, "lines": ["1,100", "2,200"]}, result
            write_slice.duckdb(env, file, opts + "INSERT INTO items VALUES (5, 500); CHECKPOINT;",
                               artifact, "blood-write-go-clone")
            result = parity.duckdb_query(env, file)
            assert result == {"returncode": 0, "lines": ["1,100", "2,200", "5,500"]}, result
            cp = run_op(env, binaries["blood"], db, ["head", "set", "-file", go_clone, "-version-tag", older])
            assert cp.returncode == 0, cp.stderr
            result = parity.duckdb_query(env, file)
            assert result == {"returncode": 0, "lines": ["1,100", "2,200"]}, result
            # The source Head is still the newer Snapshot, independent of the clone.
            source_tags = parse_plain_tags(run_op(env, binaries["go"], db, ["log", "-file", source, "-plain"]).stdout)
            assert source_tags == [{"tag": newer, "head": True}, {"tag": older, "head": False}], source_tags
            cp = run_op(env, binaries["go"], db, ["head", "clear", "-file", go_clone])
            assert cp.returncode == 0, cp.stderr
            result = parity.duckdb_query(env, file)
            assert result == {"returncode": 0, "lines": ["1,100", "2,200", "5,500"]}, result

        # Open the Blood-created Clone with the Go mount, write, pin, and clear independently.
        with write_slice.mounted(env, mounts["go"], artifact, "go-mount-blood-clone", db, bucket) as mount:
            file = mount.mountpoint / blood_clone
            result = parity.duckdb_query(env, file)
            assert result == {"returncode": 0, "lines": ["1,100", "2,200"]}, result
            write_slice.duckdb(env, file, opts + "INSERT INTO items VALUES (6, 600); CHECKPOINT;",
                               artifact, "go-write-blood-clone")
            result = parity.duckdb_query(env, file)
            assert result == {"returncode": 0, "lines": ["1,100", "2,200", "6,600"]}, result
            cp = run_op(env, binaries["go"], db, ["head", "set", "-file", blood_clone, "-version-tag", older])
            assert cp.returncode == 0, cp.stderr
            result = parity.duckdb_query(env, file)
            assert result == {"returncode": 0, "lines": ["1,100", "2,200"]}, result
            cp = run_op(env, binaries["blood"], db, ["head", "clear", "-file", blood_clone])
            assert cp.returncode == 0, cp.stderr
            result = parity.duckdb_query(env, file)
            assert result == {"returncode": 0, "lines": ["1,100", "2,200", "6,600"]}, result

        # Histories stayed independent: source has 2 tags, each clone has its inherited tag plus its own.
        for name, want_count in ((source, 2), (go_clone, 2), (blood_clone, 2)):
            go_log = run_op(env, binaries["go"], db, ["log", "-file", name, "-plain"])
            bl_log = run_op(env, binaries["blood"], db, ["log", "-file", name, "-plain"])
            assert go_log.stdout == bl_log.stdout, (name, go_log.stdout, bl_log.stdout)
            tags = parse_plain_tags(bl_log.stdout)
            assert len(tags) == want_count, (name, tags)
            if name == source:
                assert tags[0] == {"tag": newer, "head": True}, (name, tags)
            else:
                assert not any(row["head"] for row in tags), (name, tags)
        final_state = canonical_op_state(env, db)
        return {
            "older": older,
            "newer": newer,
            "object_inventory_at_clone": inv_before,
            "final_references": final_state["layer_references"],
            "independent_heads": final_state["heads"],
        }


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--blood-op", required=True)
    parser.add_argument("--go-op", required=True)
    parser.add_argument("--blood-mount", default=str(REPO_ROOT / "quackfs.blood.exe"))
    parser.add_argument("--go-mount", default=str(REPO_ROOT / "quackfs.exe"))
    parser.add_argument("--keep-state", action="store_true")
    parser.add_argument("--only", default="")
    args = parser.parse_args()
    blood_op = Path(args.blood_op).resolve()
    go_op = Path(args.go_op).resolve()
    mounts = {"go": Path(args.go_mount).resolve(), "blood": Path(args.blood_mount).resolve()}
    env = parity.Env()
    timestamp = time.strftime("%Y%m%d-%H%M%S", time.gmtime())
    artifact = REPO_ROOT / ".parity-artifacts" / f"op-cli-{timestamp}-{os.getpid()}"
    artifact.mkdir(parents=True, exist_ok=True)
    binaries = {"go": go_op, "blood": blood_op}
    summary = {"artifact_dir": str(artifact), "scenarios": {}}
    only = {item for item in args.only.split(",") if item}
    for name, fn in (
        ("validation", lambda: scenario_validation(env, binaries, artifact)),
        ("plain-and-head", lambda: scenario_plain_and_head(env, binaries, artifact)),
        ("pty", lambda: scenario_pty(env, binaries, artifact)),
        ("clone-interop", lambda: scenario_clone_interop(env, binaries, mounts, artifact, args.keep_state)),
    ):
        if only and name not in only:
            continue
        print(f"op-parity scenario={name} start", flush=True)
        try:
            with parity.scenario_guard(180):
                observed = fn()
            summary["scenarios"][name] = {"passed": True, "observed": observed}
            print(f"op-parity scenario={name} PASS", flush=True)
        except Exception as error:
            import traceback
            tb = traceback.format_exc()
            summary["scenarios"][name] = {"passed": False, "error": str(error), "traceback": tb}
            print(f"op-parity scenario={name} FAIL: {error}\n{tb}", flush=True)
    summary["passed"] = all(s["passed"] for s in summary["scenarios"].values())
    (artifact / "op-parity-summary.json").write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n")
    print(f"op-parity artifacts={artifact} passed={summary['passed']}")
    return 0 if summary["passed"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
