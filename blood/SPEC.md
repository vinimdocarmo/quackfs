# QuackFS Blood Rewrite — Build-Ready Spec

**Status:** Locked by wayfinder ticket [Lock the Blood Rewrite Spec and Go/No-Go](https://github.com/vinimdocarmo/quackfs/issues/81) on 2026-12-25.
**Map:** [Rewrite QuackFS in Blood](https://github.com/vinimdocarmo/quackfs/issues/67).
**Branch:** this spec lives on the `blood` branch only. `main` stays the Go implementation.

## Verdict

**GO for slice 1 (`read-only-mount`) only.**

The gathered route supports attempting the Blood rewrite. No later slice may start
without an explicit recorded user `go` after that slice's gate evidence is reviewed
(see [GATES.md](./GATES.md) and [Slice Plan and Gates](#slice-plan-and-gates)).

This verdict accepts the residual risks recorded under [Remaining Risks and Accepted
Constraints](#remaining-risks-and-accepted-constraints). It is not a verdict to merge
`blood` into `main`, replace the Go implementation, or commit to finishing all four
slices. "Don't rewrite" remains a valid stop at any gate.

## Authority and Source of Truth

Decisions come from the resolved wayfinder tickets and are not re-opened here except
where a later decision explicitly revised an earlier one. The locked decisions are:

| Decision | Ticket | Notes |
| --- | --- | --- |
| Blood v0.0.23 language/std fit | [#73](https://github.com/vinimdocarmo/quackfs/issues/73#issuecomment-8070551349) | No language blocker; FUSE/S3 are local packages; Go idioms redesigned. |
| Concurrency primitives audit | [#70](https://github.com/vinimdocarmo/quackfs/issues/70#issuecomment-8070498500) | Structured tasks, `PoolTasks`, `Shared`, `Mutex`, atomics, channels; no `RwLock`/`Condvar`. |
| Project/effects/testing audit | [#72](https://github.com/vinimdocarmo/quackfs/issues/72#issuecomment-8070476161) | Capped workspace, `needs`/`provide`, Sandboxed vs HostEffectful tests, 0.0.23 pin. |
| Postgres audit | [#69](https://github.com/vinimdocarmo/quackfs/issues/69#issuecomment-8070513367) | `pkg/sql` + `sql.pg` over `pkg/pg`; MD5 rejected, no query cancel; local adapters. |
| S3 building blocks audit | [#71](https://github.com/vinimdocarmo/quackfs/issues/71#issuecomment-8070525594) | HTTP/XML/crypto/CRC32 exist; SigV4, S3 errors, reconcile are local. |
| FFI/libfuse3 audit | [#68](https://github.com/vinimdocarmo/quackfs/issues/68#issuecomment-8070575724) | C shim + `CFn` works; container prep required. |
| Postgres access and modules | [#75](https://github.com/vinimdocarmo/quackfs/issues/75#issuecomment-8070958648) | Hybrid `sql.pg` + local `pg`/`metadata`; explicit tx-bound handles; SCRAM auth. |
| Dev Container preparation | [#83](https://github.com/vinimdocarmo/quackfs/issues/83#issuecomment-8071696060) | Blood 0.0.23, Clang 16/lld-16, libfuse3-dev, git 2.50.1, SCRAM-SHA-256 PG. |
| FUSE binding and mount architecture | [#74](https://github.com/vinimdocarmo/quackfs/issues/74#issuecomment-8072011679) | Low-level libfuse3 via one Blood executable + C shim; bazil-mirroring semantics. |
| S3 client and package boundaries | [#77](https://github.com/vinimdocarmo/quackfs/issues/77#issuecomment-8072439910) | Local pure-Blood `s3`, separate `objectstore`; exact no-clobber PUT contract. |
| Concurrency redesign | [#76](https://github.com/vinimdocarmo/quackfs/issues/76#issuecomment-8075970727) | Per-Database-File coordinators, cancellation gates, exact Snapshot Commit protocol; see [ADR 0001](../docs/adr/0001-snapshot-commit-module-contract.md). |
| Read-only time-travel prototype | [#82](https://github.com/vinimdocarmo/quackfs/issues/82#issuecomment-8076472803) | Real Go-format reads through libfuse3 + Postgres + LocalStack; exposed bridge and trap constraints. |
| Parity verification harness | [#79](https://github.com/vinimdocarmo/quackfs/issues/79#issuecomment-8077140668) | Two-layer verification against a pinned Go oracle; canonical differential comparison. |
| Port architecture and modules | [#78](https://github.com/vinimdocarmo/quackfs/issues/78#issuecomment-8077555619) | `blood/` workspace, package graph, inverted request bridge, fail-stop traps. |
| Slice plan and gates | [#80](https://github.com/vinimdocarmo/quackfs/issues/80#issuecomment-8077659772) | Four sequential slices with manifests, evidence, and stop gates. |

Revision recorded by this spec: [#78](https://github.com/vinimdocarmo/quackfs/issues/78#issuecomment-8077555619)
supersedes the **trap-to-`EIO`** and poisoned-lock-recovery wording in #74/#76/ADR 0001.
Any Blood trap aborts the process (fail-stop); there is no trap-to-`EIO` recovery.
The caller-thread wording of #76 is likewise superseded by #78's inverted request
bridge: storage/WAL run synchronously on the bridge's Blood worker threads, not on
libfuse's foreign C callback threads.

Use the existing terms in [GLOSSARY.md](../GLOSSARY.md). No glossary changes were
needed for this rewrite. [ADR 0001](../docs/adr/0001-snapshot-commit-module-contract.md)
records the per-file coordinator contract and the persisted Candidate digest.

## Scope and Parity Contract

Parity is **black-box behavioral parity at the external seams** plus **persisted-format
interoperability**:

- FUSE results, bytes, errnos, visibility, and mount lifecycle.
- `op` CLI stdout, stderr, and exit codes.
- PostgreSQL schema, queries, rows, advisory locks, and error behavior.
- S3 object keys, object bytes, and request semantics (conditional PUT, range GET,
  HEAD reconciliation, SigV4).
- Persisted formats: PostgreSQL schema, Candidate digest, S3 object-key format,
  Reservation request keys.

The Go oracle is pinned to commit
`388430245322a23799eaab1acc2b7a6e2bd0e2f5` (`Align QuackFS with the storage glossary
(#63)`), recorded in `tests/parity/oracle.lock`. `main` has moved since that pin; the
oracle moves only by an explicit decision. Go bugs present at the pinned revision are
preserved unless separately decided out of scope (for example #64 stays a Go issue).

Out of comparison: logs, raw timestamps, generated UUIDs, concurrency interleavings,
performance. Full comparison and normalization rules are in
[Verification Harness](#verification-harness).

### Out of Scope

- Merging Snapshot Layers and Garbage Collection (draft specs in `docs/specs/`).
- Fixing open Go bugs; the rewrite tracks pinned Go `main` behavior.
- The Personal QuackFS SQL Workspace map ([#43](https://github.com/vinimdocarmo/quackfs/issues/43)); it proceeds in Go.
- Production cutover, deployment, and merging `blood` into `main`.
- Deleting Go code or changing `main` targets.
- macOS host mounting; the Linux Dev Container is the authoritative target.
- Upstream changes to Blood std/compiler/packages. Missing pieces are local packages on
  `blood`; upstreaming comes later. Blood compiler/package bugs that block a slice are
  tracked separately and trigger the stop gate.
- Performance tuning and any AWS credential chain beyond the optional static env
  overrides below.

## Architecture and Module Boundaries

### Workspace and Toolchain

- Blood workspace lives in `blood/`. The Go tree and `tests/parity/` stay at the
  repository root untouched.
- `blood/workspace.blood` pins `toolchain: "0.0.23"`, members `["apps/*", "packages/*"]`.
- Authoritative environment: Linux Dev Container already prepared on `blood` by #83
  (Blood v0.0.23 + `std-store`, Clang 16.0.6/lld-16, `libfuse3-dev` 3.9.0,
  `pkg-config`, git 2.50.1, PostgreSQL 12 with SCRAM-SHA-256, LocalStack 4.14.0).
  `BLOOD_CC=/usr/bin/clang-16`; `BLOOD_TOOLCHAIN_AUTO=1` for non-interactive runs.
- From inside the container, LocalStack is reached at
  `http://host.docker.internal:4566` in the Dev Container; the default endpoint
  remains `http://localhost:4566` where that resolves (existing Go env contract).

### Apps

- `apps/quackfs`: mount executable. FUSE adapter over `fsx`, foreground blocking with
  `-mount <mountpoint>` and `-wal-path <dir>` defaulting to `$HOME`; preserves startup
  banner, logging, exit codes, and fail-fast behavior. It is the only executable that
  links libfuse3 through its C shim.
- `apps/op`: CLI executable, one app package with command submodules for argument
  parsing/usage, `log`, `clone`, `head`, and later the interactive browser plus
  `pkg/tui` state/channel loop. No FFI.
- `apps/op` uses the **metadata-only runtime** for all current commands, including
  `clone` (Clone copies metadata only). `apps/quackfs` uses the full runtime.

### Packages and Dependency Direction

Packages live under `blood/packages/<name>` (test-only `testkit` included). Dependency
edges point toward lower layers; no cycles.

| Package | Responsibility | Depends on |
| --- | --- | --- |
| `model` | Pure persisted values/enums (`SnapshotLayer`, `Chunk`, `VersionTag`, `Head`, file classes), filename validation, one closed `DomainError` taxonomy used in `fails { ... }`, explicit per-request cancellation handle. No caps or I/O. | none |
| `pg` | Local adapter over `pkg/sql`/`sql.pg`: pool/config, transaction-bound handles, range/UUID/plain-timestamp codecs, transaction-scoped advisory-lock helpers, server-timeout and targeted `pg_cancel_backend` cancellation helpers, SQL error classification. | `model` |
| `metadata` | Metadata models and hand-ported literal SQL query functions over explicit transaction-bound handles from `pg`. | `pg`, `model` |
| `s3` | Generic QuackFS-neutral pure-Blood S3 client: endpoint/key encoding, SigV4, XML errors, retry/effect classification, PUT reconcile, strict 206 range GET/HEAD. | none (stdlib/Blood std + `pkg/http` caps) |
| `objectstore` | Storage-facing `ObjectStore` service (`put_object`, `get_object`), configured S3 live layer, memory/recording/fault layers, `Unavailable`. Storage depends only on `objectstore`, never directly on `s3`/HTTP. | `s3`, `model` |
| `snapshotcommit` | Candidate digest, gap/range rebase logic, two-transaction commit/reconcile protocol, sans-I/O state machine separated from effect orchestration. | `metadata`, `objectstore`, `model` |
| `storage` | Manager and per-Database-File coordinators (operation gates, active layers, writer state, cancellation). | `pg`, `metadata`, `snapshotcommit`, `objectstore`, `model`; **not** `wal`, `fsx`, `fuse3` |
| `wal` | WAL File operations, per-WAL gates, failed-removal fingerprints, filesystem work over `std.sys.Fs`; defines its own narrow `DatabaseWAL` service (`CheckpointWAL`, `CheckWALWritable`, block-taking `WithWritableWAL`) rather than depending on concrete `storage`. `storage` never imports `wal`. | `model` |
| `fsx` | Protocol-neutral FUSE operation and domain node semantics. Defines its own `FileStore` and `WalStore` service contracts; owns QuackFS domain node state (per-node timestamps/modified metadata and its per-node synchronization). No dependency on concrete `storage`, `wal`, or `fuse3`. | `model` |
| `fuse3` | All FFI and libfuse3 mechanics: C shim, ABI/request queue, session/loop lifecycle, Blood-side request API, inode table, directory-handle listing cache, cache timeouts/reply fields, interrupt slots, neutral `service Backend` surface. No domain types. Only package with `ffi: Ffi`, FFI symbol grants, and `std.Unsafe`. | `model` (types only if needed; prefer neutral scalars) |
| `wiring` | Shared non-FFI composition: env/config parsing, full vs metadata-only runtime constructors, linear resource bundle with cleanup guards, live layers implementing `wal.DatabaseWAL`, `fsx.FileStore`, `fsx.WalStore`, and `objectstore`/Postgres dependencies over concrete `storage`/`wal` managers. | all service packages |
| `testkit` | Reusable test doubles/fault layers consumed only via `test_deps`. | `model`, service packages as needed |

`apps/quackfs` implements `fuse3.Backend` over `fsx`, mapping inodes/node IDs, node
kinds/modes/timeouts, and `model.DomainError` to errno/status.

### Capability and Manifest Model

- Every package declares minimal `caps`, only direct `deps`, and `test_caps` only where
  real-service tests exist; root transitive grants live in `workspace.blood`.
- Pure packages (for example `model`, snapshot math/digest) start at `caps: []` and no
  host services. `pg` gets only the Postgres/clock/fs/net/random needs required by
  `pkg/pg`/`sql.pg`; `s3`/`objectstore` get only HTTP/crypto needs from `pkg/http`;
  `wal` gets `.Fs`; roots get only host capabilities they use (`op` gains `.Tty` when
  the interactive browser arrives).
- `fuse3` alone declares `ffi: Ffi`, FFI symbol grants, and `std.Unsafe`; C shim build
  uses `c_sources: ["shim.c"]`, `c_flags: ["-I/usr/include/fuse3", "-DFUSE_USE_VERSION=31"]`,
  and `libs: ["fuse3"]` (prototype #82 verified this links with Clang 16).
- Service/layer seams are reserved for external or swappable effects: `ObjectStore`,
  `wal.DatabaseWAL`, `fsx.FileStore`, `fsx.WalStore`, `fuse3.Backend`, and standard host
  services (`std.sys.Fs`, logging, clock, random, env, stdio, process, tasks). `model`,
  snapshot math/digest, storage coordinators, `pg`, and `metadata` are concrete module
  APIs with explicit transaction/state handles, not services; DB test seams use
  `pkg/sql` layers.

### Service and Module Contracts (Contract-Level)

These are the locked contract shapes. Exact Blood source signatures and manifest
authority lines are validated against compiled Blood `0.0.23` output as the first task
of slice `read-only-mount`; validation must not change the semantics below.

#### `model`

```text
DomainError =
  | NotFound
  | ReadOnly(filename, headTag)
  | Canceled
  | Conflict(detail)
  | Invalid(detail)
  | Backend(kind: Postgres | ObjectStore | Io, detail)
  | Unavailable(detail)            // "object storage is not configured for this process"

CancelToken                        // explicit per-request handle: is_canceled(), wait/cancellation check

SnapshotLayer { id, databaseFileID, versionTagID, tag, objectKey, active, data, chunks, size }
Chunk { snapshotLayerID, committed, snapshotLayerRange: [u64; 2], databaseFileRange: [u64; 2], gap }
VersionTag { id, tag, createdAt }
Head { databaseFileID, databaseFileName, versionTagID, tag }
```

Filename rules are byte-for-byte Go `storage.IsValidFileName`,
`IsValidDatabaseFilename`, `ValidateDatabaseFilename` (including legacy names `duckdb`,
`tmp`, `.duckdb`, `.duckdb.wal`, 251-byte clone target with `.wal` suffix, no path
separators/NUL, leading spaces preserved, exact validation message).

#### `pg`

- Local pool/config pinned to `sql.pg` defaults: max size 10, 5s acquire timeout, no
  idle TTL/lifetime, test-on-checkout off; injectable so tests can cap `max_size` to 1
  or 2. `DELETE` never returns a connection holding a transaction/advisory lock to the
  pool.
- Environment contract: `POSTGRES_HOST` (`localhost`), `POSTGRES_PORT` (`5432`),
  `POSTGRES_USER` (`postgres`), `POSTGRES_PASSWORD` (`password`), `POSTGRES_DB`
  (`quackfs`), `sslmode=disable`; fail-fast startup ping preserving Go error prefixes.
- Explicit transaction-bound handle (`TxScope`/`TxHandle`) threaded through query
  calls, mirroring `MetadataStore.WithTx(tx)`. Every query inside a transaction uses
  the same leased connection; no second connection lease.
- Transaction helpers: READ COMMITTED read-write tx; `REPEATABLE READ + READ ONLY`
  tx via `Pg.begin_with`; rollback-only lock transaction for `WithWritableWAL`;
  any `tx.Commit` error is reported so callers record an **Uncertain Commit**.
- Advisory-lock helpers (transaction-scoped only):
  - `advisory_xact_lock_i64(databaseFileID)`.
  - `advisory_xact_lock_2i(namespace, hashtext(filename))` with namespace `0x57414c`
    for the WAL Head lock.
  - Exact SQL/keys/order preserved; no session-level lock API.
- Cancellation/timeouts:
  - Server-side `statement_timeout`/`lock_timeout` via startup options, unset by
    default in production (parity), configurable for tests; SQLSTATE `57014`/`55P03`
    mapped to timeout/busy.
  - Targeted `pg_cancel_backend(backend_pid)` helper opens a dedicated short-lived
    direct connection using the same config, outside the bounded pool, leaving the
    target lease untouched. No upstream `pkg/pg` CancelRequest dependency.
  - `WithWritableWAL`'s lock-holding transaction is uncancellable from client
    cancellation after the Head check.
- Codecs: `INT8RANGE` as signed i64 bounds exposed as `[u64; 2]` like Go, UUID,
  plain `TIMESTAMP`; nullable columns as `Option<T>`; local timestamp formatting
  helper used by `op log` (`2006-01-02 15:04:05.000`, `N/A` when null).
- Error classification: `sql.pg` `sql.Error` taxonomy default with a local lease
  escape hatch for exact per-call SQLSTATE/message (for example distinguishing
  `23P01`); `23505` unique violation, `57014` timeout, `55P03` busy, `40001`
  serialization failure, connection/transport errors preserved. No client-global last
  error state.

#### `metadata`

- One typed Blood function per `-- name:` query in the six `db/queries/*.sql` areas
  (`chunks`, `database_files`, `heads`, `reservations`, `snapshot_layers`,
  `version_tags`), hand-ported as literal SQL strings with original `-- name:` markers
  and positional `$N`/casts (only `sqlc.arg(...)` replaced by positional parameters),
  executed through raw-string `sql.query_*`/`sql.exec` (either `pkg/sql` unnamed paths
  or direct `pkg/pg` when exact SQLSTATE/detail is needed). No generator, no runtime
  loading of `.sql` files, no DDL/migrations.
- Operations mirror the Go `MetadataStore` surface: `GetDatabaseFileIDByName`,
  `InsertDatabaseFile`, `GetAllDatabaseFiles`, `LockDatabaseFileForCheckpoint`,
  `SetHead`, `GetHeadVersionTag`, `DeleteHead`, `GetAllHeads`, `FindReservation`,
  `Reserve`, `DeleteReservation`, `CalcSizeOf`, `InsertChunk`,
  `LoadSnapshotLayersByDatabaseFileID`, `InsertVersionTag`, `InsertSnapshotLayer`,
  `AddLayerReference`, `CopyLayerReferences`,
  `GetVersionTagIDByDatabaseFileAndTag`, `GetObjectKey`,
  `GetSnapshotLayerIDByDatabaseFileAndVersionTagID`, `GetCommittedChunksInRange`,
  `VisibleChunks`, `GetVersionTags` and the exact row types/orderings.
- Returns `model.NotFound` where Go returns `types.ErrNotFound`; preserves query order
  (chunks ascending `snapshot_layer_id, id`; version tags `sl.id DESC, v.id DESC`;
  snapshot layers `id ASC`).

#### `s3` and `objectstore`

- `objectstore.ObjectStore`:
  ```text
  put_object(key: str, data: []u8) -> result<(), ModelError>
  get_object(key: str, data_range: [u64; 2]) -> result<[]u8, ModelError>   // inclusive [start, end]
  ```
  plus `Unavailable` returning exact message `"object storage is not configured for this process"`.
  Layers: configured S3 live layer, memory/recording/fault test layers in `testkit` or
  owning package.
- `s3` client config: `endpoint` (default `http://localhost:4566`), `region`
  (`us-east-1`), `bucket_name` (`quackfs-bucket`), static credentials default
  `test`/`test`/`test` (session token `test`), optional `AWS_ACCESS_KEY_ID`,
  `AWS_SECRET_ACCESS_KEY`, optional `AWS_SESSION_TOKEN`; reject missing/empty
  credentials; snapshot config at client init; redact/clear secrets on teardown.
  `allow_http`/`allow_private_ips` derived from configured endpoint (LocalStack
  cleartext/private opt-in; public HTTPS stays fail-closed). Path-style only.
- SigV4: strict AWS URI encoding (RFC 3986 unreserved unchanged, all else uppercase
  `%XX`, `/` preserved in path), canonical query sorting, exact required headers
  `host`, `x-amz-date`, `x-amz-content-sha256` (+ `x-amz-security-token` when
  configured), reject duplicate/reserved caller auth headers, sign every supplied
  header, re-sign every attempt with fresh `x-amz-date`. No automatic redirects,
  region correction, or `x-id`/SDK metadata.
- Request headers: PUT `If-None-Match: *`, `x-amz-sdk-checksum-algorithm: CRC32`,
  `x-amz-checksum-crc32: base64(big-endian CRC32)`, `Content-Type:
  application/octet-stream`; GET inclusive `Range: bytes=start-end`; HEAD no body.
  Never log secrets/auth headers.
- Retry: default total 3 attempts including initial; retry classes HTTP 408/429/500/
  502/503/504, S3 codes `RequestTimeout`, `RequestTimeoutException`, standard throttle
  codes incl. `SlowDown`, `InternalError`, `ServiceUnavailable`, retryable connection/
  timeout; exponential backoff with full jitter, bases 50ms transient / 1s throttling,
  cap 20s, honor `Retry-After` delta-seconds capped to ceiling; per-client atomic retry
  quota (500 tokens, injectable/disableable); never retry after response-body delivery
  begins; cancellation stops retry and HEAD fallback immediately.
- `PutObject` exact reconcile: success on PUT success; success on exactly
  HTTP 412 + `PreconditionFailed` without HEAD; else if not canceled, HEAD with own
  retry budget and succeed on any 2xx; else return the original final PUT failure.
  Do not special-case `409 ConditionalRequestConflict`. HEAD only when not canceled;
  cancellation returns distinct canceled error (mapped to `EINTR`).
- `GetObject`: reject reversed ranges before any request with exact prefix
  `invalid data range: ...`; one inclusive Range request; require HTTP 206 for ranged
  GET (reject 200/other as invalid response); explicit per-request
  `max_response_bytes` = expected range size + bounded 64 KiB error-body allowance (not
  the 8 MiB HTTP default); response body buffered; storage keeps exact byte-count
  check `received incorrect number of bytes from object store: got %d, expected %d`.
- Per-request HTTP timeouts optional/injectable; Blood's fixed 10s connect / 30s
  headers / 60s total / 30s idle defaults disabled by default so caller cancellation
  governs like Go. PUT is a single buffered object, no multipart.
- Error model: structured typed errors preserving S3 `{status, code, message,
  request_id/condition, bounded diagnostic}`, transport/timeout, cancellation,
  `BodyTooLarge`, invalid range, `Unavailable`; preserve original PUT failure on
  reconcile failure; preserve pinned user-visible messages/prefixes.

#### `snapshotcommit`

- `Candidate`, `SnapshotCommit`, `CommitResult`, `Writer` port preserving the exact
  state machine in `internal/storage/snapshotcommit/snapshotcommit.go`:
  - `Commit(candidate) -> Result<CommitResult, DomainError>` reconciles any
    **Uncertain Commit** first under the Database File advisory lock; matches a
    confirmed commit by Candidate digest + chunks for WAL or by tag for named
    checkpoints; rejects a Head-pinned file with exact
    `cannot checkpoint file: ..., use DeleteHead first`; rejects duplicate Version Tag
    with `Version Tag %q already exists for file %s`; no-data rules (named retry after
    reconciled Candidate can tag committed contents without upload; WAL checkpoints
    with no data are no-ops; empty tag/no data no-op).
  - Transaction 1: advisory lock, reconcile, Head/tag checks, find/create
    **Reservation** by `(database_file_id, request_key, candidate_sha256)`, commit.
    Request keys: `"wal"` for WAL Checkpoints, `"version_tag:"+tag` for named.
  - Transaction 2: advisory lock, reconcile, insert Version Tag, insert Snapshot
    Layer (`object_key = "snapshot_layers/"+reservationID` for data commits, empty
    otherwise), `PutObject` **inside the transaction and advisory lock**, add Layer
    Reference, rebase gap chunks (stale implicit zero gap chunks subtract committed
    ranges; explicit chunks unchanged), insert chunks, delete Reservation, commit.
  - `Reconcile(databaseFileID)` under the file advisory lock returns the confirmed
    commit only if the committed Snapshot Layer ID matches the uncertain one; clears
    the uncertain entry either way.
  - Any `tx.Commit` error records an **Uncertain Commit** and returns the error;
    `tagCommittedOnRetry` preserves the retry-tagging behavior.
- **Candidate digest (persisted, never change):** SHA-256 over big-endian `u64`
  `len(Data)`, then `Data` bytes, then for each captured chunk in order four big-endian
  `u64`s: `SnapshotLayerRange[0]`, `SnapshotLayerRange[1]`, `DatabaseFileRange[0]`,
  `DatabaseFileRange[1]`. `Gap` and `Committed` excluded. Implement as a pure Blood
  function with Go golden vectors and property tests.
- Pure sans-I/O protocol pieces (decision/classification/rebase) separated from effect
  orchestration so tests can inject committer/object-store behavior deterministically.

#### `storage`

- `Manager` owns per-Database-File coordinators (`Shared<FileCoordinator>`) from a
  `Shared<Mutex<Registry>>`; coordinators live until Manager close (bounded by number
  of Database Files). Each coordinator owns that file's **Active Snapshot Layer** and
  Snapshot Commit writer state (`uncertainCommits`, `tagCommittedOnRetry`).
- Public operations (same names/semantics as Go `Manager`):
  - **Gated** (exclusive cancellation-aware per-file gate, held across DB/S3 waits
    where needed): `WriteFile`, `ReadFile`, `SizeOf`,
    `GetActiveSnapshotLayerSize`, `GetActiveSnapshotLayerData`, `Checkpoint`,
    `CheckpointWAL`, `SetHead`, `DeleteHead`, `GetHead`, `GetVersionTags`,
    `GetSnapshotHistory`.
  - **Gate-free**: `InsertDatabaseFile`, `GetAllDatabaseFiles`, `GetAllHeads`,
    `LoadSnapshotLayersByDatabaseFileID`, `CheckWALWritable` (single DB queries),
    `WithWritableWAL` (must not take the Database File gate; serializes with `SetHead`
    solely through the PostgreSQL WAL advisory lock), `Clone` (DB transaction + target
    unique constraint; never touches active layers; concurrent with checkpoints)
    and `Close`.
- Read semantics: `ReadFile` opens a `REPEATABLE READ READ ONLY` transaction, resolves
  Head (pinned Snapshot Layer) vs unpinned (latest Snapshot + Active Snapshot Layer),
  clips to signed i64 range, assembles Visible Chunks in ascending
  `snapshot_layer_id, id` order with committed chunks fetched by inclusive object
  range and active-layer bytes from memory, returns zero bytes for empty/out-of-range
  reads exactly like Go.
- Write semantics: rejects Head-pinned files with `cannot write to file: ...`, fills
  gaps with implicit zero chunks up to `offset` when writing past EOF, records chunks
  with contiguous Snapshot Layer ranges. Active layer data/chunks are copied to owned
  values before escaping any lock.
- `SizeOf` = max committed chunk end (up to Head if pinned) vs active-layer chunk end;
  unpinned includes active layer; committed-highest is authoritative when pinned.
- `GetSnapshotHistory` reads Version Tags newest-first and the Head tag from one
  consistent read transaction.
- `Checkpoint(filename, tag)` and `CheckpointWAL(filename)` capture an owned Candidate
  under the file gate, call the writer, drop the active layer only when the commit
  succeeded or a Candidate Commit was reconciled.
- `Clone` validates target/source/tag, resolves source Version Tag and Snapshot Layer,
  inserts target `database_files` row (unique violation → exact
  `target file %q already exists`), copies Layer References up to source Snapshot
  Layer ID, commits in one transaction; no object-store writes/requests.
- `WithWritableWAL(dbFilename, body)`: takes the `0x57414c` (+ `hashtext(filename)`)
  WAL advisory lock in a READ COMMITTED rollback-only transaction, re-reads Head,
  runs the body **after** verifying not canceled; the local mutation + deferred
  rollback after mutation begins complete ignoring cancellation so the advisory lock
  is held until rollback. Body is a Blood-native block/closure (never stored in
  fields), forbidden from taking Manager/Database File/WAL gates or calling back into
  storage.

#### `wal`

- `WALManager` owns per-WAL-file coordinators/gates and owned per-WAL state
  (`failedRemovals` fingerprints, metadata), retained until Manager close.
- `wal.DatabaseWAL` service contract:
  `checkpoint_wal(dbFilename)`, `check_wal_writable(dbFilename)`,
  `with_writable_wal(dbFilename, body)`; implemented in `wiring` over `storage`.
- Operations and gating:
  - `GetFileSize`, `GetModTime`, `Exists`, `Read`, `Sync` take that WAL's gate
    (filesystem reads/sync).
  - `Create` and `Write` run their filesystem mutation as the `with_writable_wal`
    body (WAL gate held; no Database File gate).
  - `Remove`: takes WAL gate, checks writable, then calls `CheckpointWAL` (which takes
    the Database File gate in the fixed order WAL gate → Database File gate), then
    removes the local file; fingerprints first-failure contents; retry allowed only if
    contents match baseline, otherwise exact errors (`cannot retry removal of WAL File
    %s: contents changed after failed removal`, unknown-contents variant).
  - `ListWALFiles` is a plain directory scan with no WAL gate.
  - `CheckWritable` stays gate-free (delegates to `CheckWALWritable`).
- Name rules exact: `IsWALFile` (`*.duckdb.wal`, plus `duckdb.wal`/`tmp.wal` legacy),
  `GetDatabaseFilename` trims `.wal`; invalid names produce exact
  `invalid WAL File name: %s`.
- Missing WAL file reads return empty bytes; attribute semantics match Go.

#### `fsx`

- Protocol-neutral nodes and domain semantics mirroring Go `internal/fsx`:
  - `Dir`: attr mode `0755`, atime/mtime/ctime now, `valid` 1s; lookup rejects invalid
    names with `ENOENT`; WAL file lookup checks visibility (`ReadOnly → ENOENT`,
    `Canceled → EINTR`), exists, size and modtime, then returns node with entry
    timeout 0; Database File lookup calls `SizeOf` (`NotFound → ENOENT`); readdir lists
    all `database_files` excluding `.duckdb.wal` names plus visible WAL files
    (`DT_File`); create validates names (invalid `EINVAL`), WAL create calls WAL
    `Create`, Database File create calls `InsertDatabaseFile`; remove rejects dirs
    `ENOSYS`, invalid names `EINVAL`, non-WAL `ENOSYS`, WAL remove maps errors through
    mutation mapping.
  - `dbFile`: attr mode `0644`, size from `SizeOf`, mtime protected per node, `valid`
    0; open sets `direct_io`; read maps `NotFound → ENOENT`; write calls `WriteFile`
    and updates modified time; release/fsync no-ops; `poll` returns `ENOSYS` always
    (kernel `no_poll` escape hatch; see Go rationale and `TestCreateWithConcurrentGC
    DoesNotDeadlock`).
  - `walFile`: attr mode `0644`, mtime/modtime fallback when missing, `valid` 0; open
    checks visibility and sets `direct_io`; setattr without size is success no-op;
    with size: `CheckWritable` (`ReadOnly → EROFS`, canceled `EINTR`) else
    `EOPNOTSUPP`; read/write/remove check visibility; write updates modified time;
    fsync syncs; poll `ENOSYS`.
- Defines `FileStore` (storage operations: `SizeOf`, `InsertDatabaseFile`,
  `GetAllDatabaseFiles`, `ReadFile`, `WriteFile`) and `WalStore` (WAL operations) as
  narrow services; owns per-node metadata and synchronization, never in storage
  coordinators.
- Error mapping table (at the `apps/quackfs` `fuse3.Backend` boundary):
  - `NotFound` → `ENOENT`
  - `ReadOnly` → `EROFS` on mutations; `ENOENT` on visibility (WAL hidden/lookup)
  - `Canceled` (or request token canceled) → `EINTR`
  - invalid filename lookup → `ENOENT`; create/remove invalid name → `EINVAL`
  - unsupported setattr size on unpinned WAL → `EOPNOTSUPP`; dir remove / non-WAL
    remove → `ENOSYS`; `poll` → `ENOSYS`
  - all other backend/I/O errors → `EIO`
  - trap → process abort (fail-stop; never translated to `EIO`)

#### `fuse3`

- Low-level libfuse3 binding (`FUSE_USE_VERSION 31`, `fuse_lowlevel_ops`) via one C
  shim (compiled into `apps/quackfs` with `c_sources`/`libs: ["fuse3"]`) holding all
  libfuse types/structs (`fuse_lowlevel_ops`, `fuse_file_info`, `struct stat`, session,
  loop) and all `fuse_reply_*` calls. Blood passes a flat `@repr(C)` callback table of
  `std.ffi.CFn` pointers plus opaque userdata; C-side static asserts check layouts.
- **Inverted request-queue bridge** (revised by #78 after prototype #82): the shim owns
  the libfuse low-level session/loop on a shim-owned thread; libfuse callbacks copy
  request descriptors/data into a bounded C queue and block awaiting completion. Blood
  `main` owns the single long-lived runtime (pools, HTTP client, storage/WAL
  coordinators, services) and drains requests through FFI extern calls, replying
  through C reply helpers. There are no C-to-Blood callbacks and no persistent service
  crossing foreign callbacks. Callback addresses are exposed through an `extern
  service` with `@c_symbol("qfs_cb_*")` returning typed `CFn` values; every symbol is
  listed in `ffi.symbols`.
- Bridge owns a fixed bounded Blood request-worker scope (wiring config, default 16,
  injectable for tests). Each worker pulls one queued request, runs `fsx`/storage/WAL
  synchronously on that worker thread, and replies. No storage-owned worker pool,
  per-request fork, actor mailbox, or detached tasks.
- Bound operations only (no extras): `init`, `destroy`, `lookup`, `forget`,
  `forget_multi`, `getattr`, `setattr`, `readdir`, `create`, `unlink`, `open`, `read`,
  `write`, `release`, `fsync`, `poll` (always `ENOSYS`), plus minimal `opendir`/
  `releasedir`. Other ops left unset (libfuse defaults/`ENOSYS`).
- Exact cache/attr contract: root directory attr timeout 1s; Database File entry
  timeout 60s; WAL File entry timeout 0; file attr timeout 0; no negative-entry
  caching; `open`/`create` set `fi->direct_io` for Database Files and WAL Files;
  `create` replies entry + open with per-node entry timeout; `poll` replies `ENOSYS`.
- Inode table: root ino 1; file inos monotonic from 2, never reused within a session;
  generation 0; `nlookup` incremented on entry/create replies, decremented by
  `forget`/`forget_multi`, entry dropped at zero (bounded table, fail-closed on
  exhaustion rather than prototype's session-retention simplification); file `fh` is
  the ino; `release` no-op. Directory opens allocate handle-table entries for listing
  snapshots; `opendir` allocates, first `readdir` or `off == 0` fetches fresh listing
  from `fsx`, nonzero offsets serve cached snapshot, `releasedir` drops it; C-side
  `dirbuf_add` helper calls `fuse_add_direntry` with byte-offset cookies; no
  synthesized `.`/`..`.
- `setattr` mirrors bazil: WAL File non-size change = successful no-op replying current
  attrs; WAL size change runs `CheckWritable` (`ReadOnly → EROFS`, canceled `EINTR`,
  else `EOPNOTSUPP`); Database File every `setattr` (including truncate) is a
  successful no-op replying current attrs.
- Callback boundary: non-capturing blood callbacks (or inverted bridge queue
  descriptors); every callback returns explicit status (0 or positive errno) with out
  params for attrs/counts/fh; borrowed buffers valid only for the synchronous operation;
  kernel write buffers borrowed and copied if retained; read reply buffer C-owned/filled
  by Blood; error values translated at `fsx` boundary before status crosses FFI.
- Mount lifecycle: preserve `quackfs -mount <mountpoint> -wal-path <dir>` foreground
  blocking behavior; mount options `fsname=quackfs` (test-only `subtype` via binding
  API, not CLI); shim sequence `fuse_session_new` → `fuse_session_mount` → install
  signal handlers → `fuse_session_loop_mt(se, 0)`; on exit remove handlers,
  `fuse_session_unmount`, `fuse_session_destroy`. `fusermount3 -u` unmounts cleanly;
  `SIGINT`/`SIGTERM` with default disposition unmounts and exits 0; mount/loop errors
  log and exit nonzero. Do not override inherited `SIG_IGN`.
- Request cancellation: shim registers `fuse_req_interrupt_func` per in-flight request;
  interrupt events queue to Blood; Blood maps in-flight request IDs to
  `CancelSource` handles and cancels the matching source through a dispatcher. Tokens
  flow through `fsx`/storage/`pg`/`s3`; canceled requests return `EINTR`; coordinator
  gate waits use bounded cancellation-aware backoff.
- Shutdown: stop accepting work, complete or cancel in-flight requests, join request
  workers, close pools/storage in reverse ownership order.
- **Traps:** fail-stop process abort. There is no `blood_last_trap_code` check, no
  trap-to-`EIO`, no poisoned-lock recovery (prototype #82 proved the hook inert in
  executable builds). Protocol/storage code under locks avoids asserts, unwraps, and
  trap-prone arithmetic; trap is a slice stop condition.

#### `wiring`

- Preserve environment contract/defaults: `POSTGRES_*`, `AWS_ENDPOINT_URL`
  (`http://localhost:4566`), `AWS_REGION` (`us-east-1`), `S3_BUCKET_NAME`
  (`quackfs-bucket`), optional `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`/
  `AWS_SESSION_TOKEN`, `LOG_LEVEL`; `sslmode=disable`; fail-fast startup checks.
- Runtime modes: full runtime (`apps/quackfs`: Postgres + S3/HTTP + storage + WAL live
  layers) and metadata-only runtime (`apps/op`: Postgres + `objectstore.Unavailable`,
  no S3 client). Output env default paths (WAL path `$HOME`) preserved.
- Runtime is a linear resource bundle with cleanup guards; roots install live layers
  and close in reverse ownership order.
- `wiring` owns the narrow live layers implementing `wal.DatabaseWAL`,
  `fsx.FileStore`, `fsx.WalStore`, and `objectstore`/Postgres runtime dependencies over
  concrete `storage`/`wal` managers. `apps/quackfs` implements `fuse3.Backend` over
  `fsx`.

#### `apps/op` CLI Contract

- Commands: `log` (`-file`, `-plain`), `clone` (`-source`, `-target`,
  `-version-tag`), `head set`/`head clear` (`-file`, `-version-tag` for set), `help`/
  `-h`/`--help`; unknown command/action and missing/extra args exact Go stdout/stderr
  text and exit code 1; help/usage exits 0.
- Single-dash Go `flag` compatibility, validation **before** opening storage, flags
  starting with `-` rejected as values unless `-flag=value` (exact messages), `--`
  ends flags, legacy flag-like filenames still work.
- Exit codes `0`/`1` (not `std.cli`'s 2), stdout vs stderr split exact, plain output
  exact:
  - header `Snapshot history for Database File: <name>`, columns `VERSION TAG`
    (36) / `TIMESTAMP` (30) / `HEAD`, dash rule, `<---` marker, timestamp
    `2006-01-02 15:04:05.000` or `N/A`;
  - `No Snapshots found for Database File: <name>` exit 0;
  - `Set Head for <file> to the Snapshot at Version Tag <tag>` /
    `Cleared Head for <file>`; clone success `Cloned <source> at Version Tag <tag> to
    <target>`; storage init error `Error: Failed to initialize storage: <err>`;
    storage errors `Error: <err>`.
- `log` falls back to plain output when `-plain`, non-TTY stdout, or terminal width
  below the table minimum (84 columns from column widths + padding).
- Interactive browser slice: table model, selection, Enter sets Head, `d` clears,
  `q`/`ctrl+c` quits, pending mutation blocks re-entry, errors retained/displayed and
  reported on exit (pending mutation exit 1, known error exit 1), narrow window
  triggers plain fallback; app-owned state/channel loops (`pkg/tui`), no stored
  `tea.Cmd`-style closures; app exits 0 on normal quit/fallback.

### Prototype Implementation Notes Carried Forward

From prototype #82 (branch `prototype/82-read-only-time-travel-mount`, commit
`eb1efb7`, not merged):

- `http.Client` rejects a caller-supplied `Host` header; the signer must canonicalize
  `host` matching the URL host/port while the HTTP layer writes the header from the
  URL. Verified GET path against LocalStack.
- Callback function pointers require the `extern service` + `@c_symbol` pattern and
  listing in `ffi.symbols`.
- `sql.pg.Pool` + pooled `http.Client.Reactor` must be created once in `main` and
  injected into workers via the inverted bridge; do not open per-callback pools.
- Language friction found: `try` wraps one failure type; interpolation of fields uses
  `${row.field}`; `str` slices use `.clone()`; `Vec` has no `resize`; `region` is a
  keyword; `.len` is a method (struct fields differ); `std.sys.Host` only in
  needs-free `ffi` `@c_fn`.
- Signals: libfuse preserves inherited `SIG_IGN`; background shell jobs may ignore
  `SIGINT`; `SIGTERM` and default-disposition `SIGINT` exit 0.
- Prototype-only `<name>.history` files were a diagnostic surface, not part of this
  spec.

## Concurrency Safety Argument

Full contract recorded in [#76](https://github.com/vinimdocarmo/quackfs/issues/76#issuecomment-8075970727)
and [ADR 0001](../docs/adr/0001-snapshot-commit-module-contract.md). Summary of what
the implementation must uphold:

1. **Per-file linearizability.** Each Database File's exclusive operation gate
   admits one gated operation at a time; coordinator state is reached only under that
   gate. Outputs and captured Candidates are owned copies. DB-only and `Clone` paths
   rely on PostgreSQL transactions/constraints. Different files proceed concurrently;
   storage/WAL execute synchronously on the calling Blood worker thread (no storage
   scheduler, actor mailbox, per-request fork, or detached tasks).
2. **Read coherence.** `ReadFile`/`SizeOf` hold the file gate across their `REPEATABLE
   READ READ ONLY` transaction and object fetch, so local active-layer/checkpoint
   changes cannot interleave; cross-manager changes are pinned by repeatable-read and
   Head resolution.
3. **Cross-manager safety.** Exact transaction-scoped advisory locks serialize per-file
   publishers/Head mutations across Managers; Reservation commits before upload;
   immutable no-clobber `PutObject` uses digest-keyed Reservation ID; upload happens
   inside the Snapshot Commit transaction under the advisory lock; Snapshot Layer ID
   reconciliation resolves Uncertain Commits; duplicate tags rejected under lock.
4. **Cancellation safety.** Cancellable waits happen before critical sections. Per-
   request cancellation tokens flow from the inverted bridge dispatcher through
   `fsx`/storage/`pg`/`s3`; canceled operations map to `EINTR`. `WithWritableWAL`'s
   post-Head mutation + deferred rollback ignore cancellation so Head cannot change
   between verification and completion. Canceled PG leases are rolled back or
   discarded, never returned with a transaction/advisory lock. Snapshot Commit
   cancellation leaves reusable Reservations; ambiguous commits are reconciled.
5. **Deadlock freedom and bounded resources.** Fixed acquisition order: cancellation
   check → local gate(s) (`WAL gate` then `Database File gate` only for
   `Remove → CheckpointWAL`; one DB file gate elsewhere) → PostgreSQL pool lease/
   transaction (`max_size 10`, `5s` acquire) → transaction-scoped advisory lock(s)
   (`WAL` then file ID on `SetHead`; one elsewhere) → object-store HTTP. Never acquire
   a local gate while holding a lease/transaction; never hold more than one Database
   File gate; every query inside a tx uses the same tx-bound metadata handle (no nested
   tx/second lease); `ReadFile` object fetches use the HTTP client, not a second DB
   lease. Gate waits use a non-blocking try plus `CancelToken.wait_timeout` with small
   explicit bounded backoff (no busy spin, no `std.rt`/custom futex/RwLock). An
   interrupt while the pool is exhausted may wait up to the 5s acquire timeout before
   returning canceled; every post-acquire wait is cancellable via the targeted
   `pg_cancel_backend` helper and/or Blood scope/socket cancellation.
6. **Format compatibility.** Candidate digest, Reservation request keys, schema/SQL,
   and S3 object-key format remain byte-for-byte identical, verified against Go golden
   vectors.
7. **Fail-stop traps.** A trap escaping through a `Mutex`/coordinator aborts the
   process; protocol code under locks avoids asserts/unwraps/trap-prone arithmetic.
   The FUSE binding returns explicit statuses for ordinary errors; traps are never
   converted to `EIO`.

Gate implementation details: coordinator is a `Shared<FileCoordinator>` found/created
under a short `Shared<Mutex<Registry>>`; the active-layer + writer-state mutation
happens under an uncontended Blood `Mutex` held only by the gate holder; gate wait is
cancellation-aware; coordinator entries are retained until Manager close. `WALManager`
replaces its Go global `RWMutex` with per-WAL gates; `WithWritableWAL` bodies are direct
Blood block-taking closures, never stored.

Required test coverage (per #76):

- Pure/VM tests: Candidate digest Go golden vectors + random property tests (empty,
  data-only, multi-chunk, gap chunks, gap flag excluded); reservation key/match and
  Snapshot Commit state machine with fake Committer/ObjectStore for commit failure,
  lost-reply commit (Uncertain Commit), Reconciliation match/mismatch, Reservation
  reuse, `tagCommittedOnRetry`, cancellation phases; gate/cancel-token behavior without
  OS services.
- Native PostgreSQL/threaded tests: port `read_snapshot_test`, `read_lookup_test`,
  `pin_serialization_test`, concurrent-checkpoint duplicate-tag and same-tag-across-
  files, capped-pool (1 and 2 connections), uncertain-commit/Reservation, WAL tests;
  add same-file linearizability/no-lost-write, cross-file parallel progress, gate-wait
  cancellation/`EINTR` and state integrity, `WithWritableWAL` cancel-before-mutation
  vs cancel-during-mutation Head serialization, pool-exhaustion bound, lock-order
  stress (`Remove` vs `SetHead`/`Checkpoint`, `Clone` vs `Checkpoint`/`SetHead`).
- Native concurrency suite runs `blood test --release --tsan` plus repeated stress runs.
- Foreign-thread bridge, pooled HTTP client, and interrupt cancellation validated in
  slice `read-only-mount`; full differential/parity harness per next section.

## Storage Compatibility Boundary

**Unchanged, byte-for-byte:**

- `db/schema.sql` and all `db/queries/*.sql` SQL text/semantics/orderings; applied
  externally with existing `psql --single-transaction` Makefile/CI targets. Blood owns
  no DDL or migrations.
- Candidate digest algorithm (above), Reservation request keys `"wal"` and
  `"version_tag:"+tag`, Reservation match key `(database_file_id, request_key,
  candidate_sha256)`.
- Advisory-lock SQL/keys/order: Checkpoint file-ID lock; `SetHead` WAL two-int lock
  (`0x57414c`, `hashtext(filename)`) then file-ID lock; `DeleteHead` file-ID lock;
  `WithWritableWAL` WAL lock in READ COMMITTED rollback-only tx; never session locks.
- Transaction protocols: two-transaction Reservation/Snapshot Commit, Head checks,
  duplicate-tag checks, gap rebase, reconciliation match by Snapshot Layer ID.
- S3 object keys `snapshot_layers/<uuid>`, path-style addressing, exact no-clobber PUT
  semantics (Conditional `If-None-Match: *` + CRC32, 412+PreconditionFailed, HEAD
  reconcile, original failure preserved), inclusive Range GET requiring 206,
  byte-count check.
- Env vars/defaults, CLI flags/messages/exit codes, filename validation rules/legacy
  names, FUSE cache timeouts/attr modes/`direct_io`/`poll → ENOSYS`, Head/WAL visibility
  semantics, error message prefixes pinned by Go tests.

**Intentionally changed (in-process only):**

- `Manager.mu`/`WALManager.mu` `sync.RWMutex` replaced by per-Database-File and per-WAL
  coordinators/gates; different files can proceed concurrently.
- Storage/WAL execute on Blood bridge worker threads rather than libfuse C callback
  threads (inverted request bridge); semantics of individual operations unchanged.
- Cancellation is an explicit token propagated through the bridge dispatcher and
  services instead of Go `context.Context`.
- Blood traps abort the process (fail-stop) rather than Go panics/errors; normal error
  paths preserve Go errno/message parity.

No persisted-format change is allowed without a separate decision and its own
correctness/migration proof.

## Verification Harness

Full contract in [#79](https://github.com/vinimdocarmo/quackfs/issues/79#issuecomment-8077140668).

### Two Layers

1. **Ported Blood suite** under the packages: behavior-level port of Go tests into
   Blood tests (Pure/Sandboxed cacheable units + tagged HostEffectful integration tests
   when Postgres/LocalStack/FUSE is required). Port each Go test's intent, scenario,
   data, and assertions, not Go structure/internal APIs. Go concurrency-internal tests
   are re-expressed as deterministic Blood seam/property tests following #76/#77.
   Retired behavior is recorded with rationale and replacement coverage.
2. **Differential harness** in `tests/parity/`: Python 3 stdlib driver orchestrating
   shell scenario steps with `psql`, `curl`/`awslocal`, `duckdb`, `fusermount3`.
   It runs the pinned Go oracle binary and the Blood binary through identical scenarios
   and compares canonical observations. Runs are serialized, use unique per-run
   database/bucket names, and clean up afterward; never touch default `quackfs`/
   `quackfs_test` databases or default test bucket. LocalStack auto-detected at
   `localhost:4566` or `host.docker.internal:4566`.

- `tests/parity/oracle.lock`: pinned Go `main` commit
  `388430245322a23799eaab1acc2b7a6e2bd0e2f5`; oracle builds cached by SHA; moves only
  by explicit decision.
- `tests/parity/ledger.json`: maps every current Go test to a Blood test, differential
  scenario, or retirement rationale. No Go test coverage disappears silently.
- Modes:
  - **Equivalence**: fresh per-run PG DB + S3 bucket per implementation, identical
    implementation-independent seed and scenario script; canonical observations
    compared.
  - **Handoff**: one shared DB + bucket where Go writes/checkpoints/clones and Blood
    continues from that exact state, and the reverse direction (Blood→Go), proving
    persisted-format compatibility. Every persisted-state-mutating slice runs both
    directions. Read-only slice uses equivalence on Go-seeded fixtures.
- Concurrent interleavings are never diffed; covered by property/seam tests.

### Comparison Matrix and Normalization

- **FUSE**: exact read bytes (full, partial, chunk boundaries, sparse gaps), size/type/
  mode, errno on failures, WAL visibility/EROFS, clean unmount; directory listings as
  sorted sets; stat timestamps checked for update invariants only, not raw values.
- **Plain `op` CLI**: exact stdout, stderr, exit code; explicit Version Tags exact;
  generated tags replaced by role tokens after verifying UUID format/uniqueness;
  timestamps tokenized after verifying format/ordering; column layout and `<---`/`✓`
  markers exact.
- **PostgreSQL**: exact schema; rows compared as canonical relational isomorphism by
  mapping surrogate IDs and generated UUIDs through structural role/first reference
  while preserving foreign keys and defined orderings (newest-first history); explicit
  tags, ranges, sizes, Candidate digests exact.
- **S3**: final bucket keys and object bytes/SHA-256/length exact up to the same role
  mapping, with key format verified; protocol/request semantics (`Range`,
  `If-None-Match`, 412+HEAD reconcile) verified in package tests and proxy traces;
  SigV4 checked separately with published vectors and an independent verifying
  stub/vector (LocalStack 4.14.0 does not reject bad signatures).
- **Failures**: compare errno/exit/message and resulting persisted state.
- Any difference is a failure unless a per-scenario allowlist entry under
  `tests/parity/allowlist/` names the exact field/pattern with rationale and decision
  link. Stale allowlist entries fail the gate; any new entry requires an explicit
  decision before the gate can pass. Allowlist starts empty.

### Fault Injection and Fixtures

- Deterministic fault injection stays primarily in Blood package tests through
  sans-I/O seams: lost commit replies, S3 412/HEAD reconciliation, timeouts,
  cancellation, PostgreSQL hold windows, scripted HTTP failures, partial body reads,
  XML error cases; fuzz/property tests for SigV4 canonicalization/signing, endpoint/key
  encoding with strict/lenient negative cases, bounded XML parsing (reject DTD/entity
  declarations; allow only predefined/numeric refs), retry decisions, reconcile state
  machine.
- Differential harness adds only external-boundary faults injectable identically into
  both binaries (PostgreSQL/S3 proxies for unavailability/lost replies/timeouts),
  matched by SQL statement shape rather than Go sqlc comment markers.
- Neutral fixtures under `tests/parity/fixtures/` never call Go or Blood storage code:
  schema baseline, SQL metadata rows, raw S3 object bytes, and real DuckDB files
  produced by pinned DuckDB v1.2.1. Small fixtures checked in with SHA-256 manifests;
  generated artifacts deterministically rebuilt by pinned DuckDB version.
- SigV4 vector tests from published AWS SigV4 vectors and/or independent verifying
  stub; LocalStack integration tagged `@tag("integration")`, `@timeout(...)` against
  LocalStack 4.14.0 with unchanged Makefile/CI bucket lifecycle, covering conditional
  PUT + 412 body preservation, inclusive/one-byte/206 GET ranges, missing-key XML
  errors, HEAD behavior, CRC32 acceptance, and >8 MiB object window reads.

### Makefile, CI, and Evidence

- Existing Go targets (`check`, `build`, `test`) stay unchanged on `blood`.
- Add `check-blood` (`blood check` + `blood lint`), `build-blood`, `test-blood`
  (unit + integration), and `parity` (`make parity` full suite, `make parity
  SLICE=<id>` for slice gate).
- Blood unit tests are cacheable Pure/Sandboxed and run in parallel. Integration tests
  use existing `POSTGRES_*`, `POSTGRES_TEST_CONN`, `AWS_*`, `S3_BUCKET_NAME` env
  contract, are `@tag("integration")`/FUSE tagged, and run with `BLOOD_JOBS=1`.
- Keep `.github/workflows/ci.yml` for `main` unchanged. Add a `blood` workflow on
  pushes/PRs targeting `blood`, with the same Postgres/LocalStack services plus FUSE,
  Clang 16/lld-16, `libfuse3-dev`, `pkg-config`, Blood v0.0.23, running
  `make check-blood`, `make test-blood`, and `make parity` with Blood/Go oracle caches.
- Parity driver records canonical dumps, diffs, and logs under gitignored
  `.parity-artifacts/<slice>-<timestamp>/`.

## Slice Plan and Gates

Four sequential slices; each depends on the recorded user `go` of the previous one.
The workspace/package skeleton is built inside `read-only-mount` (no separate
foundation slice). Each slice has a manifest under `tests/parity/slices/<id>.json`
listing required Blood tests, differential scenarios, handoff scenarios, and allowlist
entries. Gate records and status live in [GATES.md](./GATES.md).

### Standard Gate and Stop Conditions (all slices)

**Gate commands and evidence:** `make check-blood`, `make test-blood`,
`make parity SLICE=<id>`, complete `tests/parity/ledger.json` coverage for the slice,
evidence under `.parity-artifacts/<id>-<timestamp>/`. Concurrency/native slices
(`write-commit` always, and any slice touching concurrency/FUSE/native paths) also run
`blood test --release --tsan` and repeated stress runs.

**Acceptance evidence:** automated gate is necessary but not sufficient; each slice
also records its human-checkable acceptance walkthrough below.

**Gate record and authority:** record in the committed `blood/GATES.md`: slice id,
commit SHA, manifest path, commands run, pass/fail per requirement, artifact path/CI
link and checksum, allowlist state, and explicit user `go` or `stop` decision with
date. Only vinimdocarmo makes the go/no-go decision; the agent records evidence and
links the decision. The agent never self-approves a `go`. `.parity-artifacts/` stays
gitignored.

**Stop conditions (no-go is the default):**

1. Any mandatory gate item fails, is skipped, or lacks reproducible evidence.
2. Any unallowlisted diff or stale allowlist entry occurs, or a new allowlist entry
   lacks a prior decision.
3. A Blood compiler/std/FFI/package limitation cannot be solved inside local packages
   without changing a settled decision, persisted format/schema, or the concurrency
   correctness contract (including requiring an upstream Blood change).
4. Any fail-stop trap, deadlock/livelock, data loss/corruption, or unresolved
   correctness argument appears in the slice's scope.
5. No explicit `go` is recorded by vinimdocarmo after evidence review ("silence means
   stop").

A triggered stop halts the rewrite at that slice, records the reason, leaves the
`blood` branch as-is, and starts no next slice. "Don't rewrite" remains a valid
outcome. There is no fixed calendar timebox or implementation-pass cap.

### Slice 1 — `read-only-mount` (current; go recorded to start only)

- **Depends on:** nothing (foundation slice).
- **Parity scope:** workspace/package skeleton (first task: compile the skeleton and
  validate exact Blood `0.0.23` signatures/manifest authority lines against this
  contract, without changing semantics) plus the read-only time-travel FUSE mount over
  Go-seeded PostgreSQL + LocalStack. Covers root/directory lookup, getattr, readdir;
  Database File lookup/getattr/open/read/release/forget; `direct_io`; exact cache
  timeouts; `poll → ENOSYS`; writes to Head-pinned Database File → `EROFS`; clean
  unmount, `SIGINT`, `SIGTERM`. Reads cover pinned-Head and unpinned committed
  Snapshots, one Snapshot per read, multi-chunk, overlapping Snapshot Layers, sparse
  gaps, one-byte/full/partial reads, real DuckDB bytes, Head switch without remount,
  and concurrent readers. Uses the single long-lived runtime with the inverted worker
  bridge from #78 (not the prototype's per-callback Pool/Reactor workaround), plus
  per-request cancellation/`FUSE_INTERRUPT` for blocked read waits (pool/S3). Storage
  implements only the read-mount subset.
- **Excluded:** Active Snapshot Layer, all WAL operations, Checkpoint/Snapshot Commit,
  `Clone`, history queries/`op`, prototype synthetic `.history` surface, non-read
  mutation behavior on unpinned Database Files, WAL semantics. Slice 1 fixtures change
  Heads through SQL/`psql`, not `op head`.
- **Acceptance gate:** standard gate with equivalence-only differential scenarios (no
  handoff required), plus a recorded walkthrough where real DuckDB opens and queries a
  Go-seeded database through the Blood mount, pinned and unpinned, including
  multi-chunk/sparse/one-byte cases and Head switch without remount, using the single
  runtime bridge.

### Slice 2 — `write-commit`

- **Depends on:** recorded `go` for `read-only-mount`.
- **Parity scope:** complete mutable mount and storage/coordinator surface from #76:
  create/write/truncate/unlink/setattr/fsync and Active Snapshot Layer; WAL Files and
  WAL manager; Checkpoint triggered by DuckDB WAL checkpointing; two-transaction
  Snapshot Commit, Reconciliation, Reservation reuse, byte-identical Candidate digest;
  objectstore `PutObject` no-clobber/reconcile and ranged `GetObject`; `SetHead`,
  `DeleteHead`, `Clone`, `GetVersionTags`, `GetSnapshotHistory`; per-file coordinators,
  gated operations, cancellation tokens, WAL shield, fixed lock ordering, fail-stop
  semantics. No `apps/op` CLI.
- **Acceptance gate:** standard gate including native concurrency suite under
  `--release --tsan` and repeated stress runs; ported/sans-I/O fault-injection tests;
  equivalence and bidirectional handoff scenarios; walkthrough where real DuckDB
  writes/checkpoints through the Blood mount, pinned Go oracle reads and continues that
  state, reverse handoff succeeds, and fault-injected lost commit reply / Uncertain
  Commit / Reconciliation behaves correctly.

### Slice 3 — `op-plain`

- **Depends on:** recorded `go` for `write-commit`.
- **Parity scope:** `apps/op` metadata-only runtime over gated storage: plain commands
  `log -plain` and non-TTY `log`, `head set`, `head clear`, `clone`, help/usage/flag/
  error handling, matching Go oracle stdout/stderr/exit codes. No interactive TTY UI.
- **Acceptance gate:** standard gate with bidirectional Head and Clone handoff
  scenarios, plus walkthrough that each plain command, flag, help/usage path, and error
  path matches the Go oracle.

### Slice 4 — `interactive-log`

- **Depends on:** recorded `go` for `op-plain`.
- **Parity scope:** TTY `op log` interactive browser: table rendering, selection, Enter
  pin, clear-Head action, error display, quit/cancel of blocked Head mutation,
  narrow-terminal fallback; pure state/logic tests plus PTY-driven scenarios comparing
  semantic screen states, exit status, and resulting persisted state. Carries final
  whole-rewrite gate: complete ledger with no unresolved rows, `make check-blood`,
  `make test-blood`, full `make parity` across all slice manifests/handoffs, no open
  in-scope Blood side-bug blockers; add short Blood build/run document if absent.
- **Excluded:** deleting Go code/changing `main` targets, merging `blood` into `main`,
  production cutover, macOS mounting, merge/GC, performance work.
- **Acceptance gate:** standard gate plus PTY interactive-flow parity scenarios and the
  full all-slices replacement run.

### First Tasks for Slice 1 (`read-only-mount`)

1. Compile the Blood workspace skeleton `blood/`, confirm manifest authority lines and
   exact Blood `0.0.23` signatures/ABI contracts; record any compiler-required
   adjustments that preserve the locked semantics (and stop if a settled decision or
   format would change).
2. Build the C shim + inverted request-queue bridge + bounded Blood worker scope +
   request cancellation dispatcher in `fuse3`; prove single long-lived runtime service
   injection and clean mount/unmount/signals.
3. Implement `model`, `pg`, `metadata`, `s3`, `objectstore` read paths with deterministic
   seam tests (digest/codecs/XML/SigV4/retry/reconcile classified read-only surface).
4. Implement `fsx` read node semantics and `apps/quackfs` `fuse3.Backend` mapping.
5. Add `wiring` full-runtime composition, Makefile `check-blood`/`build-blood`/
   `test-blood`/`parity`, separate `blood` CI workflow, `tests/parity/` oracle lock,
   fixtures, ledger, and slice manifest.
6. Run the `read-only-mount` gate, record evidence in `GATES.md`, and hand the
   go/stop decision to vinimdocarmo.

## Remaining Risks and Accepted Constraints

| Risk | State / Mitigation |
| --- | --- |
| Blood v0.0.23 is pre-alpha; compiler/std/package bugs can appear | Local packages only; stop condition 3 tracks upstream blockers separately. Prototype #82 built and ran cleanly under Clang 16. |
| Inverted request bridge is designed but not yet proven end-to-end | Central slice-1 task; replaces prototype per-callback Pool/Reactor workaround. Gate fails/stop if it cannot inject persistent services without changing settled decisions. |
| `FUSE_INTERRUPT`/real cancellation not exercised in prototype | Slice-1 gate requires blocked-read cancellation/`EINTR`; concurrency suite adds overlap/TSAN stress in slice 2. |
| Blood traps abort the process (fail-stop); no `EIO` recovery | Accepted contract (#78). Protocol/storage code avoids trap-prone paths; any trap triggers stop condition 4. |
| Blood TLS and cryptography are explicitly unaudited pre-alpha | LocalStack parity uses cleartext HTTP. Real HTTPS inherits this caveat; production cutover is out of scope. |
| LocalStack 4.14.0 does not enforce SigV4 signatures | Signer verified by published AWS vectors and independent stub/vector tests; package tests cover wire semantics. |
| Missing FUSE/S3 packages remain local on `blood` | Upstreaming deferred; no Blood std/upstream edits in this rewrite. |
| Go `main` moved after oracle pin | Oracle pinned by explicit decision at `3884302`; moving it requires a new decision. |
| Interactive UI parity is late and weaker than byte diffing | PTY semantic screen-state scenarios plus pure `pkg/tui` logic tests; late slice has its own stop gate. |
| No fixed schedule/obligation to finish | Motivation is curiosity/learning; each slice stops by default unless the user records `go`; "don't rewrite" is valid at any gate. |

## Recording Progress

- Gate records and verdicts: [GATES.md](./GATES.md).
- Decisions index: map [Rewrite QuackFS in Blood](https://github.com/vinimdocarmo/quackfs/issues/67).
- Snapshot Commit contract: [ADR 0001](../docs/adr/0001-snapshot-commit-module-contract.md).
- Terms: [GLOSSARY.md](../GLOSSARY.md).
