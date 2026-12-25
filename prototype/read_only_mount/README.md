# Throwaway prototype: read-only time-travel mount (wayfinder #82)

This directory is a throwaway Blood v0.0.23 prototype under
`prototype/82-read-only-time-travel-mount`. It answers one question: can a Blood
executable mount an existing QuackFS Database File read-only through libfuse3 and
serve real time-travel reads from the Go implementation's PostgreSQL metadata and
S3/LocalStack storage format?

It is deliberately small and unpolished: no writes, no checkpoints, no retries,
no cancellation plumbing, no production architecture, and this branch is never
merged.

## Run it

Inside the Linux Dev Container (or from the host if the `devcontainer` CLI is on
`PATH`; the script delegates into the worktree container):

```bash
bash prototype/run_prototype.sh
```

The script creates isolated PostgreSQL database `quackfs_proto` and LocalStack
bucket `quackfs-proto-bucket` (override with `QFS_PROTO_POSTGRES_DB` /
`QFS_PROTO_S3_BUCKET`), seeds them with the Go `internal/storage.Manager`, builds
the Blood executable, mounts it at a temporary mountpoint, checks the cases
below, and unmounts. It expects PostgreSQL and LocalStack as provided by the Dev
Container; from inside the container LocalStack is usually reached at
`http://host.docker.internal:4566` (the script auto-detects it).

## What the prototype proves

- **Build:** Blood v0.0.23 + Clang 16 builds one executable with a checked-in C
  shim (`shim.c`) compiled through `c_sources`, `c_flags` including
  `-DFUSE_USE_VERSION=31` and `-I/usr/include/fuse3`, and `libs: ["fuse3"]`.
  `blood check` and `blood lint` are clean.
- **libfuse3 low-level binding:** C shim owns `struct fuse_lowlevel_ops`,
  `struct stat`, `struct fuse_file_info`, the inode table, and all
  `fuse_reply_*` calls. Blood passes a flat `@repr(C)` table of `std.ffi.CFn`
  function pointers plus a `userdata` word; every callback receives the
  userdata back and non-capturing `@c_fn` callbacks are invoked from libfuse
  workers under `fuse_session_loop_mt(se, 0)` (observed 18–19 worker threads
  during 16 concurrent readers). `open` sets `direct_io`, file `attr_timeout` is
  0, Database File `entry_timeout` is 60s, root attr timeout is 1s, `poll`
  answers `ENOSYS` (epoll registration completes), mutations answer `EROFS`, and
  both `fusermount3 -u` and SIGINT exit 0.
- **Real Go storage format:** the Go seeder uses the actual
  `internal/storage.Manager` and `objectstore.NewLocalStack` against real
  PostgreSQL schema/queries and LocalStack objects (`snapshot_layers/<uuid>`):
  - `sparse.duckdb` has two Snapshot Commits and committed sparse zero gaps.
    With Head pinned to `v1`, reads through the mount are 20 bytes
    `"V1HD" + 12 zero bytes + "V1TL"`; switching Head to `v2` through
    PostgreSQL makes the same mount serve 26 bytes
    `"V2HD" + 12 zeros + "V2TL" + 2 zeros + "V2EX"`. No remount or restart.
  - `unpinned.duckdb` has no Head and overlapping layers; the latest Snapshot
    assembles to `"AACCCCCCBBBB" + 2 zero bytes + "DD"`, proving ascending
    Snapshot Layer ordering overwrites older chunks and gap chunks are read.
  - `real.duckdb` holds real DuckDB database bytes seeded in v1 (`536576` B)
    and v2 (`798720` B) chunks. At pinned Head `rv1`, DuckDB reads `1,100` and
    `2,200`; switching Head to `rv2` reads `1,100`, `2,200`, `3,300`.
  - 16 concurrent full-file reads match the pinned v1 bytes checksum.
- **PostgreSQL path:** `sql.pg.Pool` / `sql.Db` + `sql.pg.Pg` with hand-ported
  raw-string queries matching `db/queries/*.sql`, run under a `REPEATABLE READ
  READ ONLY` transaction (`Pg.begin_with` + `sql.InTx`) for Head + chunk + size
  + history reads. The prototype parses `INT8RANGE` text locally for chunk
  bounds.
- **S3 path:** pure-Blood `S3Config`, SigV4 signer (path-style, uppercase URI
  encoding, canonical headers including session token), and the pooled
  `http.Client.Reactor` path with endpoint-derived `allow_http` /
  `allow_private_ips`, strict `206`, inclusive `Range`, and explicit
  `max_response_bytes` (expected range + 64 KiB). Real LocalStack GETs return
  the seeded objects. The signer output for a fixed vector matched an
  independent Python calculation (`Signature=2e0e4d7c...8d0bb883`); LocalStack
  does not reject bad signatures, so this independent check matters.
- **Snapshot history visible through the mount:** the root lists each Database
  File plus a prototype-only `<name>.history` read-only file (newest-first
  Version Tags, timestamps, and `HEAD` marker) served from `version_tags` +
  `heads`. This is a prototype diagnostic surface, not a production UI decision.

## What broke or needed workarounds

1. **No persistent Blood services across foreign callbacks.** `@export`/`@c_fn`
   callbacks cannot declare arbitrary Blood service `needs`; only `extern
   service`s. A needs-free `@c_fn` in a package with `ffi` can `provide {
   std.sys.Host }` and layers inside its body (the compiler treats it as a
   cdylib root even in an executable build), but it cannot receive a
   `sql.pg.Pool` or `http.Client.Reactor` created once in `main`. This prototype
   therefore opens/creates a pool and an HTTP reactor **per FUSE callback**;
   chunk GETs within one read reuse that request's reactor, but keep-alive reuse
   **across callbacks** is not proven. A production binding needs a deliberate
   ownership/sharing mechanism (or compiler/service-injection support) — this is
   the main architectural finding for #74/#78.
2. **Executable trap fallback does not work.** In an executable build, a trap
   inside either `@c_fn` or `@export` called from a C worker thread prints the
   Blood trap/backtrace and terminates the process with exit code 101; the
   `blood_last_trap_code` symbol is absent (the shim's weak reference is null).
   The shim's post-callback trap-to-`EIO` check is therefore inert in this
   build. Callbacks in this prototype must avoid traps (fallible paths and
   bounds checks). #74's trap expectation needs revisiting (cdylib/staticlib
   host or compiler support).
3. **S3 Host header:** `http.Client`'s request serializer rejects a caller-set
   `Host` header (it writes `Host` from the URL itself). The signer still signs
   `host`, but the request cannot carry it as a custom header; it must match the
   URL's host/port exactly. Removing the explicit `host` header made the GET
   path work.
4. **Getting callback addresses:** passing an `@c_fn` directly as a `CFn` value
   is rejected as storing a closure/function; the prototype declares an
   `extern service` with `@c_symbol("qfs_cb_*")` returning the typed
   `std.ffi.CFn` and lists every callback symbol in `ffi.symbols`.
5. **Dev Container networking:** LocalStack is on the host, so from inside the
   container the endpoint is `http://host.docker.internal:4566` rather than
   `localhost:4566`. The prototype derives `allow_http` and
   `allow_private_ips` from the configured cleartext endpoint; public HTTPS
   keeps both fail-closed.
6. **Signals:** libfuse preserves inherited `SIG_IGN`. Launching the mount as a
   background job of a non-interactive shell inherits ignored `SIGINT`, so
   `SIGINT` will not stop it; `SIGTERM` does. With default signal disposition
   (foreground / `Popen(restore_signals=True)`), `SIGINT` unmounts cleanly and
   exits 0.
7. **Minor language friction:** `try` wraps exactly one failure type (two-error
   calls need `catch` or a single error); field access in string interpolation
   needs `${row.field}`; `str` slices use `.clone()` not `.to_owned()`; `Vec`
   has no `resize`; `region` is a keyword; `.len` is a method except on struct
   fields; `std.sys.Host` is allowed in a needs-free `ffi` `@c_fn` but not in a
   helper.
8. **Inode table simplification:** the C shim uses monotonic inodes (root 1,
   files from 2) protected by a pthread mutex and updates `nlookup` on
   `forget`/`forget_multi`, but keeps name entries for the session instead of
   reclaiming them at zero lookup count (bounded table of 1024).

## Not covered

Writes, checkpoints, WAL Files, the `op` CLI, cloning/GC, real cancellation /
`FUSE_INTERRUPT`, S3 retries or conditional PUT, cross-callback connection
pooling, trap recovery, performance, and macOS mounting. The Go seeder creates
the database fixtures through the Go storage layer directly (including real
DuckDB file bytes), not through a second Go FUSE mount; the storage metadata
and S3 objects are nevertheless produced by the Go implementation's own code.

## Files

- `prototype/run_prototype.sh` — one-command seed/build/mount/verify script.
- `prototype/read_only_mount/` — Blood package (`bindings.blood`, `snapshot.blood`,
  `s3.blood`, `main.blood`), C shim (`shim.c`), and `package.blood`.
- `prototype/seed_go/main.go` — Go fixture seeder using `internal/storage`.
