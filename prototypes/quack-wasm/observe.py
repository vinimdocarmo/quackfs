"""Scratch observability on a separate port, reached through the gated Worker."""
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import os
from pathlib import Path
import re
import subprocess
from urllib.parse import parse_qs, urlsplit


database = "prototype-wipe-me.duckdb"
mount = Path("/mnt/probe")
wal = Path(os.environ["PROBE_WAL_DIR"]) / (database + ".wal")
history_sql = """
SELECT coalesce(json_agg(e ORDER BY e.layer_id), '[]') FROM (
    SELECT t.tag, l.id AS layer_id, l.object_key, count(c.id) AS chunks
    FROM database_files d
    JOIN layer_references r ON r.database_file_id = d.id
    JOIN snapshot_layers l ON l.id = r.snapshot_layer_id
    JOIN version_tags t ON t.id = l.version_tag_id
    LEFT JOIN chunks c ON c.snapshot_layer_id = l.id
    WHERE d.name = 'prototype-wipe-me.duckdb'
    GROUP BY t.tag, l.id, l.object_key
) e
"""


def command(*args):
    return subprocess.run(args, text=True, capture_output=True, timeout=30)


def require(result):
    result.check_returncode()
    return result.stdout.strip()


class Probe(BaseHTTPRequestHandler):
    def reply(self, body, status=200):
        payload = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def do_GET(self):
        if self.path != "/probe":
            self.reply({"error": "unknown probe action"}, 404)
            return
        history = require(command("psql", "-XAt", "-v", "ON_ERROR_STOP=1", "-c", history_sql))
        self.reply({
            "fuse": command("findmnt", "-n", "-o", "FSTYPE", "--target", str(mount)).stdout.strip(),
            "postgres": require(command("psql", "-XAt", "-c", "SELECT current_database() || '@' || host(inet_server_addr())")),
            "walBytes": wal.stat().st_size if wal.exists() else None,
            "history": json.loads(history),
        })

    def do_POST(self):
        url = urlsplit(self.path)
        tag = parse_qs(url.query).get("tag", [""])[0]
        if not re.fullmatch(r"[a-z0-9-]{1,48}", tag):
            self.reply({"error": "invalid scratch tag"}, 400)
            return
        if url.path == "/probe/named":
            marker = mount / f"publish-probe-{tag}.duckdb"
            with marker.open("ab") as file:
                os.fsync(file.fileno())
            self.reply({"namedCheckpointReturned": True})
            return
        if url.path == "/probe/snapshot":
            target = f"verify-{os.urandom(8).hex()}.duckdb"
            clone = command("op.exe", "clone", "-source", database, "-target", target, "-version-tag", tag)
            if clone.returncode:
                self.reply({"tag": tag, "cloneError": (clone.stderr or clone.stdout).strip()})
                return
            rows = require(command("duckdb", "-readonly", "-batch", "-bail", "-noheader", "-csv",
                                   str(mount / target), "-c", "SELECT id FROM sample ORDER BY id"))
            self.reply({"tag": tag, "rows": rows.splitlines()})
            return
        self.reply({"error": "unknown probe action"}, 404)


HTTPServer(("0.0.0.0", 9495), Probe).serve_forever()
