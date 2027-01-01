# Cloudflare metadata primitives audit for QuackFS

Research ticket: “Audit Cloudflare metadata primitives for QuackFS” (child of the Personal QuackFS SQL Workspace map).

This note reports facts and trade-offs only; it does **not** choose a metadata database.

**Pinned context**

- QuackFS `origin/main` at `cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e` (Blood cutover; toolchain `0.0.30`).
- Blood packages pinned by [`blood/package.lock`](https://github.com/vinimdocarmo/quackfs/blob/cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e/blood/package.lock) at commit `c28f09053cb2fdabfd3bd6ee6aa8222ad3614309`.
- Cloudflare docs were read as Markdown on 2027-01-01; page `dateModified` values are noted where they differ materially.

---

## 1. What the existing Blood metadata layer requires

### 1.1 PostgreSQL schema

[`db/schema.sql`](https://github.com/vinimdocarmo/quackfs/blob/cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e/db/schema.sql) defines:

- `database_files` (`id BIGSERIAL`, `name TEXT UNIQUE`).
- `version_tags` (`id BIGSERIAL`, `tag`, `created_at`); `tag` is indexed, not globally unique. Version Tags are file-scoped through joins with `snapshot_layers` and `layer_references`.
- `snapshot_layers` (`id BIGSERIAL`, `version_tag_id BIGINT NOT NULL UNIQUE REFERENCES version_tags(id)`, `object_key VARCHAR(255)`).
- `layer_references` (`database_file_id`, `snapshot_layer_id`, composite primary key).
- `chunks` (`id BIGSERIAL`, `snapshot_layer_id`, `snapshot_layer_range INT8RANGE`, `database_file_range INT8RANGE`, `created_at`) with PostgreSQL exclusion constraint `EXCLUDE USING GIST (snapshot_layer_id WITH =, snapshot_layer_range WITH &&)` and a GiST index on `(snapshot_layer_id, database_file_range)`.
- `heads` (`database_file_id BIGINT NOT NULL REFERENCES database_files(id)`, `version_tag_id`, `created_at`, `UNIQUE (database_file_id)`).
- `reservations` (`reservation_id UUID PRIMARY KEY`, `database_file_id`, `request_key`, `candidate_sha256 BYTEA` with length check, `UNIQUE (database_file_id, request_key, candidate_sha256)`).
- `wal_generations` (`database_file_id BIGINT PRIMARY KEY`, nullable `wal_sha256 BYTEA`, `candidate_sha256`, `snapshot_layer_id`, `version_tag_id`, cascading FKs).

PostgreSQL-specific constructs in that schema and the queries in [`blood/packages/metadata/metadata.blood`](https://github.com/vinimdocarmo/quackfs/blob/cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e/blood/packages/metadata/metadata.blood) and [`checkpoint.blood`](https://github.com/vinimdocarmo/quackfs/blob/cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e/blood/packages/metadata/checkpoint.blood) include:

- `CREATE EXTENSION btree_gist` and `EXCLUDE USING GIST`; GiST range operators (`&&`, `isempty`, `UPPER(...)::BIGINT`); `INT8RANGE` values formatted/parsed as intervals.
- `BIGSERIAL`, `BYTEA`, `UUID`, `TIMESTAMP`, `ON CONFLICT (...) DO UPDATE`, `RETURNING`, `NULLIF($5::BYTEA, ''::BYTEA)` and `?`-less positional `$N` parameters.
- Server-side transaction-scoped advisory locks:
  - `pg_advisory_xact_lock($1::BIGINT)` keyed by Database File ID (`qpg.Tx.advisory_xact_lock_i64`).
  - `pg_advisory_xact_lock($1::integer, hashtext($2))` with namespace `0x57414c` for WAL Head serialization (`qpg.Tx.advisory_xact_lock_2i`).

### 1.2 Transaction, lock and serialization model

[`blood/packages/pg/pg.blood`](https://github.com/vinimdocarmo/quackfs/blob/cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e/blood/packages/pg/pg.blood) provides:

- `Pool.read_write_tx`: `BEGIN ISOLATION LEVEL READ COMMITTED`.
- `Pool.read_tx`: `BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY`.
- An explicit transaction-bound `qpg.Tx` holding one checked-out pool lease for the whole transaction; rollback is deferred and ignores cancellation so the lock is held through rollback.
- Pool default `max_size = 10`, `acquire_timeout_ms = 5_000`; PostgreSQL startup options can set `statement_timeout` and `lock_timeout` (both unset by default in production).

[`blood/packages/storage/storage.blood`](https://github.com/vinimdocarmo/quackfs/blob/cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e/blood/packages/storage/storage.blood) adds an in-process `Coordinator` semaphore per Database File. It linearizes operations on one file inside one Blood process; different files proceed concurrently. `read_file` and `size_of` hold that local gate across the read transaction and object fetch. This is a process-local gate; cross-process coordination comes from the PostgreSQL advisory locks.

[ADR 0001](https://github.com/vinimdocarmo/quackfs/blob/cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e/docs/adr/0001-snapshot-commit-module-contract.md) records that Snapshot Commit is single-threaded per Database File coordinator, the upload runs inside the Snapshot Commit transaction under the advisory lock, and moving upload outside the transaction/lock requires a separate correctness proof.

### 1.3 Snapshot Commit, Reservation identity and restart/reconciliation

[`blood/packages/snapshotcommit/snapshotcommit.blood`](https://github.com/vinimdocarmo/quackfs/blob/cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e/blood/packages/snapshotcommit/snapshotcommit.blood):

1. `Writer.attempt` opens a `READ COMMITTED` transaction and takes the Database File advisory lock via `reconcile_locked`.
2. It reconciles an in-memory **Uncertain Commit** by looking up the Snapshot Layer for that Version Tag and comparing Snapshot Layer ID.
3. For WAL **Checkpoints**, it checks persisted `wal_generations` (`find_wal_generation`) and if `WalGeneration.matches(digest, fingerprint)` returns the prior Snapshot Commit instead of publishing again.
4. It checks the Head (`check_head`), then checks whether the file-scoped Version Tag exists (`find_version_tag_id`); duplicate tags fail `Conflict`.
5. **Reservation phase**: if the Candidate has data and no matching Reservation exists for `(database_file_id, request_key, candidate_sha256)`, it inserts a Reservation with a fresh UUID and commits the Reservation transaction (`.Reservation`) **before** upload. `request_key` is `"wal"` for WAL Checkpoints or `"version_tag:<tag>"` for named ones. A retry with the same key/digest reuses the existing `reservation_id`.
6. **Snapshot phase**: in a second transaction it inserts Version Tag and Snapshot Layer with object key `snapshot_layers/<reservation_id>` (or empty key when there is no data/has-data check bypasses reservation), calls `objectstore.ObjectStore.put_object(key, data)` **inside** the transaction and advisory lock, then adds the Layer Reference, rebases gap chunks against `visible_chunks`, inserts chunks, deletes the Reservation, and records `wal_generations` for WAL Checkpoints, then commits.
7. If the Snapshot-phase commit fails, `Writer` records an in-memory `UncertainCommit` and reports an error. Reconciliation on the next attempt under the lock resolves whether the Snapshot Commit landed. A process restart loses the in-memory `UncertainCommit`, but persisted `wal_generations`, Reservations, Layer References, and version-tag/layer joins remain; WAL replay reuses the persisted generation, and retry upload reuse relies on the Reservation row and deterministic `snapshot_layers/<reservation_id>` key. The parity `lost-replies`, `reservation-reuse`, and restart-handoff scenarios exercise these properties ([`tests/parity/write_slice.py`](https://github.com/vinimdocarmo/quackfs/blob/cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e/tests/parity/write_slice.py)).

### 1.4 Head, history, fork lineage and WAL locking

[`blood/packages/storage/snapshots.blood`](https://github.com/vinimdocarmo/quackfs/blob/cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e/blood/packages/storage/snapshots.blood):

- `get_snapshot_history` reads Database File ID, ordered Version Tags, and Head Version Tag from **one `REPEATABLE READ READ ONLY` transaction**, so a concurrent commit/Head change cannot produce a mixed history/Head result.
- `set_head` takes the WAL Head advisory lock (`0x57414c`, filename) **then** the Database File advisory lock, resolves the Version Tag for that file, and upserts `heads` (`ON CONFLICT (database_file_id) DO UPDATE`). `delete_head` takes the Database File advisory lock.
- `clone_database_file` creates the target `database_files` row and copies `layer_references` for the source up to the explicit Version Tag's Snapshot Layer in one `READ COMMITTED` transaction; it touches neither object storage nor active layers nor WAL files. The target shares the source's Snapshot Layers by reference.

[`blood/packages/storage/checkpoint.blood`](https://github.com/vinimdocarmo/quackfs/blob/cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e/blood/packages/storage/checkpoint.blood):

- `with_writable_wal` begins a read-write transaction, takes only the WAL Head advisory lock, checks the Head, runs the local WAL filesystem mutation inside the still-open transaction, and rolls back/releases in a deferred cleanup. The lock is deliberately held across the local mutation (tested in `WAL cancellation holds the PostgreSQL Head lock through the local mutation and rollback`).

### 1.5 Minimum semantics a Cloudflare primitive must provide or deliberately substitute

- **Multi-statement atomic transactions**, including committing a Reservation before upload, and atomic Snapshot-phase writes across Version Tag, Snapshot Layer, Layer Reference, Chunks, Reservation deletion and `wal_generations`.
- **Cross-request/process mutual exclusion or serialization per Database File and per WAL Head**, kept across an external object upload and across a local filesystem WAL mutation (or a redesign with a proven equivalent).
- **Consistent read view** for history + Head, and for read paths that read Head/chunks and then fetch objects.
- **Unique identity constraints** for Reservation `(database_file_id, request_key, candidate_sha256)`, UUID reservation ID, Database File name, one Head per file, one Snapshot Layer per Version Tag, and no overlapping snapshot-layer ranges per Snapshot Layer.
- **Durable state across restarts** for WAL generations, Reservations, commits and pending reconciliation. The `UncertainCommit` itself is currently in memory; durability comes from the persisted domain rows plus retry.
- **Atomic fork lineage**: creating target file and copying Layer References in one transaction, without touching object data.
- **Reconciliation hooks** for a lost commit reply / crashed attempt, and for failed WAL unlink retries.

---

## 2. Durable Objects with SQLite storage

Primary references: [SQLite-backed Durable Object Storage API](https://developers.cloudflare.com/durable-objects/api/sqlite-storage-api/), [Limits](https://developers.cloudflare.com/durable-objects/platform/limits/), [Pricing](https://developers.cloudflare.com/durable-objects/platform/pricing/), [Lifecycle](https://developers.cloudflare.com/durable-objects/concepts/durable-object-lifecycle/), [Rules of Durable Objects](https://developers.cloudflare.com/durable-objects/best-practices/rules-of-durable-objects/), [Alarms](https://developers.cloudflare.com/durable-objects/api/alarms/), [WebSockets](https://developers.cloudflare.com/durable-objects/best-practices/websockets/), [Data location](https://developers.cloudflare.com/durable-objects/reference/data-location/), [Automatic retries](https://developers.cloudflare.com/durable-objects/best-practices/automatic-retries/), [Connection to Workers bindings](https://developers.cloudflare.com/containers/configuration/workers-connections/), [Outbound traffic](https://developers.cloudflare.com/containers/configuration/outbound-traffic/).

### 2.1 Storage, transactions and SQL API

- Each Durable Object has a private, transactional, strongly consistent attached storage; storage is private to the unique instance and cannot be accessed by other objects ([Storage API](https://developers.cloudflare.com/durable-objects/api/sqlite-storage-api/)).
- `ctx.storage.sql.exec(query, ...bindings)` executes SQL with `?` placeholders. Multiple semicolon-separated statements can be in one `query`; bindings apply only to the last statement and the returned cursor is for the last statement. It returns a `SqlStorageCursor` with object/raw iteration, `.toArray()`, `.one()`, `columnNames`, `rowsRead`, `rowsWritten`, `databaseSize` ([SQL API](https://developers.cloudflare.com/durable-objects/api/sqlite-storage-api/)).
- `PRAGMA user_version` is **not supported**; schema versioning must use a table or KV storage.
- `sql.exec()` **cannot execute** `BEGIN`, `COMMIT`, `SAVEPOINT`, etc. Use `ctx.storage.transactionSync(callback)` or `ctx.storage.transaction(callback)`.
  - `transactionSync(callback)` invokes a callback in a transaction, rolls back if it throws, and **requires a synchronous callback** (not `async`, no Promise, synchronous storage operations only; intended for `sql.exec`).
  - For SQLite-backed DOs, the `transaction()` `txn` object is documented as obsolete: operations directly on `ctx.storage`, including `sql.exec()`, are considered part of the transaction where applicable. Writes with no intervening `await` are automatically coalesced/submitted atomically; output gates hold responses until pending storage writes complete; input gates block new events during synchronous execution or storage operations, while awaiting non-storage I/O (e.g. `fetch()` / R2) lets other requests interleave ([SQL transactions](https://developers.cloudflare.com/durable-objects/api/sqlite-storage-api/), [Input/output gates](https://developers.cloudflare.com/durable-objects/best-practices/rules-of-durable-objects/)).
- A cursor held across an `await` is **not** a stable snapshot and may observe later inserts/updates/deletes, including writes from a later implicit transaction that has not committed ([SQL API](https://developers.cloudflare.com/durable-objects/api/sqlite-storage-api/)).
- SQLite extensions documented as supported: FTS5, JSON, math functions. The docs link to workerd's supported-function list.
- `ctx.storage.sql` is only available on classes with the SQLite storage backend. New namespaces should use `new_sqlite_classes`; existing KV-backed namespaces remain for legacy accounts only.
- `ctx.storage.kv` / key-value methods on SQLite-backed DOs store data in a hidden `__cf_kv` table; KV `put`/`delete` accept up to 128 keys at a time; each storage method is implicitly transactional for its own key/value operations ([Storage API](https://developers.cloudflare.com/durable-objects/api/sqlite-storage-api/)).

### 2.2 Concurrency, serialization and lifecycle

- Each Durable Object is single-threaded and globally unique per ID. It processes events single-threaded, but async handlers can interleave at `await` on non-storage I/O; input and output gates protect storage races. The docs explicitly describe single-threaded execution and storage serialization as limiting throughput for one object ([What are Durable Objects / Limits FAQ](https://developers.cloudflare.com/durable-objects/platform/limits/), [Rules](https://developers.cloudflare.com/durable-objects/best-practices/rules-of-durable-objects/)).
- A single object has a soft limit of **1,000 requests/second**; excess requests are queued and eventually fail with an “overloaded” error. Many independent objects scale horizontally ([Limits FAQ](https://developers.cloudflare.com/durable-objects/platform/limits/)).
- Object location is fixed after creation (dynamic relocation is “planned”); an optional `locationHint` (`wnam`, `enam`, `sam`, `weur`, `eeur`, `apac`, `apac-ne`, `apac-se`, `oc`, `afr`, `me`) is best effort. Jurisdictions `eu`, `us`, `fedramp` restrict where the object runs/persists ([Data location](https://developers.cloudflare.com/durable-objects/reference/data-location/)).
- In-memory state is discarded on hibernation/eviction/crash/code update. Objects can be evicted after 70–140 seconds of inactivity when non-hibernateable; hibernateable objects may hibernate after 10 seconds of inactivity. There are no reliable shutdown hooks; writes must be persisted incrementally ([Lifecycle](https://developers.cloudflare.com/durable-objects/concepts/durable-object-lifecycle/)).
- During shutdown, in-flight HTTP/RPC requests that access storage are stopped immediately and return an error; requests not accessing storage may finish. This is compatible with QuackFS's “reconcile after ambiguous commit” pattern only if the protocol handles the storage-access error as an uncertain outcome and persists/reconciles it.
- Code updates: default deferred code-update strategy has `max_delay` 300 seconds; deferral is best effort and objects can reset earlier ([Accessing storage](https://developers.cloudflare.com/durable-objects/best-practices/access-durable-objects-storage/)).
- Known issues: global uniqueness is enforced on event start and storage access; if an event does not access storage, it may finish after another instance superseded it. Software updates can replace an object. `wrangler dev` documented as having read access but keeping DO writes in memory and not affecting persistent data unless `script_name` is explicit; local alarm methods may fail after hot reload ([Known issues](https://developers.cloudflare.com/durable-objects/platform/known-issues/)).
- Point-in-time recovery API can restore the entire embedded SQLite database to a point in the past **30 days**; not available in local development ([SQL API](https://developers.cloudflare.com/durable-objects/api/sqlite-storage-api/)).

### 2.3 SQLite-backed DO limits and billing

From [Limits](https://developers.cloudflare.com/durable-objects/platform/limits/) (page `dateModified: 2026-12-22`):

| Item | Limit |
|---|---|
| Objects | Unlimited within account/class |
| DO classes per account | 500 Paid / 100 Free |
| Storage per account | Unlimited Paid / 5 GB Free |
| Storage per Durable Object | 10 GB (table); FAQ states 10 GB Paid / 1 GB Free |
| Maximum columns per table | 100 |
| Maximum rows per table | Unlimited (bounded by storage) |
| Max string, BLOB, or table row | 8 MB |
| Max SQL statement length | 100 KB |
| Max bound params per query | 100 |
| Max arguments per SQL function | 32 |
| Max `LIKE`/`GLOB` pattern | 50 bytes |
| Key+value (KV API) | 8 MB combined on SQLite backend |
| WebSocket received message | 32 MiB |
| CPU per request | 30 s default, configurable to 5 min active CPU |
| Simultaneous outgoing connections/request | 6 |
| Outbound HTTP request body | 100 MiB default |
| Alarm handler wall time | 15 min |

When a SQLite-backed DO is full, writes fail with `database or disk is full: SQLITE_FULL`; reads and deletes continue to work ([Limits](https://developers.cloudflare.com/durable-objects/platform/limits/)).

Billing from [Pricing](https://developers.cloudflare.com/durable-objects/platform/pricing/) (page `dateModified` not shown in fetched copy):

- Workers Free: requests 100,000/day; duration 13,000 GB-s/day; rows read 5M/day; rows written 100,000/day; SQL stored data 5 GB total. If account exceeds daily rows read/written, SQLite-backed objects in the account cannot start until reset.
- Workers Paid: requests 1M/month included + $0.15/million; duration 400,000 GB-s/month included + $12.50/million GB-s; rows read first 25 billion/month included + $0.001/million rows; rows written first 50M/month included + $1.00/million rows; SQL stored data first 5 GB-month included + $0.20/GB-month.
- Each RPC method call on a DO stub is one billed request; each `setAlarm()` is billed as one row written; deletes count as rows written; duration is billed for 128 MB allocated while active/non-hibernateable.
- SQL query pricing/limits are intended to be identical between D1 and SQLite in DOs ([Choose a storage product](https://developers.cloudflare.com/workers/platform/storage-options/)).

### 2.4 Alarms, WebSockets/hibernation, and RPC

**Alarms** ([Alarms](https://developers.cloudflare.com/durable-objects/api/alarms/), page `dateModified: 2026-12-22`):

- Each DO has at most one alarm at a time; `setAlarm()` overrides an existing alarm. Alarms can be set at millisecond granularity but can be delayed by up to a minute due to maintenance/failover.
- Guaranteed **at-least-once** execution; retried automatically on uncaught exception with exponential backoff starting at 2 seconds, up to 6 retries for the most recent `setAlarm()` call. `alarmInfo` gives `retryCount`, `isRetry`, `scheduledTime`. Only one `alarm()` runs at a time per object; an unexpected termination may re-instantiate the handler on another machine and rerun from the beginning. Alarms can fire more than once, so handlers must be idempotent.
- Alarm handler wall time 15 minutes. `setAlarm` costs one row written. A durable alarm can drive reservation cleanup/reconciliation/GC work; it is not a transaction and does not itself prevent duplicate handler runs.

**WebSockets + hibernation** ([WebSockets](https://developers.cloudflare.com/durable-objects/best-practices/websockets/)):

- DOs can serve “thousands of clients per instance” (doc wording); WebSocket message size limit is 32 MiB received.
- Hibernation WebSocket API lets the object leave memory while clients remain connected; `serializeAttachment` persists per-connection metadata across hibernation, with a maximum serialized size of **16,384 bytes**. Attachments are lost when the connection closes.
- Hibernation criteria require no timers, no pending `waitUntil`, no open outbound connections, no standard WebSocket API, no in-flight request/event; after 10 seconds idle the runtime may hibernate. Alarms, incoming requests, and timers prevent hibernation.
- Only server-side WebSockets hibernate; outgoing WebSockets do not. An open outbound WebSocket prevents eviction for up to 15 minutes.
- Hibernation discards in-memory state; constructor runs again and state must be reloaded from storage. For QuackFS, WebSocket connection-local state (active writer gate, uncertain commit) would not survive hibernation; it must be reconstructed from durable rows.

**RPC** ([Workers RPC](https://developers.cloudflare.com/workers/runtime-apis/rpc/), page `dateModified: 2026-12-11`; [Automatic retries](https://developers.cloudflare.com/durable-objects/best-practices/automatic-retries/)):

- Workers RPC is JavaScript-native between Workers and Durable Objects on the same Cloudflare account via bindings/stubs. Structured-cloneable values, functions/stubs, `RpcTarget` classes, streams, Request/Response are supported; application classes must extend `RpcTarget`.
- Maximum serialized RPC limit is **32 MiB**; larger data should use `ReadableStream` (byte-oriented streams) or HTTP streaming.
- Runtime retries failed stub `fetch()`/RPC calls when errors have `.retryable` and either the request never reached the DO or the connection dropped with unknown delivery: default up to **5 attempts total**, no retry starts more than **10 seconds** after the initial call, configurable per stub (`maxRetries` 0–10, `timeoutMs` 500–60,000). It does **not** retry errors thrown by DO code, HTTP 500 responses, or `.overloaded` errors. Unless a method is marked `retryable()`, the DO rejects a retry whose first attempt may have reached it, so a method never runs twice from runtime retry by default. QuackFS's idempotent protocol is still needed for its own retry semantics.

### 2.5 How a Blood process in a Container reaches a DO

- Durable Objects are documented as **Workers-only access**; D1 is the managed database product with an external HTTP API ([Choose a storage product](https://developers.cloudflare.com/workers/platform/storage-options/)).
- Containers reach Workers bindings (KV, R2, **D1, Durable Objects**, etc.) through **outbound intercepts**: the container makes a plain HTTP request to a virtual hostname (e.g. `http://my.kv/...`), and a `WorkerEntrypoint` in the Worker resolves it using `this.env` bindings ([Connect to Workers and Bindings](https://developers.cloudflare.com/containers/configuration/workers-connections/), page `dateModified: 2026-12-03`).
- The DO registers intercepts via `ctx.container.interceptOutboundHttp()` / `interceptOutboundHttps()` with `ctx.exports.<Entrypoint>`; intercepts last until the container stops and must be registered each time the container starts; `ctx.exports` requires compatibility date `2025-11-17` or later (or `enable_ctx_exports`).
- Per-instance values such as the DO ID are passed in `props`; the `WorkerEntrypoint` can call `this.env.MY_DURABLE_OBJECT.idFromString(...).get(id)` and invoke DO RPC methods or `fetch()`.
- Outbound handlers run in the Workers runtime on the **same machine as the container** (doc wording) and can hold secrets that the container never sees; internal HTTP between container and handler stays on that machine. Auth/authorization can be enforced in the `WorkerEntrypoint` via `props.containerId` or lookup in KV/DB; no SDK or client library is needed inside the container.
- `enableInternet: false` blocks public Internet and non-intercepted traffic; only HTTP/HTTPS can be intercepted; non-HTTP traffic is denied; DNS lookups only resolve intercepted hostnames ([Outbound traffic](https://developers.cloudflare.com/containers/configuration/outbound-traffic/)). HTTPS interception requires the container to trust `/etc/cloudflare/certs/cloudflare-containers-ca.crt`; maximum **128 intercept entries** per container.
- Placement: with the `durable_object` scheduling policy, Cloudflare picks the container location based on request routing, capacity and images; the Container and its associated DO are **not guaranteed to run in the same location**, and a stopped container may restart elsewhere. Requests to a running container continue to reach that instance ([Placement](https://developers.cloudflare.com/containers/concepts/placement/)).
- Latency/failure path: Container Blood → local HTTP virtual host → WorkerEntrypoint on same machine → Workers RPC/HTTP to DO at the DO's fixed location → DO SQLite. DO docs state latency increases when requests must be forwarded to the data center where the DO lives; no fixed RTT is guaranteed ([Data location](https://developers.cloudflare.com/durable-objects/reference/data-location/)). DO overload returns an overloaded error; sweep failures can stop in-flight storage-accessing requests; DO code updates/evictions reset objects; RPC has 32 MiB serialized cap and optional automatic retries (above).
- The Container itself has cold starts “often in the 1–3 second range” depending on image and code; disk is ephemeral and a fresh disk is used after sleep/restart; no fixed max runtime, and host/VM events can stop active containers ([Containers FAQ](https://developers.cloudflare.com/containers/faq/), page `dateModified: 2026-12-03`). Workers Paid includes 25 GiB-hours memory, 375 vCPU-minutes, 200 GB-hours disk/month, then per-usage rates; egress charged; Workers and DO billing apply in addition ([Containers Pricing](https://developers.cloudflare.com/containers/platform/pricing/)).

### 2.6 Granularity: one DO per Database File vs per workspace vs both

Trade-offs against QuackFS semantics (no selection):

**One DO per Database File**

- Pros (factual fit):
  - DO single-threaded serialization matches the existing per-Database-File coordinator/advisory lock boundary.
  - Reservations, WAL generations, history+Head reads, chunks and Version Tags for one file live in one object and can be updated in one `transactionSync` callback.
  - Independent files scale across separate DOs; one file's CPU/storage/throughput does not block others.
  - Allocation and request distribution: one object per file, storage limit 10 GB per object (Paid).
- Seams/costs:
  - Cross-file metadata (`database_files` registry, global name uniqueness, listing all Database Files, `clone_database_file` spanning source and target, GC/reclamation queue across files) cannot be a single SQLite transaction across two DOs. A workspace-level coordinator DO or a redesign is needed; cross-DO operations are not atomic transactions.
  - Fork lineage copies Layer References from source to target: source and target DOs would require a cross-object protocol (or keeping lineage in a shared coordinator), because other objects cannot access a DO's private storage.
  - A global "one snapshot layer/version" identity may span DOs through clone references; verifying/updating shared layer metadata across objects is cross-object coordination.
  - More DO RPC calls per logical operation (registry plus file object); each RPC method call is billed.
  - Object location is permanent per object; many objects may land in different locations; no co-location guarantee with the Container.

**One DO per workspace**

- Pros (factual fit):
  - All metadata tables (files, tags, layers, refs, chunks, heads, reservations, wal_generations, lineage) in one private SQLite DB; clone/file creation + Layer Reference copy is a single local transaction; workspace-wide uniqueness/listing is natural.
  - One object to target from the Worker/Container; one location/jurisdiction; one alarm scheduler; one place for reconciliation and GC queue.
  - For a single personal workspace, total metadata size and request rate likely stay within one object's 10 GB storage and 1,000 req/s soft limit; the single object's single-threaded execution serializes all files, which matches correctness but not per-file parallelism.
- Seams/costs:
  - All database files share one single-threaded object and one bottleneck; a long operation (or `blockConcurrencyWhile` across I/O) blocks or limits all files.
  - 10 GB per-object storage cap applies to the whole workspace; D1 has a similar 10 GB database cap.
  - An upload/fetch inside the snapshot transaction cannot hold a SQLite transaction across async R2/object I/O via `transactionSync` (sync-only). Holding serialization across upload requires object-level pattern (e.g. explicit per-file operation state/queue, optimistic versioning, `blockConcurrencyWhile` — documented as an anti-pattern across I/O, or moving upload outside transaction and relying on Reservation/Reconciliation).
  - DO CPU limit (30 s default) and per-request wall time matter if serializing many files' work in one object; alarms have 15 min wall time.

**Both (workspace DO + per-file DOs)**

- Allows per-file serialization and workspace-wide coordination, but introduces a two-level system: cross-DO fork/clone, global uniqueness, listing, reconciliation and GC require coordination protocols across objects; metadata may be split between workspace registry and file objects; more RPC hopping/billing and failure modes; layer identity across cloned files spans file DOs unless canonical layer records live in the workspace DO. Data consistency across DOs is not transactional.

### 2.7 Effects on QuackFS invariants

- **Transactions**: `transactionSync` can perform multi-statement SQL atomically but cannot span an async R2 upload or a local WAL filesystem mutation. QuackFS currently relies on the Snapshot Commit transaction + advisory lock spanning `put_object`, and `with_writable_wal` holding the WAL advisory lock across a local filesystem mutation. A DO design must either keep external effects outside the SQLite transaction with a durable protocol (Reservation + Uncertain Commit + Reconciliation already exist in QuackFS, but the existing proof explicitly puts upload inside the tx/lock per ADR 0001) or serialize external I/O through DO event gating without holding a SQL transaction.
- **Advisory locks**: transaction-scoped advisory locks are PostgreSQL-specific. Within one DO, single-threaded serialization + storage transaction replaces single-object locking; but it does not lock across multiple DOs and it does not span local WAL filesystem mutations. If Container-side Blood process holds local per-file coordinator gates and Worker/DO is another process, serialization must be in one place (DO) or designed as leases/versions; DO cannot see Blood's local semaphore.
- **Consistent history + Head reads**: inside one DO, a single synchronous `transactionSync` or one RPC handler that reads Version Tags and Head in the same event cannot interleave with another storage operation, giving a consistent view for one object (and input gates/storage serialization apply). Read paths that fetch R2 objects: a SQL transaction cannot include the R2 fetch; alternatives are snapshotting Head/chunk metadata then fetching objects (objects immutable), or accepting interleaving with optimistic checks.
- **Fork lineage**: one workspace DO keeps target creation + Layer Reference copy atomic; per-file DOs require a cross-DO protocol and cannot make it a single SQLite transaction. Version Tag uniqueness is currently file-scoped through joins, not a global `version_tags.tag UNIQUE`; that rule would need to be enforced in whichever object owns the tables.
- **Pending Publish identity**: Reservation `(database_file_id, request_key, candidate_sha256)` unique constraint + UUID + deterministic object key can be implemented in SQLite with `UNIQUE`, `PRIMARY KEY` and a UUID generated by Blood/Worker. If per-file DO, this stays inside one file object; if both, reservation may be split from object upload. Because object store writes are outside SQLite, idempotent retry/reconciliation and Reservation rows remain necessary.
- **Uncertain Commit/reconciliation**: DO failover/eviction loses in-memory Writer state; the same rule as Postgres applies — derive recovery from persisted rows (WAL generation, version tag/layer, Reservation). DO alarms could later drive reconciliation, but alarms are at-least-once and may be retried up to 6 times; a handler must be idempotent and reschedule itself for indefinite retry. No shutdown hook means cleanup cannot rely on process exit.
- **Restart behavior**: DO restarts lose memory, keep SQLite; input/output gates and single-threaded execution do not persist anything extra. Local WAL files live in the Container and are lost on Container restart/placement change unless on R2/FUSE; local disk is ephemeral.

---

## 3. D1

Primary references: [D1 Limits](https://developers.cloudflare.com/d1/platform/limits/), [D1 Pricing](https://developers.cloudflare.com/d1/platform/pricing/), [D1 SQL statements](https://developers.cloudflare.com/d1/sql-api/sql-statements/), [D1 Database binding](https://developers.cloudflare.com/d1/worker-api/d1-database/), [Prepared statements](https://developers.cloudflare.com/d1/worker-api/prepared-statements/), [Query a database](https://developers.cloudflare.com/d1/best-practices/query-d1/), [Retry queries](https://developers.cloudflare.com/d1/best-practices/retry-queries/), [Global read replication](https://developers.cloudflare.com/d1/best-practices/read-replication/), [Local development](https://developers.cloudflare.com/d1/best-practices/local-development/), [Foreign keys](https://developers.cloudflare.com/d1/sql-api/foreign-keys/), [Import/export](https://developers.cloudflare.com/d1/best-practices/import-export-data/).

### 3.1 SQL semantics and transactions

- D1 is SQLite-based (“compatible with most SQLite's SQL convention”). Supported extensions documented: FTS5, JSON, math functions; it supports a subset of PRAGMAs and `sqlite_master` queries ([SQL statements](https://developers.cloudflare.com/d1/sql-api/sql-statements/), page `dateModified: 2026-12-08`).
- D1 **rejects SQL transaction control statements** (`BEGIN`, `COMMIT`, `END`, `ROLLBACK`, `SAVEPOINT`, `RELEASE`, `ROLLBACK TO`) through both Worker binding and REST API; `prepare()` alone does not execute/reject ([SQL statements](https://developers.cloudflare.com/d1/sql-api/sql-statements/)).
- `env.DB.batch([...])` runs statements in order in one SQLite transaction and commits together; if a statement fails or commit fails, none take effect. D1 manages the transaction; do not include transaction control statements in a batch ([D1 Database](https://developers.cloudflare.com/d1/worker-api/d1-database/)).
- Because D1 has no interactive `BEGIN`/`COMMIT`, read-check-write logic cannot branch on a read inside a transaction. Docs recommend guarded `UPDATE ... WHERE ... RETURNING ...` or moving to SQLite-backed DO `transactionSync()` (which cannot include D1 calls or async operations) ([Query a database](https://developers.cloudflare.com/d1/best-practices/query-d1/)).
- Foreign keys are enforced by default, equivalent to `PRAGMA foreign_keys = on` for every transaction; `PRAGMA defer_foreign_keys` defers until end of current transaction; D1 runs every query in an implicit transaction. `ON DELETE CASCADE` remains active while deferred ([Foreign keys](https://developers.cloudflare.com/d1/sql-api/foreign-keys/)).
- Prepared statements support anonymous `?` and ordered `?NNN` parameters only (named parameters not yet supported); max 100 bound parameters per query, max 100 KB statement length ([Prepared statements](https://developers.cloudflare.com/d1/worker-api/prepared-statements/), [Limits](https://developers.cloudflare.com/d1/platform/limits/)).
- D1 documents SQLite typed semantics but not PostgreSQL features: no `EXCLUDE USING GIST`, no `INT8RANGE`, no `BIGSERIAL`/`BYTEA`/`UUID` types or advisory-lock functions. QuackFS's schema would need SQLite types, range representation (e.g. integer start/end + triggers/checks), application-enforced overlap invariant, and idempotency keys instead of PG-specific constructs. SQLite's `RETURNING`, `ON CONFLICT`, unique constraints, foreign keys, triggers and transactional `batch()` are supported in D1.

### 3.2 D1 limits and billing

From [D1 Limits](https://developers.cloudflare.com/d1/platform/limits/) (page `dateModified: 2026-12-23`):

| Item | Limit |
|---|---|
| Databases per account | Paid: 1,000,000 (first 100,000 included; $0.10/mo each above); Free: 10 |
| Max database size | 10 GB Paid (cannot be increased) / 500 MB Free |
| Max storage per account | 1 TB Paid / 5 GB Free |
| Time Travel (PITR) | 30 days Paid / 7 days Free; 10 restores per 10 min per db |
| Queries per Worker invocation | 10,000 default, configurable up to 10M Paid / 1,000 Free |
| Max columns/table or query result | 100 |
| Max rows/table | Unlimited (bounded by db size) |
| Max string, BLOB, or table row | 2,000,000 bytes (2 MB) |
| Max SQL statement length | 100,000 bytes (100 KB) |
| Max bound params/query | 100 |
| Max SELECT terms in compound statement | 5 |
| Max args/SQL function | 127 |
| Max LIKE/GLOB pattern | 50 bytes |
| Max SQL query duration | 30 seconds |
| Max import (`d1 execute`) | 5 GB |
| Max query result size | 50 MB (effective 2026-11-04) |

Batch limits: per-statement limits apply to each statement inside `db.batch()`; a batch counts as one query against the Worker invocation query limit. Each individual D1 database is inherently single-threaded and processes queries one at a time; throughput is roughly `1/query duration`; excess requests queue then return an overloaded error. Each database is backed by a single Durable Object; with read replication each replica is a separate DO. A Worker invocation can open up to six simultaneous connections to D1 ([Limits FAQ](https://developers.cloudflare.com/d1/platform/limits/)). D1 runs within Workers platform CPU/memory limits.

From [D1 Pricing](https://developers.cloudflare.com/d1/platform/pricing/) (page `dateModified: 2026-10-30`):

- Free: 5M rows read/day; 100,000 rows written/day; 5 GB total storage; 10 databases.
- Paid: first 25 billion rows read/month included + $0.001/M; first 50M rows written/month included + $1.00/M; first 5 GB stored included + $0.75/GB-month; first 100,000 databases included + $0.10 per additional DB/month.
- Indexes add a written row when indexed columns change; DDL may count as mix of rows read/written; no data transfer/egress charges; read replicas do not add storage/compute charges.

### 3.3 Read replication and consistency

[D1 read replication](https://developers.cloudflare.com/d1/best-practices/read-replication/) (page `dateModified: 2026-12-31`):

- Without read replication, all queries route to a primary database instance in one location; latency depends on client proximity. With read replication, asynchronously replicated read-only copies are created in multiple regions; all writes still go to the primary. Without Sessions API, all queries execute only on the primary (even if replication enabled).
- Sessions API (`db.withSession(bookmark | "first-primary" | "first-unconstrained")`) provides **sequential consistency** using bookmarks; a read replica waits until at least as up-to-date as the bookmark. Read-your-own-writes within a session is guaranteed. Replica lag/replica routing otherwise can produce stale reads.
- Sessions API is available only via the D1 Worker binding, **not** via the REST API.
- D1 automatically retries read-only queries up to two more times on retryable error; write retries are the application's responsibility ([Retry queries](https://developers.cloudflare.com/d1/best-practices/retry-queries/)).
- D1 REST API `/query` and `/raw` do **not** support `Idempotency-Key`; D1 may commit a write even if the app times out waiting or aborts the REST request; a dropped connection or 5xx leaves outcome unknown. Docs recommend an `idempotency_key` column with `UNIQUE` + `ON CONFLICT DO NOTHING` + select in one `batch()` (the same pattern QuackFS already uses with Reservations/Candidate digest). D1 binding also does not accept per-query timeout or `AbortSignal`.

### 3.4 External HTTP access, Container access, local Miniflare behavior

- The D1 REST API supports external, non-Worker access via HTTP API; example endpoint:
  `POST https://api.cloudflare.com/client/v4/accounts/$ACCOUNT_ID/d1/database/$DATABASE_ID/query` with `Authorization: Bearer $CLOUDFLARE_API_TOKEN` ([Query a database](https://developers.cloudflare.com/d1/best-practices/query-d1/); [Choose a storage product](https://developers.cloudflare.com/workers/platform/storage-options/)). It is described as primarily a control-plane API that also exposes `/query`; no interactive transactions and no Sessions API via REST.
- A Container-hosted Blood process can reach D1 two ways: (a) call a `WorkerEntrypoint` through an outbound intercept where `env.DB.prepare/batch/withSession` runs in Workers runtime (supports Sessions API, keeps API token/secrets out of the container); or (b) call the D1 REST API over public Internet with a Cloudflare API token (requires `enableInternet: true`, not blocked by intercepts, uses bearer token, no Sessions API, no Idempotency-Key, public API latency/failure modes). Docs describe D1 as typically accessed from Workers, with external HTTP API for non-Worker tooling.
- Local development: D1 local development runs an emulated local D1 database “powered by the same SQLite engine that D1 runs in production”; `wrangler dev` uses local mode by default (Miniflare/workerd) and persists local data in `.wrangler/state` unless configured/persist-to; `cf dev` persists in `.cloudflare/state`; local-only by default with optional remote bindings; `cf d1 raw --local` / migrations `--local` operate on local state. `served_by_region` and `served_by_primary` are `undefined` locally. Miniflare exposes `getD1Database()`; `cf`/Wrangler use the same local engine ([Local development](https://developers.cloudflare.com/d1/best-practices/local-development/)). D1 local sessions/read-replication behavior is not a production replica setup; Sessions API is safe against a database without replication enabled (docs).
- Import/export: SQL text only (raw `.sqlite3` must be converted via `sqlite3 .dump`, stripping `BEGIN`/`COMMIT`); max import 5 GB; export not supported for virtual tables, and a running export blocks other database requests ([Import/export](https://developers.cloudflare.com/d1/best-practices/import-export-data/), page `dateModified: 2026-12-30`).

### 3.5 Effects on QuackFS invariants

- **Transactions/serialization**: D1 is single-threaded per database (one Durable Object) so writes are serialized, but there is no interactive transaction. QuackFS's Reservation commit followed by a Snapshot commit is already two transactions, which fits D1; however the Snapshot phase has data-dependent logic (gap rebase uses `visible_chunks` inside the transaction; Head check; duplicate tag check) and a `batch()` cannot branch on a read between statements. Options (not a choice) include guarded SQL/`INSERT ... SELECT` statements, expressing the Snapshot phase as a fixed batch with SQL-driven checks and unique constraints, accepting optimistic conflict/retry, or moving that logic to a SQLite-backed DO `transactionSync`. The `put_object` inside the transaction cannot be in a D1 transaction at all; it would need a protocol split (QuackFS already has Reservation + Recovery, but ADR 0001 requires separate proof to move upload outside transaction/lock).
- **Advisory locks**: D1 has no advisory locks. Single-threaded DB execution serializes individual statements/batches but does not provide a lock held across network awaits or around a Container-side local WAL mutation. Cross-process/session locking must be represented by rows/leases/optimistic version checks or centralized in a DO object; QuackFS's WAL Head lock held across local filesystem mutation has no D1 equivalent.
- **Consistent history + Head reads**: D1 `batch()` of two reads would run in one SQLite transaction (consistent at that point), but Sessions API applies to a Worker binding session; via REST there is no Sessions API. Without replication all queries go to primary; with replication, sessions/bounding bookmarks are needed for monotonic/consistent reads. Object fetch is external to D1.
- **Fork lineage**: clone = insert target file + copy layer references in one D1 `batch()` transaction; D1 supports that (both statements succeeded/fail together), provided no branching read is needed. Version Tag SQL uniqueness must be designed (D1 schema can add `UNIQUE` constraints; currently tag uniqueness is application-level per file).
- **Pending Publish identity**: `reservations` with UNIQUE `(database_file_id, request_key, candidate_sha256)` and UUID primary key translates directly; `wal_generations` upsert translates to `ON CONFLICT`; idempotency must still handle ambiguous REST/binding timeouts.
- **Restart/reconciliation**: D1 persists across restarts; Workers (binding) and REST callers can see ambiguous write outcomes; Time Travel exists for restoration (30 days Paid), but not a transaction retry mechanism. No alarms on D1 itself; reconciliation would run from Worker alarm/DO alarm/Queue/Workflow or on demand.

---

## 4. Hyperdrive + external PostgreSQL

Primary references: [Hyperdrive overview](https://developers.cloudflare.com/hyperdrive/), [How Hyperdrive works](https://developers.cloudflare.com/hyperdrive/concepts/how-hyperdrive-works/), [Connection lifecycle](https://developers.cloudflare.com/hyperdrive/concepts/connection-lifecycle/), [Query caching](https://developers.cloudflare.com/hyperdrive/concepts/query-caching/), [Limits](https://developers.cloudflare.com/hyperdrive/platform/limits/), [Pricing](https://developers.cloudflare.com/hyperdrive/platform/pricing/), [Connect to PostgreSQL](https://developers.cloudflare.com/hyperdrive/examples/connect-to-postgres/), [Containers outbound traffic](https://developers.cloudflare.com/containers/configuration/outbound-traffic/).

### 4.1 What Hyperdrive provides

- Supports any Postgres or MySQL database, including external providers (AWS/GCP/Azure/Supabase/Neon/PlanetScale, Postgres-compatible CockroachDB/Timescale); Workers application uses existing drivers/ORMs with `env.HYPERDRIVE.connectionString` ([Hyperdrive overview](https://developers.cloudflare.com/hyperdrive/)).
- Features: edge connection setup near Workers, a connection pool placed near origin, and query result caching. Connection setup avoids ~7 round trips (TCP, TLS, auth) from each Worker invocation to the origin.
- Pooling mode is **transaction pooling**: an explicit `BEGIN`/`COMMIT` holds an origin connection for the transaction; `SET` is transaction/query scoped and reset on return; long transactions can exhaust pool; explicit BEGIN/COMMIT supported. Hyperdrive explicitly supports transaction-level advisory locks (`pg_advisory_xact_lock`, `_shared`, `pg_try_...` including two-key `(integer, integer)` overloads) and **does not support session-level advisory locks** (`pg_advisory_lock`, etc.) ([How Hyperdrive works](https://developers.cloudflare.com/hyperdrive/concepts/how-hyperdrive-works/)).
- Query caching is **on by default**: caches non-mutating read query responses; default `max_age = 60s`, `stale_while_revalidate = 15s`, max `max_age = 1h`. Hyperdrive does **not invalidate cached reads on writes**; read-after-write consistency requires a separate cache-disabled Hyperdrive configuration for reads that must be fresh. Volatile/stable functions like `NOW()`, `CURRENT_TIMESTAMP`, `RANDOM()` prevent caching; comments text can affect cache detection ([Query caching](https://developers.cloudflare.com/hyperdrive/concepts/query-caching/)).

### 4.2 Limits, cost and operations

- Hyperdrive limits: max configured databases 10 Free / 100 Paid; initial connection timeout 15s; idle connection timeout 10 min; max origin connections per config ~20 Free / up to 1,500 Paid; max query duration 60s; max cached query response 50 MB ([Limits](https://developers.cloudflare.com/hyperdrive/platform/limits/), page `dateModified: 2026-12-15`).
- Pricing: Hyperdrive is included in Free/Paid Workers plans; Free 100,000 database queries/day (any SELECT/INSERT/UPDATE/DELETE/DDL counts; reset daily UTC); Paid unlimited; connection pooling and query caching included, no egress charges ([Pricing](https://developers.cloudflare.com/hyperdrive/platform/pricing/)).
- The origin database is entirely external: Cloudflare docs link to many providers; PlanetScale Postgres/MySQL can be created/billed via Cloudflare but is still a separate database billed at PlanetScale rates; backups, HA, patching, credentials rotation, region selection, storage limits and connection limits remain the operator's responsibility. This conflicts with the map's stated preference for Cloudflare-native primitives; the map says surface a hard platform constraint as its own decision instead of silently falling back.

### 4.3 Container-hosted Blood and Hyperdrive reality

- Hyperdrive is documented as a Worker binding (`env.HYPERDRIVE.connectionString` consumed by JS drivers inside Workers; Node compatibility required for drivers). Cloudflare's own docs for PostgreSQL from Cloudflare Containers say to connect Django to PostgreSQL using normal PostgreSQL settings **without** Hyperdrive ([Django database setup](https://developers.cloudflare.com/workers/languages/python/packages/django/), surfaced via docs search). A Container does not have a direct `HYPERDRIVE` binding; paths are (a) Container connects directly over TCP/TLS to external Postgres with `pkg/pg`/`sql.pg` (requires `enableInternet: true` because only HTTP/HTTPS outbound intercepts exist; direct TCP is not intercepted), or (b) Container calls a WorkerEntrypoint via outbound intercept and the Worker uses Hyperdrive (metadata operations become Worker RPC/HTTP calls; Blood cannot reuse its local `qpg` transaction code across that boundary directly).
- If Blood in Container connects directly to external Postgres, existing QuackFS `qpg`/`metadata`/`storage`/`snapshotcommit` PostgreSQL code is largely reusable: same schema, READ COMMITTED/REPEATABLE READ READ ONLY transactions, transaction-scoped advisory locks, `RETURNING`, `ON CONFLICT`, `BYTEA`, `INT8RANGE`, GIST exclusion constraint. Required config changes would include real TLS/credentials (current `RuntimeConfig.from_env` hardcodes `SslMode.Disable` and dev defaults) and external schema/ops/backup. `sql.pg` docs warn Blood's cryptography and TLS are early pre-alpha and unaudited and say not to use them in production ([sql README](https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/pkg/sql/README.md)); `pkg/http` carries the same warning.
- Hyperdrive caching is a correctness hazard for QuackFS metadata reads (fresh Head, reconciliation lookup, reservation check) unless cache is disabled for all metadata; cache-disabled Hyperdrive still provides pooling/edge setup. Transaction-level advisory locks are supported by Hyperdrive, matching QuackFS's use of `pg_advisory_xact_lock`; session-level locks would not be.
- Latency: Hyperdrive docs say each sequential query adds ~20–30 ms from a distant region vs 1–3 ms when Worker placement is near the database; bypassing Hyperdrive from a Container means a direct multi-round-trip TCP/TLS/auth setup per connection and network RTT to the database region. Container placement is independent of the database region; no co-location guarantee.

### 4.4 Effects on QuackFS invariants

- External PostgreSQL preserves all existing semantics natively: multi-statement transactions, advisory locks across uploads/local mutations, repeatable-read history+Head snapshot, unique constraints, GIST range exclusion, atomic fork lineage, idempotent Reservation identity, restart/reconciliation behavior. However those guarantees apply only if the Blood process uses real PostgreSQL directly (or equivalent worker proxy), not if metadata logic is reduced to D1/DO SQLite.
- Hyperdrive on the Worker side changes transaction pooling semantics (no session state/session locks; long transactions hold pooled connections; query caching must be disabled for fresh metadata reads). Hyperdrive does not make an external dependency Cloudflare-native or eliminate its operations/cost/regional requirements.
- Pending publish identity remains exactly as current schema/Reservations; snapshot upload still occurs outside PostgreSQL transaction in the sense that S3/R2 is not transactional with Postgres (current design uploads inside transaction/lock to serialize, relies on immutable key + Reservation + Reconciliation).

---

## 5. Other Cloudflare primitives (only where relevant)

- **Workers KV** ([KV Limits](https://developers.cloudflare.com/kv/platform/limits/)): eventually consistent, same-key write 1/s, value 25 MiB, reads may be cached (minimum cacheTtl 30s on reads), REST API subject to API rate limits; no transactions or multi-key atomicity. Not suitable for Head/Reservations/WAL generations consistency; could only hold config/session/read-mostly caches.
- **Queues** ([Queues Limits](https://developers.cloudflare.com/queues/platform/limits/)): at-least-once delivery; message 128 KB; 100 retries; max consumer batch 100; message retention up to 14 days; consumer invocation 15 min; queue throughput 5,000 msg/s; visibility timeout 12h (pull); not a metadata store, but could offload reconciliation/GC jobs with idempotent handlers.
- **Workflows** ([Workflows Limits](https://developers.cloudflare.com/workflows/reference/limits/)): durable multi-step orchestration; max event/step result 1 MiB; max persisted state per instance 100 MB Free / 1 GB Paid; default 10,000 steps (up to 25,000); unlimited wall time per step, CPU 30s default; completed instance retention 3 days Free / 7 days default (up to 30 days) Paid; concurrency limits; not a queryable relational metadata store, but could orchestrate long-running fork/clone/GC/reconciliation with retryable steps.
- **DO KV storage (legacy KV backend and SQLite KV API)**: KV backend only legacy namespaces (no new KV namespaces), key 2 KiB/value 128 KiB, 50 GB/account; SQLite-backed DO KV methods store in hidden `__cf_kv` table with 8 MB key+value and up to 128 keys per put/delete; each method implicitly transactional, no relational queries. Inadequate for joins, ranges, unique multi-row reservations; useful only for simple flags/metrics/counters inside a DO.
- **R2 conditional writes** ([R2 Workers API](https://developers.cloudflare.com/r2/api/workers/workers-api-reference/)): strongly consistent per object; `put`/`get` support `onlyIf` (`etagMatches`/`etagDoesNotMatch` and conditional headers); returns `null` on failed precondition. Useful for no-clobber object identity/immutable Snapshot Layer uploads, but R2 has no multi-object/multi-row transaction; metadata commits/reservation lookup still need SQL storage. R2 is already the object store candidate for Snapshot Layer objects (separate R2 audit).
- **Durable Object PITR / D1 Time Travel**: backups/restore (DO 30 days; D1 30 days Paid / 7 days Free) help operational recovery but do not provide transaction/consistency semantics for live metadata.

---

## 6. Blood support audit (SQLite, SQL, HTTP, RPC)

### 6.1 Blood `pkg/bsqlite` and `pkg/sql/sqlite`

- `pkg/bsqlite` is a pure-Blood SQLite 3 reader, transaction engine and WAL writer with **no `unsafe`/FFI**, requiring caps `[.Clock, .Fs, .Random, .Stdio]` and operating on **local files** (`Database.open`, `open_rw`, `open_writer`); `:memory:` and `sql.sqlite.Memory` are also supported ([bsqlite README](https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/pkg/bsqlite/README.md), [package.blood](https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/pkg/bsqlite/package.blood)).
- Supported SQL includes SELECT/VALUES/WITH (non-recursive), joins, set ops, subqueries, collations BINARY/NOCASE/RTRIM, GLOB, grouping/order/limit, aggregates with FILTER, 11 window functions, JSON1/date-time functions, `json_each`/`json_tree`, `RETURNING`, conflict policies/upserts, foreign keys, `ALTER TABLE`, triggers, views, `VACUUM`/`VACUUM MAIN`. Explicitly unsupported: `WITH RECURSIVE`, RIGHT/FULL/NATURAL joins, REGEXP, MATCH outside non-negated FTS5, custom collations, virtual tables except FTS5 and json_each/json_tree, UTF-16, `VACUUM INTO`/other, `ATTACH`/`DETACH`, `ANALYZE`, `EXPLAIN`, `ORDER BY` inside aggregates, `json_group_array`/`json_group_object`/`json_pretty`/`jsonb_*`, super-journal, general correlated subqueries beyond plain per-row SELECT projections; TEMP objects/trigger restrictions apply ([bsqlite README](https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/pkg/bsqlite/README.md)).
- Transactions: supports `BEGIN/COMMIT/ROLLBACK`, `SAVEPOINT/RELEASE/ROLLBACK TO` up to 64 savepoints; `PRAGMA foreign_keys` defaults OFF per connection and must toggle outside transactions; deferred FK checks run at COMMIT/opening RELEASE/autocommit completion; `RETURNING` writes require checking statement completion (`Done`/reset/finish), not just yielded row.
- Durability/locking: POSIX uses nonblocking `fcntl` open-file-description locks on Linux/macOS; rollback writers exclusive lease, WAL writers share DB/join live `-shm` and take WAL write lock per transaction; contention returns `database is locked`; Windows writers hold exclusive main lock until close. WAL frame limit is 262,144 frames (~1 GiB at 4 KiB pages) per `-wal` generation; exceeding fails `Error.ResourceLimit`. Files must be in a private directory; dirty sidecar/rename checks; closing writable connection checkpoints/removes WAL if no other connection open.
- `sql.sqlite` ([README](https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/pkg/sql/sqlite/README.md)):
  - Layers `Open(path, options)` (WAL, synchronous NORMAL, foreign_keys ON; options `readers`, `busy_ms`) / `Memory` / `MemoryWith` / `OpenBytes`.
  - `sql` typed interface: `sql"..."` bound parameters, `sql.tx`/`tx_write`/`tx_with`/`tx_retry`, nested transactions require `provide { sql.InTx(tx.id()) }`, migrations one at a time, `sql.batch()` (on SQLite **not atomic** unless run inside a transaction).
  - One writer serialized through a FIFO mutex with `busy_ms` default 5000 (fails `Busy` on timeout); optional read-only WAL readers when `readers > 0`; transaction modes Deferred/ReadOnly/Immediate/Exclusive; max bind params 32,766.
  - `sql.sqlite.Open` can lose last commits on power loss unless `Sqlite.pragma_exec("synchronous = FULL")`; `export_bytes` capped at 128 MiB; `sql.sqlite` groups/joins with fixed hash key (untrusted data caution).
  - `TxMode.ReadOnly` maps to SQLite `BEGIN DEFERRED` (SQLite has no `BEGIN READ ONLY`); read-only enforcement needs a reader connection (`readers > 0`) or `sql.ReadOnly` middleware (which does not inspect SQL). `OpenOptions` has no migrations field; use `sql.migrate`/`MemoryWith`/`OpenBytes` or external DDL. Only SQLite and PostgreSQL adapters exist (no MySQL/DuckDB/HTTP SQL driver).
- **Important boundary**: DO SQLite and D1 SQL are executed by Cloudflare's Worker/D1 runtime, not by Blood's `bsqlite`. Cloudflare does not expose DO SQLite or D1 as a local SQLite file for Blood to open. Blood `pkg/bsqlite`/`sql.sqlite` would only be usable for a metadata database stored on a Container's local disk (ephemeral, single-container, not shared with Workers) or an exported/imported SQLite image, not for accessing DO/D1 over the network. Also `bsqlite` and `sql.sqlite` are present at the pinned Blood commit but are **not currently** listed in QuackFS `blood/package.lock` or workspace deps; adding them requires dependency and capability grants (`Fs`, `Clock`, `Random`, `Stdio`; workspace grants).

### 6.2 Existing QuackFS SQL/Postgres support

- QuackFS uses `pkg/sql` + `sql.pg` + `pkg/pg` via local adapter [`blood/packages/pg/pg.blood`](https://github.com/vinimdocarmo/quackfs/blob/cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e/blood/packages/pg/pg.blood) (workspace name `qpg`), with literal SQL queries in `metadata` over explicit `qpg.Tx` handles. It has PG error mapping (unique violation 23505, serialization 40001, exclusion 23P01, timeouts 57014, busy 55P03), pool config, `read_write_tx` READ COMMITTED, `read_tx` REPEATABLE READ READ ONLY, and transaction-scoped advisory lock wrappers.
- Runtime config in [`wiring.blood`](https://github.com/vinimdocarmo/quackfs/blob/cbfee038542d6e7e7bdb56022890dc9d9e3a2c4e/blood/packages/wiring/wiring.blood) reads `POSTGRES_*` env vars and defaults to `sslmode=Disable`; `main.blood` provides `tls.Unaudited`. For a real external PostgreSQL deployment, sslmode/TLS/credentials would need changing; Blood `sql.pg` README warns Blood cryptography/TLS are early pre-alpha and unaudited, not for production. Blood `pkg/tls` is TLS 1.3 only (no TLS 1.2) and offers `tls.awslc` (trusted native AWS-LC static archives over FFI, `allow_ffi: true`, Linux/macOS/Windows x64/arm64) as a separate backend; `tls.Unaudited` is pure-Blood unaudited, and production guidance is to terminate TLS in front of Blood or use an audited native backend. QuackFS does not currently depend on `tls.awslc`.
- Direct PostgreSQL access from a Cloudflare Container is possible over TCP if Internet is enabled; Hyperdrive is a Worker binding, so Blood `qpg` code would need a Worker proxy boundary to use Hyperdrive, or direct Postgres bypassing Hyperdrive.

### 6.3 Blood HTTP/RPC capabilities relevant to Worker/DO/D1 access

- `pkg/http` provides HTTP/1.1 and HTTP/2 clients and servers, HPACK, TLS 1.3 over `pkg/tls`, routing, forms, cookies, HTML, SSE, WebSocket client/upgrade-detach helpers; caps `[.Clock, .Fs, .Net, .Process, .Random, .Scheduler]`; TLS/crypto are explicitly marked early pre-alpha, unaudited, not for production. WebSocket handshakes use `std.crypto` even without TLS ([http README](https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/pkg/http/README.md)).
  - Client: `http.Client.execute(req)` buffers response up to `max_response_bytes` default **8 MiB**; `ClientFetch` per-phase timeouts default 10s connect / 30s headers / 60s total / 30s idle; `Client.Reactor` adds keep-alive pooling, streaming, per-phase timeouts, default max 64 connections per host; defaults refuse cleartext HTTP unless `allow_http: true` and refuse private IPs unless `allow_private_ips: true`; retries helper for idempotent methods on 408/425/429/500/502/503/504. For Container outbound intercept virtual hostnames over plain HTTP, the config would need cleartext/private-address allowance (current S3 adapter opts allow_http/allow_private_ips for loopback/http endpoints).
  - Server: `http.serve` binds `127.0.0.1` only; `serve_with`/`listen_on(http.ANY_ADDR, ...)` needed to listen in a container; request head default 8 KiB/32 fields, decoded body default 1 MiB, configurable; supports signals/graceful drain; handlers are typed services/routers. A Blood process can serve an internal HTTP server or call the WorkerEntrypoint as HTTP client.
- RPC support in Blood:
  - `pkg/grpc` implements gRPC over HTTP/2 in pure Blood (generated services; TLS or opt-in h2c; default envelope 4 MiB send/receive per message; private IPs refused unless opted in) ([grpc README](https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/pkg/grpc/README.md)).
  - `pkg/jsonrpc` is a transport-independent synchronous JSON-RPC 2.0 encoder/decoder/Client/Server; no sockets/HTTP/framing; callers supply transport ([jsonrpc README](https://github.com/anomalyco/blood/blob/c28f09053cb2fdabfd3bd6ee6aa8222ad3614309/pkg/jsonrpc/README.md)).
  - There is **no Cloudflare Workers RPC binding/client for Blood**: Workers RPC is JavaScript-native between Workers/DOs. From a Container, Blood must cross the boundary with HTTP (or WebSocket/HTTP2/gRPC-style HTTP) to a WorkerEntrypoint or public Worker route; Cloudflare's documented Container binding access is specifically an HTTP outbound intercept to a `WorkerEntrypoint`. Blood's existing `pkg/http` (or a JSON-RPC/gRPC protocol carried over HTTP) is the available path; it requires no SDK inside the container per Cloudflare docs.
  - Auth over the WorkerEntrypoint intercept can remain inside the Worker (binding access, secrets, `props.containerId`, API tokens not exposed to container); if calling a public Worker/REST endpoint instead, Container must hold a token/credential and Cloudflare's auth/rate limits apply. Blood to external HTTPS (D1 REST API or Hyperdrive via public Worker route) would use Blood TLS (pre-alpha warning) or trust outbound-intercept CA if using HTTPS intercept; plain HTTP virtual-host intercept avoids container-side TLS.

---

## 7. Side-by-side trade-off facts

| Dimension | DO + SQLite | D1 | Hyperdrive + external Postgres |
|---|---|---|---|
| Native to Cloudflare | Yes (SQLite DO, Workers-only access) | Yes (managed SQLite database) | Worker acceleration only; database is external |
| Access from Container Blood | HTTP outbound intercept → WorkerEntrypoint → DO RPC/HTTP; no direct DO storage access | Via WorkerEntrypoint binding (supports Sessions API) or public REST `/query` (no Sessions API, bearer token) | Direct TCP/TLS from Container to Postgres (bypasses Hyperdrive) or WorkerEntrypoint proxy using Hyperdrive |
| Interactive multi-statement tx | `transactionSync` sync-only / storage transaction semantics; async I/O interleaves | No BEGIN/COMMIT; `batch()` is one transaction but no branching on reads; guarded `UPDATE ... RETURNING` | Full Postgres transactions, READ COMMITTED/REPEATABLE READ READ ONLY; explicit BEGIN/COMMIT |
| Serialization/locks | Single-threaded per DO + transactions; no cross-DO lock; async I/O interleaves without explicit concurrency control; no synchronous tx across fetch/R2 | Single-threaded per DB (backed by DO); no advisory locks; no lock held across network awaits/local WAL mutation | Advisory xact locks, row/table locks, unique/exclusion constraints; Hyperdrive supports xact advisory locks (no session locks) |
| Consistent history + Head | Single object handler/tx gives consistent local read; cannot include object fetch in sync tx | Batch reads consistent at execution; read replication requires Sessions bookmarks for sequential consistency; no Sessions via REST | Native repeatable-read transaction snapshot |
| Unique Reservation / idempotent retry | SQLite UNIQUE/PK; object upload outside SQLite tx must use Reservation/Reconciliation; runtime RPC auto-retry may reject duplicate unless `retryable()` | UNIQUE/PK and idempotency-key + batch pattern; ambiguous timeouts possible; no Idempotency-Key on REST | Native schema UNIQUE/PK/FK/exclusion; existing protocol unchanged |
| Storage cap | 10 GB per DO (Paid)/1 GB Free per FAQ; unlimited account Paid | 10 GB per database (not increasable); 1 TB/account Paid | External provider limits; Hyperdrive max 100 configs Paid |
| Row/object limits | 8 MB row/string/blob; 100 KB SQL; 100 params; 100 columns; 8 MB KV | 2 MB row/string/blob; 100 KB SQL; 100 params; 100 columns; 5 compound SELECT terms; 50 MB result; 30 s query | Provider-defined; Hyperdrive 60 s max statement, 50 MB cache response |
| Scheduling/reconciliation hooks | DO alarms at-least-once, retries up to 6, 15 min handler; WebSockets/Hibernation; alarms row-written | No alarm (use DO/Worker/Queue/Workflow); Time Travel restore | Worker alarms/cron/queues/external scheduler; existing ops |
| Latency/failure | DO fixed location; Container and DO may be different locations; overload at ~1,000 req/s soft; eviction/code updates reset memory; storage-accessing in-flight requests stopped during shutdown | Primary single location (read replicas with Sessions for reads); overload queue; 30 s query limit; writes may commit after timeout; DB single-threaded | Network RTT to external DB (Hyperdrive edge+pool ~1–3 ms nearby vs 20–30 ms distant per query; direct Postgres includes connection setup); provider outages/ops |
| Cost model | Requests + GB-s duration + rows read/written + GB-month; 128 MB always allocated while active | Rows read/written + GB-month + $0.10/DB above 100k; no compute/egress charge | Workers plan includes Hyperdrive (100k q/day free / unlimited paid); database hosting/ops/egress separate |
| Schema fit | SQLite subset; need replace PG `INT8RANGE`/GiST exclusion/`BYTEA`/advisory locks; supports `RETURNING`, upsert, FK, triggers, FTS5/JSON/math | SQLite subset; same replacements; FK on by default; `batch`/triggers; no `BEGIN`/`SAVEPOINT` | Exact existing PostgreSQL schema semantics |
| Fork lineage | One workspace DO: atomic clone tx; per-file DOs: cross-object cannot be one transaction | `batch()` can insert target + copy refs atomically | Single transaction; native |

---

## 8. Explicit non-decisions / facts to carry into the grilling ticket

- No choice is made here.
- Cloudflare docs show DO SQLite and D1 share SQL query pricing/limits concepts but differ in API: DO offers single-threaded objects, synchronous `transactionSync`, alarms, WebSockets/hibernation and RPC; D1 offers managed database, `batch()`, SQL migrations/HTTP API/read replication via Sessions, but no interactive transactions or advisory locks.
- The existing QuackFS proof puts `PutObject` inside the Snapshot Commit transaction/lock and holds the WAL Head advisory lock across local WAL filesystem mutation. Any Cloudflare primitive that cannot hold a transaction/lock across external I/O or a Container-local filesystem operation either needs a redesign with a separate proof or a Worker/DO serialization layer that owns that critical section.
- Blood in a Container is a native process with HTTP/1.1/2 client/server, JSON-RPC, gRPC and local SQLite (`bsqlite`/`sql.sqlite`) support; it has no direct DO/D1 binding or Cloudflare Workers RPC client. Cloudflare's documented Container access path to DO/D1/bindings is an HTTP outbound intercept to a WorkerEntrypoint; direct D1 REST access is possible with a bearer API token but lacks Sessions API and Idempotency-Key; direct external Postgres TCP is possible from a Container but bypasses Hyperdrive.
- Blood `pkg/bsqlite`/`sql.sqlite` cannot execute against DO SQLite or D1 over the network; they are local-file/in-memory engines. The current QuackFS workspace does not yet list `bsqlite`/`sql.sqlite` in its package lock/deps.
- Blood `pkg/sql`/`sql.pg` and `pkg/http` carry explicit warnings that Blood TLS/cryptography are early pre-alpha and unaudited; existing QuackFS Postgres config defaults to `sslmode=Disable` and `tls.Unaudited`. Blood TLS 1.3 is the only TLS version; `tls.awslc` is available as a trusted native backend (new `allow_ffi` dependency), and production guidance is TLS termination in front of Blood or an audited native backend.
