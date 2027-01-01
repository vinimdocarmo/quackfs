"""Mounted write parity against the #87 Go pin, including restart handoffs."""
from __future__ import annotations

from contextlib import contextmanager
from concurrent.futures import ThreadPoolExecutor
import errno
import hashlib
import json
import os
from pathlib import Path
import re
import select
import subprocess
import tempfile
import time
import uuid

import parity
import proxy


UUID4 = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}")
RESERVATION_SQL = b"reservations (reservation_id,"
GENERATION_SQL = b"wal_generations (database_file_id,"
TEST_FILE = "mounted.duckdb"
WAL_FILE = f"{TEST_FILE}.wal"
CLEAN_UNMOUNT = {"unmount_rc": 0, "process_rc": 0, "still_mounted": False}


@contextmanager
def dataset(env, schema, keep):
    suffix = f"{os.getpid()}-{uuid.uuid4().hex[:12]}"
    db = f"quackfs_write_{suffix.replace('-', '_')}"
    bucket = f"quackfs-write-{suffix}"
    parity.create_db(env, db, schema)
    try:
        parity.create_bucket(env, bucket)
        yield db, bucket
    finally:
        if not keep:
            parity.drop_db(env, db)
            parity.delete_bucket(env, bucket)
        else:
            print(f"kept {db=} {bucket=}")


@contextmanager
def mounted(env, binary, artifact, label, db, bucket, wal_dir=None, extra_env=None):
    with tempfile.TemporaryDirectory(prefix="qfs-write-") as directory:
        directory = Path(directory)
        mountpoint = directory / "mount"
        mountpoint.mkdir()
        mount = parity.Mount(
            env, binary, artifact, label, db, bucket, mountpoint=mountpoint,
            wal_dir=wal_dir or directory / "wal", extra_env=extra_env,
        )
        try:
            mount.start()
            yield mount
            result = mount.unmount()
            assert result == CLEAN_UNMOUNT, result
        finally:
            mount.stop()


@contextmanager
def commit_reply_fault(env, marker):
    protocol = proxy.PGProxy(env.pg_host, int(env.pg_port), marker, mode="drop_commit")
    port = protocol.start()
    try:
        yield protocol, {"POSTGRES_HOST": "127.0.0.1", "POSTGRES_PORT": port}
    finally:
        protocol.stop()


def query(env, db, sql):
    return parity.psql(env, db, sql=sql).stdout.strip()


def rows(env, db, sql):
    return json.loads(query(env, db, f"SELECT coalesce(json_agg(r), '[]') FROM ({sql}) r"))


def canonical_state(env, db, bucket, raw=False):
    """Relabel generated UUIDs and sequence IDs; retain every relationship, range and digest."""
    data = {
        "files": rows(env, db, "SELECT id, name FROM database_files ORDER BY id"),
        "tags": rows(env, db, "SELECT id, tag FROM version_tags ORDER BY id"),
        "layers": rows(env, db, "SELECT id, version_tag_id, object_key FROM snapshot_layers ORDER BY id"),
        "refs": rows(env, db, "SELECT database_file_id, snapshot_layer_id FROM layer_references ORDER BY 1, 2"),
        "heads": rows(env, db, "SELECT database_file_id, version_tag_id FROM heads ORDER BY 1"),
        "chunks": rows(env, db, """SELECT snapshot_layer_id, snapshot_layer_range::text, database_file_range::text
                                    FROM chunks ORDER BY snapshot_layer_id, id"""),
        "reservations": rows(env, db, """SELECT database_file_id, request_key, encode(candidate_sha256, 'hex') AS digest,
                                         reservation_id FROM reservations ORDER BY 1, 2, 3"""),
        "generations": rows(env, db, """SELECT database_file_id, version_tag_id, snapshot_layer_id,
                                        encode(wal_sha256, 'hex') AS fingerprint, encode(candidate_sha256, 'hex') AS digest
                                        FROM wal_generations ORDER BY 1"""),
    }
    keys = {}
    seen_tags = set()
    for tag in data["tags"]:
        value = tag["tag"]
        assert UUID4.fullmatch(value) and value not in seen_tags, value
        seen_tags.add(value)
    for layer in data["layers"]:
        key = layer["object_key"]
        prefix = "snapshot_layers/"
        assert key.startswith(prefix) and UUID4.fullmatch(key[len(prefix):]), key
        keys[key] = f"snapshot/{layer['id']}"
    for index, reservation in enumerate(data["reservations"]):
        key = f"snapshot_layers/{reservation['reservation_id']}"
        assert UUID4.fullmatch(reservation["reservation_id"]), reservation
        keys[key] = f"reservation/{index}"
    data["objects"] = {}
    for obj in parity._list_bucket_objects(env, bucket):
        key = obj["Key"]
        assert key in keys, f"unreferenced object: {key}"
        status, content = parity.s3_http(env, "GET", f"/{bucket}/{key}")
        assert status == 200 and len(content) == obj["Size"], (status, obj)
        data["objects"][key if raw else keys[key]] = {"sha256": hashlib.sha256(content).hexdigest(), "size": len(content)}

    if not raw:
        id_maps = {
            field: {row["id"]: index for index, row in enumerate(data[table], 1)}
            for table, field in (("files", "database_file_id"), ("tags", "version_tag_id"), ("layers", "snapshot_layer_id"))
        }
        for table, field in (("files", "database_file_id"), ("tags", "version_tag_id"), ("layers", "snapshot_layer_id")):
            for row in data[table]:
                row["id"] = id_maps[field][row["id"]]
        for table, table_rows in data.items():
            if table == "objects":
                continue
            for row in table_rows:
                for field, mapping in id_maps.items():
                    if field in row:
                        row[field] = mapping[row[field]]
        for tag in data["tags"]:
            tag["tag"] = f"wal/{tag['id']}"
        for layer in data["layers"]:
            layer["object_key"] = f"snapshot/{layer['id']}"
        for index, reservation in enumerate(data["reservations"]):
            reservation["reservation_id"] = f"reservation/{index}"
        data["objects"] = {
            (f"snapshot/{id_maps['snapshot_layer_id'][int(key.split('/')[1])]}" if key.startswith("snapshot/") else key): value
            for key, value in data["objects"].items()
        }
    return data


def outcome(operation):
    try:
        operation()
        return 0
    except OSError as error:
        return error.errno


def replay_database_writes(mount, filename, mode):
    with (mount.mountpoint / filename).open(mode, buffering=0) as dbfile:
        assert os.pwrite(dbfile.fileno(), b"AB", 2) == 2
        assert os.pwrite(dbfile.fileno(), b"C", 3) == 1
        os.fsync(dbfile.fileno())


def make_raw_candidate(mount, filename=TEST_FILE):
    replay_database_writes(mount, filename, "wb")
    with (mount.mountpoint / f"{filename}.wal").open("xb", buffering=0) as wal:
        assert os.pwrite(wal.fileno(), b"WAL!", 0) == 4
        assert os.pwrite(wal.fileno(), b"?", 5) == 1
        os.fsync(wal.fileno())


def expected_raw_state(state):
    assert len(state["layers"]) == 1, state
    assert not state["reservations"] and not state["generations"], state
    assert len(state["objects"]) == 1, state
    [snapshot] = state["objects"].values()
    assert snapshot == {"sha256": hashlib.sha256(b"\0\0ABC").hexdigest(), "size": 5}, snapshot


def write_core(env, binary, artifact, label, db, bucket):
    with mounted(env, binary, artifact, label, db, bucket) as mount:
        dbfile = mount.mountpoint / TEST_FILE
        wal = mount.mountpoint / WAL_FILE
        make_raw_candidate(mount)
        assert dbfile.read_bytes() == b"\0\0AC"
        assert wal.read_bytes() == b"WAL!\0?"
        assert wal.stat().st_mode & 0o777 == 0o644
        assert sorted(os.listdir(mount.mountpoint)) == [TEST_FILE, WAL_FILE]
        with wal.open("rb", buffering=0) as opened:
            path = mount.wal_dir / WAL_FILE
            path.write_bytes(b"edited")
            assert os.pread(opened.fileno(), 6, 0) == b"edited"
            path.write_bytes(b"WAL!\0?")
        assert outcome(lambda: os.truncate(wal, 1)) == errno.EOPNOTSUPP
        assert outcome(lambda: os.truncate(dbfile, 1)) == 0
        assert dbfile.read_bytes() == b"\0\0AC"
        assert outcome(wal.unlink) == 0
        assert not wal.exists()
        assert dbfile.read_bytes() == b"\0\0AC"
        timestamps = mount.mountpoint / "timestamps.duckdb"
        with timestamps.open("wb", buffering=0) as file, ThreadPoolExecutor(max_workers=4) as writers:
            initial = timestamps.stat()
            counts = list(writers.map(lambda _: os.pwrite(file.fileno(), b"x", 0), range(12)))
            assert counts == [1] * 12
            after = timestamps.stat()
            assert after.st_mtime_ns > initial.st_mtime_ns and after.st_ctime_ns == initial.st_ctime_ns
    with mounted(env, binary, artifact, f"{label}-reopen", db, bucket) as mount:
        visible = parity.read_full(mount.mountpoint / TEST_FILE)
        assert (mount.mountpoint / TEST_FILE).read_bytes() == b"\0\0AC"
    state = canonical_state(env, db, bucket)
    expected_raw_state(state)
    return {"mounted_read": visible, "committed": state}


def duckdb(env, file, sql, artifact, log_name):
    result = parity.run([env.duckdb, "-csv", "-noheader", str(file), "-c", sql], timeout=30)
    (artifact / "logs" / f"{log_name}.duckdb.txt").write_text(
        f"{sql}\nexit={result.returncode}\n{result.stdout}\n{result.stderr}"
    )
    assert result.returncode == 0, result.stderr
    return result.stdout.strip().splitlines()


def duckdb_checkpoint(env, binary, artifact, label, db, bucket):
    names = (TEST_FILE, "duckdb", "tmp")
    with mounted(env, binary, artifact, label, db, bucket) as mount:
        for name in names:
            duckdb(env, mount.mountpoint / name, """
                PRAGMA disable_checkpoint_on_shutdown;
                CREATE TABLE items(id INTEGER, amount INTEGER);
                INSERT INTO items VALUES (1, 100), (2, 200);
                CHECKPOINT;
                """, artifact, f"{label}-{name}")
            assert not (mount.mountpoint / f"{name}.wal").exists()
    visible = {}
    with mounted(env, binary, artifact, f"{label}-reopen", db, bucket) as mount:
        for name in names:
            file = mount.mountpoint / name
            result = parity.duckdb_query(env, file)
            assert result == {"returncode": 0, "lines": ["1,100", "2,200"]}, result
            visible[name] = {"rows": result["lines"], "mounted_read": parity.read_full(file)}
    state = canonical_state(env, db, bucket)
    assert len(state["layers"]) == len(state["objects"]) == len(names) and not state["generations"], state
    return {"files": visible, "committed": state}


def lost_replies(env, binary, artifact, label, db, bucket):
    with tempfile.TemporaryDirectory(prefix="qfs-replay-") as directory:
        wal_dir = Path(directory)
        with commit_reply_fault(env, RESERVATION_SQL) as (fault, config):
            with mounted(env, binary, artifact, f"{label}-reserve", db, bucket, wal_dir, config) as mount:
                make_raw_candidate(mount)
                assert outcome((mount.mountpoint / WAL_FILE).unlink) == errno.EIO
                assert fault.commit_reply_dropped.is_set()
                reserved = canonical_state(env, db, bucket, raw=True)
                assert len(reserved["reservations"]) == 1 and not reserved["objects"] and not reserved["layers"], reserved
                assert (wal_dir / WAL_FILE).read_bytes() == b"WAL!\0?"
        with commit_reply_fault(env, GENERATION_SQL) as (fault, config):
            with mounted(env, binary, artifact, f"{label}-snapshot", db, bucket, wal_dir, config) as mount:
                # Replay the same Database File writes; the WAL File survived the first mount.
                replay_database_writes(mount, TEST_FILE, "rb+")
                wal = mount.mountpoint / WAL_FILE
                assert outcome(wal.unlink) == errno.EIO
                assert fault.commit_reply_dropped.is_set()
                committed = canonical_state(env, db, bucket, raw=True)
                key = f"snapshot_layers/{reserved['reservations'][0]['reservation_id']}"
                assert set(committed["objects"]) == {key}
                assert len(committed["layers"]) == len(committed["generations"]) == 1 and not committed["reservations"], committed
                generation = committed["generations"][0]
                assert generation["digest"] == reserved["reservations"][0]["digest"]
                assert generation["fingerprint"] == hashlib.sha256(b"WAL!\0?").hexdigest()
                # A changed WAL File cannot retry this removal in the same process.
                path = wal_dir / WAL_FILE
                path.write_bytes(b"changed")
                assert outcome(wal.unlink) == errno.EIO
                assert canonical_state(env, db, bucket, raw=True) == committed
                path.write_bytes(b"WAL!\0?")
                assert outcome(wal.unlink) == 0
                assert (mount.mountpoint / TEST_FILE).read_bytes() == b"\0\0AC"
        replayed = canonical_state(env, db, bucket, raw=True)
        assert replayed == {**committed, "generations": []}
    final = canonical_state(env, db, bucket)
    expected_raw_state(final)
    return {
        "reservation_reused": True,
        "candidate_digest": generation["digest"],
        "wal_fingerprint": generation["fingerprint"],
        "changed_wal_retry_errno": errno.EIO,
        "committed": final,
    }


def reservation_reuse(env, binary, artifact, label, db, bucket):
    parity.psql(env, db, sql="""
        CREATE FUNCTION reject_snapshot() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN RAISE EXCEPTION 'injected Snapshot Commit rollback'; END
        $$;
        CREATE CONSTRAINT TRIGGER reject_snapshot AFTER INSERT ON wal_generations
        DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE PROCEDURE reject_snapshot();
    """)
    with tempfile.TemporaryDirectory(prefix="qfs-reservation-") as directory:
        wal_dir = Path(directory)
        with mounted(env, binary, artifact, f"{label}-rollback", db, bucket, wal_dir) as mount:
            make_raw_candidate(mount)
            assert outcome((mount.mountpoint / WAL_FILE).unlink) == errno.EIO
            assert (wal_dir / WAL_FILE).read_bytes() == b"WAL!\0?"
        reserved = canonical_state(env, db, bucket, raw=True)
        assert len(reserved["reservations"]) == len(reserved["objects"]) == 1, reserved
        assert not reserved["layers"] and not reserved["generations"], reserved
        key = f"snapshot_layers/{reserved['reservations'][0]['reservation_id']}"
        assert set(reserved["objects"]) == {key}
        parity.psql(env, db, sql="DROP TRIGGER reject_snapshot ON wal_generations; DROP FUNCTION reject_snapshot();")
        with mounted(env, binary, artifact, f"{label}-retry", db, bucket, wal_dir) as mount:
            replay_database_writes(mount, TEST_FILE, "rb+")
            assert outcome((mount.mountpoint / WAL_FILE).unlink) == 0
            assert (mount.mountpoint / TEST_FILE).read_bytes() == b"\0\0AC"
    after = canonical_state(env, db, bucket, raw=True)
    assert after["objects"] == reserved["objects"] and after["layers"][0]["object_key"] == key
    state = canonical_state(env, db, bucket)
    expected_raw_state(state)
    return {"candidate_digest": reserved["reservations"][0]["digest"], "upload_reused": True, "committed": state}


def handoff(env, binaries, artifact, label, db, bucket):
    real = "handoff.duckdb"
    opts = "PRAGMA disable_checkpoint_on_shutdown;"
    with tempfile.TemporaryDirectory(prefix="qfs-handoff-") as directory:
        wal_dir = Path(directory)
        with commit_reply_fault(env, GENERATION_SQL) as (fault, config):
            with mounted(env, binaries[0], artifact, f"{label}-first", db, bucket, wal_dir, config) as mount:
                # Deliver a normal DuckDB checkpoint first, then arm the commit fault
                # for the persisted generation used by the handoff.
                fault.mode = "pass"
                duckdb(env, mount.mountpoint / real, opts + "CREATE TABLE items(id INTEGER, amount INTEGER);"
                       "INSERT INTO items VALUES (1, 100); CHECKPOINT;", artifact, f"{label}-first")
                fault.mode = "drop_commit"
                make_raw_candidate(mount)
                assert outcome((mount.mountpoint / WAL_FILE).unlink) == errno.EIO
                assert fault.commit_reply_dropped.is_set()
                raw_read = parity.read_full(mount.mountpoint / TEST_FILE)
                real_read = parity.read_full(mount.mountpoint / real)
        before = canonical_state(env, db, bucket, raw=True)
        assert len(before["layers"]) == len(before["objects"]) == 2 and len(before["generations"]) == 1, before
        with mounted(env, binaries[1], artifact, f"{label}-second", db, bucket, wal_dir) as mount:
            assert parity.read_full(mount.mountpoint / TEST_FILE) == raw_read
            assert parity.read_full(mount.mountpoint / real) == real_read
            assert outcome((mount.mountpoint / WAL_FILE).unlink) == 0
            replayed = canonical_state(env, db, bucket, raw=True)
            assert replayed == {**before, "generations": []}
            file = mount.mountpoint / real
            assert parity.duckdb_query(env, file) == {"returncode": 0, "lines": ["1,100"]}
            duckdb(env, file, opts + "INSERT INTO items VALUES (2, 200); CHECKPOINT;", artifact, f"{label}-second")
        with mounted(env, binaries[0], artifact, f"{label}-verify", db, bucket, wal_dir) as mount:
            file = mount.mountpoint / real
            result = parity.duckdb_query(env, file)
            assert result == {"returncode": 0, "lines": ["1,100", "2,200"]}, result
            visible = parity.read_full(file)
        after = canonical_state(env, db, bucket, raw=True)
        assert len(after["layers"]) == len(after["objects"]) == 3 and not after["generations"], after
        assert all(after["objects"][key] == value for key, value in before["objects"].items()), after
    return {"before": before, "after": after, "rows": result["lines"], "mounted_read": visible}


class PSQLSession:
    def __init__(self, env, db):
        child_env = {**os.environ, **env.pg_env(db)}
        self.proc = subprocess.Popen(
            ["psql", "-h", env.pg_host, "-p", env.pg_port, "-U", env.pg_user, "-d", db,
             "-XqAt", "-v", "ON_ERROR_STOP=1", "-f", "-"],
            env=child_env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
            stderr=subprocess.PIPE, bufsize=0,
        )
        self._buffer = bytearray()

    def send(self, sql):
        self.proc.stdin.write(sql.encode())
        self.proc.stdin.flush()

    def read_line(self, timeout=5.0):
        deadline = time.monotonic() + timeout
        while True:
            newline = self._buffer.find(b"\n")
            if newline >= 0:
                line = bytes(self._buffer[:newline])
                del self._buffer[:newline + 1]
                return line.decode()
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError("psql session timed out")
            readable, _, _ = select.select([self.proc.stdout], [], [], remaining)
            if not readable:
                raise TimeoutError("psql session timed out")
            chunk = os.read(self.proc.stdout.fileno(), 4096)
            if not chunk:
                error = self.proc.stderr.read().decode(errors="replace")
                raise RuntimeError(f"psql session ended unexpectedly: {error}")
            self._buffer.extend(chunk)

    def query_one(self, sql, timeout=5.0):
        self.send(sql.rstrip() + "\n")
        return self.read_line(timeout).strip()

    def expect(self, marker, timeout=5.0):
        line = self.read_line(timeout)
        assert line.strip() == marker, f"expected {marker!r}, got {line!r}"

    def wait_for_waiters(self, count, event, timeout=5.0):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            remaining = max(0.05, deadline - time.monotonic())
            sql = f"SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event = '{event}';"
            if int(self.query_one(sql, timeout=min(remaining, 2.0))) >= count:
                return
            time.sleep(0.03)
        observed = self.query_one(
            "SELECT coalesce(string_agg(pid::text || ':' || state || ':' || coalesce(wait_event_type,'') || '/' || coalesce(wait_event,''), ', '), '')"
            " FROM pg_stat_activity WHERE datname=current_database() AND pid <> pg_backend_pid();",
            timeout=2.0,
        )
        raise AssertionError(f"expected {count} PostgreSQL {event} waiters; observed {observed}")

    def close(self):
        if self.proc.poll() is None:
            try:
                self.proc.stdin.close()
            except OSError:
                pass
            try:
                self.proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait(timeout=5)
        for stream in (self.proc.stdin, self.proc.stdout, self.proc.stderr):
            try:
                stream.close()
            except (AttributeError, OSError):
                pass


@contextmanager
def locked_transaction(session, locks):
    session.send(f"BEGIN;\n{locks}\nSELECT 'ready';\n")
    session.expect("ready")
    try:
        yield session
    except Exception:
        try:
            session.send("ROLLBACK;\nSELECT 'rolled-back';\n")
            session.expect("rolled-back")
        except Exception:
            pass
        raise
    else:
        session.send("COMMIT;\nSELECT 'committed';\n")
        session.expect("committed")


def mutation_saturation(env, binary, artifact, label, db, bucket):
    protocol = proxy.PGProxy(env.pg_host, int(env.pg_port), b"")
    port = protocol.start()
    session = PSQLSession(env, db)
    observer = PSQLSession(env, db)
    try:
        with mounted(env, binary, artifact, label, db, bucket, extra_env={
            "POSTGRES_HOST": "127.0.0.1", "POSTGRES_PORT": port,
            "QUACKFS_SLOTS": 2, "QUACKFS_WORKERS": 2, "QUACKFS_READERS": 1,
        }) as mount:
            mnt = mount.mountpoint
            for name in ("slow-a.duckdb", "slow-b.duckdb"):
                make_raw_candidate(mount, name)
                (mnt / (name + ".wal")).unlink()
            make_raw_candidate(mount)
            before = canonical_state(env, db, bucket, raw=True)
            with (mnt / "slow-a.duckdb").open("rb", buffering=0) as slow_a, \
                 (mnt / "slow-b.duckdb").open("rb", buffering=0) as slow_b, \
                 (mnt / TEST_FILE).open("rb+", buffering=0) as target, \
                 (mnt / WAL_FILE).open("rb+", buffering=0) as wal, \
                 ThreadPoolExecutor(max_workers=2) as workers:
                with locked_transaction(session, "LOCK TABLE chunks IN ACCESS EXCLUSIVE MODE;"):
                    blocked = [workers.submit(os.pread, file.fileno(), 4, 0) for file in (slow_a, slow_b)]
                    observer.wait_for_waiters(2, "relation")
                    traffic_before = protocol.frontend_bytes
                    rejected = {
                        "database_write": outcome(lambda: os.pwrite(target.fileno(), b"D", 0)),
                        "wal_write": outcome(lambda: os.pwrite(wal.fileno(), b"X", 0)),
                        "wal_create": outcome(lambda: (mnt / "new.duckdb.wal").touch(exist_ok=False)),
                        "wal_fsync": outcome(lambda: os.fsync(wal.fileno())),
                        "checkpoint": outcome((mnt / WAL_FILE).unlink),
                    }
                    assert all(code == errno.EAGAIN for code in rejected.values()), rejected
                    assert protocol.frontend_bytes == traffic_before, "rejected request reached PostgreSQL"
                    assert (mount.wal_dir / WAL_FILE).read_bytes() == b"WAL!\0?"
                    assert not (mount.wal_dir / "new.duckdb.wal").exists()
                assert [result.result(timeout=5) for result in blocked] == [b"\0\0AC", b"\0\0AC"]
                assert os.pread(target.fileno(), 4, 0) == b"\0\0AC"
            assert canonical_state(env, db, bucket, raw=True) == before
            with (mnt / TEST_FILE).open("rb+", buffering=0) as target, \
                 (mnt / WAL_FILE).open("rb+", buffering=0) as wal:
                assert os.pwrite(target.fileno(), b"D", 0) == 1
                assert os.pwrite(wal.fileno(), b"X", 0) == 1
                (mnt / "new.duckdb.wal").touch(exist_ok=False)
                os.fsync(wal.fileno())
                assert os.pread(wal.fileno(), 6, 0) == b"XAL!\0?"
                (mnt / WAL_FILE).unlink()
                assert os.pread(target.fileno(), 4, 0) == b"D\0AC"
            after = canonical_state(env, db, bucket, raw=True)
            assert len(after["layers"]) == len(before["layers"]) + 1 and not after["generations"], after
    finally:
        session.close()
        observer.close()
        protocol.stop()
    return {"rejected": rejected, "no_backend_traffic": True, "before": before, "after": after}


def head_wal_serialization(env, binary, artifact, label, db, bucket):
    with mounted(env, binary, artifact, label, db, bucket) as mount:
        mnt = mount.mountpoint
        make_raw_candidate(mount)
        (mnt / WAL_FILE).unlink()
        session = PSQLSession(env, db)
        observer = PSQLSession(env, db)
        try:
            with (mnt / WAL_FILE).open("xb+", buffering=0) as wal, ThreadPoolExecutor(max_workers=1) as workers:
                assert wal.write(b"before") == 6
                # Same transaction lock order as Go SetHead: WAL-name, then Database File ID.
                with locked_transaction(session, f"""
                    DO $$ BEGIN
                        PERFORM pg_advisory_xact_lock({0x57414c}, hashtext('{TEST_FILE}'));
                        PERFORM pg_advisory_xact_lock(id) FROM database_files WHERE name = '{TEST_FILE}';
                    END $$;
                """):
                    pending = workers.submit(outcome, lambda: os.pwrite(wal.fileno(), b"after!", 0))
                    observer.wait_for_waiters(1, "advisory")
                    assert (mount.wal_dir / WAL_FILE).read_bytes() == b"before"
                    session.send("""INSERT INTO heads(database_file_id, version_tag_id)
                                   SELECT database_file_id, version_tag_id
                                   FROM layer_references JOIN snapshot_layers
                                   ON id = snapshot_layer_id;\n""")
                assert pending.result(timeout=5) == errno.EROFS
                assert (mount.wal_dir / WAL_FILE).read_bytes() == b"before"
                assert WAL_FILE not in os.listdir(mnt)
                assert outcome(lambda: os.pread(wal.fileno(), 6, 0)) == errno.ENOENT
                assert outcome(lambda: os.ftruncate(wal.fileno(), 1)) == errno.EROFS
                session.send("DELETE FROM heads;\nSELECT 'heads-cleared';\n")
                session.expect("heads-cleared")
                assert os.pwrite(wal.fileno(), b"after!", 0) == 6
                assert (mount.wal_dir / WAL_FILE).read_bytes() == b"after!"
            (mnt / WAL_FILE).unlink()
            state = canonical_state(env, db, bucket)
            expected_raw_state(state)
        finally:
            session.close()
            observer.close()
    return {"waited_for_head": True, "pinned_write": errno.EROFS, "retry_bytes": "after!", "committed": state}


def run(env, binaries, manifest, artifact, keep_state):
    import traceback

    scenarios = {
        "write-core": write_core, "duckdb-checkpoint": duckdb_checkpoint, "lost-replies": lost_replies,
        "reservation-reuse": reservation_reuse,
        "mutation-saturation": mutation_saturation, "head-wal-serialization": head_wal_serialization,
    }
    results = {}
    for scenario in manifest["scenarios"]:
        name = scenario["id"]
        try:
            with parity.scenario_guard():
                observed = {}
                participants = binaries if scenario["type"] == "equivalence" else {"blood": binaries["blood"]}
                for impl, binary in participants.items():
                    print(f"parity scenario={name} impl={impl} start", flush=True)
                    with dataset(env, manifest["schema"], keep_state) as (db, bucket):
                        observed[impl] = scenarios[name](env, binary, artifact, f"{name}-{impl}", db, bucket)
                    (artifact / f"{name}-{impl}.json").write_text(json.dumps(observed[impl], indent=2) + "\n")
                    print(f"parity scenario={name} impl={impl} done", flush=True)
                if name == "duckdb-checkpoint":
                    for impl_obs in observed.values():
                        impl_obs["committed"].pop("chunks", None)
                diffs = parity.diff_json(observed["go"], observed["blood"], name) if "go" in observed else []
                if diffs:
                    print(f"parity scenario={name} diffs={json.dumps(diffs[:8])}", flush=True)
                results[name] = {"passed": not diffs, "diffs": diffs}
        except Exception as error:
            results[name] = {"passed": False, "error": str(error), "traceback": traceback.format_exc()}
            print(f"parity scenario={name} error={error}\n{results[name]['traceback']}", flush=True)
    for scenario in manifest["handoff_scenarios"]:
        name = scenario["id"]
        print(f"parity handoff={name} start", flush=True)
        try:
            with parity.scenario_guard():
                with dataset(env, manifest["schema"], keep_state) as (db, bucket):
                    obs = handoff(env, (binaries[scenario["first"]], binaries[scenario["second"]]), artifact, name, db, bucket)
                results[name] = {"passed": True, "observations": obs}
                print(f"parity handoff={name} done", flush=True)
        except Exception as error:
            results[name] = {"passed": False, "error": str(error), "traceback": traceback.format_exc()}
            print(f"parity handoff={name} error={error}\n{results[name]['traceback']}", flush=True)
    summary = {"slice": manifest["id"], "allowlist_entries": len(parity.load_allowlist(manifest)), "scenarios": results,
               "passed": all(result["passed"] for result in results.values())}
    path = artifact / "parity-summary.json"
    path.write_text(json.dumps(summary, indent=2) + "\n")
    print(f"parity slice={manifest['id']} artifacts={artifact}")
    for name, result in results.items():
        print(f"  {name}: {'PASS' if result['passed'] else 'FAIL'} {result.get('error', '')}")
    return summary["passed"]
