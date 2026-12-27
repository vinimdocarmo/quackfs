#!/usr/bin/env python3
"""QuackFS mount parity driver (Python 3 stdlib only)."""
from __future__ import annotations

import argparse
import base64
import errno
import faulthandler
import hashlib
import json
import os
import re
import select
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request
import urllib.parse
import urllib.error
from contextlib import contextmanager
from pathlib import Path

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parent.parent
sys.path.insert(0, str(SCRIPT_DIR))
import proxy  # noqa: E402

FIXTURES = SCRIPT_DIR / "fixtures"
READ_FIXTURES = FIXTURES / "read-mount"


def die(msg: str, code: int = 2):
    print(f"parity: ERROR: {msg}", file=sys.stderr)
    raise SystemExit(code)


def run(cmd, *, env=None, cwd=None, timeout=120, check=False, capture=True):
    merged = os.environ.copy()
    if env:
        merged.update(env)
    proc = subprocess.Popen(
        cmd,
        env=merged,
        cwd=str(cwd) if cwd else None,
        stdout=subprocess.PIPE if capture else None,
        stderr=subprocess.PIPE if capture else None,
        text=True,
        start_new_session=True,
    )
    try:
        stdout, stderr = proc.communicate(timeout=timeout)
        cp = subprocess.CompletedProcess(cmd, proc.returncode, stdout, stderr)
    except subprocess.TimeoutExpired as exc:
        try:
            os.killpg(proc.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        stdout, stderr = proc.communicate()
        cp = subprocess.CompletedProcess(
            cmd, 124, exc.stdout or stdout or "", (exc.stderr or stderr or "") + "\nTIMEOUT"
        )
    if check and cp.returncode != 0:
        die(f"command failed: {' '.join(map(str, cmd))}\n{cp.stderr}")
    return cp


@contextmanager
def scenario_guard(seconds=90):
    faulthandler.dump_traceback_later(seconds, exit=True)
    try:
        yield
    finally:
        faulthandler.cancel_dump_traceback_later()


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def normalize_log(text: str) -> str:
    text = re.sub(r"^\d{2}:\d{2}:\d{2}\s+", "", text, flags=re.M)
    text = re.sub(r"^\d{4}[-/]\d{2}[-/]\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d+)?Z?\s+", "", text, flags=re.M)
    return text.strip()


class Env:
    def __init__(self):
        self.configure_psql_path()
        self.pg_host = os.environ.get("POSTGRES_HOST", "localhost")
        self.pg_port = os.environ.get("POSTGRES_PORT", "5432")
        self.pg_user = os.environ.get("POSTGRES_USER", "postgres")
        self.pg_password = os.environ.get("POSTGRES_PASSWORD") or os.environ.get("PGPASSWORD", "password")
        self.aws_endpoint = self.detect_localstack()
        self.aws_region = os.environ.get("AWS_REGION", "us-east-1")
        self.aws_access_key = os.environ.get("AWS_ACCESS_KEY_ID", "test")
        self.aws_secret_key = os.environ.get("AWS_SECRET_ACCESS_KEY", "test")
        self.aws_session_token = os.environ.get("AWS_SESSION_TOKEN", "test")
        self.duckdb = os.environ.get("DUCKDB", "duckdb")
        self.cc = os.environ.get("CC", "cc")

    @staticmethod
    def configure_psql_path():
        found = shutil.which("psql")
        if not found or not os.path.realpath(found).endswith("pg_wrapper"):
            return
        candidates = sorted(Path("/usr/lib/postgresql").glob("*/bin/psql"))
        if candidates:
            bindir = str(candidates[-1].parent)
            path = os.environ.get("PATH", "")
            if bindir not in path.split(os.pathsep):
                os.environ["PATH"] = bindir + os.pathsep + path

    @staticmethod
    def detect_localstack() -> str:
        candidates = []
        if os.environ.get("AWS_ENDPOINT_URL"):
            candidates.append(os.environ["AWS_ENDPOINT_URL"].rstrip("/"))
        candidates += ["http://localhost:4566", "http://host.docker.internal:4566"]
        for ep in candidates:
            try:
                with urllib.request.urlopen(ep + "/_localstack/health", timeout=1) as resp:
                    if resp.status == 200:
                        return ep
            except Exception:
                continue
        die("LocalStack is not reachable at localhost:4566 or host.docker.internal:4566")

    def pg_env(self, db: str | None = None):
        env = {
            "PGPASSWORD": self.pg_password,
            "POSTGRES_HOST": self.pg_host,
            "POSTGRES_PORT": self.pg_port,
            "POSTGRES_USER": self.pg_user,
            "POSTGRES_PASSWORD": self.pg_password,
        }
        if db:
            env["POSTGRES_DB"] = db
        return env

    def aws_env(self, endpoint: str | None = None):
        return {
            "AWS_ENDPOINT_URL": endpoint or self.aws_endpoint,
            "AWS_REGION": self.aws_region,
            "AWS_DEFAULT_REGION": self.aws_region,
            "AWS_ACCESS_KEY_ID": self.aws_access_key,
            "AWS_SECRET_ACCESS_KEY": self.aws_secret_key,
            "AWS_SESSION_TOKEN": self.aws_session_token,
            "AWS_DEFAULT_OUTPUT": "json",
        }


def psql(env: Env, db: str, sql: str | None = None, file: Path | None = None, check: bool = True, timeout: int = 60):
    cmd = [
        "psql",
        "-h", env.pg_host,
        "-p", str(env.pg_port),
        "-U", env.pg_user,
        "-d", db,
        "-v", "ON_ERROR_STOP=1",
        "-X",
        "-q",
        "-A",
        "-t",
    ]
    if file is not None:
        cmd += ["--single-transaction", "-f", str(file)]
    if sql is not None:
        cmd += ["-c", sql]
    cp = run(cmd, env=env.pg_env(db), timeout=timeout, check=False)
    if check and cp.returncode != 0:
        die(f"psql failed ({db}): {cp.stderr}\nSQL: {sql or file}")
    return cp


def create_db(env: Env, db: str, schema: str = "schema.sql"):
    cp = psql(env, "postgres", sql=f'CREATE DATABASE "{db}";', check=False)
    if cp.returncode != 0:
        die(f"create database {db} failed: {cp.stderr}")
    psql(env, db, file=FIXTURES / schema)


def drop_db(env: Env, db: str):
    psql(
        env,
        "postgres",
        sql=(
            "SELECT pg_terminate_backend(pid) FROM pg_stat_activity "
            f"WHERE datname = '{db}' AND pid <> pg_backend_pid();"
        ),
        check=False,
    )
    psql(env, "postgres", sql=f'DROP DATABASE IF EXISTS "{db}";', check=False)


def s3_http(env: Env, method: str, path: str, endpoint: str | None = None, body: bytes | None = None,
            timeout: int = 60) -> tuple[int, bytes]:
    ep = (endpoint or env.aws_endpoint).rstrip("/")
    url = ep + "/" + path.lstrip("/")
    req = urllib.request.Request(url, data=body, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            return resp.status, resp.read()
    except urllib.error.HTTPError as exc:
        return exc.code, exc.read()
    except Exception as exc:
        die(f"S3 request {method} {url} failed: {exc}")


def create_bucket(env: Env, bucket: str, endpoint: str | None = None):
    status, body = s3_http(env, "PUT", f"/{bucket}", endpoint)
    if status not in (200, 201, 204, 409):
        die(f"create bucket {bucket} failed: status={status} body={body[:300]!r}")


def upload_file(env: Env, bucket: str, key: str, path: Path, endpoint: str | None = None):
    data = path.read_bytes()
    encoded = urllib.parse.quote(key, safe="/")
    status, body = s3_http(env, "PUT", f"/{bucket}/{encoded}", endpoint, body=data)
    if status not in (200, 201, 204):
        die(f"upload {bucket}/{key} failed: status={status} body={body[:300]!r}")


def _list_bucket_objects(env: Env, bucket: str) -> list[dict]:
    status, body = s3_http(env, "GET", f"/{bucket}?list-type=2")
    if status not in (200, 404):
        die(f"list bucket {bucket} failed: status={status} body={body[:300]!r}")
    if status == 404:
        return []
    import xml.etree.ElementTree as ET
    root = ET.fromstring(body)
    out = []
    for elem in root.iter():
        tag = elem.tag.split("}", 1)[-1]
        if tag == "Contents":
            item = {}
            for child in elem:
                ctag = child.tag.split("}", 1)[-1]
                if ctag in ("Key", "Size", "ETag"):
                    item[ctag] = (child.text or "")
            if "Key" in item:
                item["Size"] = int(item.get("Size", "0"))
                out.append(item)
    return sorted(out, key=lambda x: x["Key"])


def delete_bucket(env: Env, bucket: str):
    try:
        for obj in _list_bucket_objects(env, bucket):
            encoded = urllib.parse.quote(obj["Key"], safe="/")
            s3_http(env, "DELETE", f"/{bucket}/{encoded}")
        s3_http(env, "DELETE", f"/{bucket}")
    except Exception:
        pass


def generate_real_duckdb(env: Env, manifest: dict, outdir: Path) -> dict[str, bytes]:
    outdir.mkdir(parents=True, exist_ok=True)
    v1 = outdir / "real_v1.duckdb"
    v2 = outdir / "real_v2.duckdb"
    specs = manifest["generated_duckdb"]
    cp = run([env.duckdb, str(v1), "-c", specs["real_v1.duckdb"]["sql"]], timeout=60)
    if cp.returncode != 0:
        die(f"duckdb v1 generation failed: {cp.stderr}")
    shutil.copyfile(v1, v2)
    cp = run([env.duckdb, str(v2), "-c", specs["real_v2.duckdb"]["sql"]], timeout=60)
    if cp.returncode != 0:
        die(f"duckdb v2 generation failed: {cp.stderr}")
    result = {}
    for name, path in (("real_v1.duckdb", v1), ("real_v2.duckdb", v2)):
        want = specs[name]
        got_sha = sha256_file(path)
        if got_sha != want["sha256"] or path.stat().st_size != want["size"]:
            die(f"generated {name} does not match pinned DuckDB v1.2.1 manifest: {got_sha} size={path.stat().st_size}")
        result[name] = path.read_bytes()
    return result


def verify_fixture_manifest():
    manifest = json.loads((READ_FIXTURES / "manifest.json").read_text())
    for entry in manifest["checked_in_files"]:
        p = FIXTURES / entry["path"]
        if not p.exists():
            die(f"missing fixture {entry['path']}")
        if sha256_file(p) != entry["sha256"] or p.stat().st_size != entry["size"]:
            die(f"fixture hash mismatch: {entry['path']}")
    return manifest


def seed_implementation_fixture(env: Env, db: str, bucket: str, real_bytes: dict[str, bytes], endpoint: str | None = None):
    create_db(env, db)
    create_bucket(env, bucket, endpoint=endpoint)
    psql(env, db, file=READ_FIXTURES / "seed.sql")
    objs_dir = READ_FIXTURES / "objects" / "snapshot_layers"
    for f in sorted(objs_dir.iterdir()):
        upload_file(env, bucket, f"snapshot_layers/{f.name}", f, endpoint=endpoint)
    real_keys = {
        "real_v1.duckdb": "snapshot_layers/88888888-8888-8888-8888-888888888888",
        "real_v2.duckdb": "snapshot_layers/99999999-9999-9999-9999-999999999999",
    }
    with tempfile.TemporaryDirectory(prefix="qfs-parity-obj-") as td:
        for name, key in real_keys.items():
            p = Path(td) / name
            p.write_bytes(real_bytes[name])
            upload_file(env, bucket, key, p, endpoint=endpoint)
    # Insert committed chunk rows for the two real DuckDB Snapshot Layers (split into 3 chunks each).
    chunk_rows = []
    for layer_id, name in ((5, "real_v1.duckdb"), (6, "real_v2.duckdb")):
        data = real_bytes[name]
        n = len(data)
        parts = 3
        step = (n + parts - 1) // parts
        for off in range(0, n, step):
            end = min(off + step, n)
            chunk_rows.append(f"({layer_id}, '[{off},{end})', '[{off},{end})')")
    if chunk_rows:
        psql(
            env,
            db,
            sql="INSERT INTO chunks (snapshot_layer_id, snapshot_layer_range, database_file_range) VALUES "
            + ", ".join(chunk_rows) + ";",
        )


def build_go_oracle(env: Env, artifact_dir: Path, slice_manifest: dict) -> Path:
    lock = json.loads((SCRIPT_DIR / "oracle.lock").read_text())
    key = slice_manifest.get("oracle", "read-mount")
    pin = lock.get(key)
    if not pin or not pin.get("commit"):
        die(f"oracle.lock has no pin for {key}")
    sha = pin["commit"]
    cache_root = REPO_ROOT / ".parity-artifacts" / ".oracle-cache" / sha
    out_bin = cache_root / "quackfs-go"
    if out_bin.exists() and os.access(out_bin, os.X_OK):
        return out_bin
    cache_root.mkdir(parents=True, exist_ok=True)
    srcdir = cache_root / "src"
    if not srcdir.exists():
        cp = run(["git", "cat-file", "-e", f"{sha}^{{commit}}"], cwd=REPO_ROOT)
        if cp.returncode == 0:
            tmpdir = cache_root / "src.tmp"
            if tmpdir.exists():
                shutil.rmtree(tmpdir)
            tmpdir.mkdir(parents=True)
            archive = cache_root / "src.tar"
            with archive.open("wb") as f:
                cp = subprocess.run(["git", "archive", "--format=tar", sha], cwd=str(REPO_ROOT), stdout=f, stderr=subprocess.PIPE)
                if cp.returncode != 0:
                    die(f"git archive {sha} failed: {cp.stderr.decode()}")
            cp = run(["tar", "-xf", str(archive), "-C", str(tmpdir)], timeout=120)
            if cp.returncode != 0:
                die(f"extract oracle failed: {cp.stderr}")
            archive.unlink()
            tmpdir.rename(srcdir)
        else:
            env_src = os.environ.get("PARITY_GO_SOURCE_DIR")
            if env_src and Path(env_src).is_dir():
                shutil.copytree(env_src, srcdir)
            else:
                die(
                    f"pinned Go oracle commit {sha} is not present in git metadata and no cached "
                    f"source exists at {srcdir} (populate .parity-artifacts/.oracle-cache/{sha}/src "
                    "from the host git repository or set PARITY_GO_SOURCE_DIR)"
                )
    go_env = {"GOEXPERIMENT": "synctest"}
    cp = run(["go", "build", "-o", str(out_bin), "./cmd/quackfs"], cwd=srcdir, env=go_env, timeout=300)
    if cp.returncode != 0:
        die(f"go oracle build failed: {cp.stderr}")
    return out_bin


def parse_mount_options(mnt: Path) -> dict:
    try:
        lines = Path("/proc/mounts").read_text().splitlines()
    except OSError:
        return {}
    target = str(mnt)
    for line in lines:
        parts = line.split()
        if len(parts) >= 4 and parts[1] == target:
            opts = parts[3].split(",")
            return {
                "source": parts[0],
                "fstype": parts[2],
                "read_only": "ro" in opts,
            }
    return {}


def wait_mounted(mnt: Path, proc, timeout: float = 15.0):
    deadline = time.time() + timeout
    while time.time() < deadline:
        if proc.poll() is not None:
            return False
        if parse_mount_options(mnt):
            try:
                os.stat(mnt)
                return True
            except OSError:
                pass
        time.sleep(0.05)
    return False


class Mount:
    def __init__(self, env: Env, binary: Path, artifact_dir: Path, label: str, db: str, bucket: str,
                 endpoint: str | None = None, extra_env: dict | None = None, mountpoint: Path | None = None,
                 wal_dir: Path | None = None):
        self.env = env
        self.binary = binary
        self.label = label
        self.db = db
        self.bucket = bucket
        self.endpoint = endpoint or env.aws_endpoint
        self.mountpoint = mountpoint or Path(tempfile.mkdtemp(prefix=f"qfs-parity-{label}-"))
        self.wal_dir = wal_dir or Path(tempfile.mkdtemp(prefix=f"qfs-parity-wal-"))
        self.stdout_path = artifact_dir / "logs" / f"{label}.mount.stdout"
        self.stderr_path = artifact_dir / "logs" / f"{label}.mount.stderr"
        self.stdout_path.parent.mkdir(parents=True, exist_ok=True)
        self.extra_env = extra_env or {}
        self.proc = None
        self._out = None
        self._err = None

    def start(self, timeout: float = 15.0):
        env = os.environ.copy()
        env.update(self.env.pg_env(self.db))
        env.update(self.env.aws_env(self.endpoint))
        env["S3_BUCKET_NAME"] = self.bucket
        env.update({k: str(v) for k, v in self.extra_env.items()})
        cmd = [str(self.binary), "-mount", str(self.mountpoint), "-wal-path", str(self.wal_dir)]
        self._out = self.stdout_path.open("wb")
        self._err = self.stderr_path.open("wb")
        self.proc = subprocess.Popen(cmd, env=env, stdout=self._out, stderr=self._err, start_new_session=False)
        if not wait_mounted(self.mountpoint, self.proc, timeout=timeout):
            self.stop()
            tail = self.stderr_path.read_text(errors="replace")[-2000:]
            die(f"{self.label}: mount did not become ready (rc={self.proc.returncode})\n{tail}")

    def stop(self):
        if self.proc is not None and self.proc.poll() is None:
            try:
                self.proc.terminate()
                self.proc.wait(timeout=2)
            except Exception:
                try:
                    self.proc.kill()
                except Exception:
                    pass
        if self.mountpoint.exists():
            run(["fusermount3", "-uz", str(self.mountpoint)], timeout=10)
        for f in (self._out, self._err):
            try:
                if f:
                    f.close()
            except Exception:
                pass

    def unmount(self, timeout: float = 10.0) -> dict:
        cp = run(["fusermount3", "-u", str(self.mountpoint)], timeout=10)
        try:
            rc = self.proc.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            self.proc.kill()
            rc = self.proc.wait(timeout=5)
            return {"unmount_rc": cp.returncode, "process_rc": rc, "process_exit": "timeout",
                    "still_mounted": bool(parse_mount_options(self.mountpoint))}
        for f in (self._out, self._err):
            try:
                if f:
                    f.close()
            except Exception:
                pass
        return {
            "unmount_rc": cp.returncode,
            "process_rc": rc,
            "still_mounted": bool(parse_mount_options(self.mountpoint)),
        }


def read_window(path: Path, offset: int, length: int) -> dict:
    try:
        fd = os.open(str(path), os.O_RDONLY)
        try:
            data = os.pread(fd, length, offset) if length > 0 else b""
        finally:
            os.close(fd)
        if len(data) <= 64:
            return {"ok": True, "hex": data.hex(), "len": len(data)}
        return {"ok": True, "len": len(data), "sha256": hashlib.sha256(data).hexdigest()}
    except OSError as exc:
        return {"errno": exc.errno, "errno_name": errno.errorcode.get(exc.errno, str(exc.errno))}


def read_fd_window(fd: int, offset: int, length: int) -> dict:
    try:
        data = os.pread(fd, length, offset)
        return {"ok": True, "hex": data.hex(), "len": len(data)}
    except OSError as exc:
        return {"errno": exc.errno, "errno_name": errno.errorcode.get(exc.errno, str(exc.errno))}


def read_full(path: Path) -> dict:
    try:
        with path.open("rb") as f:
            data = f.read()
        return {"ok": True, "len": len(data), "sha256": hashlib.sha256(data).hexdigest()}
    except OSError as exc:
        return {"errno": exc.errno, "errno_name": errno.errorcode.get(exc.errno, str(exc.errno))}


def stat_info(path: Path) -> dict:
    try:
        st = os.stat(str(path))
        return {
            "ok": True,
            "type": __import__("stat").S_IFMT(st.st_mode),
            "mode": st.st_mode & 0o7777,
            "size": st.st_size,
            "nlink": st.st_nlink,
        }
    except OSError as exc:
        return {"errno": exc.errno, "errno_name": errno.errorcode.get(exc.errno, str(exc.errno))}


def duckdb_query(env: Env, path: Path) -> dict:
    cp = run([env.duckdb, "-readonly", "-csv", "-noheader", str(path), "-c", "SELECT id, amount FROM items ORDER BY id;"], timeout=30)
    if cp.returncode != 0:
        return {"returncode": cp.returncode, "stderr_trim": cp.stderr.strip()[-500:]}
    return {"returncode": 0, "lines": cp.stdout.strip().splitlines()}


def cli_observations(env: Env, binary: Path) -> dict:
    out = {}
    for name, args in (("no_args", []), ("help", ["-h"]), ("unknown", ["-bogus"]), ("missing_flag_arg", ["-mount"])):
        cp = run([str(binary), *args], env=env.pg_env("quackfs_test"), timeout=10)
        err = cp.stderr
        out[name] = {
            "returncode": cp.returncode,
            "stdout_empty": cp.stdout == "",
            "usage_present": "Usage: ./quackfs -mount <mountpoint>" in err,
            "help_mount_present": "-mount" in err,
            "help_wal_present": "-wal-path" in err,
            "unknown_flag_present": "flag provided but not defined: -bogus" in err if name == "unknown" else None,
            "missing_arg_present": "flag needs an argument: -mount" in err if name == "missing_flag_arg" else None,
        }
    return out


def canonical_db_state(env: Env, db: str) -> dict:
    queries = {
        "database_files": "SELECT id, name FROM database_files ORDER BY id;",
        "version_tags": "SELECT id, tag FROM version_tags ORDER BY id;",
        "snapshot_layers": "SELECT id, version_tag_id, object_key FROM snapshot_layers ORDER BY id;",
        "layer_references": "SELECT database_file_id, snapshot_layer_id FROM layer_references ORDER BY 1, 2;",
        "chunks": "SELECT snapshot_layer_id, snapshot_layer_range::text, database_file_range::text FROM chunks ORDER BY snapshot_layer_id, snapshot_layer_range;",
        "heads": "SELECT database_file_id, version_tag_id FROM heads ORDER BY database_file_id;",
    }
    out = {}
    for name, sql in queries.items():
        cp = psql(env, db, sql=sql)
        out[name] = [line for line in cp.stdout.strip().splitlines() if line]
    return out


def bucket_state(env: Env, bucket: str) -> dict:
    try:
        objs = _list_bucket_objects(env, bucket)
        return {"objects": [{"Key": o["Key"], "Size": o["Size"], "ETag": o.get("ETag")} for o in objs]}
    except Exception as exc:
        return {"error": str(exc)}


def mount_core_scenario(env: Env, binary: Path, artifact_dir: Path, db: str, bucket: str, label: str) -> dict:
    obs = {"cli": cli_observations(env, binary)}
    mount = Mount(env, binary, artifact_dir, label, db, bucket)
    try:
        mount.start()
        obs["mount_options"] = parse_mount_options(mount.mountpoint)
        # Give the process a moment to flush the banner to stdout.
        time.sleep(0.15)
        banner = mount.stdout_path.read_bytes()
        obs["banner_sha256"] = hashlib.sha256(banner).hexdigest()
        obs["banner_len"] = len(banner)

        mnt = mount.mountpoint
        obs["root"] = {
            "entries": sorted(os.listdir(mnt)),
            "stat": stat_info(mnt),
        }
        files = ["sparse.duckdb", "unpinned.duckdb", "real.duckdb", "onebyte.duckdb", "duckdb", "tmp"]
        obs["stats"] = {name: stat_info(mnt / name) for name in files}
        obs["missing"] = {
            "valid_missing": stat_info(mnt / "missing.duckdb"),
            "bad_extension": stat_info(mnt / "bad.txt"),
            "hidden": stat_info(mnt / ".hidden.duckdb"),
            "wal": stat_info(mnt / "ghost.duckdb.wal"),
        }
        obs["reads"] = {
            "sparse_full": read_window(mnt / "sparse.duckdb", 0, 64),
            "sparse_win0": read_window(mnt / "sparse.duckdb", 0, 1),
            "sparse_win3": read_window(mnt / "sparse.duckdb", 3, 1),
            "sparse_win4": read_window(mnt / "sparse.duckdb", 4, 8),
            "sparse_win15": read_window(mnt / "sparse.duckdb", 15, 2),
            "sparse_win16": read_window(mnt / "sparse.duckdb", 16, 4),
            "sparse_win19": read_window(mnt / "sparse.duckdb", 19, 4),
            "sparse_win20": read_window(mnt / "sparse.duckdb", 20, 4),
            "sparse_zero": read_window(mnt / "sparse.duckdb", 0, 0),
            "unpinned_full": read_window(mnt / "unpinned.duckdb", 0, 64),
            "unpinned_win0": read_window(mnt / "unpinned.duckdb", 0, 4),
            "unpinned_win2": read_window(mnt / "unpinned.duckdb", 2, 6),
            "unpinned_win12": read_window(mnt / "unpinned.duckdb", 12, 4),
            "onebyte_full": read_window(mnt / "onebyte.duckdb", 0, 16),
            "onebyte_1": read_window(mnt / "onebyte.duckdb", 1, 1),
            "onebyte_2": read_window(mnt / "onebyte.duckdb", 2, 1),
            "onebyte_3": read_window(mnt / "onebyte.duckdb", 3, 1),
            "onebyte_4": read_window(mnt / "onebyte.duckdb", 4, 1),
            "legacy_duckdb": read_window(mnt / "duckdb", 0, 32),
            "legacy_tmp": read_window(mnt / "tmp", 0, 32),
            "real_v1_full": read_full(mnt / "real.duckdb"),
        }
        obs["duckdb_v1"] = duckdb_query(env, mnt / "real.duckdb")

        # Direct I/O handle opened before the out-of-band Head switch, plus epoll/POLL check.
        fd_sparse = os.open(str(mnt / "sparse.duckdb"), os.O_RDONLY)
        fd_real = os.open(str(mnt / "real.duckdb"), os.O_RDONLY)
        try:
            ep = select.epoll()
            try:
                ep.register(fd_sparse, select.EPOLLIN)
                obs["epoll"] = {"ok": True}
            except OSError as exc:
                obs["epoll"] = {"errno": exc.errno, "errno_name": errno.errorcode.get(exc.errno, str(exc.errno))}
            finally:
                ep.close()

            # Head-pinned write -> EROFS; open itself succeeds on a rw mount.
            write_obs = {}
            try:
                fdw = os.open(str(mnt / "sparse.duckdb"), os.O_RDWR)
                write_obs["open_ok"] = True
                try:
                    os.write(fdw, b"x")
                    write_obs["write_ok"] = True
                except OSError as exc:
                    write_obs["write_errno"] = exc.errno
                    write_obs["write_errno_name"] = errno.errorcode.get(exc.errno, str(exc.errno))
                finally:
                    os.close(fdw)
            except OSError as exc:
                write_obs["open_ok"] = False
                write_obs["open_errno"] = exc.errno
            obs["write_pinned"] = write_obs

            # Unlink non-WAL valid name -> ENOSYS; invalid -> EINVAL.
            unlink_obs = {}
            for key, name in (("non_wal", "sparse.duckdb"), ("invalid", "bad.txt")):
                try:
                    os.unlink(str(mnt / name))
                    unlink_obs[key] = {"ok": True}
                except OSError as exc:
                    unlink_obs[key] = {"errno": exc.errno, "errno_name": errno.errorcode.get(exc.errno, str(exc.errno))}
            obs["unlink"] = unlink_obs

            # setattr no-op on DB Files: chmod/truncate succeed and leave attrs checked below.
            setattr_obs = {}
            try:
                os.chmod(str(mnt / "sparse.duckdb"), 0o600)
                setattr_obs["chmod_ok"] = True
            except OSError as exc:
                setattr_obs["chmod_ok"] = False
                setattr_obs["chmod_errno"] = exc.errno
            try:
                os.truncate(str(mnt / "sparse.duckdb"), 4)
                setattr_obs["truncate_ok"] = True
            except OSError as exc:
                setattr_obs["truncate_ok"] = False
                setattr_obs["truncate_errno"] = exc.errno
            obs["setattr"] = setattr_obs
            obs["after_setattr_stat"] = stat_info(mnt / "sparse.duckdb")

            # Out-of-band Head switches, without remounting.
            psql(
                env,
                db,
                sql=(
                    "UPDATE heads SET version_tag_id = 2 WHERE database_file_id = 1;"
                    "UPDATE heads SET version_tag_id = 6 WHERE database_file_id = 3;"
                ),
            )
            obs["after_head_switch"] = {
                "stats": {
                    "sparse.duckdb": stat_info(mnt / "sparse.duckdb"),
                    "real.duckdb": stat_info(mnt / "real.duckdb"),
                    "onebyte.duckdb": stat_info(mnt / "onebyte.duckdb"),
                },
                "sparse_existing_fd": read_fd_window(fd_sparse, 0, 64),
                "real_existing_fd_first": read_fd_window(fd_real, 0, 16),
                "sparse_fresh": read_window(mnt / "sparse.duckdb", 0, 64),
                "real_fresh": read_full(mnt / "real.duckdb"),
                "onebyte_fresh": read_window(mnt / "onebyte.duckdb", 0, 16),
                "duckdb_v2": duckdb_query(env, mnt / "real.duckdb"),
            }
        finally:
            os.close(fd_sparse)
            os.close(fd_real)

        obs["unmount"] = mount.unmount()
        obs["db_state"] = canonical_db_state(env, db)
        obs["bucket_state"] = bucket_state(env, bucket)
    finally:
        try:
            mount.stop()
        except Exception:
            pass
    return obs


def strict_range_scenario(env: Env, binary: Path, artifact_dir: Path, db: str, label: str,
                          objects: dict[str, bytes]) -> dict:
    """S3 proxy ignores Range and replies HTTP 200 with the exact requested bytes."""
    bucket = f"fixture-{label}"
    s3p = proxy.S3Proxy(objects, bucket, mode="ignore_range_200")
    port = s3p.start()
    mount = Mount(env, binary, artifact_dir, f"{label}-strict206", db, bucket, endpoint=f"http://127.0.0.1:{port}")
    try:
        mount.start()
        obs = {
            "sparse_read": read_window(mount.mountpoint / "sparse.duckdb", 0, 64),
            "unpinned_read": read_window(mount.mountpoint / "unpinned.duckdb", 0, 64),
            "unmount": mount.unmount(),
        }
    finally:
        s3p.stop()
        try:
            mount.stop()
        except Exception:
            pass
    return obs


def signal_scenario(env: Env, binary: Path, artifact_dir: Path, db: str, bucket: str, label: str) -> dict:
    out = {}
    for sig_name, sig in (("SIGTERM", signal.SIGTERM), ("SIGINT", signal.SIGINT)):
        mount = Mount(env, binary, artifact_dir, f"{label}-sig-{sig_name}", db, bucket)
        try:
            mount.start()
            t0 = time.time()
            mount.proc.send_signal(sig)
            try:
                rc = mount.proc.wait(timeout=5.0)
                timed_out = False
            except subprocess.TimeoutExpired:
                timed_out = True
                mount.proc.kill()
                rc = mount.proc.wait(timeout=5)
            elapsed = round(time.time() - t0, 3)
            still_mounted = bool(parse_mount_options(mount.mountpoint))
            out[sig_name] = {
                "process_rc": rc,
                "timed_out": timed_out,
                "within_deadline": (not timed_out) and elapsed <= 5.0,
                "still_mounted": still_mounted,
            }
            if still_mounted:
                run(["fusermount3", "-uz", str(mount.mountpoint)], timeout=10)
        finally:
            try:
                mount.stop()
            except Exception:
                pass
    return out


def diff_json(a, b, path=""):
    diffs = []
    if type(a) is not type(b):
        return [{"path": path or "$", "go": a, "blood": b}]
    if isinstance(a, dict):
        for k in sorted(set(a) | set(b)):
            p = f"{path}.{k}" if path else k
            if k not in a:
                diffs.append({"path": p, "go": None, "blood": b[k]})
            elif k not in b:
                diffs.append({"path": p, "go": a[k], "blood": None})
            else:
                diffs.extend(diff_json(a[k], b[k], p))
    elif isinstance(a, list):
        if len(a) != len(b):
            diffs.append({"path": path, "go": a, "blood": b})
        else:
            for i, (x, y) in enumerate(zip(a, b)):
                diffs.extend(diff_json(x, y, f"{path}[{i}]"))
    elif a != b:
        diffs.append({"path": path, "go": a, "blood": b})
    return diffs


def load_allowlist(manifest: dict) -> list[dict]:
    entries = []
    allow_dir = SCRIPT_DIR / "allowlist"
    for filename in manifest.get("allowlist", []):
        try:
            data = json.loads((allow_dir / filename).read_text())
        except Exception as exc:
            die(f"invalid allowlist file {filename}: {exc}")
        if isinstance(data, dict):
            data = [data]
        for e in data:
            e["_file"] = filename
            entries.append(e)
    return entries


def apply_allowlist(diffs: list[dict], allowlist: list[dict]):
    """Return (unallowlisted, used_entries). Each allowlist entry must carry a decision link."""
    if not diffs:
        return [], set()
    unallowed = []
    used = set()
    for d in diffs:
        matched = False
        for idx, e in enumerate(allowlist):
            if not e.get("decision"):
                continue
            scenario = e.get("scenario")
            field = e.get("field")
            pattern = e.get("pattern")
            if scenario and d.get("scenario") != scenario and not d.get("path", "").startswith(scenario + "."):
                continue
            if field and not re.search(field, d.get("path", "")):
                continue
            if pattern:
                blob = json.dumps({"go": d.get("go"), "blood": d.get("blood")}, sort_keys=True)
                if not re.search(pattern, blob):
                    continue
            used.add(idx)
            matched = True
            break
        if not matched:
            unallowed.append(d)
    return unallowed, used


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--slice", default=None)
    ap.add_argument("--blood-bin", default=str(REPO_ROOT / "quackfs.blood.exe"))
    ap.add_argument("--keep-state", action="store_true")
    args = ap.parse_args()

    manifests = sorted((SCRIPT_DIR / "slices").glob("*.json"))
    if args.slice:
        manifests = [p for p in manifests if p.stem == args.slice]
        if not manifests:
            die(f"no slice manifest for {args.slice}")
    if not manifests:
        die("no slice manifests found under tests/parity/slices")

    blood_bin = Path(args.blood_bin)
    if not blood_bin.exists():
        die(f"Blood binary not found: {blood_bin} (run make build-blood)")
    passed = True
    for path in manifests:
        manifest = json.loads(path.read_text())
        passed = run_slice(manifest, blood_bin.resolve(), args.keep_state) and passed
    raise SystemExit(0 if passed else 1)


def run_slice(manifest, blood_bin, keep_state):
    slice_id = manifest["id"]
    timestamp = time.strftime("%Y%m%d-%H%M%S", time.gmtime())
    artifact_dir = REPO_ROOT / ".parity-artifacts" / f"{slice_id}-{timestamp}"
    artifact_dir.mkdir(parents=True, exist_ok=True)
    (artifact_dir / "logs").mkdir(exist_ok=True)
    # Keep a copy of the slice manifest used.
    (artifact_dir / "slice-manifest.json").write_text(json.dumps(manifest, indent=2) + "\n")

    env = Env()
    go_bin = build_go_oracle(env, artifact_dir, manifest)
    binaries = {"go": go_bin, "blood": blood_bin}
    if slice_id == "write-and-checkpoint":
        import write_slice
        return write_slice.run(env, binaries, manifest, artifact_dir, keep_state)

    fixture_manifest = verify_fixture_manifest()
    real_bytes = generate_real_duckdb(env, fixture_manifest, artifact_dir / "generated")
    objects = {}
    for f in sorted((READ_FIXTURES / "objects" / "snapshot_layers").iterdir()):
        objects[f"snapshot_layers/{f.name}"] = f.read_bytes()
    objects["snapshot_layers/88888888-8888-8888-8888-888888888888"] = real_bytes["real_v1.duckdb"]
    objects["snapshot_layers/99999999-9999-9999-9999-999999999999"] = real_bytes["real_v2.duckdb"]

    suffix = f"{time.strftime('%Y%m%d%H%M%S', time.gmtime())}-{os.getpid()}"
    state = {}
    observations = {}
    try:
        for impl, binary in binaries.items():
            print(f"parity slice={slice_id} impl={impl} start", flush=True)
            db = f"quackfs_parity_{suffix.replace('-', '_')}_{impl}"
            bucket = f"quackfs-parity-{suffix}-{impl}"
            state[impl] = {"db": db, "bucket": bucket}
            seed_implementation_fixture(env, db, bucket, real_bytes)
            impl_obs = {}
            for scenario in manifest.get("scenarios", []):
                sid = scenario["id"]
                if not scenario.get("enabled", True):
                    continue
                typ = scenario.get("type", "equivalence")
                with scenario_guard():
                    if sid == "mount-core":
                        impl_obs[sid] = mount_core_scenario(env, binary, artifact_dir, db, bucket, impl)
                    elif sid == "strict-range-200":
                        impl_obs[sid] = strict_range_scenario(env, binary, artifact_dir, db, impl, objects)
                    elif sid == "signal-shutdown":
                        impl_obs[sid] = signal_scenario(env, binary, artifact_dir, db, bucket, impl)
                    elif typ == "blood-acceptance":
                        # Executed separately by acceptance.py; parity records the manifest requirement.
                        continue
                    else:
                        die(f"unknown scenario {sid}")
            observations[impl] = impl_obs
            (artifact_dir / f"observations-{impl}.json").write_text(json.dumps(impl_obs, indent=2, sort_keys=True) + "\n")
            print(f"parity slice={slice_id} impl={impl} done", flush=True)
    finally:
        if not keep_state:
            for impl, st in state.items():
                try:
                    drop_db(env, st["db"])
                except Exception:
                    pass
                try:
                    delete_bucket(env, st["bucket"])
                except Exception:
                    pass

    scenarios = [s["id"] for s in manifest.get("scenarios", []) if s.get("enabled", True)
                 and s.get("type", "equivalence") != "blood-acceptance"]
    all_diffs = []
    scenario_results = {}
    for sid in scenarios:
        go_obs = observations.get("go", {}).get(sid)
        blood_obs = observations.get("blood", {}).get(sid)
        ds = diff_json(go_obs, blood_obs, sid)
        scenario_results[sid] = {"diff_count": len(ds), "diffs": ds}
        all_diffs.extend(ds)

    acceptance_result = None
    has_acceptance = any(s.get("type") == "blood-acceptance" and s.get("enabled", True) for s in manifest.get("scenarios", []))
    if has_acceptance:
        import acceptance  # local module
        acceptance_result = acceptance.run_acceptance(env, blood_bin.resolve(), artifact_dir, fixture_manifest, real_bytes)
        print(f"acceptance: {'PASS' if acceptance_result.get('passed') else 'FAIL'} ({len(acceptance_result.get('assertions', []))} assertions)")

    allowlist = load_allowlist(manifest)
    unallowed, used = apply_allowlist(all_diffs, allowlist)
    stale = [allowlist[i].get("_file", str(i)) for i in range(len(allowlist)) if i not in used and allowlist[i].get("scenario") in scenarios]

    summary = {
        "slice": slice_id,
        "artifact_dir": str(artifact_dir),
        "commit": manifest.get("oracle", "read-mount"),
        "scenarios": scenario_results,
        "allowlist_entries": len(allowlist),
        "stale_allowlist": stale,
        "unallowlisted_diffs": unallowed,
        "acceptance_passed": (acceptance_result.get("passed") if acceptance_result is not None else None),
        "acceptance_assertions": (acceptance_result.get("assertions") if acceptance_result is not None else None),
        "passed": len(unallowed) == 0 and len(stale) == 0 and (acceptance_result is None or acceptance_result.get("passed") is True),
    }
    (artifact_dir / "parity-summary.json").write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n")
    print(f"parity slice={slice_id} artifacts={artifact_dir}")
    for sid in scenarios:
        r = scenario_results[sid]
        status = "PASS" if r["diff_count"] == 0 else "DIFFS=" + str(r["diff_count"])
        print(f"  scenario {sid}: {status}")
        for d in r["diffs"][:8]:
            print(f"    diff {d['path']}: go={json.dumps(d['go'])[:160]} blood={json.dumps(d['blood'])[:160]}")
    if stale:
        print(f"  STALE allowlist entries: {stale}")
    if unallowed:
        print(f"  UNALLOWLISTED diffs: {len(unallowed)} (gate fails until explicitly allowed with decision link)")
    print(f"  allowlist entries: {len(allowlist)}; passed={summary['passed']}")
    return summary["passed"]


if __name__ == "__main__":
    main()
