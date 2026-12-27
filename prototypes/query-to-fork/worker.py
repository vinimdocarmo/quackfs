import http.client
import json
import socket
import sys
import uuid
from dataclasses import dataclass
from http.server import BaseHTTPRequestHandler, HTTPServer
from itertools import count
from pathlib import Path
from typing import Optional

import duckdb


ROOT = Path(sys.argv[1])
PORT = int(sys.argv[2])
ASSETS = Path(__file__).parent
READ = duckdb.StatementType.SELECT
WRITES = {duckdb.StatementType.CREATE, duckdb.StatementType.INSERT,
          duckdb.StatementType.UPDATE, duckdb.StatementType.DELETE}


class MountConnection(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.settimeout(self.timeout)
        self.sock.connect(str(ROOT / "mount.sock"))


def mount(operation, file, **args):
    conn = MountConnection("localhost", timeout=35)
    try:
        conn.request("POST", "/" + operation, json.dumps(dict(file=file, **args)))
        response = conn.getresponse()
        body = response.read()
        if response.status != 200:
            raise RuntimeError(body.decode().strip())
        return json.loads(body)
    finally:
        conn.close()


@dataclass
class Publication:
    tag: str
    before: set
    had_wal: bool
    phase: str = "duckdb"


@dataclass
class Database:
    name: str
    connection: duckdb.DuckDBPyConnection
    source: Optional[dict] = None
    dirty: bool = False
    pending: Optional[Publication] = None

    def history(self):
        return mount("history", self.name)

    def has_wal(self):
        return (ROOT / "db" / (self.name + ".wal")).exists()

    def view(self):
        return dict(name=self.name, source=self.source, dirty=self.dirty,
                    pending=self.pending is not None, wal=self.has_wal(),
                    history=self.history())

    def query(self, sql):
        if self.pending:
            raise ValueError("Confirm the previous publication before running SQL on this database.")
        statements = self.connection.extract_statements(sql)
        if len(statements) != 1 or statements[0].type not in WRITES | {READ}:
            raise ValueError("Run one SELECT, CREATE TABLE, INSERT, UPDATE, or DELETE at a time.")
        writes = statements[0].type in WRITES
        before = {entry["tag"] for entry in self.history()} if writes else set()
        result = self.connection.execute(sql)
        if writes:
            self.dirty = True
            history = self.history()
            if not self.has_wal() and any(entry["tag"] not in before for entry in history):
                self.dirty = False
            return dict(message="Changes committed to the working database.")

        columns = [column[0] for column in result.description]
        rows = []
        size = len(json.dumps(columns))
        if size > 65536:
            return dict(message="Statement succeeded. Column names exceed the preview limit.")
        batch = result.fetchmany(101)
        for row in batch[:100]:
            cells = [str(value) if value is not None else None for value in row]
            size += len(json.dumps(cells)) + 2
            if size > 65536:
                break
            rows.append(cells)
        return dict(message="Statement succeeded", columns=columns, rows=rows,
                    truncated=len(rows) < len(batch))

    def publish(self, drop_reply=False):
        if not self.dirty:
            return dict(message="No new version")

        if self.pending is None:
            self.pending = Publication("publish-" + str(uuid.uuid4()),
                                       {entry["tag"] for entry in self.history()}, self.has_wal())
        pending = self.pending
        try:
            history = self.history()
            if pending.phase == "duckdb":
                self.connection.execute("CHECKPOINT")
                pending.phase = "wal"
                history = self.history()

            if pending.phase == "wal":
                new_tags = [entry["tag"] for entry in history if entry["tag"] not in pending.before]
                if self.has_wal():
                    pending.phase = "duckdb"
                    return dict(message="Version not confirmed")
                if new_tags and (not pending.had_wal or len(new_tags) != 1
                                 or new_tags[0].startswith("publish-")):
                    return dict(message="Version not confirmed")
                if new_tags:
                    return self.confirm(new_tags[0], "WAL Checkpoint")
                pending.phase = "named"

            if any(entry["tag"] == pending.tag for entry in history):
                return self.confirm(pending.tag, "Named Checkpoint")
            receipt = mount("checkpoint", self.name, tag=pending.tag, dropReply=drop_reply)
            if receipt["tag"] == pending.tag:
                return self.confirm(pending.tag, "Named Checkpoint")
            if not receipt["tag"] and {entry["tag"] for entry in history} == pending.before:
                self.dirty = False
                self.pending = None
                return dict(message="No new version")
        except (RuntimeError, OSError, http.client.HTTPException, duckdb.Error) as err:
            print(f"Publication {pending.tag} for {self.name} not confirmed: {err}", file=sys.stderr)
        return dict(message="Version not confirmed")

    def confirm(self, tag, method):
        self.dirty = False
        self.pending = None
        return dict(message=f"Published {tag}", tag=tag, method=method)


def open_database(name, source=None):
    conn = duckdb.connect(str(ROOT / "db" / name), config={"enable_external_access": "false"})
    conn.execute("PRAGMA disable_checkpoint_on_shutdown")
    return Database(name, conn, source)


databases = {}
publication_receipts = {}
revisions = count()
for name in ("sales.duckdb", "bulk.duckdb"):
    database = open_database(name)
    database.connection.execute("CREATE TABLE orders (id INTEGER, region VARCHAR, amount DECIMAL(12,2))")
    database.connection.execute("INSERT INTO orders VALUES (1, 'West', 240.00), (2, 'East', 125.50)")
    database.dirty = True
    receipt = database.publish()
    if "tag" not in receipt:
        raise RuntimeError(f"Could not publish demo data for {name}: {receipt}")
    if name == "bulk.duckdb":
        database.connection.execute("SET checkpoint_threshold = '1KB'")
    databases[name] = database


def workspace_state(**extra):
    return dict(revision=next(revisions), databases=[db.view() for db in databases.values()], **extra)


class Handler(BaseHTTPRequestHandler):
    def local(self):
        return self.headers.get("Host") in {f"localhost:{PORT}", f"127.0.0.1:{PORT}"}

    def send(self, body, content_type, status=200):
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        try:
            self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def send_json(self, payload, status=200):
        self.send(json.dumps(payload).encode(), "application/json", status)

    def do_GET(self):
        if not self.local():
            return self.send_error(403)
        path = self.path.partition("?")[0]
        if path == "/":
            return self.send((ASSETS / "index.html").read_bytes(), "text/html; charset=utf-8")
        if path == "/app.js":
            return self.send((ASSETS / "app.js").read_bytes(), "text/javascript; charset=utf-8")
        if path == "/state":
            return self.send_json(workspace_state())
        return self.send_error(404)

    def do_POST(self):
        if not self.local() or self.headers.get("Content-Type") != "application/json":
            return self.send_error(403)
        try:
            length = int(self.headers.get("Content-Length", "0"))
            if not 0 < length <= 16384:
                return self.send_error(413)
            request = json.loads(self.rfile.read(length))
            database = databases[request["file"]]
            if self.path == "/query":
                result = database.query(request["sql"])
            elif self.path == "/publish":
                receipt_key = (database.name, uuid.UUID(request["id"]))
                result = publication_receipts.get(receipt_key)
                if result is None:
                    result = database.publish(request.get("dropReply", False))
                    if not database.pending:
                        publication_receipts[receipt_key] = result
            elif self.path == "/fork":
                target = request["target"]
                tag = request["tag"]
                mount("fork", database.name, tag=tag, target=target)
                databases[target] = open_database(target, dict(file=database.name, tag=tag))
                result = dict(target=target)
            else:
                return self.send_error(404)
            return self.send_json(workspace_state(result=result))
        except (duckdb.Error, ValueError, KeyError, RuntimeError, OSError, http.client.HTTPException) as err:
            return self.send_json(dict(error=str(err)), 400)


print(f"Query-to-fork prototype: http://localhost:{PORT}", flush=True)
with HTTPServer(("127.0.0.1", PORT), Handler) as server:
    server.serve_forever()
