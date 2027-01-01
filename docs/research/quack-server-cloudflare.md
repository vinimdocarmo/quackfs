# Audit: Quack server hosting for the Cloudflare MVP

Research ticket: **Audit Quack server hosting for the Cloudflare MVP** ([QuackFS #108](https://github.com/vinimdocarmo/quackfs/issues/108)).

- Map: [Does Quack belong in the Cloudflare MVP](https://github.com/vinimdocarmo/quackfs/issues/107). Spec owner remains [Personal QuackFS SQL Workspace on Cloudflare](https://github.com/vinimdocarmo/quackfs/issues/93).
- Baseline: QuackFS `origin/main` at `cbfee03` (`feat(blood): port QuackFS mount and op to Blood, remove Go`).
- Date: 2027-01-01.
- Scope: facts and sources only. This note does **not** choose an architecture and does **not** decide whether Quack belongs in the MVP.
- Domain terms follow [`GLOSSARY.md`](../../GLOSSARY.md): Database File, Live Database File, WAL File, Checkpoint, Snapshot Commit, Version Tag, Head, Active Snapshot Layer.
- DuckDB 2.0.1 pins the `quack` extension at `duckdb-quack` commit `3bc63c01f80a13d57ca02a721dd13908c1d934c1` ([`quack.cmake` at v2.0.1](https://github.com/duckdb/duckdb/blob/v2.0.1/.github/config/extensions/quack.cmake)). DuckDB 2.0.0 pinned `f96420ed46aee9c42064bdb99ddfd1230d6c0086`. Source citations below use the 2.0.1 pin unless noted.

The settled Cloudflare Container design on map #93 is: Blood FUSE mount, a separate Blood SQL process on `libduckdb` 2.0.1, one DuckDB connection per tab and writable Database File, Publish as DuckDB `CHECKPOINT` plus a named Checkpoint, and Container sleep or restart that drops in-process state ([issue 95](https://github.com/vinimdocarmo/quackfs/issues/95#issuecomment-8288732185), [issue 99](https://github.com/vinimdocarmo/quackfs/issues/99#issuecomment-8290586121), [issue 100](https://github.com/vinimdocarmo/quackfs/issues/100#issuecomment-8291184411)).

## 1. What starts a Quack server

A Quack server is an HTTP listener started from an existing DuckDB session. Everything that session can see becomes reachable over the protocol ([Quack overview](https://duckdb.org/docs/2.0/quack/overview)).

### 1.1 Start paths

- SQL: `CALL quack_serve('quack:localhost')`, or `CALL quack_serve()` with the URI omitted. Optional `token`. Returns listen URI, HTTP URL, and, with the default authentication function, `auth_token` ([overview](https://duckdb.org/docs/2.0/quack/overview), [reference](https://duckdb.org/docs/2.0/quack/reference)).
- CLI: DuckDB 2.0 added `-serve [quack[:SECRET]]`. Without a database path it serves an in-memory database on `localhost:9494`. `duckdb analytics.duckdb -serve` serves that Database File. By default `-serve` calls `quack_serve`. `-serve` also creates a persistent default `quack` secret if none exists ([CLI arguments](https://duckdb.org/docs/2.0/clients/cli/arguments), [2.0.0 announcement](https://duckdb.org/2026/10/21/announcing-duckdb-200.html)).
- `libduckdb`: the C API opens a database with `duckdb_open` / `duckdb_open_ext`, creates connections with `duckdb_connect`, and runs SQL with `duckdb_query` ([C API startup](https://duckdb.org/docs/2.0/clients/c/connect), [C API query](https://duckdb.org/docs/2.0/clients/c/query)). `LOAD`, `INSTALL`, and `CALL` are SQL. Extensions load on clients generally ([extensions overview](https://duckdb.org/docs/2.0/extensions/overview)). There is no separate C entry point named `quack_serve`; a `libduckdb` process starts the server by loading `quack` and running `CALL quack_serve(...)`.
- Stop: `CALL quack_stop('quack:localhost')` ([overview](https://duckdb.org/docs/2.0/quack/overview)).
- The serving process is a native DuckDB instance. The 2.0.1 server implementation binds a TCP port with httplib, starts a listen thread, and creates one DuckDB `Connection` per accepted Quack client ([`quack_http_server.cpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/quack_http_server.cpp), [`quack_server.cpp` `CreateNewConnection`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/quack_server.cpp), [`quack_server.hpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/include/quack_server.hpp)).

### 1.2 Native process, Database File, POSIX filesystem, locks, WAL File

Quack does not replace DuckDB storage. It exposes the serving instance.

- **Native DuckDB process.** Official start paths are the CLI, a SQL `CALL` inside a DuckDB session, and embeddings that can run that SQL. Deployment recipes run DuckDB on an EC2 VM behind nginx ([deployment](https://duckdb.org/docs/2.0/quack/setup/deployment), [Wasm setup](https://duckdb.org/docs/2.0/quack/setup/quack_wasm)).
- **Writable Database File.** Not always required. `duckdb -serve` with no path serves in-memory ([CLI arguments](https://duckdb.org/docs/2.0/clients/cli/arguments)). A persistent Database File is required when the data must survive process restart. QuackFS Live Database Files are named DuckDB databases assembled from Snapshot Layers ([`GLOSSARY.md`](../../GLOSSARY.md)).
- **POSIX filesystem.** An on-disk DuckDB Database File uses the local filesystem: open, random read/write, a sibling WAL File, a sibling `.tmp` directory, and `fsync` ([files created by DuckDB](https://duckdb.org/docs/2.0/operations_manual/footprint_of_duckdb/files_created_by_duckdb), [DuckDB `local_file_system.cpp` v2.0.1](https://github.com/duckdb/duckdb/blob/v2.0.1/src/common/local_file_system.cpp)). QuackFS presents those bytes as POSIX files through the Blood FUSE mount so native DuckDB can open them ([containerless research](https://github.com/vinimdocarmo/quackfs/blob/research/containerless-cloudflare/docs/containerless-cloudflare-workspace.md), [issue 95](https://github.com/vinimdocarmo/quackfs/issues/95#issuecomment-8288732185)).
- **File locks.** DuckDB takes an `fcntl(F_SETLK)` advisory lock at open. A read-write open fails if locks are unsupported (`ENOTSUP`) ([`local_file_system.cpp` v2.0.1](https://github.com/duckdb/duckdb/blob/v2.0.1/src/common/local_file_system.cpp), [concurrency](https://duckdb.org/docs/2.0/connect/concurrency)). One process may read-write a Database File; other processes may open it read-only only when there is no writer ([concurrency](https://duckdb.org/docs/2.0/connect/concurrency)).
- **WAL File.** DuckDB writes `database_filename.wal` beside an on-disk Database File. `CHECKPOINT` copies WAL contents into the Database File. Successful shutdown with `checkpoint_on_shutdown` (default true in [`config.hpp` v2.0.1](https://github.com/duckdb/duckdb/blob/v2.0.1/src/include/duckdb/main/config.hpp)) checkpoints and deletes the WAL File ([files created by DuckDB](https://duckdb.org/docs/2.0/operations_manual/footprint_of_duckdb/files_created_by_duckdb), [pragmas](https://duckdb.org/docs/2.0/configuration/pragmas), [`storage_manager.hpp` `GetWALPath` default `.wal`](https://github.com/duckdb/duckdb/blob/v2.0.1/src/include/duckdb/storage/storage_manager.hpp)). During checkpoint, DuckDB may also use `.wal.checkpoint` ([`storage_manager.cpp` v2.0.1](https://github.com/duckdb/duckdb/blob/v2.0.1/src/storage/storage_manager.cpp)).
- Serving an on-disk Database File therefore still needs the same native DuckDB file contract: a writable path, POSIX operations, file locks, and a WAL File. Quack adds a network listener on top of that instance.

## 2. Running Quack without a Cloudflare Container

### 2.1 What official docs host

Official Quack deployment is a native DuckDB process. The published recipe is AWS EC2 with DuckDB, the `quack` extension, nginx, and Let's Encrypt ([deployment](https://duckdb.org/docs/2.0/quack/setup/deployment)). The Wasm setup page uses the same class of host and then connects **from** DuckDB-Wasm **to** that server ([Quack on WebAssembly](https://duckdb.org/docs/2.0/quack/setup/quack_wasm)). No official DuckDB or Cloudflare document describes `quack_serve` on Workers, Durable Objects, or DuckDB-Wasm.

Cloudflare Containers can run `linux/amd64` processes with a filesystem ([Containers overview](https://developers.cloudflare.com/containers/), [architecture](https://developers.cloudflare.com/containers/platform-details/architecture/), [issue 95](https://github.com/vinimdocarmo/quackfs/issues/95#issuecomment-8288732185)). That is the runtime map #93 already chose for native DuckDB.

### 2.2 Workers and Durable Objects

- Workers run JavaScript and WebAssembly in a V8 isolate. Threading is not possible. The Web Worker API is not supported ([Workers WebAssembly](https://developers.cloudflare.com/workers/runtime-apis/webassembly/)).
- Isolate memory is 128 MB. Paid CPU is 30 s default, configurable to 5 min. Worker size is 64 MiB uncompressed ([Workers limits](https://developers.cloudflare.com/workers/platform/limits/)).
- Durable Objects use the same isolate model, are single-threaded, and reset in-memory state on hibernation ([Durable Object limits](https://developers.cloudflare.com/durable-objects/platform/limits/)).
- Workers `node:fs` is an in-memory VFS. `/tmp` is request-scoped and not persistent. File locking is not supported ([Workers `node:fs`](https://developers.cloudflare.com/workers/runtime-apis/nodejs/fs/)).
- Native DuckDB, FUSE, POSIX WAL Files, and `fcntl` locks cannot run on Workers or Durable Objects alone ([containerless research](https://github.com/vinimdocarmo/quackfs/blob/research/containerless-cloudflare/docs/containerless-cloudflare-workspace.md)).
- The 2.0.1 Quack server needs OS threads, a bound TCP listen socket, and a live DuckDB `DatabaseInstance` ([`quack_http_server.cpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/quack_http_server.cpp), [`quack_server.hpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/include/quack_server.hpp)). Those are Container/Linux capabilities, not Worker isolate capabilities.
- A Worker can still **proxy** HTTP to a Container (section 5). Proxying is not hosting `quack_serve`.

### 2.3 DuckDB-Wasm as the server

- Official DuckDB-Wasm is a client engine in the browser. Default mode is single-threaded. Instantiation uses a Web Worker ([Wasm overview](https://duckdb.org/docs/2.0/clients/wasm/overview)).
- DuckDB documents Quack on Wasm as a **client** path to a native server, including CORS because browser HTTP follows browser rules ([Quack on WebAssembly](https://duckdb.org/docs/2.0/quack/setup/quack_wasm), [Wasm extensions / HTTPFS](https://duckdb.org/docs/2.0/clients/wasm/extensions)).
- The duckdb-wasm `main` README shows `LOAD quack` after installing the extension. It does not document `quack_serve` in the browser ([duckdb-wasm README](https://github.com/duckdb/duckdb-wasm/blob/main/README.md)).
- The 2.0.1 native Quack server listens with httplib on a TCP port. A browser page and a Worker isolate do not provide that listen socket.
- duckdb-quack issue 389 records DuckDB-Wasm **clients** attaching to a native Quack server. It does not describe Wasm as the server ([issue 389](https://github.com/duckdb/duckdb-quack/issues/389)).
- Whether a custom Wasm build can implement the Quack **server** protocol is not documented. Official sources treat Wasm as a client.

## 3. Sessions, connections, transactions, SET, cancel, concurrency

### 3.1 Client modes

Three client modes ([overview](https://duckdb.org/docs/2.0/quack/overview)):

1. `ATTACH 'quack:host' AS name` then `CONNECT name`: recommended. Subsequent SQL runs on the server.
2. `ATTACH` only: remote catalog; qualify names. `BEGIN` / `COMMIT` involving the attached catalog are forwarded ([overview](https://duckdb.org/docs/2.0/quack/overview), [`attach_transactions.test`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/test/sql/attach_transactions.test)).
3. `quack_query(uri, query)`: stateless. The 2.0.1 bind path calls `ConnectToServer` for that invocation ([`quack_scan.cpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/quack_scan.cpp)).

`CONNECT` routes the client session to the remote. `DISCONNECT` returns to the local database ([CONNECT](https://duckdb.org/docs/2.0/sql/statements/connect)). After `CONNECT`, `BEGIN` / `COMMIT` / `ROLLBACK` are forwarded verbatim ([`connect_transactions.test`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/test/sql/connect_transactions.test), [`quack_catalog.cpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/storage/quack_catalog.cpp)).

`ATTACH` keeps server-side temp tables and `SET` variables across calls. `quack_query` alone does not ([deployment](https://duckdb.org/docs/2.0/quack/setup/deployment)).

### 3.2 Server-side connections and leases

- Each successful `CONNECTION_REQUEST` creates a server-side DuckDB `Connection` on the serving `DatabaseInstance` ([`quack_server.cpp` `CreateNewConnection`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/quack_server.cpp)).
- Default max connections: `quack_server_max_connections = 1024`. Idle HTTP keep-alive: `quack_server_keep_alive_timeout = 300` seconds ([reference](https://duckdb.org/docs/2.0/quack/reference)).
- Default heartbeat lease: `quack_default_heartbeat_timeout = 60` seconds. Clients renew with `HEARTBEAT_REQUEST`. An expired lease cannot be revived; the next message returns `Connection heartbeat lease expired` ([reference](https://duckdb.org/docs/2.0/quack/reference), [`quack_server.cpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/quack_server.cpp), [`heartbeat_lifecycle.test`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/test/sql/heartbeat_lifecycle.test)).
- `DETACH` sends `DISCONNECT` and drops the server connection ([`heartbeat_lifecycle.test`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/test/sql/heartbeat_lifecycle.test)).
- DuckDB connections store transactional state. Closing a connection ends that state ([C API `duckdb_connect`](https://duckdb.org/docs/2.0/clients/c/connect)). The 2.0.1 `Connection` destructor removes the connection from the instance ([`connection.cpp` v2.0.1](https://github.com/duckdb/duckdb/blob/v2.0.1/src/main/connection.cpp)). Whether an open remote transaction always rolls back on lease expiry is the same DuckDB connection-close rule; this audit did not run a live disconnect-during-transaction test.

### 3.3 SET

- DuckDB `SET` uses the option's default scope. Most options default to `GLOBAL` and apply to the whole instance. `SESSION` applies to the current session. `TimeZone` defaults to `SESSION` in 2.0. `GLOBAL` values are not written to the Database File ([SET](https://duckdb.org/docs/2.0/sql/statements/set), [configuration](https://duckdb.org/docs/2.0/configuration/overview)).
- `schema` and `search_path` are local configuration options ([configuration](https://duckdb.org/docs/2.0/configuration/overview)).
- After `CONNECT`, SQL including `SET` is forwarded to the server connection for that client ([CONNECT](https://duckdb.org/docs/2.0/sql/statements/connect), [deployment sticky session](https://duckdb.org/docs/2.0/quack/setup/deployment)). A forwarded `SET threads = 8` is therefore a statement on that server-side connection. If the option's default scope is `GLOBAL`, DuckDB applies it to the whole serving instance ([SET](https://duckdb.org/docs/2.0/sql/statements/set)).
- Quack auth settings `quack_authentication_function` and `quack_authorization_function` are global. A plain `SET` on them is forwarded to the global slot ([reference](https://duckdb.org/docs/2.0/quack/reference)).
- Issue 100 already recorded the same DuckDB 2.0 `SET` scope facts for the per-tab `libduckdb` connections ([issue 100](https://github.com/vinimdocarmo/quackfs/issues/100#issuecomment-8291184411)).

### 3.4 Cancel and interrupt

- `quack_cancel(catalog, connection_id)` sends `CANCEL_REQUEST`. The SQL helper uses query UUID 0, which cancels whatever is running on that connection ([reference](https://duckdb.org/docs/2.0/quack/reference), [`quack_cancel.cpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/quack_cancel.cpp), [`quack_server.cpp` `CANCEL_REQUEST`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/quack_server.cpp)).
- Cancel calls DuckDB `Interrupt()` on the server-side connection and marks the query cancelled ([`quack_server.cpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/quack_server.cpp), [`cancellations.test`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/test/sql/cancellations.test)).
- A new `PREPARE_REQUEST` on the same connection first aborts the previous producer with `superseded by a new query` ([`quack_server.cpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/quack_server.cpp)).
- The stable C API also exposes `duckdb_interrupt` on a connection ([C API](https://duckdb.org/docs/2.0/clients/c/connect)). Issue 100 uses that interrupt for Cancel on the per-tab `libduckdb` connection ([issue 100](https://github.com/vinimdocarmo/quackfs/issues/100#issuecomment-8291184411)).
- An HTTP abort at a proxy is not `quack_cancel`. Cancel is a Quack protocol message.

### 3.5 Concurrency and multi-client writes

- DuckDB 2.0 documents Quack as the supported way to write one native Database File from multiple processes ([concurrency](https://duckdb.org/docs/2.0/connect/concurrency), [FAQ](https://duckdb.org/quack/faq)).
- Inside the serving process, each Quack client gets its own DuckDB connection. DuckDB MVCC allows concurrent writes that do not conflict. Appends never conflict. Concurrent update or delete of the same row fails the later transaction ([concurrency](https://duckdb.org/docs/2.0/connect/concurrency)).
- Direct writers: a second native process cannot open the same Database File read-write while the serving process holds the write lock ([concurrency](https://duckdb.org/docs/2.0/connect/concurrency), [`local_file_system.cpp`](https://github.com/duckdb/duckdb/blob/v2.0.1/src/common/local_file_system.cpp)). A DuckDB 2.0.1 CLI used as a verification tool cannot open the live writer's file read-write at the same time.
- Issue 100 already chose multi-tab writes through one DuckDB connection per tab on the same Live Database File, with same-row conflicts erroring on the later statement ([issue 100](https://github.com/vinimdocarmo/quackfs/issues/100#issuecomment-8291184411)). Quack supplies that multi-connection pattern over HTTP. The conflict rule remains DuckDB MVCC.

## 4. CHECKPOINT, WAL File removal, and Snapshot Commit

A DuckDB `CHECKPOINT` and a QuackFS Snapshot Commit are separate facts. DuckDB consolidates the WAL File. QuackFS records a Version Tag only after its own commit protocol ([`GLOSSARY.md`](../../GLOSSARY.md), [ADR 0001](../../docs/adr/0001-snapshot-commit-module-contract.md)).

### 4.1 DuckDB CHECKPOINT on the serving instance

- `CHECKPOINT` synchronizes the WAL File into the Database File. Default `CHECKPOINT` fails if any connection has a running transaction. `FORCE CHECKPOINT` waits for the checkpoint lock. Since v1.4 it does not abort in-progress transactions ([CHECKPOINT](https://duckdb.org/docs/2.0/sql/statements/checkpoint)).
- Automatic checkpoint default: `checkpoint_threshold` / `wal_autocheckpoint` 16.0 MiB ([configuration](https://duckdb.org/docs/2.0/configuration/overview)).
- Checkpoint finish removes or replaces the WAL File ([`storage_manager.cpp` `WALFinishCheckpoint`](https://github.com/duckdb/duckdb/blob/v2.0.1/src/storage/storage_manager.cpp)). QuackFS treats WAL File unlink as the Checkpoint trigger ([`GLOSSARY.md`](../../GLOSSARY.md), [`backend.blood` unlink](https://github.com/vinimdocarmo/quackfs/blob/cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e/blood/apps/quackfs/backend.blood)).
- Closing the last connection checkpoints on shutdown when `checkpoint_on_shutdown` is enabled ([pragmas](https://duckdb.org/docs/2.0/configuration/pragmas), [`config.hpp` default true](https://github.com/duckdb/duckdb/blob/v2.0.1/src/include/duckdb/main/config.hpp)).
- `checkpoint_on_detach` defaults to `DEFAULT`, which defers to `checkpoint_on_shutdown`. A requested detach checkpoint does not run while another connection still references the database ([configuration](https://duckdb.org/docs/2.0/configuration/overview), [pragmas](https://duckdb.org/docs/2.0/configuration/pragmas)).

### 4.2 CHECKPOINT through Quack

- On the **client**, `CHECKPOINT` against an attached Quack catalog calls `QuackTransactionManager::Checkpoint`, which throws `NotImplementedException("Checkpoint not implemented yet")` ([`quack_transaction_manager.cpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/storage/quack_transaction_manager.cpp)).
- After `CONNECT`, statements are forwarded verbatim to the server connection ([`quack_catalog.cpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/storage/quack_catalog.cpp)). A forwarded `CHECKPOINT` therefore runs as SQL on the serving DuckDB instance, which is the process that owns the Database File and WAL File.
- SQL executed on the serving instance itself, including `CALL quack_serve` in that same session, can also run `CHECKPOINT` locally.

### 4.3 Interaction with QuackFS Snapshot Commit

- Current mount: WAL File unlink calls `fsx.WalStore.remove`, the Checkpoint trigger ([`backend.blood`](https://github.com/vinimdocarmo/quackfs/blob/cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e/blood/apps/quackfs/backend.blood)). Unlink is accepted only for WAL File names.
- If a Quack server opens a FUSE-mounted Live Database File, its `CHECKPOINT`, auto-checkpoint, and shutdown checkpoint still unlink or replace that WAL File. Those unlinks remain visible to the mount.
- Issue 99 Publish: while the SQL connection is quiescent with no open transaction, run DuckDB `CHECKPOINT`, then a named Checkpoint on the mount Manager when committed changes still have no Snapshot Commit and no WAL File remains. Success requires the exact request Version Tag in Durable Object history ([issue 99](https://github.com/vinimdocarmo/quackfs/issues/99#issuecomment-8290586121)).
- Issue 100: Publish waits for in-flight statements on that Database File, refuses an open explicit transaction on any connection for that file, and serializes concurrent Publish requests. A WAL-triggered Snapshot Commit is attributed to Publish only when that request's exact Version Tag is confirmed in history ([issue 100](https://github.com/vinimdocarmo/quackfs/issues/100#issuecomment-8291184411)).
- Quack does not add a Snapshot Commit, Version Tag, or Head. Automatic DuckDB checkpoints on the serving instance would still unlink the WAL File and could trigger a Checkpoint with a generated Version Tag, the same class of event as today's WAL-triggered Checkpoint.
- Plain `CHECKPOINT` still fails while any serving connection has a running transaction, including another tab's Quack connection on that Database File ([CHECKPOINT](https://duckdb.org/docs/2.0/sql/statements/checkpoint)).

## 5. Auth, TLS, HTTP, reverse proxy, Worker in front

### 5.1 Defaults

- Token required. Minimum 4 characters. If omitted, `quack_serve` uses a matching `quack` secret or generates a random token and returns it ([security](https://duckdb.org/docs/2.0/quack/security), [reference](https://duckdb.org/docs/2.0/quack/reference), [`quack_server.cpp` `ValidateToken`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/quack_server.cpp)).
- Clients send the token on every connection via a scoped `quack` secret or `TOKEN` ([overview](https://duckdb.org/docs/2.0/quack/overview), [security](https://duckdb.org/docs/2.0/quack/security)).
- Default bind is localhost. Non-local bind needs `allow_other_hostname = true` ([overview](https://duckdb.org/docs/2.0/quack/overview)).
- Local URIs default to plain HTTP. Non-local URIs default to HTTPS with a self-signed certificate unless `ssl_cert_file` and `ssl_key_file` are set ([overview](https://duckdb.org/docs/2.0/quack/overview), [reference](https://duckdb.org/docs/2.0/quack/reference)).
- Default authorization allows every query (`quack_nop_authorization`) ([security](https://duckdb.org/docs/2.0/quack/security)).
- A Quack server exposes the full SQL surface of the serving instance, including writes ([security](https://duckdb.org/docs/2.0/quack/security), [Securing DuckDB](https://duckdb.org/docs/2.0/operations_manual/securing_duckdb/overview)).
- `-serve` stores its token in a persistent unencrypted `quack` secret ([Securing DuckDB](https://duckdb.org/docs/2.0/operations_manual/securing_duckdb/overview)).
- `create_secret_if_not_exists` can persist a generated token under `~/.duckdb/stored_secrets` ([reference](https://duckdb.org/docs/2.0/quack/reference), [duckdb-quack README](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/README.md)).

### 5.2 HTTP protocol

- Client-driven request/response over HTTP or HTTPS. Default port 9494. Messages use DuckDB serialization. Requests are `POST` to `/quack`. Content type in 2.0.1 source is `application/vnd.duckdb` ([overview](https://duckdb.org/docs/2.0/quack/overview), [reference HTTP log](https://duckdb.org/docs/2.0/quack/reference), [`quack_http_server.cpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/quack_http_server.cpp)). The overview page says `application/duckdb`; the reference log and server source use `application/vnd.duckdb`.
- FAQ says Quack uses HTTP/2.0 ([FAQ](https://duckdb.org/quack/faq)). Reverse-proxy recipes use HTTP/1.1 keep-alive to the upstream ([reverse proxy](https://duckdb.org/docs/2.0/quack/setup/reverse_proxy)).
- The 2.0.1 server answers `OPTIONS /quack` with `Access-Control-Allow-Origin: *` and sets the same origin header on `POST /quack` ([`quack_http_server.cpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/quack_http_server.cpp)).
- Large results stream through follow-up `FETCH` requests ([overview](https://duckdb.org/docs/2.0/quack/overview)).

### 5.3 Reverse proxy

Production guidance: bind Quack to localhost and put a TLS-terminating reverse proxy in front ([overview](https://duckdb.org/docs/2.0/quack/overview), [security](https://duckdb.org/docs/2.0/quack/security), [2.0.0 announcement](https://duckdb.org/2026/10/21/announcing-duckdb-200.html)). Documented recipes are nginx and Caddy ([reverse proxy](https://duckdb.org/docs/2.0/quack/setup/reverse_proxy)):

- Raise body size (recipe uses 256 MiB) because `PREPARE` and insert bodies exceed nginx's 1 MiB default.
- Raise read/send timeouts (recipe uses 600 s) because queries can sit between `FETCH`es.
- Keep HTTP/1.1 keep-alive to upstream. Quack uses persistent connections to keep server-side `quack_connection_id` state alive.
- Disable response buffering so streamed `FETCH` responses pass through.

The `quack` secret accepts `EXTRA_HTTP_HEADERS` for a proxy or load balancer in front of the server ([duckdb-quack README](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/README.md)).

### 5.4 Worker in front of the server

- A Container is reached only through its Durable Object. HTTP requests go Worker `fetch` → Durable Object → `ctx.container.getTcpPort(port).fetch(...)` ([Containers overview](https://developers.cloudflare.com/containers/), [architecture](https://developers.cloudflare.com/containers/platform-details/architecture/)).
- Map #93 already routes browser traffic through the Worker, then the workspace Durable Object, then Container HTTP ([issue 99](https://github.com/vinimdocarmo/quackfs/issues/99#issuecomment-8290586121), [issue 100](https://github.com/vinimdocarmo/quackfs/issues/100#issuecomment-8291184411)).
- Quack traffic is HTTP `POST /quack`. A Worker or Durable Object can forward HTTP to a Container port. That is the documented Container ingress path.
- Incoming Worker request bodies on a custom domain are capped by Cloudflare plan: 100 MB on Free and Pro ([Workers limits](https://developers.cloudflare.com/workers/platform/limits/)). Durable Object outbound `fetch` bodies default to 100 MiB ([Durable Object limits](https://developers.cloudflare.com/durable-objects/platform/limits/)). Quack's nginx recipe uses 256 MiB. Whether a given insert body fits the Worker/DO hop is a size fact, not a protocol ban.
- Waiting on `fetch` does not count as Worker CPU time ([Workers limits](https://developers.cloudflare.com/workers/platform/limits/)).
- Whether Worker/DO `fetch` preserves Quack HTTP keep-alive, disables buffering, and holds a 600 s idle `FETCH` gap the way the nginx recipe requires is not documented on the Quack reverse-proxy page. That page covers nginx and Caddy only.
- Map #93 currently says the browser talks only to the Worker. Whether a browser Quack client may speak Quack HTTP to that Worker is ticket 109 / map 107, not this audit.

## 6. Extension loading

- `quack` is a core extension. Docs say it is transparently autoinstalled and autoloaded on first use. Explicit `INSTALL quack` and `LOAD quack` also work ([core extension page](https://duckdb.org/docs/2.0/core_extensions/quack), [duckdb-quack README](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/README.md), [FAQ](https://duckdb.org/quack/faq)).
- Defaults: `autoinstall_known_extensions = true`, `autoload_known_extensions = true` ([configuration](https://duckdb.org/docs/2.0/configuration/overview), [`settings.json` v2.0.1](https://github.com/duckdb/duckdb/blob/v2.0.1/src/common/settings.json)).
- Autoload can be turned off with `SET autoinstall_known_extensions = false` and `SET autoload_known_extensions = false` ([Securing DuckDB](https://duckdb.org/docs/2.0/operations_manual/securing_duckdb/overview)).
- `LOAD` fails if the extension is not installed. `INSTALL` downloads it. `INSTALL AND LOAD` does both ([LOAD / INSTALL](https://duckdb.org/docs/2.0/sql/statements/load_and_install)).
- Extension binaries are tied to DuckDB version and platform ([extension distribution](https://duckdb.org/docs/2.0/extensions/extension_distribution)). Observed 2027-01-01: `https://extensions.duckdb.org/v2.0.1/linux_amd64/quack.duckdb_extension.gz` returned HTTP 200, 19,252,446 bytes.
- Issue 99 keeps extension autoinstall off in the Container SQL process ([issue 99](https://github.com/vinimdocarmo/quackfs/issues/99#issuecomment-8290586121)). Map 107 notes that explicit `LOAD quack` is allowed if Quack is chosen, and autoinstall of other extensions stays off ([map 107](https://github.com/vinimdocarmo/quackfs/issues/107)).
- `enable_external_access = false` blocks `ATTACH` of a Database File, `COPY`, and external readers. The setting description also names loading/installing modules ([configuration](https://duckdb.org/docs/2.0/configuration/overview), [Securing DuckDB](https://duckdb.org/docs/2.0/operations_manual/securing_duckdb/overview)). Disabling `LocalFileSystem` refuses `INSTALL` and `LOAD` because extensions load from local files; load needed extensions first ([Securing DuckDB](https://duckdb.org/docs/2.0/operations_manual/securing_duckdb/overview)). Issue 99 keeps external access off after the SQL process has opened mounted Database Files.
- `INSTALL` from the network needs outbound access. Container `enableInternet` defaults to false ([issue 95](https://github.com/vinimdocarmo/quackfs/issues/95#issuecomment-8288732185)). A preinstalled extension image avoids that download. This audit did not build that image.

## 7. Beta status, protocol stability, DuckDB 2.0 / 2.0.1 pin

- Quack was introduced in DuckDB 1.5.3. DuckDB 2.0 ships a polished version and adds `CONNECT` ([FAQ](https://duckdb.org/quack/faq), [2.0.0 announcement](https://duckdb.org/2026/10/21/announcing-duckdb-200.html), [troubleshooting](https://duckdb.org/docs/2.0/quack/troubleshooting)).
- FAQ: Quack is **beta**. Breaking changes are expected, including protocol, function names, and default settings. DuckDB 2.0 improved performance and stability, but **the protocol is not yet stable** ([FAQ](https://duckdb.org/quack/faq)).
- The duckdb-quack README calls the extension a pre-release and experimental ([README at 2.0.1 pin](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/README.md)).
- Core extension page: expect further improvements in upcoming patch releases ([core extension](https://duckdb.org/docs/2.0/core_extensions/quack)).
- Wire version at the 2.0.1 pin is `QUACK_VERSION = 3`. The server speaks exactly that version and rejects a client whose `[min, max]` range does not include it ([`quack_message.hpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/include/quack_message.hpp), [`quack_server.cpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/quack_server.cpp)).
- DuckDB 2.0.0 LTS released 2026-10-21, supported until at least October 2027. DuckDB 2.0.1 LTS released 2026-11-20 as a bugfix release and bumped Quack ([2.0.0 announcement](https://duckdb.org/2026/10/21/announcing-duckdb-200.html), [2.0.1 announcement](https://duckdb.org/2026/11/20/announcing-duckdb-201.html), [v2.0.1 release](https://github.com/duckdb/duckdb/releases/tag/v2.0.1)).
- Issue 99 pinned the Container SQL process to `libduckdb` 2.0.1 through the stable C API. C API v2 is unstable. New Database Files use DuckDB 2.0's default v2.0.0 storage format, storage version 69 ([issue 99](https://github.com/vinimdocarmo/quackfs/issues/99#issuecomment-8290586121), [C API overview](https://duckdb.org/docs/2.0/clients/c/overview), [storage versions](https://duckdb.org/docs/2.0/internals/storage)).
- Map 107: Quack beta is acceptable for this personal MVP if the decision names the pin, the breakage risk, and what a prototype must prove ([map 107](https://github.com/vinimdocarmo/quackfs/issues/107)). This audit records the beta and pin facts. It does not make that decision.
- Client and server must agree on wire version 3. A 1.5.x Quack client is not documented as compatible with a 2.0.1 server.

## 8. Fit with the settled Container design

Facts only. No placement is chosen.

### 8.1 Blood FUSE mount

- The Container exists so native DuckDB can open a POSIX path presented by Blood `quackfs.main` ([issue 99](https://github.com/vinimdocarmo/quackfs/issues/99#issuecomment-8290586121), [containerless research](https://github.com/vinimdocarmo/quackfs/blob/research/containerless-cloudflare/docs/containerless-cloudflare-workspace.md)).
- A Quack server that opens those mounted Database Files still needs that FUSE path, file locks, and WAL Files. Quack does not assemble Snapshot Layers and does not replace the mount.
- Issue 95: after sleep or restart, the mount, processes, DuckDB memory, and local WAL directory are gone and must be rebuilt from durable R2 / Durable Object state ([issue 95](https://github.com/vinimdocarmo/quackfs/issues/95#issuecomment-8288732185)).

### 8.2 Blood SQL process on libduckdb 2.0.1

- Settled: a Blood SQL process loads `libduckdb` 2.0.1 through the stable C API and opens mounted Database Files as a FUSE client ([issue 99](https://github.com/vinimdocarmo/quackfs/issues/99#issuecomment-8290586121)).
- That same `libduckdb` process can `LOAD quack` and `CALL quack_serve` if the extension is present. CLI `-serve` is a second native DuckDB process, not `libduckdb`.
- A second native process opening the same Database File read-write conflicts with the writer's file lock (section 3.5).
- Issue 99 keeps `temp_directory` on Container-local disk. DuckDB's default temp directory is `<database>.tmp` beside the Database File ([files created by DuckDB](https://duckdb.org/docs/2.0/operations_manual/footprint_of_duckdb/files_created_by_duckdb), [issue 95](https://github.com/vinimdocarmo/quackfs/issues/95#issuecomment-8288732185)).

### 8.3 One DuckDB connection per tab

- Issue 100: each browser tab gets its own DuckDB connection per Live Database File. Temporary tables, session settings, and an explicit transaction stay on that tab's connection. One statement at a time. Cancel interrupts only the active statement. Refresh reattaches to the same connection ([issue 100](https://github.com/vinimdocarmo/quackfs/issues/100#issuecomment-8291184411)).
- Quack `ATTACH` / `CONNECT` also gives each client a server-side DuckDB connection that holds temp tables, `SET`, and transactions (section 3).
- Differences recorded as facts, not as a redesign:
  - Quack lease default is 60 s unless heartbeats renew it. Issue 100 SQL sessions end on Close, tab close, or a 2-minute **workspace** heartbeat timeout. Those are different timers.
  - Quack `quack_query` is stateless. Issue 100 Run SQL keeps connection state across calls.
  - A new Quack query on the same connection supersedes the previous one. Issue 100 refuses a second Run SQL until the first finishes or Cancel returns.
  - Issue 100 Cancel uses the live connection interrupt. Quack Cancel is `quack_cancel` or a `CANCEL_REQUEST`.
  - DuckDB-Wasm `wasm_eh` clients send no heartbeats ([issue 389](https://github.com/duckdb/duckdb-quack/issues/389)). That client fact belongs mainly to ticket 109; it matters here because a Quack server lease still expires without heartbeats.

### 8.4 Publish

- Publish is DuckDB `CHECKPOINT` plus a named Checkpoint, attributed only when the request Version Tag is in history ([issue 99](https://github.com/vinimdocarmo/quackfs/issues/99#issuecomment-8290586121), [issue 100](https://github.com/vinimdocarmo/quackfs/issues/100#issuecomment-8291184411)).
- Client-side `CHECKPOINT` on a Quack catalog is unimplemented. Server-side or `CONNECT`-forwarded `CHECKPOINT` is ordinary DuckDB `CHECKPOINT` and still unlinks the WAL File (section 4).
- Publish still has to wait for in-flight work and refuse open transactions on every connection that writes that Database File.

### 8.5 Container sleep or restart

- Container disk is ephemeral. After sleep, the next start gets a fresh disk from the image ([architecture](https://developers.cloudflare.com/containers/platform-details/architecture/), [issue 95](https://github.com/vinimdocarmo/quackfs/issues/95#issuecomment-8288732185)).
- Quack server state is in-process: listen socket, tokens in memory unless persisted as a secret, `quack_connection_id` map, server-side DuckDB connections, leases, and result caches ([`quack_server.hpp`](https://github.com/duckdb/duckdb-quack/blob/3bc63c01f80a13d57ca02a721dd13908c1d934c1/src/include/quack_server.hpp)).
- Issue 100: after Container stop, every tab is told its SQL session ended. Temporary tables, settings, and open transactions are gone. An interrupted statement is not replayed. The next SQL request starts the Container, remounts, and opens fresh connections ([issue 100](https://github.com/vinimdocarmo/quackfs/issues/100#issuecomment-8291184411)).
- A Quack server inside that Container would lose the same in-process session state on sleep or restart. Clients would need a new handshake. Unpublished WAL File durability across sleep remains on [Choose the Cloudflare durability and restart contract](https://github.com/vinimdocarmo/quackfs/issues/101).
- `quack_enable_reconnects` defaults to false. When enabled, the server caches the last result until the client acknowledges it ([reference](https://duckdb.org/docs/2.0/quack/reference)). That cache is also in-process.

### 8.6 Without the Container

Workers, Durable Objects, and DuckDB-Wasm do not host the documented native `quack_serve` process (section 2). Dropping the Container is already a map #93 redesign for native DuckDB, FUSE, POSIX WAL Files, and locks ([containerless research](https://github.com/vinimdocarmo/quackfs/blob/research/containerless-cloudflare/docs/containerless-cloudflare-workspace.md)). Quack does not remove those requirements for a writable native Database File.

## 9. Unresolved questions

These are gaps in primary sources or unrun checks. They are not decisions.

- Whether Worker or Durable Object `fetch` to a Container port preserves Quack keep-alive, streaming, and long `FETCH` gaps.
- Whether a Blood `libduckdb` 2.0.1 process in the planned Container image can `LOAD` the published `linux_amd64` `quack` binary and bind `quack_serve` on localhost.
- Exact rollback of an open Quack transaction on lease expiry or Container death; DuckDB connection close is the documented rule, not a QuackFS mount test.
- Whether `enable_external_access = false` blocks `INSTALL quack` after the Database File is already open.
- Wasm Quack **server** support: undocumented.
- HTTP/2 versus HTTP/1.1 on the actual Container hop: FAQ says HTTP/2.0; reverse-proxy recipes use HTTP/1.1 to localhost.
- Content-type string: overview `application/duckdb` versus source/log `application/vnd.duckdb`.

## Sources

- DuckDB Quack overview, reference, security, reverse proxy, deployment, Wasm setup, troubleshooting, core extension, FAQ: https://duckdb.org/docs/2.0/quack/overview and linked pages; https://duckdb.org/quack/faq
- DuckDB 2.0 CLI, C API, concurrency, CHECKPOINT, SET, configuration, files, storage, extensions, Wasm, securing: https://duckdb.org/docs/2.0/
- Announcements: https://duckdb.org/2026/05/12/quack-remote-protocol, https://duckdb.org/2026/10/21/announcing-duckdb-200.html, https://duckdb.org/2026/11/20/announcing-duckdb-201.html
- duckdb-quack at `3bc63c01f80a13d57ca02a721dd13908c1d934c1`
- DuckDB v2.0.1 source: `local_file_system.cpp`, `storage_manager.cpp`, `storage_manager.hpp`, `config.hpp`, `settings.json`, `connection.cpp`, `quack.cmake`
- Cloudflare Workers, Durable Objects, Containers docs cited above
- QuackFS map #93, issues 95, 99, 100, 107, 108; `GLOSSARY.md`; ADR 0001; containerless research note on `research/containerless-cloudflare`
