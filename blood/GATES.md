# Blood Rewrite Gate Log

Gate records for the two mount slices defined by [SPEC.md](./SPEC.md) and
[map #67](https://github.com/vinimdocarmo/quackfs/issues/67).

## Authority

- Only vinimdocarmo records the `go` or `stop` decision for a slice gate. The agent
  records evidence and links the decision; the agent never self-approves a `go`.
- `write-and-checkpoint` starts only after a recorded `go` on the `read-mount` gate
  and the write entry decisions in [#87](https://github.com/vinimdocarmo/quackfs/issues/87).
- Silence/no decision means stop.
- Evidence artifacts live under gitignored `.parity-artifacts/<slice>-<timestamp>/`;
  the gate record cites the artifact path or CI link and checksum.
- `.parity-artifacts` and allowlist state are part of each record. The allowlist starts
  empty; any new entry requires a prior explicit decision and stale entries fail the
  gate.

## Stop Conditions

Record a stop when any of these triggers:

1. Any mandatory gate item fails, is skipped, or lacks reproducible evidence.
2. Any unallowlisted diff or stale allowlist entry occurs, or a new allowlist entry
   lacks a prior decision.
3. A Blood compiler/std/FFI/package limitation cannot be solved inside local packages
   without changing a settled decision, persisted format/schema, or the concurrency
   correctness contract (including requiring an upstream Blood change).
4. Any fail-stop trap, deadlock/livelock, data loss/corruption, or unresolved
   correctness argument appears in the slice's scope.
5. No explicit `go` is recorded by vinimdocarmo after evidence review.

A triggered stop halts the rewrite at that slice, records the reason, leaves the
`blood` branch as-is, and starts no next slice.

## Status

| Slice | Manifest | Gate evidence | User decision |
| --- | --- | --- | --- |
| `read-mount` ([#86](https://github.com/vinimdocarmo/quackfs/issues/86)) | `tests/parity/slices/read-mount.json` | **PASS** — `.parity-artifacts/read-mount-20261226-183820/`; CI: [Blood run 51990158017](https://github.com/vinimdocarmo/quackfs/actions/runs/51990158017) (success, commit `8a26277`); allowlist: 3 approved entries, no stale/unallowlisted diffs | **go** — vinimdocarmo, 2026-12-26 ([decision](https://github.com/vinimdocarmo/quackfs/issues/86#issuecomment-8100065568)) |
| `write-and-checkpoint` ([#87](https://github.com/vinimdocarmo/quackfs/issues/87)) | `tests/parity/slices/write-and-checkpoint.json` | **Local checks passed** — see the evidence record below | **go** — vinimdocarmo, 2026-12-27 ([decision](https://github.com/vinimdocarmo/quackfs/issues/87#issuecomment-8114744660)) |

### Preparation ([#85](https://github.com/vinimdocarmo/quackfs/issues/85))

- ThreadSanitizer smoke passed on 2026-12-26 in a fresh Dev Container built from
  the branch Dockerfile: Ubuntu 20.04.6/aarch64, Blood 0.0.23 (`#2104e071`),
  Clang 16.0.6, matching `libclang-rt-16-dev`, GNU `ld` 2.34, libfuse3 3.9.0.
  `blood test --release --tsan` executed and passed one concurrent test
  (`refused=0`). A separate `blood build --release --tsan` linked a Blood program
  with a C shim: the executable contained `__tsan_init` and returned the expected
  C-call result (exit 43). This is toolchain verification, not slice evidence.
  An amd64 CI runtime check is still required when wiring the CI gate.
- `make test` passed with FUSE enabled in the same container, using isolated
  PostgreSQL and LocalStack test fixtures.
- Queue-full `EAGAIN`, strict ranged GET `206`, and clean signal shutdown are
  proposed [read parity decisions](./SPEC.md#read-parity-decisions); approval
  is pending and no exceptions have been allowlisted.
- The read oracle is `3884302`; the write oracle/WAL protocol (including #66)
  remains an entry decision for #87.

## Slice Gate Records

### `read-mount` — pass

- **Commit SHA:** `8a2627736abc426abea81f229a2035dde8bc93d9` (implementation commit `1860f2c087129d578f5fc8720447de59f17c6a96`; exception allowlist/correctness `fecabde`; CI workflow follow-ups `44ed82a`, `8e9fc49`, `8a26277`)
- **Manifest:** `tests/parity/slices/read-mount.json`
- **Commands run (Dev Container, Ubuntu 20.04/aarch64, Blood 0.0.23, Clang 16.0.6, libfuse3 3.9.0; latest run on `8a26277`):**
  - `make check-blood` → **PASS** (`ok: check`; `ok: 0 lint findings`)
  - `make test-blood` → **PASS** (`picked=38 passed=38 failed=0 skipped=0 refused=0`; 24 executed, 14 cached)
  - `make test-blood-tsan` (`blood test --release --tsan`) → **PASS** (`picked=38 executed=38 passed=38 failed=0 skipped=0 refused=0`)
  - Repeated native TSan stress (5× `blood test --release --tsan packages/storage packages/fsx packages/objectstore packages/wiring`) → **PASS** (10/10 each run)
  - Standalone interrupt/acceptance (2× `python3 tests/parity/acceptance.py`) → **PASS** (18/18 assertions each run)
  - `make parity SLICE=read-mount` → **PASS (exit 0)**: integrated acceptance **PASS (18/18)**; `mount-core` **PASS**; `strict-range-200` and `signal-shutdown` diffs match the 3 approved allowlist entries; allowlist entries `3`; no stale or unallowlisted diffs.
  - GitHub Actions Blood workflow run **51990158017** on `8a26277` → **success**: [run link](https://github.com/vinimdocarmo/quackfs/actions/runs/51990158017). Native Linux amd64 runner verified Clang 16/TSan, libfuse3, PostgreSQL 12 SCRAM-SHA-256, LocalStack 4.14.0, DuckDB v1.2.1, Blood v0.0.23, `make check-blood`, `make build-blood`, `make test-blood`, `make test-blood-tsan`, and `make parity SLICE=read-mount`.
- **Result per requirement:**
  - **Skeleton / manifest authority / compiler-adjusted signatures:** **PASS.** `blood check` and `blood lint` pass. Compiler-preserving adjustments recorded below; no settled decision, schema, or persisted format changed.
  - **Real read mount over Go-format PostgreSQL + LocalStack with pinned Go oracle `388430245322a23799eaab1acc2b7a6e2bd0e2f5`:** **PASS** for `mount-core`. Blood built from `blood/` uses the real `qpg`/`metadata`/`s3`/`objectstore`/`storage`/`fsx`/`fuse3`/`wiring` path; no prototype adapter. Go oracle binary is cached by SHA under `.parity-artifacts/.oracle-cache/<sha>/`.
  - **Core mounted read parity (`mount-core`):** **PASS.** Exact match on CLI flags/exit codes (`no_args`, `-h`, unknown flag, missing flag arg), startup banner SHA-256/length, `/proc/mounts` source/fstype/rw, root listing as a sorted set, missing/invalid/WAL-name ENOENT, file type/mode/size, full/partial/windowed reads, multi-chunk pinned `sparse.duckdb` with committed zero gaps, unpinned overlapping-layer `unpinned.duckdb`, one-byte chunks/gaps `onebyte.duckdb`, legacy `duckdb`/`tmp`, real DuckDB `SELECT` results (`1,100`/`2,200`), direct-I/O existing-fd read after out-of-band Head switch (`rv1`→`rv2`, `3,300` row; sparse `V1`→`V2`), `epoll`/`poll → ENOSYS`, Head-pinned write `EROFS` (30), `setattr` chmod/truncate no-op, clean `fusermount3 -u` unmount + exit 0, and canonical PostgreSQL rows + S3 bucket contents. S3 object bytes/SHA-256 and request semantics are covered by the Blood S3 stub/LocalStack tests; SigV4 by the published AWS SigV4 vector + independent vector/stub tests (LocalStack 4.14.0 does not enforce signatures).
  - **Reads cover pinned/unpinned, overlapping layers, sparse gaps, one-byte/full/partial windows, real DuckDB bytes, Head switch without remount, concurrent readers:** **PASS** via `mount-core`, storage integration tests (`pinned Head…`, `capped pool…`, `small window…`), and TSan stress repeats.
  - **Cancellation/interrupt acceptance:** **PASS** (18/18 assertions, twice standalone and once inside parity):
    - HTTP stalled headers → client-visible `EINTR` (errno 4, eintr=1, sig=2) while an unrelated `fast.duckdb` read succeeds with `FAST`; HTTP stalled body → `EINTR`; `pg_stat_activity` shows 0 `idle in transaction`.
    - Withheld PostgreSQL reply after server produced it (PG wire proxy): `held=true`, unrelated `fast.duckdb` read succeeds during hold, client `EINTR`, held connection closed/discarded, 0 `idle in transaction`, fresh read `SLOW` succeeds.
    - Real active PostgreSQL lock wait (`LOCK TABLE snapshot_layers IN ACCESS EXCLUSIVE MODE` held by a still-open transaction): backend `Lock` wait observed, client `EINTR`, lease cleanup clean, fresh read after release succeeds.
    - Saturation (`QUACKFS_SLOTS=2 QUACKFS_WORKERS=2 QUACKFS_READERS=1`, two distinct stalled files): overload probe rejects with `EAGAIN` (11) before backend work; both admitted stalled clients receive `EINTR`; recovery read returns `FAST`; refilling slots then `SIGTERM` exits 0 within 3 s with mountpoint unmounted.
  - **Parity exceptions / allowlist:** **PASS after maintainer approval.** All three proposed read exceptions were approved by vinimdocarmo on 2026-12-26 ([decision](https://github.com/vinimdocarmo/quackfs/issues/86#issuecomment-8100065568)); exact scenario-level allowlist entries are in `tests/parity/allowlist/read-mount.json` and the manifest records them as approved. The allowlist has 3 entries; no stale entries; no unallowlisted diffs.
  - **TSan / concurrency / stress:** **PASS.** Native Clang 16 TSan suite and 5 repeated stress runs pass with 0 failures.
  - **CI workflow:** `.github/workflows/blood.yml` added for pushes/PRs to `blood` with ubuntu-22.04, PostgreSQL 12 (SCRAM-SHA-256 configured), LocalStack 4.14.0, FUSE, Clang 16 + matching `libclang-rt-16-dev`, `libfuse3-dev`, `pkg-config`, DuckDB v1.2.1, Blood v0.0.23, Go oracle cache and Blood cache; runs `blood pkg fetch`, `make check-blood`, `make build-blood`, `make test-blood`, `make test-blood-tsan`, `make parity SLICE=read-mount`. **Verified on the native GitHub runner in run 51990158017 (success on commit `8a26277`).**
  - **Ledger coverage:** `tests/parity/ledger.json` covers all 123 Go test names found under `internal/` and `cmd/` (`43 mapped`, `47 deferred to write-and-checkpoint #87`, `31 out-of-scope`, `1 retired`). Scope exclusions record Go CLI/op/interactive browser/CLI-only clone workflows and write-slice deferral.
- **Compiler/manifest authority adjustments (semantics preserved):**
  - Local PostgreSQL adapter package is named `qpg` (`namespace qpg`) to avoid the official `pg` dependency name collision (`pkg/pg` vs local `pg`); workspace manifest pins `toolchain: "0.0.23"` and members `["apps/*", "packages/*"]`.
  - `fuse3.Shim` is a public `shareable extern service` so the root app can `provide { fuse3.Shim }`; all libfuse3 callbacks and `fuse_reply_*` calls remain in `shim.c`, with C `_Static_assert`s matching `@repr(C) Desc` (328 bytes).
  - `op_init` is a no-op (setting `conn->max_read`/`conn->max_write` caused libfuse `init() and fuse_session_new() requested different maximum read size (1048576 vs 0)`); the 1 MiB write ceiling is enforced in both C admission and Blood.
  - Mount options are `fsname=quackfs` (rw) with test-only `subtype`; removing prototype `ro` is required for Go oracle parity of mount flags and DB `setattr` no-op behavior (Head-pinned writes still return `EROFS` from the backend). Root directory `nlink` is 1 to match oracle attrs.
- **Allowlist state:** 3 approved entries in `tests/parity/allowlist/read-mount.json` (all linked to decision comment 8100065568): `strict-range-200`, `signal-shutdown`, `queue-full-eagain`. No stale entries.
- **Evidence:** `.parity-artifacts/read-mount-20261226-183820/` (gitignored local artifact directory) containing `parity-summary.json` (SHA-256 `61e4b3cef1b31fdb785d5ac24ade203290dbe5e8b083f6c229c002f9f7f473ef`), `acceptance.json` (SHA-256 `63b102539b4ca8cde18a96a268f05688b65c1b7fcdb25bc8219127b5199cb185`), `observations-go.json`, `observations-blood.json`, `ci-run.json`, `gate2-check-blood.log`, `gate2-test-blood.log`, `gate2-test-blood-tsan.log`, `gate2-parity.log`, `blood-binary.sha256`, `slice-manifest.json`, per-mount logs, and `SHA256SUMS` covering all included logs/observations/CI metadata. CI run: https://github.com/vinimdocarmo/quackfs/actions/runs/51990158017.
- **Acceptance walkthrough:** real DuckDB queries through the mount: `real.duckdb` pinned `rv1` → rows `1,100;2,200`; out-of-band Head switch without remount → `rv2` rows `1,100;2,200;3,300`, including through an already-open direct-I/O fd. `sparse.duckdb` pinned v1 = `V1HD` + 12 zero bytes + `V1TL` (20 bytes) and switches to v2 = `V2HD` + 12 zero bytes + `V2TL` + 2 zero bytes + `V2EX` (26 bytes). `unpinned.duckdb` = `AA` + `CCCCCC` + `BBBB` + 2 zero bytes + `DD` (16 bytes). `onebyte.duckdb` = `A\0B\0C` (5 bytes) with one-byte reads/windows. Sparse window, one-byte chunk, overlapping-layer, legacy-name, missing/invalid/WAL-name ENOENT, poll/ENOSYS, Head-pinned `EROFS`, setattr no-op, and unmount checks all matched Go exactly. Interrupt/lease-cleanup/withheld-reply/saturation walkthrough results are recorded under cancellation/interrupt acceptance above.
- **User decision:** **go** by vinimdocarmo on **2026-12-26** — [decision comment](https://github.com/vinimdocarmo/quackfs/issues/86#issuecomment-8100065568). `write-and-checkpoint` (#87) requires its own entry decisions before implementation (write oracle/WAL protocol including #66, and write saturation policy).

### `write-and-checkpoint` — local checks passed

- **Verified code:** `5fecbcddb7f16b0f1dbe14e6a7038f079ce72731`. The same
  run's parity harness, manifest and ledger are committed in `68f89c4`.
- **Entry decision:** [#87 decision](https://github.com/vinimdocarmo/quackfs/issues/87#issuecomment-8100639210).
  Write oracle `0d3875af14af9d274f106fdd95d4d27dbd61f09b`, including #66.
  Read oracle remains `388430245322a23799eaab1acc2b7a6e2bd0e2f5`.
  Both test schema files were checked byte for byte against their pinned Go
  revisions. Blood applies no schema changes.
- **Environment:** `quackfs-blood` Linux arm64 Dev Container, Blood 0.0.23,
  Clang 16 with matching compiler-rt, FUSE, PostgreSQL and LocalStack. Ran on
  2026-12-26 UTC.
- **Checks:**
  - `env -u TEST_FUSE_SKIP make test` passed, including
    `TestStorageCheckpointOnDuckDBCheckpoint` and `TestFuseScenario`.
  - `make check-blood` passed with zero lint findings; `make test-blood` passed 50/50.
  - `TSAN_OPTIONS=halt_on_error=1 make test-blood-tsan` ran all 50 tests natively
    and passed. Five repeats of
    `blood test --release --tsan packages/snapshotcommit packages/storage packages/wal packages/fsx packages/wiring`
    passed 20/20 each, with `BLOOD_JOBS=1`, `POSTGRES_DB=quackfs_test`
    and `TSAN_OPTIONS=halt_on_error=1`.
  - `make parity SLICE=write-and-checkpoint` and `make parity` both passed.
    All eight write scenarios passed on both runs. The read rerun passed its
    18 acceptance assertions with the three previously approved exceptions.
- **Acceptance walkthrough:**
  - Real DuckDB created, wrote, checkpointed and reopened `.duckdb`, `duckdb`
    and `tmp` files. Go and Blood returned rows `1,100` and `2,200` with equal
    mounted bytes, persisted chunk ranges and S3 object bytes. Each handoff
    reopened the other mount's existing DuckDB bytes, added a row and
    checkpointed. Both directions also removed a retained WAL File using
    the previous mount's persisted generation without publishing again.
  - PostgreSQL reply drops covered a landed Reservation and a landed Snapshot
    Commit separately. A failed unlink retained the WAL File. Changed WAL bytes
    prevented a same-process retry; restoring them let the retry confirm and
    unlink. A separate commit rollback after upload proved that restart reused
    the same Reservation and existing object. Native tests checked that earlier
    Candidate confirmation survives a subsequent Snapshot Commit failure, and
    that a later named Checkpoint can create its tag without reuploading.
  - A mounted WAL write waited on the Go-compatible Head lock and returned
    `EROFS` after the Head was set, leaving the WAL bytes unchanged. The native
    cancellation test observed the Head lock still held during a canceled
    mutation; the lock was released and the pool remained usable after rollback.
  - With both admission slots occupied, a Database File write, WAL write,
    create, fsync and WAL-unlink Checkpoint syscall returned `EAGAIN` without
    PostgreSQL traffic or changes to Database File bytes, WAL bytes, metadata
    or S3. After the stalls ended, retries succeeded and produced one
    Snapshot Commit.
- **Ledger:** All 124 distinct test names at the write pin are recorded in
  `tests/parity/ledger.json`: 91 mapped, 32 out of scope, one retired Go cleanup
  test. The 122 test names at the read pin remain covered.
- **Implementation notes:** Blood 0.0.23 does not accept a block parameter on
  `DatabaseWAL`. Wiring translates a typed Create or Write to the synchronous
  `WithWritableWAL` block under the PostgreSQL lock. The FUSE mount negotiates
  Go's 128 KiB write limit to preserve captured chunk boundaries. Coordinator
  state is keyed by the immutable mount filename in the pinned schema.
- **Allowlist:** zero write entries and zero write diffs. The read allowlist
  remains scoped to `read-mount`.
- **Evidence:** Relative to the worktree root. SHA-256 values below are for
  each directory's `SHA256SUMS`.

  | Run | Directory under `.parity-artifacts/` | SHA-256 |
  | --- | --- | --- |
  | Go, Blood, TSan and stress logs | `write-and-checkpoint-20261226-checks/` | `9a748200cf3a4af6f577326a85029869b6f7fd7f53eb6f27d77e7881a4a38505` |
  | Write-only parity | `write-and-checkpoint-20261226-192933/` | `9d812b9f78638a17b0c10920c26c1eaecf9b98019ad4aeaa8dfbf3ffaab4a453` |
  | Full parity, write results | `write-and-checkpoint-20261226-193004/` | `288302b5a6289c5331f570c3d4fb5dce6ee93fe88dd270a216298c6f5ce63cad` |
  | Full parity, read results | `read-mount-20261226-192956/` | `ebd880676425dca13e473343232311757783ea2c8cb57ea0338bd5415822c446` |

- **User decision:** **go** by vinimdocarmo on **2026-12-27** —
  [decision comment](https://github.com/vinimdocarmo/quackfs/issues/87#issuecomment-8114744660).

Copy the template below for each gate run.

```markdown
### <slice id> — <pass | fail | stopped>

- **Commit SHA:** `<sha>`
- **Manifest:** `tests/parity/slices/<id>.json`
- **Commands run:** `make check-blood`, `make test-blood`, `make parity SLICE=<id>`, `blood test --release --tsan`, and repeated stress runs (plus full `make parity` for `write-and-checkpoint`)
- **Result per requirement:** (list each mandatory manifest item with pass/fail)
- **Ledger coverage:** (slice Go tests mapped to Blood tests/differential scenarios/retirements)
- **Allowlist state:** (empty, or entries with decision links; stale check)
- **Evidence:** `.parity-artifacts/<id>-<timestamp>/` or CI link + checksum
- **Acceptance walkthrough:** (recorded items and result)
- **User decision:** `go | stop` by vinimdocarmo on `<date>` — link (or `none = stop`)
```
