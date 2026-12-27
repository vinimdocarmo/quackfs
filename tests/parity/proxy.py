"""External-boundary fault proxies for the QuackFS parity/acceptance harness.

Only Python stdlib is used. The S3 proxy serves an in-memory/object-file map and
can ignore Range (HTTP 200), stall headers, or stall the response body. The
PostgreSQL proxy forwards the v3 wire protocol and can withhold the server reply
for the first query containing a chosen marker.
"""
from __future__ import annotations

import socket
import socketserver
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Callable, Dict, Optional
from urllib.parse import unquote


class S3Proxy:
    def __init__(self, objects: Dict[str, bytes], bucket: str, mode: str = "range206",
                 stall_key: Optional[str] = None, stall_seconds: float = 5.0,
                 key_modes: Optional[Dict[str, str]] = None):
        self.objects = objects
        self.bucket = bucket
        self.mode = mode
        self.stall_key = stall_key
        self.stall_seconds = stall_seconds
        self.key_modes = key_modes or {}
        self.requests: list[dict] = []
        self.lock = threading.Lock()
        self.request_seen = threading.Event()
        self.server = None
        self.thread = None

    def start(self) -> int:
        proxy = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"
            def log_message(self, *_a):
                pass

            def _key(self) -> str:
                path = unquote(self.path.split("?", 1)[0])
                prefix = "/" + proxy.bucket + "/"
                if path.startswith(prefix):
                    return path[len(prefix):]
                if path.startswith("/"):
                    return path[1:]
                return path

            def do_GET(self):
                key = self._key()
                rng = self.headers.get("Range")
                with proxy.lock:
                    proxy.requests.append({"method": "GET", "key": key, "range": rng, "t": time.time()})
                proxy.request_seen.set()
                data = proxy.objects.get(key)
                if data is None:
                    body = b"<Error><Code>NoSuchKey</Code><Message>missing</Message></Error>"
                    self.send_response(404)
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                    self.wfile.flush()
                    return
                start, end = 0, len(data) - 1
                if rng and rng.startswith("bytes="):
                    spec = rng[len("bytes="):].split(",", 1)[0]
                    if "-" in spec:
                        a, b = spec.split("-", 1)
                        if a:
                            start = int(a)
                        if b:
                            end = int(b)
                        if not a and b:
                            start = max(0, len(data) - int(b))
                end = min(end, len(data) - 1)
                body = data[start:end + 1] if start <= end else b""
                mode = proxy.key_modes.get(key, proxy.mode)
                if mode == "stall_headers" and (key == proxy.stall_key or key in proxy.key_modes):
                    time.sleep(proxy.stall_seconds)
                status = 200 if mode == "ignore_range_200" else 206
                self.send_response(status)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                try:
                    self.wfile.flush()
                    if mode == "stall_body" and (key == proxy.stall_key or key in proxy.key_modes):
                        time.sleep(proxy.stall_seconds)
                    self.wfile.write(body)
                    self.wfile.flush()
                except (BrokenPipeError, ConnectionResetError, OSError):
                    pass

            def do_HEAD(self):
                key = self._key()
                with proxy.lock:
                    proxy.requests.append({"method": "HEAD", "key": key, "t": time.time()})
                data = proxy.objects.get(key)
                if data is None:
                    self.send_response(404)
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return
                self.send_response(200)
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()

        class Server(ThreadingHTTPServer):
            daemon_threads = True
            allow_reuse_address = True

        self.server = Server(("127.0.0.1", 0), Handler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        return self.server.server_address[1]

    def stop(self):
        if self.server is not None:
            self.server.shutdown()
            self.server.server_close()
            self.server = None

    @property
    def endpoint(self) -> str:
        return f"http://127.0.0.1:{self.server.server_address[1]}"


class PGProxy:
    """Withhold a query reply or drop the COMMIT reply of a matching transaction."""

    def __init__(self, upstream_host: str, upstream_port: int, marker: bytes,
                 mode: str = "pass", hold_seconds: float = 10.0):
        self.upstream_host = upstream_host
        self.upstream_port = upstream_port
        self.marker = marker
        self.mode = mode
        self.hold_seconds = hold_seconds
        self.lock = threading.Lock()
        self.held_once = threading.Event()
        self.client_closed = threading.Event()
        self.held_closed = threading.Event()
        self.commit_reply_dropped = threading.Event()
        self.frontend_bytes = 0
        self.connections = []
        self.server = None
        self.thread = None

    def start(self) -> int:
        proxy = self

        class Handler(socketserver.BaseRequestHandler):
            def handle(self):
                client = self.request
                upstream = socket.create_connection((proxy.upstream_host, proxy.upstream_port), timeout=10)
                upstream.settimeout(None)
                client.settimeout(None)
                with proxy.lock:
                    proxy.connections.append(self.client_address)
                state = {"hold": False, "tail": b"", "closed": False, "matched_tx": False}
                stop = threading.Event()

                def client_to_server():
                    try:
                        while not stop.is_set():
                            data = client.recv(65536)
                            if not data:
                                break
                            with proxy.lock:
                                proxy.frontend_bytes += len(data)
                            if proxy.mode in ("withhold_reply", "drop_commit") and not state["hold"]:
                                scan = state["tail"] + data
                                matched = proxy.marker in scan
                                if proxy.mode == "drop_commit":
                                    state["matched_tx"] |= matched
                                    if b"ROLLBACK\x00" in scan:
                                        state["matched_tx"] = False
                                    matched = state["matched_tx"] and b"Q\x00\x00\x00\x0bCOMMIT\x00" in scan
                                if matched:
                                    with proxy.lock:
                                        if not proxy.held_once.is_set():
                                            proxy.held_once.set()
                                            state["hold"] = True
                                    state["tail"] = b""
                                else:
                                    state["tail"] = scan[-(max(len(proxy.marker), 12) - 1):]
                            try:
                                upstream.sendall(data)
                            except OSError:
                                break
                    except OSError:
                        pass
                    finally:
                        state["closed"] = True
                        proxy.client_closed.set()
                        if state["hold"]:
                            proxy.held_closed.set()
                        stop.set()
                        try:
                            client.shutdown(socket.SHUT_RDWR)
                        except OSError:
                            pass
                        try:
                            client.close()
                        except OSError:
                            pass
                        try:
                            upstream.shutdown(socket.SHUT_RDWR)
                        except OSError:
                            pass
                        try:
                            upstream.close()
                        except OSError:
                            pass

                def server_to_client():
                    tail = b""
                    try:
                        while not stop.is_set():
                            data = upstream.recv(65536)
                            if not data:
                                break
                            if state["hold"]:
                                if proxy.mode == "drop_commit":
                                    scan = tail + data
                                    if b"C\x00\x00\x00\x0bCOMMIT\x00" not in scan:
                                        tail = scan[-11:]
                                        continue
                                    proxy.commit_reply_dropped.set()
                                    client.shutdown(socket.SHUT_RDWR)
                                    break
                                # Server already produced the reply; withhold it from the client.
                                deadline = time.time() + proxy.hold_seconds
                                while not state["closed"] and time.time() < deadline:
                                    time.sleep(0.05)
                                stop.set()
                                break
                            try:
                                client.sendall(data)
                            except OSError:
                                break
                    except OSError:
                        pass
                    finally:
                        stop.set()
                        if state["closed"]:
                            try:
                                client.close()
                            except OSError:
                                pass
                            try:
                                upstream.close()
                            except OSError:
                                pass

                t1 = threading.Thread(target=client_to_server, daemon=True)
                t2 = threading.Thread(target=server_to_client, daemon=True)
                t1.start(); t2.start()
                t1.join(); t2.join()
                if state["hold"]:
                    try:
                        client.close()
                    except OSError:
                        pass
                    try:
                        upstream.close()
                    except OSError:
                        pass

        class Server(socketserver.ThreadingTCPServer):
            daemon_threads = True
            allow_reuse_address = True

        self.server = Server(("127.0.0.1", 0), Handler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        return self.server.server_address[1]

    def stop(self):
        if self.server is not None:
            self.server.shutdown()
            self.server.server_close()
            self.server = None
