# Audit: Blood v0.0.23 PostgreSQL client support for QuackFS metadata

Ticket: [#69](https://github.com/vinimdocarmo/quackfs/issues/69) (map [#67](https://github.com/vinimdocarmo/quackfs/issues/67)).

## Evidence base and verification status

**Verified facts** come from source inspection at fixed commits:

- **Blood v0.0.23** — tag commit `f3fc22cb0beab5bef698feaf274a7d472deb61af` (`release: prepare v0.0.23`), packages `pkg/pg`, `pkg/sql`, `pkg/sql/pg`, and `pkg/pool`.
  Source references below of the form `pkg/pg/tx.blood:110-155` point to
  `https://github.com/anomalyco/blood/blob/f3fc22cb0beab5bef698feaf274a7d472deb61af/pkg/pg/tx.blood#L110-L155`
  (analogous URLs for the other paths). READMEs under those packages are cited as primary package docs.
- **QuackFS `main`** — commit `388430245322a23799eaab1acc2b7a6e2bd0e2f5` (the parent of this research branch).
  References such as `db/schema.sql:1` point to
  `https://github.com/vinimdocarmo/quackfs/blob/388430245322a23799eaab1acc2b7a6e2bd0e2f5/db/schema.sql#L1`.
- PostgreSQL 12 server defaults cited from the official PostgreSQL 12 documentation
  ([`password_encryption`](https://www.postgresql.org/docs/12/runtime-config-connection.html),
  [password authentication](https://www.postgresql.org/docs/12/auth-password.html)) where the
  repository's own `.devcontainer/` configuration is evaluated.

**Unverified / not executed in this audit (assumptions called out in §4):**

- No Blood program was compiled or run, and no live PostgreSQL connection was made. Everything
  about Blood's runtime behavior is inferred from the v0.0.23 source and its scripted tests.
- The Dev Container's actual password hash and authentication request were not inspected on a
  running server; the MD5 conclusion is inferred from `.devcontainer/postgresql-init.sh`, the
  Ubuntu focal PostgreSQL 12 package, and PostgreSQL 12's documented default.
- No recommendation here was tested against the wire-level `PGProxy` harness.

## Bottom line

Blood v0.0.23 has a real PostgreSQL wire client (`pkg/pg`) with transactions, extended-query
parameter binding, typed codecs, prepared-statement caching, and a bounded pool adapter
(`pkg/sql/pg`) over `pkg/sql` and `pkg/pool`. All SQL features QuackFS actually sends are
server-side SQL, so they are reachable through raw SQL on either layer:

- **Workable now (with small adapters):** CRUD, joins, `RETURNING`, `ON CONFLICT`, `INT8RANGE`
  operators/casts, `ON` conflict handling, `EXISTS`/`LIMIT`, bytea/UUID/range binding and
  decoding, multi-statement DDL, read-only repeatable-read transactions, transaction-scoped
  advisory locks, unique/FK/check/constraint SQLSTATE detection, bounded connection pooling,
  and statement timeouts configured server-side.
- **Critical environment prerequisite:** Blood v0.0.23 **rejects MD5 authentication** and only
  supports SCRAM-SHA-256 (plus cleartext only with explicit `sslmode=disable`). The authoritative
  Dev Container configures PostgreSQL 12 with `md5` `pg_hba.conf` entries and resets the password
  under PostgreSQL 12's default `password_encryption = md5`; that produces an
  `AuthenticationMD5Password` request on a fresh container. Either switch the container to
  SCRAM-SHA-256 or add MD5 support upstream; a local package cannot easily patch this because the
  startup handshake is private to `pkg/pg` (§2.10).
- **Main client gap:** there is no per-query timeout, cancellation context, or PostgreSQL
  `CancelRequest` API. Normal query I/O has no deadline; only the connect/startup handshake is
  bounded. QuackFS currently relies on Go `context` cancellation and tests it, so cancellation
  parity needs server-side timeouts, a helper using a second connection to call
  `pg_cancel_backend(pid)`, or an upstream `pkg/pg` change (§2.8, §3).
- **Smaller gaps that fit a local package:** no advisory-lock helper (especially safe session-lock
  ownership for a pooled connection); `sql.pg` has no typed `INT8RANGE`/`UUID`/`TIMESTAMP`
  `FromVal`/`ToVal` adapters in `sql.Row` even though `pkg/pg` has UUID/range codecs; and
  `sql.Error` loses exact SQLSTATE/diagnostic text (the pool's `last_server_error` is a racy
  pool-wide snapshot).

---

## 1. QuackFS metadata access inventory

### 1.1 Schema (`db/schema.sql`)

All features below are exercised by `psql -f ./db/schema.sql` in `Makefile` (`db.init`/`db.test.init`),
not by Go code; the Go process only runs queries against an already-created schema.

- `CREATE EXTENSION IF NOT EXISTS btree_gist` (`db/schema.sql:1`) — prerequisite for GiST equality
  in the exclusion constraint; privileged DDL.
- `BIGSERIAL PRIMARY KEY`, `TEXT UNIQUE NOT NULL`, foreign keys, `CHECK (octet_length(...) = 32)`,
  composite `UNIQUE`, composite primary key (`db/schema.sql:3-37`).
- `INT8RANGE NOT NULL` columns and a GiST exclusion constraint
  `EXCLUDE USING GIST (snapshot_layer_id WITH =, snapshot_layer_range WITH &&)`
  (`db/schema.sql:40-48`), enforcing non-overlapping `snapshot_layer_range` per Snapshot Layer.
- Nullable `TIMESTAMP DEFAULT CURRENT_TIMESTAMP` columns (`version_tags.created_at`,
  `snapshot_layers.created_at`, `chunks.created_at`, `heads.created_at`; `db/schema.sql:10-14,17-22,40-48,51-57`).
  Because they are not `NOT NULL`, sqlc models them as `sql.NullTime` (`db/sqlc/models.go`), and
  `op log` prints `N/A` when null, otherwise formats `2006-01-02 15:04:05.000` (`cmd/op/main.go:488-493`).
- GiST index on `(snapshot_layer_id, database_file_range)` plus B-tree indexes
  (`db/schema.sql:59-62`).

### 1.2 Queries and SQL features (`db/queries/*.sql`, `internal/storage/storage.go`)

- Positional parameters `$1..$4`, mostly at `:one`/`:many`/`:exec` boundaries (`db/queries/*.sql`).
- `INSERT ... RETURNING id` (`database_files.sql:4-5`, `version_tags.sql:1-2`,
  `snapshot_layers.sql:19-24`).
- Upsert `ON CONFLICT (database_file_id) DO UPDATE SET version_tag_id = $2, created_at = CURRENT_TIMESTAMP`
  (`heads.sql:1-5`).
- Range functions/operators: `UPPER(c.database_file_range)::BIGINT` (`chunks.sql:3,14`),
  `NOT isempty(c.database_file_range)` (`chunks.sql:12`), overlap `c.database_file_range && $3::INT8RANGE`
  (`chunks.sql:35`), insertion of `int8range` values (`chunks.sql:17-21`), and conditional filters
  `($1::BIGINT = 0 OR c.snapshot_layer_id <= $1::BIGINT)` (`chunks.sql:10,34`).
- Explicit casts on bind parameters (`::BIGINT`, `::INT8RANGE`) to pin PostgreSQL inference
  (`chunks.sql:10,35`, `database_files.sql:11`, `snapshot_layers.sql:54,59-60`).
- `INNER JOIN` across `chunks`/`layer_references`/`snapshot_layers`/`version_tags`/`heads`/
  `database_files`; multi-column `ORDER BY` and `LIMIT 1` (`chunks.sql`, `heads.sql`,
  `snapshot_layers.sql`, `version_tags.sql`).
- Insert-from-select `INSERT INTO layer_references ... SELECT ...` for cloning
  (`snapshot_layers.sql:50-60`).
- `DELETE` by ID / by head file ID (`heads.sql:13-15`, `reservations.sql:15-19`).
- Transaction-scoped advisory locks:
  - one-argument `pg_advisory_xact_lock($1::BIGINT)` (`database_files.sql:10-11`);
  - two-integer key `pg_advisory_xact_lock($1::integer, hashtext($2))` with namespace `0x57414c`
    and `dbFilename` hashed server-side (`internal/storage/storage.go:554-563`, used by
    `WithWritableWAL` and `SetHead`).
- No `FOR UPDATE` / `FOR SHARE` row locks, no stored procedures, no `LISTEN`/`NOTIFY`, no arrays or
  JSON in production queries, no `COPY`. Session-level advisory locks (`pg_advisory_lock`) are not
  used by current production code; only transaction-level locks are used.

### 1.3 Access patterns in Go that the Blood port must preserve

1. **Bound metadata store** — `MetadataStore` holds `*sqlc.Queries`; `WithTx(tx)` returns a copy
   bound to `*sql.Tx`, so every method executes on the pool by default or on the transaction's
   connection when wrapped (`internal/storage/metadata/metadata.go:52-73`). This is the Go analogue
   of `provide { sql.InTx(tx.id()) }` or passing `TxScope.In(tx_id)` in Blood.
2. **Repeatable-read read-only snapshots** — `ReadFile` and `GetSnapshotHistory` start a
   `BeginTx` with `Isolation: LevelRepeatableRead, ReadOnly: true`, and run all lookups (Head,
   chunks, object keys, history tags) inside it, committing at the end with `defer tx.Rollback()`
   (`storage.go:188-230, 811-846`). This guarantees a read never mixes a Head with chunks from a
   later Snapshot Commit; `internal/storage/read_snapshot_test.go` covers the race.
3. **Object-store reads inside a transaction** — `ReadFile` calls `getChunkData` while the read
   transaction is open; the transaction-bound `meta` is passed in specifically because using the
   pool-backed store would need a second connection and would park forever on a capped pool
   (`storage.go:615-637`; test `internal/storage/capped_pool_test.go:20-54`). The same applies to
   maximum pool size 1 and `sql.pg`'s transaction ownership rules.
4. **Clone transaction** — `Clone` takes the manager mutex, starts a default-isolation
   (`READ COMMITTED`) transaction, resolves source ID/tag/snapshot layer, inserts the target
   `database_files` row, copies `layer_references`, and commits; a `23505` unique violation on the
   target name maps to `"target file %q already exists"`
   (`storage.go:332-422`, test `clone_test.go:517-561`). Rollback is deferred and panic-aware.
5. **Head mutations with two advisory-lock domains** — `SetHead` begins a transaction, takes the
   two-integer WAL lock by filename (`lockWALHead`), then the one-bigint checkpoint lock by file ID
   (`lockDatabaseFileForHeadUpdate`), resolves the Version Tag, upserts the Head, and commits
   (`storage.go:641-710`). `DeleteHead` takes only the one-bigint lock, deletes, and commits
   (`storage.go:740-773`). `lockAndReconcile` in `snapshotcommit` takes the one-bigint lock for
   each commit/reconcile transaction (`internal/storage/snapshotcommit/snapshotcommit.go:378-402`).
   The two lock key spaces are intentionally separate: bigint checkpoint lock vs two-int WAL lock
   namespaced by `0x57414c`.
6. **Pinned connection with a lock-only, rollback-only transaction** — `WithWritableWAL` explicitly
   checks out one `*sql.Conn` (`mgr.db.Conn(ctx)`), begins a `READ COMMITTED` transaction with
   `context.WithoutCancel(ctx)`, takes the two-int WAL advisory lock, re-checks the Head inside the
   transaction, runs a local filesystem `mutate()` callback, and returns. The deferred
   `tx.Rollback()` releases the advisory lock; the transaction is never committed
   (`storage.go:520-552`). Cancellation is deliberately detached from the transaction so a local
   syscall in progress does not lose the lock mid-operation.
7. **Two-phase Snapshot Commit under the checkpoint advisory lock** —
   `snapshotcommit.Writer.Commit` loops on `tryCommit`; each attempt is one transaction that begins
   with `lockAndReconcile(databaseFileID)` (`storage.go` equivalent `LockDatabaseFileForCheckpoint`).
   For a candidate with data it first finds/inserts a `reservations` row and **commits that
   transaction**, returns `retryInNewTransaction = true`, and starts a fresh transaction
   (`snapshotcommit.go:221-298`). The second transaction re-takes the advisory lock, inserts
   Version Tag + Snapshot Layer, then calls **S3 `PutObject` while the Postgres transaction and
   advisory lock are still open**, adds the Layer Reference, re-queries committed chunks to rebase
   sparse gaps, inserts chunks, deletes the Reservation, and commits
   (`snapshotcommit.go:300-357, 404+`). On commit failure it records an in-memory Uncertain Commit
   and later `Reconcile` re-takes the lock to see whether the commit landed
   (`snapshotcommit.go:342-402`).
8. **No-rows semantics as domain errors** — metadata methods convert `sql.ErrNoRows` to
   `types.ErrNotFound` or zero/empty values depending on method: `GetDatabaseFileIDByName`,
   `FindReservation`, `GetVersionTagIDByDatabaseFileAndTag`,
   `GetSnapshotLayerIDByDatabaseFileAndVersionTagID`, `GetHeadVersionTag` return
   `types.ErrNotFound`; `CalcSizeOf` returns `0`; `GetObjectKey` returns `""` with no error
   (`metadata.go:75-104, 172-182, 232-272, 367-377`).
9. **Error classification** — the only SQLSTATE check in production code is
   `isUniqueViolation` using `*pq.Error` code `"23505"` in `Clone` (`storage.go:419-422`).
   Other DB errors are wrapped with `fmt.Errorf` and surfaced; read-only rejection is a domain
   `types.ReadOnlyError` built when a Head exists (`db/types/errors.go`). The schema's exclusion
   constraint violation (`23P01`) and FK/check errors are not specially type-switched in Go.
10. **Wiring and connection lifecycle** — `internal/wiring/wiring.go` builds a lib/pq keyword DSN
    from `POSTGRES_HOST/PORT/USER/PASSWORD/DB` with `sslmode=disable`, calls `sql.Open` and
    `db.Ping()` at boot, and returns `db.Close` as cleanup (`wiring.go:59-87`). `Open` also wires
    LocalStack S3; `OpenMetadata` supplies a fail-loud unavailable object store (`wiring.go:20-57`).
    There is no explicit pool sizing in production wiring; `database/sql` defaults apply, while
    tests cap connections via `SetMaxOpenConns(1)` / `(2)` (`capped_pool_test.go:29`,
    `read_lookup_test.go:25`, `cmd/op/log_integration_test.go:30`).
11. **Cancellation in tests and op UI** — `read_lookup_test.go:71-117` cancels a `ReadFile` blocked
    on a table lock and accepts either `context.Canceled` or SQLSTATE `57014`; it also tests
    server-side `SET statement_timeout = '250ms'` producing `57014`. The interactive `op log`
    cancels an in-flight head mutation on quit and expects `context.Canceled`
    (`cmd/op/main_test.go:863-895`). `WithWritableWAL` uses `context.WithoutCancel` specifically to
    keep its lock transaction alive across local syscalls (`storage.go:534-536`).
12. **Test-only PostgreSQL SQL** — tests use `LOCK TABLE ... IN ACCESS EXCLUSIVE MODE`, `SET
    statement_timeout`, `SELECT ... FROM pg_locks`, `pg_backend_pid()`, `ANY($1)` with `pq.Array`,
    and a TCP proxy that delays messages whose SQL text contains sqlc `-- name:` markers
    (`internal/storage/read_lookup_test.go:49-115`, `pin_serialization_test.go:123-138`,
    `cmd/op/log_integration_test.go:33-118`, `internal/quackfstest/pgproxy.go:98-106,217-240`).
    These are not production queries, but the parity harness needs equivalents (§2.11).

---

## 2. Blood v0.0.23 capabilities

### 2.1 Packages and layers available

| Package | Role in v0.0.23 | Key source |
|---|---|---|
| `pkg/pg` | PostgreSQL v3.0 wire client: linear `Conn`, startup/auth/TLS, simple and extended queries, transactions/savepoints, COPY, pipeline, LISTEN/NOTIFY, prepared-statement cache, value codecs, errors. No pool. | `pkg/pg/README.md:11-28` |
| `pkg/sql` | Driver-independent `sql.Db` service, query builder (`sql"..."`), typed `Row`/`FromVal` decoding, transactions/`InTx` savepoints, retries, middleware, `sql.Error` taxonomy. No network. | `pkg/sql/README.md:1-21,54-106` |
| `pkg/sql/pg` | PostgreSQL adapter implementing `sql.Db` and peer service `Pg`, plus bounded `Pool` over `pkg/pg` + `pkg/pool`. | `pkg/sql/pg/README.md:12-21,47-78` |
| `pkg/pool` | Generic bounded LIFO resource pool with idle TTL, max lifetime, linear checkout tickets. Pure Blood, no capabilities. | `pkg/pool/README.md`; `pkg/pool/types.blood:13-150` |

`pkg/pg` itself only offers a linear connection (`pkg/pg/conn.blood:286-308`); pooling comes from
`pkg/sql/pg.Pool` (`pkg/sql/pg/pool.blood:155-170`) or a caller-owned `pkg/pool.Pool`.

### 2.2 Transactions and isolation

- **Direct `pg.Conn`:** `Conn.tx` runs `BEGIN ... COMMIT`, requires `TxStatus.Idle` on entry,
  checks that `COMMIT` really committed and returns to `Idle`, rolls back on body error, and marks
  the connection closed if rollback/release fails while preserving the original error
  (`pkg/pg/tx.blood:101-151`, README `pkg/pg/README.md:35`).
- **Explicit options:** `TxOptions { isolation, read_only, deferrable }` and
  `format_begin_sql` emit `BEGIN ISOLATION LEVEL ... [READ ONLY] [DEFERRABLE]`; `Isolation` has
  `ReadUncommitted`, `ReadCommitted`, `RepeatableRead`, `Serializable`
  (`pkg/pg/tx.blood:4-36,128-151`).
- **Savepoints:** `Conn.savepoint` wraps a named savepoint, releases on success, and rolls back to
  it on failure; strict protocol checks are covered by source and tests
  (`pkg/pg/tx.blood:153-175`; README line 35).
- **`sql.pg`:** `Pg.begin_with(pg.TxOptions)` starts a transaction with explicit PostgreSQL
  options and returns a monotonic non-zero `tx_id` for `sql.Db.run(..., TxScope.In(tx_id))`,
  `sql.Db.commit/rollback`, or `sql.InTx` (`pkg/sql/pg/peer.blood:11-14`; `pool.blood:979-1016`).
  `sql.TxMode` maps as: `Deferred -> BEGIN`; `Immediate -> READ COMMITTED` (documented as
  PostgreSQL not having eager `BEGIN IMMEDIATE`); `Exclusive -> SERIALIZABLE`; `ReadOnly ->
  READ COMMITTED READ ONLY` (`pkg/sql/pg/convert.blood:76-89`). Therefore QuackFS's
  **RepeatableRead + ReadOnly** reads need `Pg.begin_with(pg.TxOptions{isolation: .RepeatableRead,
  read_only: true})`, not `sql.TxMode.ReadOnly`, or direct `pg.Conn.tx_with`.
- **Transaction handle lifetime and connection pinning:** `sql.pg` tracks active transactions in
  a pool registry; each `TxScope.In(tx_id)` checks out the same lease, and commit/rollback retire
  it. Operations on a `tx_id` with an operation in flight fail `sql.Error.Busy`; retired IDs fail
  `sql.Error.Transaction`; if a statement leaves the connection non-idle it is discarded
  (`pkg/sql/pg/README.md:64-71`; `pool.blood:979-1063`). Multiple concurrent transactions run on
  separate connections up to `max_size`.
- **Nested transaction caveat:** calling `sql.tx`/`tx_write`/`tx_retry` inside a transaction
  without `provide { sql.InTx(tx.id()) }` starts a **second transaction** (on PostgreSQL, another
  connection) (`pkg/sql/README.md:198-200`). This is why QuackFS's `WithTx`-threaded helpers must
  become either explicit `TxScope.In(tx_id)` calls or an `InTx` scope. If a Connection is capped at
  one, the nested path would wait/timeout for a second lease instead of silently borrowing the
  first.
- **Rollback-only lock transactions:** `Conn.tx`/`Conn.tx_with` and `sql.tx_with` commit on normal
  return (`pkg/pg/tx.blood:122-125,147-150`; `pkg/sql/tx.blood:18-35`). They do not express
  QuackFS's `WithWritableWAL` "never commit, roll back on success" pattern directly. The protocol
  supports raw `BEGIN`/`ROLLBACK` via `simple_query`, and the `sql.Db` service exposes
  `begin`/`commit`/`rollback` separately (`pkg/sql/db.blood:119-150`), so the pattern is still
  implementable with a small local helper around `sql.Db` or a raw `pg.Conn`; it is not first-class
  in the scoped transaction helpers.

### 2.3 Advisory locks (transaction and session level)

**No advisory-lock API exists in Blood v0.0.23.** A repo-wide search of `pkg/pg`, `pkg/sql`, and
`docs` for `advisory`/`pg_advisory` found no implementation or helper (only unrelated SQL in tests).
Both layers can still execute the SQL because `pkg/pg` sends arbitrary SQL and passes unknown
functions through unchanged:

- **Transaction-scoped (`pg_advisory_xact_lock`):**
  - `Conn.simple_query("SELECT pg_advisory_xact_lock($1::BIGINT)", ...)` or
    `Conn.query(...)`/`Conn.exec(...)` can run it inside an explicit transaction.
  - `Conn.exec` is usable for a `SELECT pg_advisory_xact_lock(...)` even though the statement
    returns a row: `run_extended(..., want_rows=false)` still decodes and discards `DataRow`
    frames, then syncs to `ReadyForQuery` (`pkg/pg/conn/startup_exec.blood:505-512,620-645`;
    `pkg/pg/conn.blood:678-680`). This directly matches QuackFS's sqlc `:exec` declarations
    (`db/queries/database_files.sql:10-11`; `storage.go:554-563`). The two-integer form with
    `hashtext($2)` is just SQL text and also works.
  - Through `sql.pg`, raw `sql.exec`/`sql.query_*` statements (or `sql"..."` queries with bound
    values) can call the same SQL inside a transaction; existing `$N` SQL is passed through
    unchanged by `translate_placeholders` when any unquoted `$N` exists
    (`pkg/sql/pg/convert.blood:130-160`). `sql.exec` routes through the same extended-query path
    (`pkg/sql/pg/pool.blood:868-907`).
  - The server lock lifetime is the transaction's lifetime, so the connection must be held in a
    transaction. With `sql.pg`, `TxScope.In(tx_id)` keeps the same leased connection for each
    call; with `pg.Conn`, `Conn.tx`/`tx_with` or manual `BEGIN`/`ROLLBACK` on one linear connection
    does the same. This covers QuackFS's current `LockDatabaseFileForCheckpoint`, WAL lock, and
    `WithWritableWAL` needs from the client side.
- **Session-scoped (`pg_advisory_lock`, `pg_advisory_unlock`, `pg_advisory_unlock_all`):** the SQL
  is sendable, but it must run on a connection the caller keeps dedicated until unlock/close.
  `sql.pg` explicitly exposes `Pool.acquire` returning a linear `Lease` with a public
  `conn: pg.Conn` for "dedicated session-scoped features such as LISTEN or COPY"
  (`pkg/sql/pg/README.md:55`; `pkg/sql/pg/pool.blood:91-97`; `pkg/sql/pg/peer.blood:6-9`), or a
  caller can open a `pg.Conn` directly.
  - **Safety caveat:** `Pool.release` only discards connections that are closed or not `Idle`; an
    idle connection holding a session advisory lock looks healthy and would be returned to the
    idle stack, leaking the lock to the next borrower (`pool.blood:567-601`). A local helper must
    either unlock before `Pool.release` or use `Pool.discard`; the same hazard applies to any
    session state changed with `SET` (including `statement_timeout`/`search_path`).
  - No client-side bookkeeping of held session locks exists; a local RAII/session wrapper is
    needed to make the ownership rule hard to get wrong. Current QuackFS production code uses only
    transaction-scoped advisory locks, so session locks are relevant only if the concurrency
    redesign (#76) chooses them.

### 2.4 Parameter binding

- **`pkg/pg` extended protocol:** `Conn.exec(sql, params: [Param], stmt_id, prepare)` and
  `Conn.query(...)` bind parameters with `Param { oid, binary, bytes: Option<Vec<u8>> }`
  (`pkg/pg/wire.blood:46-52`; `pkg/pg/conn.blood:674-689`). Constructors:
  - `Param.text(s)` -> text payload, `UNSPECIFIED` OID (`0`) (`conn.blood:10-13`);
  - `Param.null()` -> SQL NULL (`conn.blood:15-18`);
  - `Param.ext(oid, binary, bytes)` -> explicit OID and text/binary format (`conn.blood:20-23`).
- **Wire limit:** parameter count is encoded as signed 16-bit count; more than `32_767` parameters
  fails protocol encoding (`pkg/pg/wire.blood:13,152-156,368-374`; `sql.pg` enforces the same
  `MAX_PARAMS` and returns `sql.Error.Usage`; `pkg/sql/pg/convert.blood:4-6,254-265`). QuackFS
  queries bind at most four values, so this is not a concern.
- **Text vs binary:** client parameters are text unless `binary=true`; result-format count is
  always zero, so **results are always text format** (`wire.blood:367-399`). `Param.binary` can be
  used for explicit binary extension parameters, but no result binary decoding is requested by
  `pkg/pg`.
- **No named bind parameters:** placeholders are positional `$1..$n` on the wire. QuackFS's SQL
  already uses `$1..$4` (sqlc named args are compile-time only and emit `$N` casts).
- **`sql.pg` translation:** `translate_placeholders` rewrites unquoted `?` and `?N` to `$1..$N`
  outside strings, identifiers, dollar-quotes, line comments, and nested block comments; SQL with
  no `?` or with any existing unquoted `$N` is passed verbatim, and parameterless SQL is not
  rewritten at all (`convert.blood:130-220`). Thus QuackFS's existing `$1` SQL works as-is with
  `sql.query_*`/`sql.exec`/`sql.query_one(... str, [Val])`, or through typed `sql"..."` queries.
- **`sql.Val` binding map:** `Null -> Param.null`; `Bool -> BOOL` text; `Int(i64) -> INT8` text;
  `Real -> FLOAT8` text; `Text -> UNSPECIFIED` OID text (lets PostgreSQL infer `text`, `uuid`,
  `jsonb`, `numeric`, `timestamptz`, `date`, enums); `Bytes -> BYTEA` hex text; `Ext {tag,
  binary, bytes}` is forwarded verbatim only for `.Postgres` (`convert.blood:230-252`;
  `pkg/sql/value.blood:6-50`). Explicit SQL casts like `::BIGINT` and `::INT8RANGE` work with
  either `Val.Text` or the matching `Val.Int`/`Val.Ext`.
- **Range/UUID/bytea binding:** `pkg/pg` has `Bytea.to_param`, `Uuid.to_param`, `Date.to_param`,
  `Timestamptz.to_param`, `Numeric.to_param`, `Jsonb.to_param` as `Param.ext(oid, false, text)`
  (`pkg/pg/types.blood:136,272,464,588,613,64`), and `Range<T>` has `encode_range`/`decode_range`
  generic codecs plus OID constant `INT8RANGE = 3926` (`pkg/pg/types.blood:674-683,801,906,957,998`;
  `pkg/pg/oid.blood:41`). There is no `Int8Range.to_param` helper in `sql.pg`, but a caller can
  bind range text as `sql.text(encoded)` with `$n::INT8RANGE`, or `sql.ext(.Postgres,
  pg.INT8RANGE, false, bytes)`; QuackFS's Go `Range.Value()` writes the same PostgreSQL text
  syntax (`[start,end)`, `db/types/range.go:9-14`).
- **Bytea:** `sql.bytes(...)`/`Vec<u8>` -> `Val.Bytes` -> hex `bytea` with BYTEA OID; decoding
  `BYTEA` returns `Val.Bytes`/`Vec<u8>` (`convert.blood:244,327-329`; `pkg/pg/types.blood:594-615`).
  QuackFS's 32-byte `candidate_sha256` (`reservations.candidate_sha256`) fits this directly.

### 2.5 Typed and nullable results

- **Raw layer (`pkg/pg`):** `QueryResult { fields: Vec<FieldDesc>, rows: Vec<Vec<Option<Vec<u8>>>>,
  rows_affected, command_tag }` (`pkg/pg/conn.blood:25-32`). `FieldDesc` exposes column name,
  table OID, column attribute, `type_oid`, `type_size`, `type_mod`, and format
  (`pkg/pg/wire.blood:28-37`). NULL cells are `None`; non-NULL cells are raw text-format bytes
  (because results are requested in text format). Decoding is explicit per column using codecs or
  `pg.decode_*` functions:
  - scalar codecs for bool, i16/i32/i64, f32/f64, bytea (`pkg/pg/codec.blood`, summarized in
    `pkg/pg/README.md:20`);
  - types: `Uuid`, `Date`, `Timestamptz`, `Numeric`, `Bytea`, `Jsonb`, 1-D `IntArray`/`TextArray`,
    and generic `Range<T>/Bound<T>` with `decode_range_raw`/`encode_range_raw`/`decode_range`/
    `encode_range` (`pkg/pg/types.blood`; README line 21).
  - `Range<T>` distinguishes `.Empty` and `.Bounded { lower, upper }` with `Bound.Unbounded`,
    `.Inclusive(T)`, `.Exclusive(T)` (`types.blood:672-685`). `decode_range` returns bounds as
    `Option<T>` inside `Bound`; `encode_range` accepts an element formatter. QuackFS's
    `int8range` columns can be decoded by manually parsing bounds to `i64`/`u64` and rejecting
    empty/unbounded forms if parity requires the invariant.
- **Typed layer (`sql.pg`):** converts each cell via `pg_cell_to_val`:
  `NULL -> Val.Null`; text `BOOL -> Bool`; `INT2/INT4/INT8/OID -> Int(i64)`; `FLOAT4/FLOAT8 ->
  Real(f64)`; `BYTEA -> Bytes`; **all other OIDs (including UUID, TIMESTAMP, NUMERIC, JSONB,
  arrays, ranges, enums) -> `Val.Text`** (`pkg/sql/pg/convert.blood:268-332`). Binary-format
  non-BYTEA cells become `Val.Ext` (not normally requested).
  `@derive(sql.Row)` matches columns by name (renames via `@sql.Row(column: "...")`) and supports
  `bool`, `i8..i64`, `u8..u64`, `f32`, `f64`, `str`, `Vec<u8>`, `Option<T>`, and custom types
  implementing `sql.FromVal` (`pkg/sql/README.md:83-85`; `pkg/sql/value.blood:116-228`). NULL maps
  to `Option::None` (`FromVal for Option<T>`, `value.blood:221-228`). Query helpers give
  `NotFound` / `Option<T>` semantics: `query_one` fails `NotFound` on zero rows,
  `query_opt`/`scalar_opt` return `None` on zero rows (and `scalar_opt` also for NULL), and
  more-than-one-row is `Decode` (`pkg/sql/README.md:58-66`). That maps QuackFS's `sql.ErrNoRows`
  branches (`metadata.go:75-104,172-182,232-272,367-377`).
- **Custom `FromVal`/`ToVal` are intended extension points:** traits are public and tests
  implement them for custom types (`pkg/sql/value.blood:116-119`; `pkg/sql/patch.blood:6-11`;
  examples in `pkg/sql/sql_tests.blood:335-365`). A local package can implement wrappers for
  `INT8RANGE`, `UUID`, `TIMESTAMP`, etc. (not compiled in this audit).
- **QuackFS-specific gaps:**
  - **`INT8RANGE`:** `pkg/pg` has the codecs/OID, but `sql.pg` has no built-in `Int8Range`
    `FromVal`/`ToVal`; a Row field must be `str`/custom `FromVal` and then parsed via
    `pg.decode_range` (or decode directly from `pg.Conn.query`). Local adapter fits easily.
  - **`TIMESTAMP` (without time zone):** `pkg/pg/types.blood` has `Date` and `Timestamptz` but no
    plain `Timestamp` wrapper; `sql.pg` returns PostgreSQL text for OID `TIMESTAMP = 1114`
    (`pkg/pg/oid.blood:28`; `convert.blood:270-331`). `version_tags.created_at` is nullable
    `TIMESTAMP` and `op log` requires exact `YYYY-MM-DD HH:MM:SS.mmm` display, returning `"N/A"`
    when null (`cmd/op/main.go:488-493`; `db/schema.sql:13`). Blood needs a local timestamp parser/
    formatter or SQL `to_char(...)`/cast; no built-in parity.
  - **`UUID`:** `pg.Uuid` (16-byte wrapper, lowercase text, `parse`, `to_param`, `Uuid.nil`)
    exists (`pkg/pg/types.blood:70-137`), and `sql.pg` will accept/bind UUID text with
    `Val.Text` or `Val.Ext(pg.UUID, ...)`; but `sql.Row` has no built-in `FromVal` for `pg.Uuid`.
    A local wrapper can parse `Val.Text` via `pg.Uuid.parse`; reservation IDs are generated with
    `uuid.New()` in Go (`metadata.go:184-190`), so Blood also needs UUID generation (not a
    `pkg/pg` API).
  - **`u64`:** `sql.Val.Int` is signed `i64`, and `ToVal for u64` rejects values above
    `std.i64.MAX` with `sql.Error.Usage`; `FromVal for u64` rejects negative `Int`
    (`pkg/sql/patch.blood:4-10,45-50`; `pkg/sql/value.blood:180-189`; README line 201). QuackFS's
    DB columns are `BIGINT`/`INT8RANGE` (signed 64-bit) and Go casts ids to `int64` at SQL
    boundaries (`metadata.go:198`, etc.), so this is compatible if Blood keeps the same signed
    DB range; unsigned values above `i64::MAX` are inherently unrepresentable in the existing
    schema.
  - **`sql.Dialect.Postgres.caps().max_bind_params` / `has_any_array`:** arrays are not used by
    production queries; only tests cleanup uses arrays.

### 2.6 Error codes and unique-violation detection

- **`pkg/pg` error model:** `pg.Error` is a tagged enum with `.Server(ServerError)`; `ServerError`
  parses severity, SQLSTATE code, message, detail, hint, position, schema/table/column/constraint
  (`pkg/pg/error.blood:4-52`). Helper predicates cover `is_unique` (`23505`), `is_foreign_key`
  (`23503`), `is_not_null` (`23502`), `is_check` (`23514`), `is_serialization_failure` (`40001`),
  `is_deadlock` (`40P01`), `is_invalid_password` (`28P01`) (`error.blood:19-38`). Exact SQLSTATE
  is always available as `srv.code`, so a caller can detect `23P01` (exclusion violation) by
  string comparison even though no dedicated predicate exists. `simple_query` and `run_extended`
  drain to `ReadyForQuery` before returning the first server error, keeping the connection
  synchronized (`conn.blood:618-672`; `startup_exec.blood:644-672`).
- **`sql.pg` mapping:** `sql.Error` is a payload-free `Copy` enum:
  `Connection`, `Busy`, `Timeout`, `UniqueViolation`, `ForeignKeyViolation`, `Constraint`,
  `Syntax { at }`, `NotFound`, `Decode`, `Transaction`, `MigrationMismatch`, `Usage`, `Internal`
  (`pkg/sql/error.blood:87-103`). Mapping from SQLSTATE:
  - `23505 -> UniqueViolation`; `23503 -> ForeignKeyViolation`;
  - `23502`, `23514`, and any other `23*` -> `Constraint` (this includes QuackFS's exclusion
    constraint `23P01`; no distinct `ExclusionViolation` variant);
  - `40001`, `40P01`, `55P03` (lock_not_available), `53300` -> `Busy`; other `40*` -> `Transaction`;
  - `57014` (query_canceled / statement_timeout) -> `Timeout`; `57P01`/`57P02`/`57P03` -> `Connection`;
  - `42601` -> `Syntax { at: position-1 (0-based) }`; other `42*` and `0A*` -> `Usage`;
  - `08*`/`28*` -> `Connection`; `25*` -> `Transaction`; `22*` -> `Decode`;
  - client `.Config/.Unsupported -> Usage`; `.Auth/.Closed -> Connection`; `.Protocol ->
    Internal`; `.Codec -> Decode`; `.Io/.Tls` timeout-text -> Timeout else Connection
    (`pkg/sql/pg/convert.blood:21-74`; README `pkg/sql/pg/README.md:78`).
- **Diagnostic loss caveat:** because `sql.Error` has no payload, the exact `ServerError` is
  retained in a single **pool-wide** `last_server_error` snapshot (`Pg.last_server_error` /
  `Pool.last_server_error`); concurrent errors overwrite it (`pkg/sql/pg/peer.blood:22-32`;
  `pkg/sql/pg/pool.blood:330-338`). QuackFS's Clone only needs `23505` (`UniqueViolation` is
  reliable), but preserving Go's error messages/details or classifying `23P01` distinctly in a
  concurrent server would need either direct `pkg/pg` calls (per-call `Error.Server(ServerError)`)
  or a local wrapper/serialization mechanism. The pool has special preservation for rollback
  errors in `TxStatus.Failed` (`peer.blood:25-31`).
- **No-rows vs server errors:** `sql.query_one`/`scalar` use `sql.Error.NotFound`; `sql.Error`
  doesn't carry `sql.ErrNoRows` details, which matches QuackFS's sentinel `ErrNotFound` mapping
  (`metadata.go` above). `sql.exec` on a statement returning zero rows simply returns an affected
  count, so advisory-lock SQL via `exec` is unaffected.

### 2.7 Connection pooling and session reuse

- **Pool configuration (`sql.pg.PoolConfig`):** wraps `pg.Config` plus `max_size` (default 10),
  `min_idle` (0), `idle_ttl_ns` (0), `max_lifetime_ns` (0), `acquire_timeout_ms` (5000; 0 =
  immediate non-blocking acquire failing `sql.Error.Busy`; non-zero expiry fails `sql.Error.Timeout`),
  `stmt_cache` (default `Lru { cap: 64 }`), and `test_on_checkout` (false; when true runs `SELECT 1`
  on reused connections) (`pkg/sql/pg/pool.blood:1-43`; README `pkg/sql/pg/README.md:47-56`).
  `Pool.open` / `Pool.open_url` / `Pool.open_with_roots` create a lazy pool; `Pool.warmup` pre-opens
  up to `min_idle` (`pool.blood:298-312,608-646`; `pkg/pool/types.blood:13-33`).
- **Acquire/release behavior:** `Pool.acquire` returns a linear `Lease` with public `conn: pg.Conn`
  and private ticket (`pool.blood:91-97,530-546`). Reused connections get a bounded non-blocking
  `Conn.check_idle` liveness check; unhealthy/expired connections are discarded and replaced.
  `Pool.release` returns a connection to idle only if `!is_closed && tx_status == Idle` and lifetime
  not exceeded; otherwise it closes/discards it (`pool.blood:567-601`; README lines 49-56).
  `Pool.discard` unconditionally closes. `Pool.close` rolls back best-effort and closes active
  transactions, drains idle connections, and traps if an external `Lease` is still outstanding
  (`pool.blood:358-388`; README line 56). `Pool.stats()` exposes occupancy/counters
  (`pool.blood:314-328`; `pkg/pool/types.blood:35-62`).
- **Transactions and connections:** `sql.pg` maintains active transactions by `tx_id` in a shared
  registry, holds the transaction's lease in pool state between calls, and rejects concurrent
  operations on the same `tx_id` as `Busy` (`pool.blood:828-1063`; README lines 66-70). A
  transaction closure can therefore retain a connection across non-DB work (e.g. QuackFS's S3
  `PutObject` inside the Snapshot Commit transaction, `snapshotcommit.go:312-317`). The pool slot
  stays in use for the whole upload, so `max_size` must cover concurrent uploads plus other
  metadata operations; `Pool.acquire` `acquire_timeout_ms` bounds waiting for a slot.
- **Session-scoped state:** because idle same-session connections are recycled, session state
  changed by raw SQL (e.g. `SET statement_timeout`, `SET search_path`) or **session advisory locks**
  persists into later borrowers unless reset or the lease is discarded (`Pool.release` does not
  detect these). `sql.pg`'s own prepared statements are cached per connection and invalidated by
  DDL/`clear_stmt_caches`; this is managed separately (`pkg/sql/pg/stmt_cache.blood:1-23`; README
  lines 58-62). A local session wrapper should reset/discard after session mutations.
- **Prepared statement cache / PgBouncer:** `pkg/pg.Conn` has a bounded LRU cache keyed by
  `stmt_id` + exact SQL + parameter OIDs; collisions execute unnamed; evictions close named
  statements; `0A000`/`26000` invalidate; `DISCARD ALL`/`DEALLOCATE` clear
  (`pkg/pg/README.md:37`; `pkg/pg/conn/startup_exec.blood` cache code). `sql.pg` uses unnamed
  queries for `stmt_id == 0` including raw-string `sql.query_*`/`sql.exec`/`sql.returning_*`;
  static-shape `sql"..."` queries hash to named prepared statements by default. Behind PgBouncer
  transaction/statement pooling set `StmtCache.Off` or `pg.Config.prepare = .None`; `PoolConfig`
  preserves explicit `prepare: .None` / `max_cached_stmts: 0` fail-closed (`README.md:60-62`;
  `stmt_cache.blood:25-75`; `convert.blood:1-6`). QuackFS currently uses lib/pq without named
  server-side prepared statements (`db/sqlc/db.go` calls `db.ExecContext`/`QueryContext` with no
  `Prepared` setup; `metadata.NewMetadataStore` calls `sqlc.New(db)`), so Blood's named-statement
  cache is a compatibility option rather than a requirement.
- **Connection pinning and nested transactions:** `WithWritableWAL`'s `db.Conn(ctx)` pin maps to a
  direct `pg.Conn` or a `Pool.acquire` `Lease` held for the lock transaction; in `sql.pg` a
  `TxScope.In(tx_id)` uses the transaction's leased connection rather than acquiring a second one.
  Calling a nested transaction without `InTx` can consume another pooled connection and wait/fail
  under `max_size = 1` (`README.md:68-71,198-200`; `capped_pool_test.go`). A capped-pool parity
  test should verify this path.

### 2.8 Timeouts and cancellation

- **Connect timeout:** `pg.Config.connect_timeout_ms` (default 10,000 ms) applies as one
  monotonic deadline across DNS resolution, dial, SSLRequest/TLS handshake, and startup/auth
  (`pkg/pg/config.blood:28-49`; `pkg/pg/conn.blood:538-606`; README `pkg/pg/README.md:45`).
  `Config.from_url` accepts `connect_timeout` in seconds and converts to ms, and accepts only a
  fixed set of URL params (`convert` see `config.blood:189-290`). `dial_tcp` connects to IPv4
  addresses only and fails `Unsupported` if a host resolves only to IPv6 (`pkg/pg/transport.blood:965-1020`;
  README line 22) — relevant if `localhost` resolution behaves unusually, though the Dev Container
  has IPv4 loopback.
- **Normal query I/O has no deadline:** `conn_flush_interleaved` and `conn_read_exact`/`conn_read_msg`
  use the transport without a deadline, and `Conn` has no timeout field or cancellation token
  (`pkg/pg/conn/io.blood:216-240,260-324`; `pkg/pg/conn.blood:286-308`). A blocked query waits
  until server response, connection error, or a server-side timeout.
- **No PostgreSQL CancelRequest/cancel API:** `Conn` stores `backend_pid` and `secret_key` from
  `BackendKeyData` but exposes only `backend_pid()`; `secret_key` is private and there is no
  `CancelRequest` encoder or `pg_cancel_backend` helper in `pkg/pg` (`conn.blood:294-295,324-325`;
  `startup_exec.blood:22-25`; search of `pkg/pg` and `pkg/sql` found no `CancelRequest`/cancel
  implementation). Blood has no Go-style `context.Context` cancellation in these signatures.
  `sql.pg.Pool.acquire_timeout_ms` bounds only waiting for a pool slot, not query execution.
- **Server-side timeouts are available:** `pg.Config.options` is sent in the StartupMessage
  (`pkg/pg/config.blood:36-38`; `conn/startup_exec.blood:4-14`; `wire.blood:196-241`), so QuackFS
  can configure `-c statement_timeout=... -c lock_timeout=...` (or per-session `SET` via SQL,
  being careful about pool reuse) to bound query/lock waits. A timeout raises SQLSTATE `57014`
  (`statement_timeout`) or `55P03` (`lock_timeout`/lock not available), which map to
  `sql.Error.Timeout` / `sql.Error.Busy` (`convert.blood:21-55`). Be careful enabling
  `idle_in_transaction_session_timeout` if long local work or S3 uploads happen inside an open
  transaction (Snapshot Commit and `WithWritableWAL` patterns).
- **Parity impact:** Go tests explicitly expect cancellation of blocked reads/head mutations
  (`read_lookup_test.go:71-117`; `cmd/op/main_test.go:863-895`) and `WithWritableWAL` deliberately
  detaches cancellation during the local mutate (`storage.go:534-536`). Blood v0.0.23 has no
  equivalent client-side cancellation. A local package can approximate it by opening a second
  admin connection and issuing `SELECT pg_cancel_backend($1)` using the exposed `backend_pid`
  (requires privileges/ownership and a separately designed connection; the target query still
  blocks until cancellation is observed), or by closing the dedicated connection (which loses the
  connection and requires careful pool/session disposal). True `CancelRequest` on the existing
  socket needs `secret_key` exposed and a wire encoder addition upstream; server-side
  `statement_timeout`/`lock_timeout` is the straightforward Blood-native replacement, at the cost
  of changing cancellation semantics/error mapping.

### 2.9 Multi-statement and special SQL features

- `Conn.simple_query` supports multiple statements in one `Query` message, returns a
  `Vec<QueryResult>` (one per statement), and drains every backend message until `ReadyForQuery`
  even after an error (`pkg/pg/conn.blood:618-672`; README `pkg/pg/README.md:32`).
  `sql.exec_script` runs parameterless multi-statement SQL via simple query on a pooled connection
  and rejects/fails if a script leaves the connection outside `Idle` (e.g. contains its own
  transaction control) (`pkg/sql/pg/pool.blood:797-813,909-913`; `pkg/sql/README.md:68,96`). The
  QuackFS schema script has no transaction control; `psql --single-transaction` currently provides
  the atomic wrapper externally (`Makefile:47,61`). Blood can apply it with `sql.exec_script` only
  if the connection user has extension-creation privileges; otherwise keep schema initialization
  in psql/harness.
- All schema/query features are ordinary server-side SQL: `CREATE EXTENSION btree_gist`, GiST
  `EXCLUDE` constraints, `int8range`/`&&`/`isempty`/`UPPER(...)::BIGINT`, `ON CONFLICT ... DO
  UPDATE`, `RETURNING`, casts, `CURRENT_TIMESTAMP`, joins, `ORDER BY ... DESC LIMIT 1`,
  `hashtext()`, advisory-lock functions. None require a special client codec except `int8range`
  values and `bytea`/`uuid` parameter/result formatting described in §2.4-2.5.
- `pg.Conn` also offers pipelines (`Conn.run_pipeline`), `COPY`, and `LISTEN`/`NOTIFY`
  (`pkg/pg/README.md:23-28`), which QuackFS does not use. `sql.pg` exposes `Pg.notify` and
  batch/pipeline support (`pkg/sql/pg/peer.blood:16-17`);
  `sql.exec_script`/`sql.Db.run_batch` may matter for the parity harness but not metadata logic.
- `simple_query` / extended execution do not send multi-statement parameterized queries; each
  metadata query in QuackFS is a single statement, so that limitation does not bite. The schema is
  DDL without parameters.

### 2.10 Authentication, TLS, configuration, and environment compatibility

- **Supported auth:** startup handles `AuthenticationOk`, `AuthenticationCleartextPassword` (only
  over non-TLS when `sslmode` is explicitly `Disable`; refused after a `Prefer` fallback), and
  `SCRAM-SHA-256`; **`AuthenticationMD5Password` always fails** with `Error.Auth("md5 auth not
  supported; use scram-sha-256")` (`pkg/pg/conn/startup_exec.blood:26-104`;
  `pkg/pg/README.md:45-46`). MD5 rejection is not configurable.
- **Dev Container conflict (verified from repo config, not live-tested):** `.devcontainer/Dockerfile`
  installs Ubuntu focal's `postgresql` package, and `.devcontainer/postgresql-init.sh` edits
  `/etc/postgresql/12/main/pg_hba.conf` to replace `ident` with `md5`, appends `host all all
  0.0.0.0/0 md5`, and runs `ALTER USER postgres WITH ENCRYPTED PASSWORD 'password'` (lines 15-25).
  PostgreSQL 12's documented default `password_encryption` is `md5`, and an `md5` pg_hba entry
  switches to SCRAM automatically only when the stored password is SCRAM; therefore a fresh
  Dev Container should present `AuthenticationMD5Password` to Blood and be rejected. Resetting the
  password after setting `password_encryption=scram-sha-256` and configuring SCRAM in `pg_hba.conf`
  (or upgrading the container's Postgres auth config) is required before Blood `pkg/pg` can
  connect. This is an environment/config gap, not solved by a local query package.
- **TLS / crypto warning:** `pkg/pg` and `sql.pg` carry Blood's warning that TLS/crypto are early
  pre-alpha/unaudited; QuackFS's local `sslmode=disable` avoids TLS. `SslMode.Disable` is plain
  TCP; `Prefer` sends `SSLRequest` and upgrades if `'S'`; `Require`/`VerifyFull` verify against
  `tls.TrustStore` (and `VerifyFull` rejects IP literal hosts); `verify-ca` is rejected
  (`pkg/pg/README.md:3-9,38-44`; `pkg/pg/config.blood:11-18,189-290`). `pkg/pg`'s `Config` fields
  map directly from `POSTGRES_*` env vars in Blood wiring; `Config.from_url` supports only
  `sslmode`, `application_name`, `options`, `connect_timeout` query params and rejects unknown
  ones (`config.blood:235-290`), unlike lib/pq's broader keyword DSN (`internal/wiring/wiring.go:71`).
- **Capabilities:** `pg` requires `{Clock, Fs, Net, Random}` (and `TlsRoots` via `connect` when
  system roots are used); `sql.pg` requires `{Clock, Fs, Net, Random}` plus `Net/Dns/Poll/Clock/
  Random/TlsRoots` for pooled layers (`pkg/pg/package.blood`; `pkg/sql/pg/package.blood`). Host
  wiring will need these capabilities granted. `Pool.open_with_roots` / `acquire_with_roots`
  avoid `TlsRoots` when an explicit trust store is used.

### 2.11 Test and parity-harness implications

- **Wire-level holds:** `internal/quackfstest/pgproxy.go` recognizes `Q` (simple query) and `P`
  (Parse) frontend messages, matches substrings of printable message bytes, and currently keys on
  sqlc `-- name:` comments such as `"InsertChunk"` (`pgproxy.go:98-106,217-240`). Blood will use
  simple query for multi-statement scripts and extended Parse for parameterized queries; its
  prepared-statement cache may send Parse once and reuse Bind/Execute, so proxy holds must target
  the Parse/simple-query text and Blood's raw SQL should either retain explicit marker comments or
  the harness must match SQL text independent of sqlc comments. Tests relying on proxy holds:
  `read_snapshot_test.go:26-66`, `storage_test.go` / `checkpoint_test.go` etc.
- **Server-side observability SQL:** `pg_locks`, `pg_backend_pid()`, `LOCK TABLE`, and
  `SET statement_timeout` are plain SQL and supported by `pkg/pg`/`sql.pg` (for `SET`, use a
  dedicated lease or startup `options` to avoid leaking session state). `pg_locks` checks confirm
  both the two-int WAL lock and bigint checkpoint advisory lock semantics can be instrumented
  without client changes (`pin_serialization_test.go:123-138`); the usual one-bigint lock key in
  `pg_locks` is `((classid::bigint << 32) | objid::bigint)` (test at line 130).
- **Testing without Postgres:** `pkg/sql` has a `sql.Recorder(dialect)` test double, and
  `pkg/pg`/`sql.pg` have scripted `SimNet`/`MockPg` tests (e.g. `pkg/sql/pg/sql_pg_tests.blood:1192-1235,1745+`).
  `PGProxy` + real Postgres remains the right parity harness for wire/ordering tests; note Blood's
  connection pool and transaction lease model differs from `database/sql` (no `MaxOpenConns` knob;
  `acquire_timeout_ms` bounds waits).
- **Fault injection gap:** Go's `checkpoint_test.go` wraps `driver.Conn` to drop a commit reply;
  Blood's pool/lease has no driver-hook seam comparable to Go's `database/sql/driver`, so a
  parity harness would need a TCP proxy or a mock `pg.Conn`/`sql.Db` layer to simulate a lost
  commit reply. `pkg/sql/pg`'s `Pool` also discards connections on unhealthy/non-idle state, and
  `tx` helpers validate COMMIT tags, which may interact with proxy-based fault tests.

---

## 3. Gap analysis and local-package fit

| Area needed by QuackFS | v0.0.23 capability | Gap / caveat | Can a local package cover it? |
|---|---|---|---|
| DDL/schema, joins, `ON CONFLICT`, `RETURNING`, `int8range` SQL operators, `hashtext`, casts | All pass unchanged through `simple_query`/extended queries; arbitrary SQL supported | None for server-side features; schema init currently external `psql` | Yes, or keep schema setup in harness; `sql.exec_script` works for parameterless script if privileges and no transaction control |
| Transactions, repeatable-read + read-only snapshots, savepoints | `pg.Conn.tx_with(TxOptions)` and `sql.pg.Pg.begin_with`; `InTx` savepoints | `sql.TxMode.ReadOnly` is `READ COMMITTED READ ONLY`, so use `Pg.begin_with` or direct `pg.Conn.tx_with`; nested calls need `InTx`/explicit tx scope | Yes, a thin tx helper adapting `Pg.begin_with` to a closure with commit/rollback; no core blocker |
| Transaction-scoped advisory locks (`pg_advisory_xact_lock`, bigint and two-int) | Arbitrary SQL; `Conn.exec`/`sql.exec` works on `SELECT` returning rows; transaction holds connection | No typed helper; must ensure transaction and lock use same connection | Yes, trivial local helper wrapping `exec`/`query`; no gap in client |
| Session-scoped advisory locks (`pg_advisory_lock/unlock`) | `pg.Conn` direct or `Pool.acquire` `Lease.conn`; arbitrary SQL | No session-lock wrapper; `Pool.release` leaks idle session state; must unlock/reset or `Pool.discard`; no dedicated session ownership facility | Yes, local `Session`/guard wrapper owning `Lease`, exposing lock/unlock and discarding on exit; careful API design |
| Placeholder/parameter binding (`$1`, casts, bytea, UUID, range) | `Param.text/null/ext`; `sql.Val` + translation; bytea/UUID/range codecs and OIDs | `sql.pg` lacks direct `Int8Range`/`Uuid` ToVal/FromVal sugar; use `sql.text`/`sql.ext` + casts or custom `ToVal` | Yes, local codec adapters |
| Typed/nullable row results | `sql.Row` derive, `Option<T>`, `FromVal`; `pkg/pg` raw `Option<Vec<u8>>` + codecs | `INT8RANGE`, `UUID`, plain `TIMESTAMP` no built-in `sql.Row` type; timestamp formatting parity needs local parser or SQL formatting; `u64 > i64::MAX` rejected | Yes, local `FromVal` wrappers/timestamp helper; direct `pkg/pg` decode if preferred |
| Error codes / unique violations / no rows | `pg.ServerError` exact SQLSTATE + helpers; `sql.Error` taxonomy; `NotFound`; `.is_unique()` | `sql.Error` is payload-free; `last_server_error` is pool-global/racy; `23P01` maps only to `Constraint` (no distinct variant); error message/detail parity requires per-call capture | Yes, wrapper using direct `pkg/pg` errors or local per-call detail store; `UniqueViolation` already reliable for Clone |
| Pooling / connection reuse / pinning | `sql.pg.Pool` bounded LIFO/semaphore pool, idle TTL, lifetime, acquire timeout, health check, `Lease`, active tx registry; `pkg/pool` generic | Session state leaks through idle reuse (locks/`SET`); upload-in-tx holds a slot; nested tx without `InTx` can need second connection; no `database/sql` `driver` hooks for fault injection | Yes, wrappers/patterns; pooling itself is sufficient |
| Timeouts / cancellation | `connect_timeout_ms` for handshake; server-side `statement_timeout`/`lock_timeout` via `Config.options`/SQL; 57014/55P03 mapping | **No per-query deadline, no `Context`/cancel API, no `CancelRequest`; `secret_key` private; normal I/O blocks** | Partially: server timeouts now; local helper can cancel via second connection + `pg_cancel_backend(backend_pid)` or close a dedicated conn, but true client-side cancellation like Go's needs upstream `pkg/pg` work or concurrency redesign |
| Authentication / environment | SCRAM-SHA-256 and cleartext (only `sslmode=disable`); TLS 1.3 optional; `sslmode=disable` supported; IPv4 dial only | **Dev Container PostgreSQL 12 configured `md5` + default MD5 password storage -> Blood rejects MD5**; local package cannot patch private startup handshake | Environment fix (SCRAM config / upgrade DB auth) rather than local query package; upstream `pkg/pg` change if MD5 must be supported |
| Multi-statement scripts / schema init | `simple_query` multi-result; `sql.exec_script` | `exec_script` rejects scripts that start/leave a transaction; schema currently applied via `psql --single-transaction` | Keep schema init external or local harness helper; not a client gap |
| Test harness / fault injection | `sql.Recorder`, scripted `SimNet`/`MockPg`, real `PGProxy` | Proxy currently matches sqlc `-- name:` comments in `Q`/`P`; Blood named statement cache sends Parse once/reuses Bind/Execute; no `database/sql/driver` wrapper seam | Local harness can adapt proxy markers/expectations; up to #79 design |

**Recommended local package shape (no implementation here):**

1. A small `pgx`-style local module on `pkg/pg.Conn` / `sql.pg` containing:
   - typed `Int8Range` (`[start,end)`) `encode`/`decode` built on `pg.Range`/`Bound` and
     `pg.INT8RANGE`, plus `sql.ToVal`/`sql.FromVal` adapters;
   - a `Timestamp`/format helper matching `op log`'s `2006-01-02 15:04:05.000` / `N/A`
     (`pkg/pg` has no plain `TIMESTAMP` type);
   - UUID helper (generation + `sql.FromVal`/`ToVal` around `pg.Uuid`);
   - a transaction helper wrapping `Pg.begin_with(.RepeatableRead, read_only: true)` for read
     snapshots and a rollback-only transaction helper for `WithWritableWAL` (using raw
     `BEGIN`/`ROLLBACK` or `sql.Db.begin`/`rollback`);
   - advisory-lock helpers (`advisory_xact_lock_i64`, `advisory_xact_lock_2i`,
     `advisory_lock_i64`, `advisory_unlock_i64`) and a linear session/lease guard that unlocks or
     `Pool.discard`s, preventing session-state leaks;
   - a per-call error wrapper if exact SQLSTATE/diagnostics are needed alongside `sql.Error`.
2. Resolve the Dev Container auth mismatch by configuring PostgreSQL for SCRAM-SHA-256 (and, if
   CI uses a different Postgres major, verifying its default auth too); supporting MD5 would
   require modifying `pkg/pg`'s startup handshake upstream.
3. Decide cancellation policy under #76/#79: server-side `statement_timeout`/`lock_timeout` is
   available immediately; client cancellation parity requires either an admin connection using
   `pg_cancel_backend(backend_pid)` or upstream `pkg/pg` support (expose secret key, encode
   CancelRequest, or support cancellation-aware I/O). Note `WithWritableWAL`'s `WithoutCancel`
   intent must be preserved if cancellation is introduced, and `idle_in_transaction_session_timeout`
   must not kill long S3 uploads/transactions unintentionally.

---

## 4. Separated assumptions / not verified

- **No live execution:** all connectivity, auth, SQL, and cancellation statements are static
  source conclusions. In particular, the MD5 rejection is verified in `pkg/pg` and the Dev Container
  config is verified to request `md5`, but the running container's actual `pg_authid` hash/startup
  error was not observed. A quick live check (`SHOW password_encryption`, `pg_hba.conf`, connect
  with Blood or a wire trace) would confirm before implementation.
- **Blood compiler/API fit of local adapters:** implementing `sql.FromVal`/`sql.ToVal` for local
  wrappers and holding `Lease` across helper closures follows the public traits/examples in
  `pkg/sql`/`pkg/sql/pg`, but the local package was not compiled against the v0.0.23 toolchain.
  The skill snapshot notes v0.0.22 syntax; only v0.0.23 source was read here.
- **Cancellation implementation:** `pg_cancel_backend(backend_pid)` from a second connection is a
  standard PostgreSQL facility and `Conn.backend_pid()` is public, but its exact behavior under
  Blood's linear connection/fork model and the required privilege/lifecycle were not prototyped.
  Raw protocol `CancelRequest` is not exposed by `pkg/pg` (`secret_key` private), so it is not
  achievable in a local package alone without an upstream change or wire-layer substitution.
- **TLS/crypto:** `pkg/pg` and `sql.pg` are explicitly marked early pre-alpha/unaudited; this audit
  assumes `sslmode=disable` for the local Dev Container and does not validate TLS behavior.
- **PostgreSQL multi-statement atomicity:** `simple_query` runs multiple statements in one simple
  query; the audit does not rely on its implicit transaction semantics for schema parity because
  the Makefile currently uses `psql --single-transaction` and schema.sql contains no transaction
  control.
- **Proxy-based test adaptations:** exact behavior of Blood's extended Parse/Bind/Execute framing
  against the existing `PGProxy` was not run; the harness design in #79 needs to confirm marker
  matching and named-statement caching interactions.
