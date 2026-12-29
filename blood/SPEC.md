# QuackFS Blood Mount Rewrite

**Status:** The [original spec lock (#81)](https://github.com/vinimdocarmo/quackfs/issues/81)
was revised to the two-slice mount scope in [#85](https://github.com/vinimdocarmo/quackfs/issues/85).
**Map:** [Rewrite QuackFS in Blood](https://github.com/vinimdocarmo/quackfs/issues/67).
**Branch:** this spec lives on the `blood` branch only. `main` stays the Go implementation.

The original FUSE integration described below used libfuse3. The Blood
executable now uses bfuser 0.0.4 (`main` at `86063bf`) with Blood 0.0.26; see
[the integration proof](../docs/bfuser-integration-spike.md). The mount slices
and their acceptance criteria still apply.

## Verdict

The maintainer approved `read-mount` and recorded the entry decisions for
`write-and-checkpoint`. See [GATES.md](./GATES.md) for evidence and decisions.

The integration spike supports attempting the mount port; it does not pass either
slice gate. "Don't rewrite" remains a valid stop at either gate.

## Authority and Source of Truth

These wayfinder decisions are the background for this spec. Use the follow-ups for
the current scope, bridge, cancellation, and gate environment.

| Decision | Ticket | Notes |
| --- | --- | --- |
| Blood v0.0.23 language/std fit | [#73](https://github.com/vinimdocarmo/quackfs/issues/73#issuecomment-8070551349) | No language blocker; FUSE/S3 are local packages; Go idioms redesigned. |
| Concurrency primitives audit | [#70](https://github.com/vinimdocarmo/quackfs/issues/70#issuecomment-8070498500) | Structured tasks, `PoolTasks`, `Shared`, `Mutex`, atomics, channels; no `RwLock`/`Condvar`. |
| Project/effects/testing audit | [#72](https://github.com/vinimdocarmo/quackfs/issues/72#issuecomment-8070476161) | Capped workspace, `needs`/`provide`, Sandboxed vs HostEffectful tests, 0.0.23 pin. |
| Postgres audit | [#69](https://github.com/vinimdocarmo/quackfs/issues/69#issuecomment-8070513367) | `pkg/sql` + `sql.pg` over `pkg/pg`; MD5 rejected, no query cancel; local adapters. |
| S3 building blocks audit | [#71](https://github.com/vinimdocarmo/quackfs/issues/71#issuecomment-8070525594) | HTTP/XML/crypto/CRC32 exist; SigV4, S3 errors, reconcile are local. |
| FFI/libfuse3 audit | [#68](https://github.com/vinimdocarmo/quackfs/issues/68#issuecomment-8070575724) | C shim + `CFn` works; container prep required. |
| Postgres access and modules | [#75](https://github.com/vinimdocarmo/quackfs/issues/75#issuecomment-8070958648) | Hybrid `sql.pg` + local `pg`/`metadata`; explicit tx-bound handles; SCRAM auth. |
| Dev Container preparation | [#83](https://github.com/vinimdocarmo/quackfs/issues/83#issuecomment-8079854958) | Blood 0.0.23, Clang 16 and matching compiler-rt, libfuse3-dev, SCRAM-SHA-256 PostgreSQL. |
| FUSE binding and mount architecture | [#74](https://github.com/vinimdocarmo/quackfs/issues/74#issuecomment-8079873905) | Low-level libfuse3 via one Blood executable + C shim; bazil-mirroring semantics. |
| S3 client and package boundaries | [#77](https://github.com/vinimdocarmo/quackfs/issues/77#issuecomment-8072439910) | Local pure-Blood `s3`, separate `objectstore`; exact no-clobber PUT contract. |
| Concurrency redesign | [#76](https://github.com/vinimdocarmo/quackfs/issues/76#issuecomment-8079873900) | Per-Database-File coordinators, cancellation gates, Snapshot Commit and Reconciliation; see [ADR 0001](../docs/adr/0001-snapshot-commit-module-contract.md). |
| Read-only time-travel prototype | [#82](https://github.com/vinimdocarmo/quackfs/issues/82#issuecomment-8076472803) | Real Go-format reads through libfuse3 + Postgres + LocalStack; exposed bridge and trap constraints. |
| Parity verification harness | [#79](https://github.com/vinimdocarmo/quackfs/issues/79#issuecomment-8079855004) | Mount-only verification against pinned Go oracles; canonical differential comparison. |
| Port architecture and modules | [#78](https://github.com/vinimdocarmo/quackfs/issues/78#issuecomment-8079854955) | `blood/` workspace, C-only deferred-reply bridge, one bounded cancellation watcher per active request, fail-stop traps. |
| Slice plan and gates | [#80](https://github.com/vinimdocarmo/quackfs/issues/80#issuecomment-8079854961) | `read-mount` → `write-and-checkpoint`, with evidence and user stop/go gates. |

Storage and WAL work run synchronously on the bridge's Blood workers. Each admitted
request may have one bounded cancellation watcher; storage and WAL do not spawn their
own tasks. Blood traps are fail-stop, including traps while holding a coordinator gate.

Use the existing terms in [GLOSSARY.md](../GLOSSARY.md). No glossary changes were
needed for this rewrite. [ADR 0001](../docs/adr/0001-snapshot-commit-module-contract.md)
records the per-file coordinator contract and the persisted Candidate digest.

## Scope and Parity Contract

Parity covers **mounted behavior** and **persisted-format interoperability**:

- FUSE results, bytes, errnos, visibility, and mount lifecycle.
- PostgreSQL schema, queries, rows, advisory locks, and error behavior.
- S3 object keys, object bytes, and request semantics (conditional PUT, range GET,
  HEAD reconciliation, SigV4).
- Persisted formats: PostgreSQL schema, Candidate digest, S3 object-key format,
  Reservation request keys.

The `read-mount` oracle is pinned to Go commit
`388430245322a23799eaab1acc2b7a6e2bd0e2f5`. The `write-and-checkpoint` oracle is
`0d3875af14af9d274f106fdd95d4d27dbd61f09b`, including [#66](https://github.com/vinimdocarmo/quackfs/pull/66)
and its restart-safe `wal_generations` protocol. Both pins are in
`tests/parity/oracle.lock`; each slice uses the schema from its own pin.
See the [write entry decision](https://github.com/vinimdocarmo/quackfs/issues/87#issuecomment-8100639210).

Out of comparison: logs, raw timestamps, generated UUIDs, concurrency interleavings,
performance. Full comparison and normalization rules are in
[Verification Harness](#verification-harness).

### Out of Scope

- Merging Snapshot Layers and Garbage Collection (draft specs in `docs/specs/`).
- Blood `op` commands, the interactive browser, and CLI-only workflows such as Clone.
  The existing Go `op` may arrange fixtures or inspect history; compatible cloned
  metadata remains readable by the mount.
- Fixing unrelated Go bugs.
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

- The Blood workspace lives in `blood/`; Go remains at the repository root, and the
  new mount parity harness goes in `tests/parity/`.
- `blood/workspace.blood` pins `toolchain: "0.0.23"`, members `["apps/*", "packages/*"]`.
- Authoritative environment: Linux Dev Container prepared on `blood` by #83/#85
  (Blood v0.0.23 + `std-store`, Clang 16.0.6 with matching compiler-rt,
  `libfuse3-dev` 3.9.0,
  `pkg-config`, git 2.50.1, PostgreSQL 12 with SCRAM-SHA-256, LocalStack 4.14.0).
  `BLOOD_CC=/usr/bin/clang-16`; `BLOOD_TOOLCHAIN_AUTO=1` for non-interactive runs.
- The focal arm64 image uses GNU `ld`: focal's `ld.lld` crashes under
  `--icf=safe` when linking the arm64 TSan runtime. On amd64 the Dockerfile
  retains `lld-16`.
- From inside the container, LocalStack is reached at
  `http://host.docker.internal:4566` in the Dev Container; the default endpoint
  remains `http://localhost:4566` where that resolves (existing Go env contract).

### Mount executable

- `apps/quackfs`: mount executable. FUSE adapter over `fsx`, foreground blocking with
  `-mount <mountpoint>` and `-wal-path <dir>` defaulting to `$HOME`; preserves startup
  banner, logging, exit codes, and fail-fast behavior. It links libfuse3 through
  the `fuse3` package's C shim.

### Packages and Dependency Direction

Packages live under `blood/packages/<name>` (test-only `testkit` included). Dependency
edges point toward lower layers; no cycles.

| Package | Responsibility | Depends on |
| --- | --- | --- |
| `model` | Pure persisted values/enums (`SnapshotLayer`, `Chunk`, `VersionTag`, `Head`, file classes), filename validation, and one closed `DomainError` taxonomy used in `fails { ... }`. No caps or I/O. | none |
| `pg` | Local adapter over `pkg/sql`/`sql.pg`: pool/config, transaction-bound handles, codecs, transaction-scoped advisory locks, lease cleanup on scope cancellation, and SQL error classification. | `model` |
| `metadata` | Metadata models and hand-ported literal SQL query functions over explicit transaction-bound handles from `pg`. | `pg`, `model` |
| `s3` | Generic QuackFS-neutral pure-Blood S3 client: endpoint/key encoding, SigV4, XML errors, retry/effect classification, PUT reconcile, ranged GET and HEAD. | none (Blood std + `pkg/http` caps) |
| `objectstore` | Storage-facing `ObjectStore` service (`put_object`, `get_object`), configured S3 live layer, memory/recording/fault layers, `Unavailable`. Storage depends only on `objectstore`, never directly on `s3`/HTTP. | `s3`, `model` |
| `snapshotcommit` | Candidate digest, gap/range rebase logic, two-transaction commit/reconcile protocol, sans-I/O state machine separated from effect orchestration. | `metadata`, `objectstore`, `model` |
| `storage` | Manager and per-Database-File coordinators (operation gates, active layers, writer state, cancellation). | `pg`, `metadata`, `snapshotcommit`, `objectstore`, `model`; **not** `wal`, `fsx`, `fuse3` |
| `wal` | WAL File operations, per-WAL gates, failed-removal fingerprints, filesystem work over `std.sys.Fs`; defines its own narrow `DatabaseWAL` service (`CheckpointWAL`, `CheckWALWritable`, block-taking `WithWritableWAL`) rather than depending on concrete `storage`. `storage` never imports `wal`. | `model` |
| `fsx` | Protocol-neutral FUSE operation and domain node semantics. Defines its own `FileStore` and `WalStore` service contracts; owns QuackFS domain node state (per-node timestamps/modified metadata and its per-node synchronization). No dependency on concrete `storage`, `wal`, or `fuse3`. | `model` |
| `fuse3` | All FFI and libfuse3 mechanics: C shim, ABI/request queue, session/loop lifecycle, Blood-side request API, inode table, directory-handle listing cache, cache timeouts/reply fields, interrupt slots, neutral `service Backend` surface. No domain types. Only package with `ffi: Ffi`, FFI symbol grants, and `std.Unsafe`. | none |
| `wiring` | Non-FFI composition: env/config parsing, mount runtime with cleanup guards, live layers implementing `wal.DatabaseWAL`, `fsx.FileStore`, `fsx.WalStore`, and `objectstore`/Postgres dependencies over concrete `storage`/`wal` managers. | mount service packages |
| `testkit` | Reusable test doubles/fault layers consumed only via `test_deps`. | `model`, service packages as needed |

`apps/quackfs` implements `fuse3.Backend` over `fsx`, mapping inodes/node IDs, node
kinds/modes/timeouts, and `model.DomainError` to errno/status.

### Capability and Manifest Model

- Every package declares minimal `caps`, only direct `deps`, and `test_caps` only where
  real-service tests exist; root transitive grants live in `workspace.blood`.
- Pure packages (for example `model`, snapshot math/digest) start at `caps: []` and no
  host services. `pg` gets only the Postgres/clock/fs/net/random needs required by
  `pkg/pg`/`sql.pg`; `s3`/`objectstore` get only HTTP/crypto needs from `pkg/http`;
  `wal` gets `.Fs`; the mount root gets only host capabilities it uses.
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
of `read-mount`; validation must not change the semantics below.

#### `model`

```text
DomainError =
  | NotFound
  | ReadOnly(filename, headTag)
  | Canceled
  | Conflict(detail)
  | Invalid(detail)
  | Unsupported
  | Backend(kind: Postgres | ObjectStore | Io, detail)
  | Unavailable(detail)            // "object storage is not configured for this process"

SnapshotLayer { id, databaseFileID, versionTagID, tag, objectKey, active, data, chunks, size }
Chunk { snapshotLayerID, committed, snapshotLayerRange: [u64; 2], databaseFileRange: [u64; 2], gap }
VersionTag { id, tag, createdAt }
Head { databaseFileID, databaseFileName, versionTagID, tag }
```

Mount filename rules follow Go `storage.IsValidFileName` and `wal.IsWALFile`,
including `duckdb`, `tmp`, `duckdb.wal`, and `tmp.wal`. Preserve leading spaces.
Clone target validation is outside the mount contract.

#### `pg`

- Local pool/config pinned to `sql.pg` defaults: max size 10, 5s acquire timeout, no
  idle TTL/lifetime, test-on-checkout off; injectable so tests can cap `max_size` to 1
  or 2. Never return a connection holding a transaction or advisory lock to the pool.
- Environment contract: `POSTGRES_HOST` (`localhost`), `POSTGRES_PORT` (`5432`),
  `POSTGRES_USER` (`postgres`), `POSTGRES_PASSWORD` (`password`), `POSTGRES_DB`
  (`quackfs`), `sslmode=disable`; fail-fast startup ping preserving Go error prefixes.
- Explicit transaction-bound handle (`TxScope`/`TxHandle`) threaded through query
  calls, mirroring `MetadataStore.WithTx(tx)`. Every query inside a transaction uses
  the same leased connection; no second connection lease.
- Transaction helpers: READ COMMITTED read-write tx; `REPEATABLE READ + READ ONLY`
  tx via `Pg.begin_with` or an equivalent explicit lease; rollback-only lock
  transaction for `WithWritableWAL`. Surface phase-specific commit errors.
- Advisory-lock helpers (transaction-scoped only):
  - `advisory_xact_lock_i64(databaseFileID)`.
  - `advisory_xact_lock_2i(namespace, hashtext(filename))` with namespace `0x57414c`
    for the WAL Head lock.
  - Exact SQL/keys/order preserved; no session-level lock API.
- Cancellation/timeouts:
  - Server-side `statement_timeout`/`lock_timeout` via startup options, unset by
    default in production (parity), configurable for tests; SQLSTATE `57014`/`55P03`
    mapped to timeout/busy.
  - Cancel the request's Blood scope to wake client-side I/O, including a held
    PostgreSQL reply. `pg_cancel_backend` can interrupt an active statement but
    cannot wake a client waiting for a reply the server already sent. Do not rely
    on a second PostgreSQL connection for canceling FUSE reads.
  - On cancellation, roll back or discard the lease; reuse only a clean `Idle`
    connection. A client-side canceled/closed lease is discarded before the next
    borrower. A late interrupt must not reach another request's scope or lease.
  - `WithWritableWAL`'s lock-holding transaction is uncancellable from client
    cancellation once mutation begins; see the WAL shield below.
- Codecs: `INT8RANGE` as signed i64 bounds exposed as `[u64; 2]` like Go, UUID,
  plain `TIMESTAMP` where required; nullable columns as `Option<T>`.
- Error classification: `sql.pg` `sql.Error` taxonomy default with a local lease
  escape hatch for exact per-call SQLSTATE/message (for example distinguishing
  `23P01`); `23505` unique violation, `57014` timeout, `55P03` busy, `40001`
  serialization failure, connection/transport errors preserved. No client-global last
  error state.

#### `metadata`

- One typed Blood function per in-scope `-- name:` query in `db/queries/*.sql`,
  hand-ported as literal SQL strings with original `-- name:` markers
  and positional `$N`/casts (only `sqlc.arg(...)` replaced by positional parameters),
  executed through raw-string `sql.query_*`/`sql.exec` (either `pkg/sql` unnamed paths
  or direct `pkg/pg` when exact SQLSTATE/detail is needed). No generator, no runtime
  loading of `.sql` files, no DDL/migrations.
- Operations mirror the Go `MetadataStore` surface: `GetDatabaseFileIDByName`,
  `GetAllDatabaseFiles`, `GetHeadVersionTag`, `GetSnapshotLayerIDByDatabaseFileAndVersionTagID`,
  `CalcSizeOf`, `VisibleChunks`, and `GetObjectKey` for reads. The write slice adds
  `InsertDatabaseFile`, `LockDatabaseFileForCheckpoint`, `FindReservation`, `Reserve`,
  `DeleteReservation`, `InsertChunk`, `InsertVersionTag`, `InsertSnapshotLayer`,
  `AddLayerReference`, and `GetVersionTagIDByDatabaseFileAndTag` for the pinned
  Checkpoint protocol, plus any operations required by the selected write oracle.
- Returns `model.NotFound` where Go returns `types.ErrNotFound`; preserves query order
  (chunks ascending `snapshot_layer_id, id`).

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
  `invalid data range: ...`; one inclusive Range request. Strictly requiring `206`
  is a proposed difference from the Go oracle; see [Read parity decisions](#read-parity-decisions).
  Set explicit per-request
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

- `Candidate`, `SnapshotCommit`, `CommitResult`, and `Writer` preserve the pinned
  state machine in `internal/storage/snapshotcommit/snapshotcommit.go`, subject
  to the write oracle decision:
  - `Commit(candidate) -> (CommitResult, Option<DomainError>)` is a contract-level
    shape: the result carries an optional Snapshot Commit and a
    `candidateCommitReconciled` flag. The flag must survive a later error on the
    same call. The operation reconciles any
    **Uncertain Commit** first under the Database File advisory lock; matches a
    confirmed commit by Candidate digest + chunks for WAL or by tag for named
    checkpoints; rejects a Head-pinned file with exact
    `cannot checkpoint file: ..., use DeleteHead first`; rejects duplicate Version Tag
    with `Version Tag %q already exists for file %s`; no-data rules (named retry after
    reconciled Candidate can tag committed contents without upload; WAL checkpoints
    with no data are no-ops; empty tag/no data no-op).
  - With data, take the file advisory lock, reconcile, check Head/tag, and look up
    the **Reservation** by `(database_file_id, request_key, candidate_sha256)`.
    Request keys are `"wal"` for WAL Checkpoints and `"version_tag:"+tag` for
    named requests. If a Reservation is missing, insert it and commit that
    transaction before retrying under a new transaction with the same checks.
    An existing Reservation can be used immediately; no-data commits do not
    need a Reservation.
  - In the Snapshot Commit transaction, insert the Version Tag and Snapshot
    Layer (`object_key = "snapshot_layers/"+reservationID` for data commits, empty
    otherwise), `PutObject` **inside the transaction and advisory lock**, add the
    Layer Reference, then for data commits rebase gap chunks, insert chunks and
    delete the Reservation. Commit. Explicit chunks are unchanged; subtract
    committed ranges only from stale implicit zero gap chunks.
   - A WAL Snapshot Commit records `wal_generations` in the same transaction:
     Database File ID, optional WAL SHA-256, Candidate SHA-256, Snapshot Layer ID,
     and Version Tag ID. A retry or a new Manager uses matching evidence to
     recognize the committed generation. Compare fingerprints when both are
     known, otherwise compare Candidate digests. The WAL manager deletes the
     record after unlink succeeds.
   - `Reconcile(databaseFileID)` under the file advisory lock returns the confirmed
    commit only if the committed Snapshot Layer ID matches the uncertain one; clears
    the uncertain entry either way.
  - A commit error in the Reservation phase returns the error without recording an
    **Uncertain Commit** of a Snapshot. A commit error in the Snapshot Commit
    phase records the Snapshot Layer ID for **Reconciliation** and returns the
    error. `tagCommittedOnRetry` preserves retry-tagging when the Candidate was
    confirmed but the current request failed.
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
- Mount operations (names follow the Go `Manager`):
  - **Gated** (exclusive cancellation-aware per-file gate, held across DB/S3 waits
    where needed): `WriteFile`, `ReadFile`, `SizeOf`,
    `Checkpoint` and `CheckpointWAL`. Checkpoint with an explicit Version Tag is
    an internal protocol/test seam, not a new mount command.
  - **Gate-free**: `InsertDatabaseFile`, `GetAllDatabaseFiles`, `CheckWALWritable`,
    `WithWritableWAL` (must not take the Database File gate; serializes with a Go
    `SetHead` through the PostgreSQL WAL advisory lock), and `Close` after the
    request workers have joined.
- Read semantics: `ReadFile` opens a `REPEATABLE READ READ ONLY` transaction, resolves
  Head (pinned Snapshot Layer) vs unpinned (latest Snapshot + Active Snapshot Layer),
  clips to signed i64 range, assembles Visible Chunks in ascending
  `snapshot_layer_id, id` order with committed chunks fetched by inclusive object
  range and active-layer bytes from memory, returns zero bytes for empty/out-of-range
  reads exactly like Go.
- Write semantics: rejects Head-pinned files with `cannot write to file: ...`.
  Reconcile any Uncertain Commit before appending; retire the stale Active
  Snapshot Layer if it landed. Fill gaps with implicit zero chunks up to `offset`
  when writing past EOF and record contiguous Snapshot Layer ranges. Copy active
  layer data/chunks to owned values before escaping any lock.
- `SizeOf` = max committed chunk end (up to Head if pinned) vs active-layer chunk end;
  unpinned includes active layer; committed-highest is authoritative when pinned.
- `Checkpoint(filename, tag)` and `CheckpointWAL(filename)` capture an owned Candidate
  under the file gate and call the writer. Retire the Active Snapshot Layer if the
  request produced a Snapshot Commit or confirmed an earlier commit of the same
  Candidate, even if the current request subsequently failed.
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
  `checkpoint_wal(dbFilename, fingerprint)`, `clear_wal_generation(dbFilename)`,
  `check_wal_writable(dbFilename)` and a synchronous WAL mutation under the WAL Head
  lock; implemented in `wiring` over `storage`. Blood 0.0.23 does not support a
  block parameter in the service declaration. The service passes a closed Create
  or Write request, and `wiring` invokes the local mutation in the
  `storage.Manager.with_writable_wal` block.
- Operations and gating:
  - `GetFileSize`, `GetModTime`, `Exists`, `Read`, `Sync` take that WAL's gate
    (filesystem reads/sync).
  - `Create` and `Write` run their filesystem mutation as the `with_writable_wal`
    body (WAL gate held; no Database File gate).
  - `Remove`: takes WAL gate, checks writable, then calls `CheckpointWAL` (which takes
    the Database File gate in the fixed order WAL gate → Database File gate), then
     removes the local file and clears the durable generation; fingerprints first-failure contents; retry allowed only if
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
     all `database_files` excluding names matched by `wal.IsWALFile`, plus visible WAL files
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
  receive loop) and all `fuse_reply_*` calls. Use a flat request/reply ABI with opaque,
  request-lifetime handles, explicit statuses/out parameters and C-side layout asserts.
  Only Blood-to-C calls cross the ABI; all libfuse callbacks remain in C.
- **Admission and deferred replies:** a fixed set of C receivers drives
  `fuse_session_receive_buf` / `fuse_session_process_buf`. A callback copies request
  data into a bounded slot, registers its interrupt latch, publishes the descriptor,
   and returns. Neither waiting for a worker nor waiting for a free slot may block a
   receiver: interrupts arrive on the same session. Handle no-reply/control operations
   without using a data slot. At capacity, reject before enqueue or backend work with
   `EAGAIN`, including Database File writes, WAL mutations and Checkpoints. The write
   acceptance case verifies no partial effects and a successful retry.
   Negotiate a maximum 128 KiB write like the Go mount so an identical DuckDB write
   sequence captures identical Candidate chunk boundaries.
- Blood `main` owns one long-lived PostgreSQL pool and HTTP Reactor plus the mount
  services. Use a bounded set of plain scoped worker `fork`s (default 16, configurable,
  no more than the slot capacity). Workers borrow the shared pool and inherit
  `http.Client`; install transaction-bound query layers as needed inside the worker.
  Workers drain requests through FFI, run `fsx`/storage/WAL synchronously and respond
  through C helpers. No storage-owned task pool or detached tasks.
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
- Request lifetime: copy names (bounded by Linux `NAME_MAX` plus terminator) and
  write bytes before returning from the C callback. The shim retains the request
  and owns its buffers through reply; Blood borrows reply buffers only during the
  admitted request. Unregister the interrupt hook before replying and recycling the
  slot. Complete each request exactly once, including reply-send failures and
  `fuse_reply_none` for FORGET. Prevent a late event or reply from targeting a reused
  slot. Error values become status codes before crossing FFI.
- Mount lifecycle: preserve `quackfs -mount <mountpoint> -wal-path <dir>` foreground
  blocking behavior; mount options `fsname=quackfs` (test-only `subtype` via binding
  API, not CLI); shim sequence `fuse_session_new` → `fuse_session_mount` → install
  signal handlers → fixed receive/process loop. `fusermount3 -u` unmounts cleanly;
  mount/loop errors log and exit nonzero. The proposed clean `SIGINT`/`SIGTERM`
  behavior is in [Read parity decisions](#read-parity-decisions). Do not override
  inherited `SIG_IGN`.
- Request cancellation: the C interrupt handler only latches the interrupt on its
  slot and may issue a nonblocking wakeup. A canceled queued request can return
  `EINTR` before any I/O. For active work, one bounded watcher `fork` watches the
  latch and the shutdown signal, and cancels that request's ambient Blood scope.
  This wakes cancellable coordinator, PostgreSQL, and HTTP waits. The watcher exits
  on completion and joins before the slot is recycled. Cancellation must still
  progress when every data slot is full and at small worker widths; the wakeup
  cannot require admission to the data queue.
- Shutdown: stop admission and wake the C receivers and waiting workers, finish or
  cancel admitted work, and join both groups before removing handlers, unmounting,
  destroying the libfuse session and closing storage/pool/Reactor resources. Keep
  the session and interrupt slots live until outstanding replies and watchers are
  finished.
- **Traps:** fail-stop process abort. There is no `blood_last_trap_code` check, no
  trap-to-`EIO`, no poisoned-lock recovery (prototype #82 proved the hook inert in
  executable builds). Protocol/storage code under locks avoids asserts, unwraps, and
  trap-prone arithmetic; trap is a slice stop condition.

#### `wiring`

- Preserve environment contract/defaults: `POSTGRES_*`, `AWS_ENDPOINT_URL`
  (`http://localhost:4566`), `AWS_REGION` (`us-east-1`), `S3_BUCKET_NAME`
  (`quackfs-bucket`), optional `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`/
  `AWS_SESSION_TOKEN`, `LOG_LEVEL`; `sslmode=disable`; fail-fast startup checks.
- The mount runtime owns PostgreSQL, S3/HTTP, storage and, in the write slice,
  WAL services. WAL path defaults to `$HOME`.
- The runtime is a linear resource bundle with cleanup guards. The mount root
  installs live layers and closes them in reverse ownership order.
- `wiring` owns the narrow live layers implementing `wal.DatabaseWAL`,
  `fsx.FileStore`, `fsx.WalStore`, and `objectstore`/Postgres runtime dependencies over
  concrete `storage`/`wal` managers. `apps/quackfs` implements `fuse3.Backend` over
  `fsx`.

### Prototype Implementation Notes Carried Forward

From prototype #82 (branch `prototype/82-read-only-time-travel-mount`, commit
`eb1efb7`, not merged):

- `http.Client` rejects a caller-supplied `Host` header; the signer must canonicalize
  `host` matching the URL host/port while the HTTP layer writes the header from the
  URL. Verified GET path against LocalStack.
- A follow-up [bridge integration spike](https://github.com/vinimdocarmo/quackfs/issues/78#issuecomment-8079854955)
  proved one pool and Reactor shared by plain scoped Blood workers, client-visible
  `EINTR` for stalled HTTP headers/body and an active PostgreSQL wait, concurrent reads,
  and bounded shutdown. The held PostgreSQL reply was exercised in a separate probe.
  The mount spike used a minimal backend and name tags; the read gate still covers
  the real storage path and ABI.
- Language friction found: `try` wraps one failure type; interpolation of fields uses
  `${row.field}`; `str` slices use `.clone()`; `Vec` has no `resize`; `region` is a
  keyword; `.len` is a method (struct fields differ).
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
   gate. Outputs and captured Candidates are owned copies. DB-only paths rely on
   PostgreSQL transactions/constraints. Different files proceed concurrently;
   storage/WAL execute synchronously on the calling Blood worker thread.
2. **Read coherence.** `ReadFile`/`SizeOf` hold the file gate across their `REPEATABLE
   READ READ ONLY` transaction and object fetch, so local active-layer/checkpoint
   changes cannot interleave; cross-manager changes are pinned by repeatable-read and
   Head resolution.
3. **Cross-manager safety.** Exact transaction-scoped advisory locks serialize per-file
   publishers/Head mutations across Managers; Reservation commits before upload;
   immutable no-clobber `PutObject` uses digest-keyed Reservation ID; upload happens
   inside the Snapshot Commit transaction under the advisory lock; Snapshot Layer ID
   reconciliation resolves Uncertain Commits; duplicate tags rejected under lock.
4. **Cancellation safety.** A bridge watcher cancels only its request's Blood scope;
   canceled waits map to `EINTR`. `WithWritableWAL` checks cancellation before the
   mutation, then its local mutation and deferred rollback ignore cancellation so
   Head cannot change between verification and completion. Prove this through the
   write gate. Canceled PG leases are rolled back or discarded, never returned with
   a transaction/advisory lock. Snapshot Commit cancellation leaves reusable
   Reservations; ambiguous Snapshot Commits are reconciled.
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
   returning canceled. After acquisition, async client waits must observe the
   request scope, except for the shielded WAL mutation/rollback.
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
  stress (`Remove` vs an external Go `SetHead` and `Checkpoint`).
- Native concurrency suite runs `blood test --release --tsan` plus repeated stress runs.
- Exercise `FUSE_INTERRUPT` with the actual metadata and object reads in `read-mount`,
  including a withheld PostgreSQL reply and an unrelated successful concurrent
  read. Differential/parity harness per the next section.

## Storage Compatibility Boundary

**Preserve against the relevant Go oracle:**

- `db/schema.sql` and in-scope SQL semantics and orderings; apply the oracle schema
  externally with `psql --single-transaction`. Blood owns no DDL or migrations.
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
  reconcile, original failure preserved), inclusive Range GET and byte-count check.
- Env vars/defaults, mount flags/messages/exit codes, mount filename rules/legacy
  names, FUSE cache timeouts/attr modes/`direct_io`/`poll → ENOSYS`, Head/WAL visibility
  semantics, and in-scope error message prefixes, subject to approved parity
  exceptions.

**Internal changes:**

- `Manager.mu`/`WALManager.mu` `sync.RWMutex` replaced by per-Database-File and per-WAL
  coordinators/gates; different files can proceed concurrently.
- Storage/WAL execute on Blood bridge worker threads rather than libfuse C callback
  threads (inverted request bridge); semantics of individual operations unchanged.
- Each Blood request scope is cancellable from its bridge slot; the one bounded
  watcher is part of the bridge, not the storage protocol.
- Blood traps abort the process (fail-stop) rather than Go panics/errors; normal error
  paths preserve Go errno/message parity.

No persisted-format change is allowed without a separate decision and its own
correctness/migration proof.

### Read parity decisions

The [read gate decision](https://github.com/vinimdocarmo/quackfs/issues/86#issuecomment-8100065568)
approved these scenario-level exceptions for `read-mount`. They do not carry over to
the write slice, which has its own admission requirement and an empty allowlist.

| Scenario | Go oracle | Proposed Blood behavior and comparison |
| --- | --- | --- |
| Admission slots deliberately filled by stalled requests; another valid read request arrives | No explicit queue-full errno from the Go FUSE server. | Reject before enqueue/backend work with `EAGAIN` (11); only the overload probe may differ in its admission result/errno. Require exact persisted state, prompt interrupt of admitted work, and recovery after freeing a slot. No general `EAGAIN` allowance or assumption that the kernel retries it. |
| S3 proxy ignores the requested Range and returns HTTP `200` with the expected byte count | Go accepts the response body and only checks its length. | Require `206`; return `EIO` on the read. Allow only the outcome/bytes difference for this proxy response. Valid `206` range reads must still match exactly. |
| `SIGINT` or `SIGTERM` with default disposition while the mount is serving | Go installs no graceful handler; the harness may need to clean up the mount. | Cancel or drain requests, unmount and exit 0 within a deadline. Record this as a Blood lifecycle requirement and allow only the signal-exit/automatic-unmount difference from the oracle. Explicit `fusermount3 -u` still has an equivalence case. |

## Verification Harness

See the mount scope update in [#79](https://github.com/vinimdocarmo/quackfs/issues/79#issuecomment-8079855004).

### Two Layers

1. **Ported Blood suite** under the packages: behavior-level port of Go tests into
   Blood tests (Pure/Sandboxed cacheable units + tagged HostEffectful integration tests
   when Postgres/LocalStack/FUSE is required). Port each in-scope Go test's intent,
   scenario, data, and assertions. Re-express internal Go concurrency tests as
   deterministic Blood seam/property tests following #76/#77.
   Retired behavior is recorded with rationale and replacement coverage.
2. **Differential harness** in `tests/parity/`: Python 3 stdlib driver orchestrating
   shell scenario steps with `psql`, `curl`/`awslocal`, `duckdb`, `fusermount3`.
   It runs the pinned Go oracle binary and the Blood binary through identical scenarios
   and compares canonical observations. Runs are serialized, use unique per-run
   database/bucket names, and clean up afterward; never touch default `quackfs`/
   `quackfs_test` databases or default test bucket. LocalStack auto-detected at
   `localhost:4566` or `host.docker.internal:4566`.

- `tests/parity/oracle.lock`: `read-mount` pin
  `388430245322a23799eaab1acc2b7a6e2bd0e2f5` and, after #87's entry decision, the
  write pin. Cache builds by SHA; move pins only by explicit decision.
- `tests/parity/ledger.json`: map each in-scope Go mount/storage test to a Blood
  test, differential scenario, or retirement rationale. Record scope exclusions
  for Go CLI, browser, and CLI-only workflows.
- Modes:
  - **Equivalence**: fresh per-run PG DB + S3 bucket per implementation, identical
    implementation-independent seed and scenario script; canonical observations
    compared.
  - **Handoff**: one shared DB + bucket where Go writes/checkpoints and Blood
     continues from that exact state, and the reverse direction (Blood→Go), proving
     persisted-format compatibility. `write-and-checkpoint` runs both directions;
     `read-mount` uses equivalence on Go-seeded fixtures.
- Concurrent interleavings are never diffed; covered by property/seam tests.

### Comparison Matrix and Normalization

- **FUSE**: exact read bytes (full, partial, chunk boundaries, sparse gaps), size/type/
  mode, errno on failures, WAL visibility/EROFS, clean unmount; directory listings as
  sorted sets; stat timestamps checked for update invariants only, not raw values.
- **Mount command**: check mount flags, startup failures and exit status; compare
  emitted exit codes unless a scenario has an approved exception.
- **PostgreSQL**: exact schema; rows compared as canonical relational isomorphism by
  mapping surrogate IDs and generated UUIDs through structural role/first reference
  while preserving foreign keys and defined orderings (newest-first history).
  Verify generated Version Tag UUID format/uniqueness before replacing them by
  role tokens; explicit tags, ranges, sizes and Candidate digests are exact.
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
  Clang 16 and its matching `libclang-rt-16-dev` TSan runtime, `libfuse3-dev`,
  `pkg-config`, and Blood v0.0.23. Keep lld off focal arm64 and verify the TSan
  smoke test runs on the native CI runner. Run
  `make check-blood`, `make test-blood`, and `make parity` with Blood/Go oracle caches.
- Parity driver records canonical dumps, diffs, and logs under gitignored
  `.parity-artifacts/<slice>-<timestamp>/`.

## Slice Plan and Gates

After the [#85](https://github.com/vinimdocarmo/quackfs/issues/85) gate preparation,
deliver `read-mount` then `write-and-checkpoint`. Each slice manifest lists
required Blood tests, differential scenarios, any handoff scenarios, and
allowlist entries. Gate records and status live in [GATES.md](./GATES.md).

### Standard Gate and Stop Conditions (all slices)

**Gate commands and evidence:** `make check-blood`, `make test-blood`,
`make parity SLICE=<id>`, complete `tests/parity/ledger.json` coverage for the slice,
evidence under `.parity-artifacts/<id>-<timestamp>/`. Both slices run the native
concurrency suite with `blood test --release --tsan` and repeated stress runs.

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

### Slice 1 — `read-mount`

- **Work:** [#86](https://github.com/vinimdocarmo/quackfs/issues/86); manifest
  `tests/parity/slices/read-mount.json`. Go to start after #85; no read gate is passed yet.
- **Parity scope:** workspace/package skeleton (first task: compile the skeleton and
  validate exact Blood `0.0.23` signatures/manifest authority lines against this
  contract, without changing semantics) plus the read-only time-travel FUSE mount over
  Go-seeded PostgreSQL + LocalStack. Covers root/directory lookup, getattr, readdir;
  Database File lookup/getattr/open/read/release/forget; `direct_io`; exact cache
  timeouts; `poll → ENOSYS`; writes to a Head-pinned Database File → `EROFS`;
  mount exit and unmount. Reads cover pinned-Head and unpinned committed
  Snapshots, one Snapshot per read, multi-chunk, overlapping Snapshot Layers, sparse
  gaps, one-byte/full/partial reads, real DuckDB bytes, Head switch without remount,
  and concurrent readers. Uses the single long-lived runtime with the inverted worker
  bridge from #78 and its per-request scope watchers. Storage implements only
  the read subset.
- **Excluded:** Active Snapshot Layer, all WAL operations, Checkpoint/Snapshot Commit,
  the prototype's synthetic `.history` surface, and mutation behavior on
  unpinned files. Change fixture Heads out of band using SQL or Go `op`.
- **Acceptance gate:** equivalence against the pinned Go oracle. Record real
  DuckDB queries through the mount, pinned and unpinned, including
  multi-chunk/sparse/one-byte cases and Head changes without remount. With the
  shared pool and Reactor, verify client-visible `EINTR` on delayed HTTP and
  PostgreSQL I/O (including a withheld reply), unrelated successful reads,
  correct lease cleanup, and bounded shutdown at saturation. Link approved
  parity exceptions and record the result before requesting a go for writes.

### Slice 2 — `write-and-checkpoint`

- **Work:** [#87](https://github.com/vinimdocarmo/quackfs/issues/87); manifest
  `tests/parity/slices/write-and-checkpoint.json`. Requires recorded `go` after
  the read gate, an explicit write oracle/WAL protocol decision (including #66),
  and a write saturation policy with understood retry/side effects.
- **Parity scope:** create and mutate Database Files on the mount, preserve
  truncate/setattr/fsync behavior and Head guards, manage WAL Files, and
  Checkpoint on DuckDB WAL removal. Preserve the selected Snapshot Commit,
  Reconciliation and Reservation protocol, byte-identical Candidate digest,
  and WAL mutation shield. Keep the chosen cross-manager lock and publication
  guarantees. Use Go `op` or SQL when needed to arrange fixtures or inspect
  history; the Blood port does not implement those operations as commands.
- **Acceptance gate:** standard gate and full `make parity` across both
  manifests, with a complete mount ledger. Real DuckDB writes and Checkpoints
  through the Blood mount; Go continues that persisted state, and Blood
  continues state written by Go. Cover lost commit replies, Reconciliation
  followed by a later failure, Reservation reuse, Head/WAL serialization and
  restart/replay under the selected oracle. Record the final mount go/stop.

### First Tasks for `read-mount`

1. Compile the Blood workspace skeleton `blood/`, confirm manifest authority lines and
   exact Blood `0.0.23` signatures/ABI contracts; record any compiler-required
   adjustments that preserve the locked semantics (and stop if a settled decision or
   format would change).
2. Adapt the verified deferred-reply bridge in `fuse3`. Exercise the real
   name/descriptor ABI, fixed workers, per-request watcher, and clean mount lifecycle.
3. Implement `model`, `pg`, `metadata`, `s3`, `objectstore` read paths with deterministic
   seam tests (codecs, XML, SigV4 and read retries).
4. Implement `fsx` read node semantics and `apps/quackfs` `fuse3.Backend` mapping.
5. Add `wiring` full-runtime composition, Makefile `check-blood`/`build-blood`/
   `test-blood`/`parity`, separate `blood` CI workflow, `tests/parity/` oracle lock,
   fixtures, ledger, and slice manifest.
6. Run the `read-mount` gate, record evidence in `GATES.md`, and hand the
   go/stop decision to vinimdocarmo.

## Remaining Risks and Accepted Constraints

| Risk | State / Mitigation |
| --- | --- |
| Blood v0.0.23 is pre-alpha; compiler/std/package bugs can appear | Local packages only; stop condition 3 tracks upstream blockers separately. Prototype #82 built and ran cleanly under Clang 16. |
| Real mount integration passed with a small backend | The read gate exercises the production descriptor layouts, metadata and S3 paths, held replies, and saturated shutdown; the spike is not gate evidence. |
| Overload rejects requests in the integration spike | `EAGAIN` was visible to callers. Decide exact read exceptions and revisit write admission before implementing mutations. |
| Blood traps abort the process (fail-stop); no `EIO` recovery | Accepted contract (#78). Protocol/storage code avoids trap-prone paths; any trap triggers stop condition 4. |
| Blood TLS and cryptography are explicitly unaudited pre-alpha | LocalStack parity uses cleartext HTTP. Real HTTPS inherits this caveat; production cutover is out of scope. |
| LocalStack 4.14.0 does not enforce SigV4 signatures | Signer verified by published AWS vectors and independent stub/vector tests; package tests cover wire semantics. |
| Missing FUSE/S3 packages remain local on `blood` | Upstreaming deferred; no Blood std/upstream edits in this rewrite. |
| Go `main` moved after the `read-mount` pin | `write-and-checkpoint` must record a write oracle and restart/Reconciliation contract before implementation. |
| No fixed schedule/obligation to finish | Motivation is curiosity/learning; each slice stops by default unless the user records `go`; "don't rewrite" is valid at any gate. |

## Recording Progress

- Gate records and verdicts: [GATES.md](./GATES.md).
- Decisions index: map [Rewrite QuackFS in Blood](https://github.com/vinimdocarmo/quackfs/issues/67).
- Snapshot Commit contract: [ADR 0001](../docs/adr/0001-snapshot-commit-module-contract.md).
- Terms: [GLOSSARY.md](../GLOSSARY.md).
