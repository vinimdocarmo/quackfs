# Containerless Personal QuackFS SQL Workspace on Cloudflare

Research note for map [#93](https://github.com/vinimdocarmo/quackfs/issues/93), **Personal QuackFS SQL Workspace on Cloudflare**.

- Baseline: QuackFS `origin/main` at `cbfee03` (`feat(blood): port QuackFS mount and op to Blood, remove Go`).
- Date: 2027-01-01.
- Scope: facts, sources, feasible design alternatives, hard blockers, and unresolved questions. This note does **not** choose an architecture.
- Allowed runtime under investigation: Workers, Durable Objects, SQLite (Durable Object SQLite and/or D1), Durable Workflows, and/or R2. Cloudflare Containers are excluded.
- Domain terms follow [`GLOSSARY.md`](../GLOSSARY.md): Database File, Snapshot Commit, Version Tag, Head, Snapshot Layer, Layer Reference, Active Snapshot Layer, WAL File, Checkpoint, Reservation, Uncertain Commit, Reconciliation, Fork/clone.

The current map destination assumes a browser workspace and control plane on Workers and Durable Objects, R2 for Snapshot Layer objects, and the Blood QuackFS FUSE mount plus DuckDB running natively in a Cloudflare Container. The question is whether that Container can be dropped, even if QuackFS design and software change.

## 1. Why the current design needs a Container

The current Blood mount exists so a native DuckDB process can open a POSIX path. That combination needs a Linux process, a FUSE mount, a local WAL directory, and native DuckDB. None of those exist on Workers or Durable Objects.

### 1.1 FUSE mount and native Blood binary

- The mount executable is Blood `quackfs.main`. Its package requires `.Clock`, `.Env`, `.Fs`, `.Net`, `.Process`, `.Random`, `.Scheduler`, and `.Stdio`, and depends on `bfuser` v0.0.7 with FFI ([`blood/apps/quackfs/package.blood`](../blood/apps/quackfs/package.blood)).
- `bfuser` is the FUSE adapter. The backend implements POSIX-facing operations DuckDB uses: lookup, getattr, open, read, write, create, unlink, and fsync ([`blood/apps/quackfs/backend.blood`](../blood/apps/quackfs/backend.blood), [`blood/apps/quackfs/bfuser_callbacks.blood`](../blood/apps/quackfs/bfuser_callbacks.blood)).
- Unlink is accepted only for WAL File names. A WAL File unlink calls `fsx.WalStore.remove`, which is the current Checkpoint trigger ([`blood/apps/quackfs/backend.blood`](../blood/apps/quackfs/backend.blood)).
- WAL Files live on a local directory (`-wal-path`, default `$HOME`), not in object storage. Create, write, read, fsync, fingerprint, and remove all use `std.sys.Fs` ([`blood/packages/wal/wal.blood`](../blood/packages/wal/wal.blood), [`blood/apps/quackfs/main.blood`](../blood/apps/quackfs/main.blood)).
- The storage Manager already assembles Database File bytes from Snapshot Layers plus the Active Snapshot Layer. FUSE is the presentation layer that lets native DuckDB issue random reads and writes against that assembly ([`blood/packages/storage/storage.blood`](../blood/packages/storage/storage.blood)).
- Prior Container audit: Cloudflare Containers can run `linux/amd64` processes, FUSE is shown in production by Cloudflare's R2 FUSE example, and disk is ephemeral. After sleep or restart the mount, DuckDB process, and local WAL directory must be rebuilt ([issue 95 resolution](https://github.com/vinimdocarmo/quackfs/issues/95#issuecomment-8288732185), [Containers audit](https://github.com/vinimdocarmo/quackfs/blob/research/cloudflare-containers/docs/cloudflare-containers-audit.md)).

### 1.2 Native DuckDB opening a filesystem path

Native DuckDB is an in-process engine that opens a database file through its `FileSystem` API: open, random read/write, seek, truncate, sync, remove, and directory operations ([DuckDB `file_system.hpp` v2.0.1](https://github.com/duckdb/duckdb/blob/v2.0.1/src/include/duckdb/common/file_system.hpp)).

On a local filesystem, DuckDB:

- takes an `fcntl(F_SETLK)` advisory lock at open; a read-write open fails if locks are unsupported (`ENOTSUP`) ([DuckDB `local_file_system.cpp` v2.0.1](https://github.com/duckdb/duckdb/blob/v2.0.1/src/common/local_file_system.cpp), [concurrency](https://duckdb.org/docs/stable/connect/concurrency.html));
- writes a sibling WAL File named by appending `.wal`;
- creates a sibling temporary directory `database_filename.tmp/` for on-disk connections ([files created by DuckDB](https://duckdb.org/docs/stable/operations_manual/footprint_of_duckdb/files_created_by_duckdb.html));
- checkpoints WAL contents into the Database File on `CHECKPOINT`, automatic WAL-size threshold (default 16.0 MiB), or successful shutdown when checkpoint-on-shutdown is enabled ([CHECKPOINT](https://duckdb.org/docs/stable/sql/statements/checkpoint.html), [configuration](https://duckdb.org/docs/stable/configuration/overview.html), [pragmas](https://duckdb.org/docs/stable/configuration/pragmas.html));
- `fsync`s files for durability ([`local_file_system.cpp` `FileSync`](https://github.com/duckdb/duckdb/blob/v2.0.1/src/common/local_file_system.cpp)).

QuackFS currently treats DuckDB WAL File removal as a Checkpoint. A DuckDB `CHECKPOINT` and a QuackFS Snapshot Commit are separate facts: the engine consolidates the WAL; QuackFS records a Version Tag only after its own commit protocol ([`docs/adr/0001-snapshot-commit-module-contract.md`](adr/0001-snapshot-commit-module-contract.md), [issue 88](https://github.com/vinimdocarmo/quackfs/issues/88)).

### 1.3 Workers and Durable Objects cannot host that process

- Workers run JavaScript and WebAssembly in a V8 isolate. Threading is not possible. The Web Worker API is not supported ([Workers WebAssembly](https://developers.cloudflare.com/workers/runtime-apis/webassembly/)).
- Isolate memory is 128 MB, including the JavaScript heap and WebAssembly allocations. Worker size is 64 MiB uncompressed. Startup must finish in 1 second. Paid CPU is 30 s default, configurable to 5 min ([Workers limits](https://developers.cloudflare.com/workers/platform/limits/)).
- Durable Objects are Workers with the same JavaScript/WASM runtime and similar memory and CPU limits ([What are Durable Objects?](https://developers.cloudflare.com/durable-objects/concepts/what-are-durable-objects/), [Durable Object limits](https://developers.cloudflare.com/durable-objects/platform/limits/)).
- Workers `node:fs` is an in-memory virtual filesystem. `/tmp` is writable, unique to each request, and not persistent. Temporary files count toward the 128 MB memory limit. Individual files are capped at 128 MB. File locking, permissions, and `fs.watch` are unsupported or absent ([Workers `node:fs`](https://developers.cloudflare.com/workers/runtime-apis/nodejs/fs/)).
- Bindings for R2, Durable Objects, D1, and Workflows are JavaScript `env` APIs ([Workers bindings](https://developers.cloudflare.com/workers/runtime-apis/bindings/)). WASM sees only JS imports/exports.
- Native Node DuckDB (`@duckdb/node-api` / Neo) ships platform binaries for Linux, macOS, and Windows, not Workers isolates ([Node.js Neo overview](https://duckdb.org/docs/stable/clients/node_neo/overview.html)).
- Cloudflare's documented Worker databases are D1, Durable Object SQLite, Hyperdrive Postgres/MySQL, and similar bindings. DuckDB is documented as an external Iceberg/R2 catalog client, not as a Workers runtime database ([Connect to databases](https://developers.cloudflare.com/workers/databases/connecting-to-databases/), [Basin Catalog DuckDB](https://developers.cloudflare.com/basin-catalog/config-examples/duckdb/)).

A Container is therefore required only for the **current** native FUSE + native DuckDB + local WAL design. Dropping the Container requires a different DuckDB embedding and a different presentation of Database File bytes.

## 2. DuckDB without a Container

### 2.1 DuckDB-Wasm in the browser

Official DuckDB docs currently list the WebAssembly client as a primary client at version 2.0.1 ([clients overview](https://duckdb.org/docs/stable/clients/overview.html), [Wasm overview](https://duckdb.org/docs/stable/clients/wasm/overview.html)). npm and GitHub artifacts observed on 2027-01-01 do **not** use a `2.0.1` package version:

- npm `latest` is `@duckdb/duckdb-wasm@1.33.1-dev57.0`; npm `next` is `1.33.1-dev136.0` ([npm registry](https://registry.npmjs.org/@duckdb/duckdb-wasm)).
- GitHub latest release observed is `v1.33.0` (2025-12-16). The `v1.33.0` README says DuckDB-Wasm is based on DuckDB v1.4.3 ([v1.33.0 README](https://github.com/duckdb/duckdb-wasm/blob/v1.33.0/README.md)). The `main` README says DuckDB-Wasm is based on DuckDB v2.0.1 ([main README](https://github.com/duckdb/duckdb-wasm/blob/main/README.md)).
- This version mismatch is unresolved. Storage-format compatibility depends on which engine actually ships.

Documented browser facts:

- DuckDB-Wasm runs a full DuckDB engine in the browser. Default mode is single-threaded. Multithreading is experimental and needs `SharedArrayBuffer` plus cross-origin isolation ([Wasm overview](https://duckdb.org/docs/stable/clients/wasm/overview.html), [instantiate](https://duckdb.org/docs/stable/clients/wasm/instantiation.html), [deploy](https://duckdb.org/docs/stable/clients/wasm/deploying_duckdb_wasm.html)).
- Instantiation uses a Web Worker. The documented browser API is `AsyncDuckDB` over `new Worker(...)` ([Wasm overview](https://duckdb.org/docs/stable/clients/wasm/overview.html)).
- Virtual filesystem backends include registered buffers, browser files, HTTP(S), and OPFS. `registerFileBuffer`, `registerFileURL`, and `registerFileHandle` put files in that VFS ([import data](https://duckdb.org/docs/stable/clients/wasm/data_ingestion.html)).
- Persistence uses `opfs://` paths. OPFS requires synchronous access handles inside a Web Worker. Docs say to `CHECKPOINT` to flush writes. One handle may hold a file at a time ([instantiate / OPFS](https://duckdb.org/docs/stable/clients/wasm/instantiation.html)).
- Default spill is enabled. Default temporary directory is `js_buffer://tmp`. Spill can be pointed at `opfs://` ([instantiate](https://duckdb.org/docs/stable/clients/wasm/instantiation.html)).
- WebAssembly memory is limited to 4 GB; browsers may impose stricter limits ([Wasm overview](https://duckdb.org/docs/stable/clients/wasm/overview.html)).
- Database files can be attached from HTTPS, including the documented form `ATTACH 'https://blobs.duckdb.org/data/test.db'` ([duckdb-wasm README](https://github.com/duckdb/duckdb-wasm/blob/main/README.md)). Native DuckDB documents the same HTTPS/S3 attach as **read-only**; writing the database over HTTPS or S3 is not possible ([attach over HTTPS or S3](https://duckdb.org/docs/stable/guides/network_cloud_storage/duckdb_over_https_or_s3.html), [HTTP partial reads](https://duckdb.org/docs/stable/extensions/httpfs/https.html)).
- DuckDB-Wasm HTTP writes fail in the browser runtime (`Cannot write to HTTP file`). Registered JS buffers and OPFS handles support random reads and writes. S3 writes of registered files use synchronous XHR PUT in the browser runtime ([`runtime_browser.ts`](https://github.com/duckdb/duckdb-wasm/blob/main/packages/duckdb-wasm/src/bindings/runtime_browser.ts)). Whether that S3 write path can host a writable DuckDB Database File is not documented.
- Native `httpfs` is not compiled into DuckDB-Wasm. `LOAD httpfs` opts into a JavaScript reimplementation. Requests are HTTPS and subject to CORS ([Wasm extensions](https://duckdb.org/docs/stable/clients/wasm/extensions.html)).
- A growing subset of extensions is supported. `INSTALL` in Wasm does not durably install; `LOAD` fetches a signed `.wasm` extension ([Wasm extensions](https://duckdb.org/docs/stable/clients/wasm/extensions.html)).
- Query results are Arrow tables. Results can be materialized or streamed ([run queries](https://duckdb.org/docs/stable/clients/wasm/query.html)).

Measured artifact sizes from jsDelivr on 2027-01-01:

| Package | Artifact | Bytes |
| --- | --- | --- |
| `@duckdb/duckdb-wasm@1.33.1-dev57.0` (`latest`) | `dist/duckdb-eh.wasm` | 35,913,747 |
| `@duckdb/duckdb-wasm@1.33.1-dev57.0` | `dist/duckdb-mvp.wasm` | 41,325,187 |
| `@duckdb/duckdb-wasm@1.33.1-dev57.0` | `dist/duckdb-coi.wasm` | 35,644,774 |
| `@duckdb/duckdb-wasm@1.33.1-dev136.0` (`next`) | `dist/duckdb-base.wasm` | 33,728,679 |
| `@duckdb/duckdb-wasm@1.33.1-dev136.0` | `dist/duckdb-threads.wasm` | 33,742,724 |
| `@duckdb/duckdb-wasm@1.32.0` | `dist/duckdb-eh.wasm` | 34,242,586 |

Workers Static Assets cap an individual file at 25 MiB ([Workers limits](https://developers.cloudflare.com/workers/platform/limits/)). The measured DuckDB-Wasm engine binaries are larger than that cap, so they cannot be served as Workers Static Assets without another host such as R2 or an external CDN.

DuckDB 2.0 creates new Database Files in storage version 69. Versions before 2.0 cannot read that format. Explicit `STORAGE_VERSION` can write older formats ([storage versions](https://duckdb.org/docs/stable/internals/storage.html)). The local MVP pinned DuckDB 1.2.1 ([`docs/research/duckdb-query-interfaces.md` on `research/duckdb-query-interfaces`](https://github.com/vinimdocarmo/quackfs/blob/research/duckdb-query-interfaces/docs/research/duckdb-query-interfaces.md)). A browser engine newer than 1.2.1 can write files the old pin cannot open.

### 2.2 DuckDB-Wasm in a Worker or Durable Object

No Cloudflare or DuckDB primary document states that official DuckDB-Wasm runs inside a Worker isolate.

Constraints that collide with the official DuckDB-Wasm packaging:

- Official browser instantiation requires a Web Worker. Workers do not support the Web Worker API ([Workers WebAssembly](https://developers.cloudflare.com/workers/runtime-apis/webassembly/)).
- Official Node instantiation uses `NODE_RUNTIME` and `fs.openSync` ([`runtime_node.ts`](https://github.com/duckdb/duckdb-wasm/blob/main/packages/duckdb-wasm/src/bindings/runtime_node.ts)). Workers `node:fs` is request-scoped, in-memory, and has no file locks ([Workers `node:fs`](https://developers.cloudflare.com/workers/runtime-apis/nodejs/fs/)).
- Workers forbid `WebAssembly.compile`, `WebAssembly.instantiate` with a buffer, and streaming compile. Wasm must be imported as a precompiled module ([Workers web standards](https://developers.cloudflare.com/workers/runtime-apis/web-standards/), [Wasm in JavaScript](https://developers.cloudflare.com/workers/runtime-apis/webassembly/javascript/)).
- A 32–36 MiB engine binary can fit under the 64 MiB Worker size limit, but isolate memory is 128 MB including JS heap and Wasm allocations ([Workers limits](https://developers.cloudflare.com/workers/platform/limits/)). DuckDB's default `memory_limit` is 80% of RAM ([configuration](https://duckdb.org/docs/stable/configuration/overview.html)). A Worker-hosted engine would have to run with a much smaller working set, and spill buffers would still count toward isolate memory.
- OPFS is a browser origin filesystem. Workers do not provide browser OPFS. The Workers File System Access API, behind `enable_web_file_system`, uses the same in-memory VFS as `node:fs` ([Workers web standards](https://developers.cloudflare.com/workers/runtime-apis/web-standards/)).
- Durable Object in-memory state is reset on hibernation ([What are Durable Objects?](https://developers.cloudflare.com/durable-objects/concepts/what-are-durable-objects/)). A live DuckDB session in a Durable Object would have to be rebuilt from durable storage after idle eviction.

A custom DuckDB-Wasm runtime for Workers is not documented by DuckDB or Cloudflare. Whether a blocking, non-Worker instantiation of the engine binary can run inside an isolate is unresolved, and even a successful instantiate would still face the 128 MB isolate cap.

### 2.3 Python Workers and Pyodide DuckDB

- Python Workers execute Pyodide inside a V8 isolate ([How Python Workers work](https://developers.cloudflare.com/workers/languages/python/how-python-workers-work/)).
- Python Workers support pure packages, PyEmscripten wheels, and packages included in Pyodide ([Python packages](https://developers.cloudflare.com/workers/languages/python/packages/)).
- Current Pyodide lists `duckdb` 1.5.1 ([Pyodide packages](https://pyodide.org/en/stable/usage/packages-in-pyodide.html)).
- Python Workers inherit Workers isolate limits. They do not add FUSE, native processes, or a durable POSIX filesystem.
- Whether a deployed Python Worker can actually import and run Pyodide `duckdb` 1.5.1, and with what memory cost on top of Pyodide itself, is unresolved.

### 2.4 Querying assembled bytes without FUSE

Native DuckDB and DuckDB-Wasm can query Parquet and other files over HTTP range requests, and can attach a remote `.duckdb` file read-only ([HTTP(S) support](https://duckdb.org/docs/stable/extensions/httpfs/https.html), [S3 API](https://duckdb.org/docs/stable/extensions/httpfs/s3api.html)). DuckDB documents R2 as an S3-compatible service that should work, with the caveat that not all features may be supported ([S3 API](https://duckdb.org/docs/stable/extensions/httpfs/s3api.html)). DuckDB also has an `R2` secret type for `r2://` URLs.

Those remote paths do not replace a writable Database File:

- HTTPS/S3 attach is read-only.
- QuackFS Snapshot Layers are not Parquet tables. They are byte-range layers of a DuckDB Database File. A query engine still needs either a materialized `.duckdb` image or a VFS that serves assembled ranges.
- Current storage already implements that assembly as `Manager.read_file` / `Manager.write_file` over Snapshot Layers and the Active Snapshot Layer ([`storage.blood`](../blood/packages/storage/storage.blood)). FUSE is not required to assemble bytes. FUSE is required only to present those bytes as a POSIX file to native DuckDB.

Materializing a temp `.duckdb` in Worker memory collides with the 128 MB isolate limit and the request-scoped `/tmp` VFS. Materializing into R2 produces an object DuckDB can attach read-only, not a writable live Database File.

## 3. QuackFS storage without FUSE

### 3.1 What storage already does without POSIX presentation

The storage Manager is a byte-range store:

- Reads overlay the Active Snapshot Layer on the latest Snapshot, or serve the Head Snapshot when a Head is set.
- Writes append to the in-memory Active Snapshot Layer.
- Checkpoint captures a Candidate and runs the Snapshot Commit protocol.

That logic does not itself require FUSE. The FUSE backend translates POSIX operations into those Manager calls and into WAL File operations ([`backend.blood`](../blood/apps/quackfs/backend.blood), [`fsx.blood`](../blood/packages/fsx/fsx.blood)).

R2 can store Snapshot Layer objects. Workers R2 bindings support ranged `get`, conditional `put` via `onlyIf`, and strong read-after-write consistency on the binding and S3 API ([R2 Workers API](https://developers.cloudflare.com/r2/api/workers/workers-api-reference/), [R2 consistency](https://developers.cloudflare.com/r2/reference/consistency/), [R2 limits](https://developers.cloudflare.com/r2/platform/limits/)). Prior R2 audit: R2 matches Blood's PUT/GET/HEAD contract after TLS and credential fixes ([issue 97](https://github.com/vinimdocarmo/quackfs/issues/97#issuecomment-8288762557)).

Durable Object SQLite can store Snapshot Commit metadata, Version Tags, Heads, Layer References, Reservations, and WAL generations. It cannot store Snapshot Layer payloads as single rows: maximum string/`BLOB`/row size is 8 MB, and each object is capped at 10 GB on Workers Paid ([Durable Object limits](https://developers.cloudflare.com/durable-objects/platform/limits/)). D1 has a 2 MB row/BLOB cap and a 10 GB database cap ([D1 limits](https://developers.cloudflare.com/d1/platform/limits/)).

### 3.2 What DuckDB requires from a filesystem

For a writable Database File, DuckDB needs:

- random reads and writes at byte offsets;
- create/open of the Database File;
- create, append/write, read, and unlink of the WAL File;
- a temporary directory for spill;
- durability via sync/checkpoint;
- exclusive write locking on native local files.

Current QuackFS adds:

- WAL File create/write intercepted so Head can make the file read-only;
- WAL File unlink as the Checkpoint trigger;
- local WAL fsync;
- rejection of non-WAL unlinks.

A userspace VFS can replace FUSE only if the chosen DuckDB embedding can open that VFS. DuckDB-Wasm already has such a VFS in the browser. Native DuckDB's local filesystem expects POSIX files and `fcntl` locks. Workers have neither a durable POSIX filesystem nor `fcntl`.

### 3.3 WAL File semantics without FUSE

Current WAL Files are local POSIX files. `wal.Manager` uses `stat`, `open`, `read_at`, `write_at`, `sync`, list, and fingerprint ([`wal.blood`](../blood/packages/wal/wal.blood)). ADR 0001 requires WAL Head locking around local WAL mutation ([ADR 0001](adr/0001-snapshot-commit-module-contract.md)).

Without FUSE, possible WAL-equivalent stores, none of which preserve the current POSIX WAL File unchanged:

- Browser OPFS WAL File beside an `opfs://` Database File. DuckDB-Wasm documents OPFS persistence and `CHECKPOINT`. Observing OPFS unlink from workspace JS, and mapping that unlink onto a Snapshot Commit, is not documented as a QuackFS Checkpoint hook.
- Explicit Publish that runs DuckDB `CHECKPOINT`, then uploads a Candidate. Current workspace stories already separate SQL commit from Publish ([issue 88](https://github.com/vinimdocarmo/quackfs/issues/88)). Automatic DuckDB checkpoints would still need a detection path if history must list them as Version Tags.
- WAL-equivalent bytes in Durable Object SQLite or R2. DO SQLite rows are capped at 8 MB, so a WAL image larger than 8 MB must be chunked or stored in R2. R2 is strongly consistent but is not a POSIX append/fsync filesystem.

Unpublished working state today lives in DuckDB memory, the local WAL File, and the in-process Active Snapshot Layer. After Container sleep those local pieces disappear and must be rebuilt ([issue 95](https://github.com/vinimdocarmo/quackfs/issues/95#issuecomment-8288732185)). A containerless design has the same durability problem unless unpublished bytes are written to browser OPFS, Durable Object SQLite, or R2.

### 3.4 Snapshot Commit, Head, clone, honest publication

These domain operations are metadata plus object bytes. They do not require FUSE if:

- Candidate bytes can be captured from the writable DuckDB store;
- Snapshot Layer objects can be uploaded to R2 with no-clobber semantics;
- metadata transactions can record Reservation, Snapshot Commit, Head, and Layer References;
- Uncertain Commit can be reconciled from persisted rows and R2 HEAD/GET.

Prior metadata audit: Durable Object SQLite `transactionSync` cannot span an async R2 upload. D1 `batch()` cannot branch on a read inside the batch. Neither primitive provides PostgreSQL advisory locks across an upload ([issue 96](https://github.com/vinimdocarmo/quackfs/issues/96#issuecomment-8288753815), [metadata primitives](https://github.com/vinimdocarmo/quackfs/blob/research/cloudflare-metadata/docs/cloudflare-metadata-primitives.md), [DO SQLite API](https://developers.cloudflare.com/durable-objects/api/sqlite-storage-api/)). ADR 0001 currently requires the upload to run inside the Snapshot Commit transaction and lock; moving it out needs a separate correctness proof.

Clone copies Layer References. That is metadata. The clone becomes independently writable only after a writable DuckDB store is opened on the cloned Snapshot.

Honest publication still requires distinguishing SQL commit, DuckDB checkpoint, and confirmed Snapshot Commit. Dropping FUSE does not remove Uncertain Commit or lost-reply recovery.

## 4. Blood without a Container

### 4.1 Current mount and `op` still fail wasm linking

Local recheck on 2027-01-01, Blood 0.0.30, throwaway copy of `blood/`, `wasm32-unknown-unknown`:

- `blood build quackfs.main --target wasm32-unknown-unknown` failed: undefined `__wasi_clock_time_get`, `close`, `waitpid`, and further POSIX/WASI symbols.
- `blood build op.main --target wasm32-unknown-unknown` failed on the same class of symbols, including `isatty`.
- `blood build quackfs.main --target wasm32-wasip1` failed the same way in this environment; no external WASI libc was supplied.

These results match the prior Blood Cloudflare audit ([issue 94](https://github.com/vinimdocarmo/quackfs/issues/94#issuecomment-8288792214), [blood-cloudflare-fit.md](https://github.com/vinimdocarmo/quackfs/blob/research/blood-cloudflare-fit/docs/research/blood-cloudflare-fit.md)).

### 4.2 Pure and digest pieces can compile

Local wasm32-unknown-unknown `cdylib` probes in the same throwaway copy:

| Probe | Result |
| --- | --- |
| `model.is_wal_file` / `model.is_valid_database_filename` | built, 7,190 bytes, `WebAssembly.Module.imports === []` |
| `fsx.ROOT_MODE` / `fsx.FILE_MODE` | built, 1,751 bytes, zero imports |
| `snapshotcommit.candidate_digest([], [])` | built, 16,248 bytes, zero imports |

These probes show that filename rules, FUSE-neutral constants, and the Candidate digest can compile to freestanding Workers-style WASM. They do not show that the current storage Manager can.

### 4.3 Current WAL, Snapshot Commit UUID, and Postgres path cannot

- A binary that calls `wal.Manager.list` failed wasm link on POSIX symbols `lstat`, `mkdir`, `fstatat`, `open`, and `close`. The `wal` package requires `.Fs` and uses `std.sys.Fs` throughout ([`wal/package.blood`](../blood/packages/wal/package.blood)).
- A binary that calls `snapshotcommit.uuid()` failed wasm link on `getentropy`. UUID generation needs `std.sys.Random` ([`snapshotcommit.blood`](../blood/packages/snapshotcommit/snapshotcommit.blood)).
- `storage.Manager` is constructed from `qpg.Pool` and every read/write/checkpoint path talks to PostgreSQL through `qpg` ([`storage.blood`](../blood/packages/storage/storage.blood), [`storage/package.blood`](../blood/packages/storage/package.blood)). `qpg` depends on Blood `pg` / `sql.pg` and needs `.Clock`, `.Fs`, `.Net`, `.Random` ([`pg/package.blood`](../blood/packages/pg/package.blood)). Prior audit: `pkg/http` and `pkg/pg` need sockets, DNS, poll, clock, random, and TLS roots that freestanding Workers WASM does not provide ([issue 94](https://github.com/vinimdocarmo/quackfs/issues/94#issuecomment-8288792214)).
- Blood cannot open Durable Object or D1 SQL directly. Bindings are JS APIs. A Blood WASM module would need JS glue and an async step/resume bridge ([issue 94](https://github.com/vinimdocarmo/quackfs/issues/94#issuecomment-8288792214), [issue 96](https://github.com/vinimdocarmo/quackfs/issues/96#issuecomment-8288753815)).

### 4.4 Redesign versus rewrite

A redesigned Blood storage/metadata library, without FUSE, POSIX WAL files, or PostgreSQL sockets, could compile pure protocol pieces to Workers WASM. That library does not exist today. It would still need JS glue for R2, Durable Objects, clock, and random, because Workers WASM cannot call bindings directly.

The alternative is to rewrite the Cloudflare workspace storage and control path in TypeScript/JavaScript on Workers and Durable Objects, and keep Blood only for a local/native track if one remains. Map #93 currently places the local Dev Container MVP out of scope ([issue 93](https://github.com/vinimdocarmo/quackfs/issues/93)).

Blood WASM cannot replace native DuckDB. There is no first-party Blood DuckDB package. Native libduckdb FFI and process spawn are Container/Linux options, not Workers options ([issue 94](https://github.com/vinimdocarmo/quackfs/issues/94#issuecomment-8288792214)).

## 5. Durable Objects, Workflows, and R2 as compute and durability plane

### 5.1 Durable Object SQLite versus DuckDB Database Files

Durable Object SQLite is a metadata and coordination store, not a DuckDB engine:

- 10 GB per object on Workers Paid; 8 MB maximum row/BLOB; 100 KB SQL statement; 100 bound parameters ([Durable Object limits](https://developers.cloudflare.com/durable-objects/platform/limits/)).
- Single-threaded object, 30 s default CPU configurable to 5 min, 128 MB isolate memory inherited from Workers.
- `sql.exec` rejects `BEGIN`/`SAVEPOINT`; transactions use `transactionSync`, whose callback must complete synchronously ([SQLite storage API](https://developers.cloudflare.com/durable-objects/api/sqlite-storage-api/)).
- D1: 10 GB database, 2 MB row/BLOB, 30 s max query, 50 MB result, single-threaded per database ([D1 limits](https://developers.cloudflare.com/d1/platform/limits/)).

A personal DuckDB Database File can exceed 8 MB and can exceed a 128 MB working set. Snapshot Layer payloads therefore belong in R2, not in DO SQLite rows. Query execution against DuckDB tables cannot be moved onto DO SQLite without abandoning DuckDB Database Files as the workspace engine.

One Durable Object per Database File matches the current per-file coordinator. One workspace Durable Object keeps clone and registry operations in one SQLite database, at the cost of one 10 GB metadata cap and serialized access. Cross-object clone is not one SQLite transaction ([issue 96](https://github.com/vinimdocarmo/quackfs/issues/96#issuecomment-8288753815)).

### 5.2 Unpublished working state and WAL-equivalent data

Durable places available without a Container:

- R2 objects, unlimited bucket storage, 5 TiB object max, ~5 GiB single-part upload max ([R2 limits](https://developers.cloudflare.com/r2/platform/limits/)).
- Durable Object SQLite, 10 GB per object, 8 MB row.
- Browser OPFS, if SQL runs in the browser. OPFS is per browser origin, not a Cloudflare durable store.

Worker `/tmp` and Durable Object memory are not durable. After isolate eviction or Durable Object hibernation, unpublished bytes that lived only in memory are gone.

If SQL runs in the browser, unpublished work can survive a page reload in OPFS, but Cloudflare cannot see that work until the browser uploads it. Honest publication then depends on the browser producing Candidate bytes and the control plane confirming a Snapshot Commit.

If SQL must run on Cloudflare without a Container, unpublished DuckDB state has no documented durable POSIX home. It would have to be checkpointed into R2 or chunked into SQLite, and the DuckDB engine would have to run inside isolate limits.

### 5.3 Workflows for Checkpoint / Publish orchestration

Workflows provide durable multi-step execution, retries, and persisted state ([Workflows overview](https://developers.cloudflare.com/workflows/)). Limits relevant here ([Workflows limits](https://developers.cloudflare.com/workflows/reference/limits/)):

- Paid CPU per step: 30 s default, configurable to 5 min.
- Non-stream step result: 1 MiB. Large Candidate bytes must go to R2; the step should return a reference.
- Event payload: 1 MiB.
- Instance state: 1 GB Paid.
- Steps: 10,000 default, configurable to 25,000.
- Step wall time unlimited; CPU still limited.

Workflows can orchestrate Reservation, R2 upload, Snapshot Commit, and Reconciliation retries. They are not a query engine and not a metadata database. Prior metadata audit recorded the same role ([issue 96](https://github.com/vinimdocarmo/quackfs/issues/96#issuecomment-8288753815)).

A Workflow step still cannot hold a Durable Object SQLite transaction across an R2 upload. Publish orchestration would still need an explicit Reservation / upload / commit / reconcile protocol.

### 5.4 Session model

Current workspace stories require one persistent SQL session per Database File, transaction state across Run SQL requests, and one writer tab ([issue 88](https://github.com/vinimdocarmo/quackfs/issues/88)). Native DuckDB provides that by keeping one process and one open file.

Containerless options:

- **SQL in the browser.** DuckDB-Wasm can keep a connection, OPFS database, and CHECKPOINT in the page. Session ownership and single-writer exclusion can live in a Durable Object. The Cloudflare side never opens the Database File. Browser memory and OPFS quotas become the working-set limits. Two tabs need the same "Database in use" rule.
- **SQL on the server.** Workers/DO would have to host DuckDB-Wasm or Pyodide DuckDB. Isolate memory, no Web Workers, and hibernation make a long-lived native-like session undocumented and likely infeasible for non-trivial files.
- **SQL as request/response with no retained session.** This would drop temporary tables, settings, and explicit transactions across Run SQL requests, which the current workspace stories require.

One writer remains a metadata/session rule. Native DuckDB file locks are not available on R2 or Workers VFS.

## 6. Candidate shapes

These are feasible-looking shapes or blocked shapes. None is chosen here.

### Shape A — Browser DuckDB-Wasm, Cloudflare control and storage plane

- Browser runs DuckDB-Wasm and SQL.
- Workers serve the UI and API. Durable Objects own session lock, Head, Snapshot Commit metadata, clone, and publication outcomes.
- R2 stores Snapshot Layer objects and/or assembled Database File images.
- FUSE is dropped. Native Blood mount is dropped from the Cloudflare path.
- Publish captures Candidate bytes in the browser or by assembling uploaded working state, then runs Snapshot Commit on the Durable Object.
- Looks feasible for a personal workspace **if** browser memory/OPFS can hold the Database File, the ~32–36 MiB Wasm engine can be served from a host that allows files larger than 25 MiB, and WAL/Checkpoint detection is redesigned.
- Blood is optional on this path. Storage/control can be TypeScript. A redesigned Blood WASM library is possible for pure protocol pieces, with JS glue.

### Shape B — DuckDB-Wasm inside a Worker or Durable Object

- Would keep SQL on Cloudflare without a Container.
- Collides with official DuckDB-Wasm's Web Worker / Node `fs` packaging, Workers' ban on runtime Wasm compile, 64 MiB Worker size, 128 MB isolate memory, request-scoped `/tmp`, and Durable Object hibernation.
- No primary source shows this working. Treat as blocked for a general personal SQL workspace unless a prototype proves otherwise.

### Shape C — Python Worker with Pyodide DuckDB

- Pyodide includes DuckDB 1.5.1, and Python Workers run Pyodide.
- Same isolate memory and lack of durable POSIX FS as Shape B.
- Load and memory cost inside Cloudflare Python Workers is unresolved.

### Shape D — Materialize or attach assembled Database File bytes

- Workers/DO assemble Snapshot Layers into a `.duckdb` object in R2 or a response body.
- Browser DuckDB-Wasm or a remote client attaches it read-only over HTTPS.
- Useful for Head/Snapshot reads. Not sufficient for a writable live Database File, because HTTPS/S3 attach cannot write.

### Shape E — Replace DuckDB with Durable Object SQLite or D1

- SQL would run on Cloudflare SQLite.
- This drops DuckDB Database Files as the workspace engine and changes the glossary definition of Database File. It is a different product, not a containerless QuackFS workspace.

### Shape F — Keep current native FUSE + DuckDB design and only drop the Container

- Hard-blocked. Workers/DO cannot run the native Blood mount, FUSE, native DuckDB, or a durable local WAL directory.

## 7. Hard blockers

1. **Current native design cannot run on the allowed runtime.** Workers and Durable Objects cannot execute the Blood FUSE mount, native DuckDB, POSIX WAL files, `fcntl` locks, or a durable local filesystem ([Workers limits](https://developers.cloudflare.com/workers/platform/limits/), [Workers `node:fs`](https://developers.cloudflare.com/workers/runtime-apis/nodejs/fs/), [DuckDB local file locks](https://github.com/duckdb/duckdb/blob/v2.0.1/src/common/local_file_system.cpp)).
2. **Current Blood mount and `op` cannot compile to Workers WASM.** Rechecked on 2027-01-01: `quackfs.main` and `op.main` fail `wasm32-unknown-unknown` linking on WASI/POSIX symbols.
3. **Current Blood WAL, UUID, and PostgreSQL adapters cannot compile or run as-is on Workers WASM.** WAL needs POSIX `std.sys.Fs`. UUID needs `getentropy`. Storage needs `qpg` sockets.
4. **R2 and HTTP cannot host a writable DuckDB Database File.** Official DuckDB attach over HTTPS/S3 is read-only ([attach over HTTPS or S3](https://duckdb.org/docs/stable/guides/network_cloud_storage/duckdb_over_https_or_s3.html)).
5. **Durable Object SQLite and D1 cannot store Snapshot Layer payloads or replace DuckDB.** 8 MB / 2 MB row caps, 10 GB database caps, and a different SQL engine ([Durable Object limits](https://developers.cloudflare.com/durable-objects/platform/limits/), [D1 limits](https://developers.cloudflare.com/d1/platform/limits/)).
6. **Server-side DuckDB in a Worker/DO isolate is blocked for a general workspace unless a prototype disproves the isolate constraints.** 128 MB memory, no Web Workers, no durable POSIX FS, official DuckDB-Wasm packaging mismatch.
7. **A containerless design that keeps native DuckDB on Cloudflare is blocked.** Native DuckDB needs a local filesystem. The allowed runtime has none.

These blockers do **not** by themselves prove that every containerless personal workspace is impossible. They prove that the Container can be dropped only by changing DuckDB embedding, FUSE presentation, WAL File semantics, and likely Blood's Cloudflare role.

## 8. Design changes required if containerless is pursued

If a later decision drops the Container, the following changes are required by the facts above. This list is not a recommendation to make that decision.

- Drop FUSE from the Cloudflare path. Present Database File bytes through DuckDB-Wasm's VFS, a materialized image, or another non-POSIX interface.
- Change DuckDB embedding away from a native process opening a mount path. The documented non-Container DuckDB engine that can open writable files is DuckDB-Wasm in the browser, with OPFS or registered buffers.
- Change WAL File semantics. POSIX WAL create/append/unlink/fsync and unlink-triggered Checkpoint cannot stay as they are. Publish, OPFS checkpoint observation, or an uploaded WAL-equivalent would have to become the Checkpoint input.
- Change Blood's Cloudflare role. The current mount cannot run on Workers. Either redesign a FUSE-free Blood library with JS glue, or rewrite the Cloudflare storage/control path in TypeScript and keep Blood off that path.
- Change metadata off PostgreSQL. Durable Object SQLite or D1 would hold Snapshot Commit metadata, with a new protocol because `transactionSync` cannot span R2 upload ([issue 96](https://github.com/vinimdocarmo/quackfs/issues/96#issuecomment-8288753815), [ADR 0001](adr/0001-snapshot-commit-module-contract.md)).
- Change durability of unpublished work. Container-local WAL and mount state would be replaced by browser OPFS, R2 working-state objects, or chunked SQLite, with explicit restart recovery.
- Change the MVP destination in map #93, which currently assumes the Blood FUSE mount plus DuckDB in a Cloudflare Container ([issue 93](https://github.com/vinimdocarmo/quackfs/issues/93)).
- Change serving of the DuckDB-Wasm engine if SQL runs in the browser. Workers Static Assets cannot host the measured 32–36 MiB Wasm files.
- Revisit DuckDB version and storage format. Browser Wasm artifacts observed here are not versioned `2.0.1` on npm, while DuckDB docs claim Wasm client 2.0.1. New 2.0 files are unreadable by pre-2.0 engines.

Domain operations that can survive those changes, if Candidate capture and Snapshot Commit remain honest: Snapshot Commit, Version Tag, Head, clone via Layer References, single writer, and Uncertain Commit / Reconciliation.

## 9. Unresolved questions

1. Which DuckDB-Wasm artifact is actually current: docs/client table 2.0.1, npm `latest` 1.33.1-dev57.0, npm `next` 1.33.1-dev136.0, or GitHub `v1.33.0` based on DuckDB 1.4.3?
2. Can official DuckDB-Wasm instantiate inside a Worker or Durable Object without a Web Worker, and what isolate memory remains after the 32–36 MiB engine loads?
3. Can a Cloudflare Python Worker import Pyodide `duckdb` 1.5.1, and what memory does that consume?
4. Can DuckDB-Wasm open a writable Database File from a registered buffer or OPFS image assembled from QuackFS Snapshot Layers, including WAL replay?
5. Can browser workspace code observe DuckDB-Wasm OPFS WAL create/unlink and map automatic checkpoints onto Snapshot Commits?
6. What personal Database File sizes and query working sets fit in browser memory/OPFS, and which queries spill successfully?
7. Can a custom DuckDB-Wasm runtime serve range reads from R2 through a Worker without materializing the whole Database File?
8. Does DuckDB-Wasm S3 PUT support a writable Database File on R2, given official docs that S3 attach is read-only?
9. How should Snapshot Commit move the R2 upload outside a Durable Object SQLite transaction while preserving Reservation reuse and Uncertain Commit reconciliation (ADR 0001)?
10. If SQL runs in the browser, how are unpublished working changes recovered after browser storage loss, and what does Cloudflare treat as durable before Publish?
11. Can a redesigned FUSE-free Blood storage library compile to Workers WASM and call R2/DO through JS glue with acceptable size and async bridging?
12. What CORS, auth, and range-request contract would a Worker need so browser DuckDB-Wasm can read private R2 objects?
13. Do DuckDB-Wasm 1.4.x / 2.0.x files remain compatible with any retained native DuckDB pin?
14. Can Workflows orchestrate Publish without exceeding the 1 MiB step-result cap, by storing Candidate bytes only in R2?

## 10. Local checks performed

Throwaway copy of `blood/` at `/tmp`, Blood 0.0.30, `BLOOD_CC=clang-19`, `wasm-ld`:

```text
blood build quackfs.main --target wasm32-unknown-unknown
  -> link failed: __wasi_clock_time_get, close, waitpid, ...

blood build op.main --target wasm32-unknown-unknown
  -> link failed: __wasi_clock_time_get, isatty, close, ...

blood build quackfs.main --target wasm32-wasip1
  -> link failed: __wasi_clock_time_get, close, waitpid, ...

model filename probe, wasm32-unknown-unknown cdylib
  -> 7,190 bytes, zero imports

fsx constant probe, wasm32-unknown-unknown cdylib
  -> 1,751 bytes, zero imports

snapshotcommit.candidate_digest probe, wasm32-unknown-unknown cdylib
  -> 16,248 bytes, zero imports

wal.Manager.list probe, wasm32-unknown-unknown
  -> link failed: lstat, mkdir, fstatat, open, close

snapshotcommit.uuid probe, wasm32-unknown-unknown
  -> link failed: getentropy
```

DuckDB-Wasm artifact sizes were measured by downloading the jsDelivr objects listed in §2.1.

No Cloudflare Worker deploy, DuckDB-Wasm isolate instantiate, or browser OPFS prototype was run. Those remain prototype questions.
