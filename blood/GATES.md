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
| `read-mount` ([#86](https://github.com/vinimdocarmo/quackfs/issues/86)) | `tests/parity/slices/read-mount.json` | Recorded locally: `.parity-artifacts/read-mount-20261226-164932/`; gate not passed (14 unallowlisted diffs from 3 proposed read exceptions; allowlist empty) | **No decision recorded** — pending vinimdocarmo review/approval of proposed exceptions and explicit `go`/`stop`; default stop until then |
| `write-and-checkpoint` ([#87](https://github.com/vinimdocarmo/quackfs/issues/87)) | `tests/parity/slices/write-and-checkpoint.json` (to be created in slice) | Blocked on read gate and write entry decisions | — |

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

### `read-mount` — not passed (blocked on unapproved proposed exceptions; no user decision)

- **Commit SHA:** `1860f2c087129d578f5fc8720447de59f17c6a96`
- **Manifest:** `tests/parity/slices/read-mount.json`
- **Commands run (all from the Dev Container, Ubuntu 20.04/aarch64, Blood 0.0.23, Clang 16.0.6, libfuse3 3.9.0):**
  - `make check-blood` → **PASS** (`ok: check`; `ok: 0 lint findings`)
  - `make test-blood` → **PASS** (`picked=38 passed=38 failed=0 skipped=0 refused=0`; 24 executed, 14 cached)
  - `make test-blood-tsan` (`blood test --release --tsan`) → **PASS** (`picked=38 executed=38 passed=38 failed=0 skipped=0 refused=0`)
  - Repeated native TSan stress (5× `blood test --release --tsan packages/storage packages/fsx packages/objectstore packages/wiring`) → **PASS** (10/10 each run)
  - Standalone interrupt/acceptance (2× `python3 tests/parity/acceptance.py`) → **PASS** (18/18 assertions each run)
  - `make parity SLICE=read-mount` → **EXIT 2 (gate not passed)**: integrated acceptance **PASS (18/18)**; `mount-core` **PASS** (Go oracle vs Blood canonical observations identical); `strict-range-200` **DIFFS=10**; `signal-shutdown` **DIFFS=4**; 14 unallowlisted diffs, allowlist entries `0`.
- **Result per requirement:**
  - **Skeleton / manifest authority / compiler-adjusted signatures:** **PASS.** `blood check` and `blood lint` pass. Compiler-preserving adjustments recorded below; no settled decision, schema, or persisted format changed.
  - **Real read mount over Go-format PostgreSQL + LocalStack with pinned Go oracle `388430245322a23799eaab1acc2b7a6e2bd0e2f5`:** **PASS** for `mount-core`. Blood built from `blood/` uses the real `qpg`/`metadata`/`s3`/`objectstore`/`storage`/`fsx`/`fuse3`/`wiring` path; no prototype adapter.
  - **Core mounted read parity (`mount-core`):** **PASS.** Exact match on CLI flags/exit codes (`no_args`, `-h`, unknown flag, missing flag arg), startup banner SHA-256/length, `/proc/mounts` source/fstype/rw, root listing as a sorted set, missing/invalid/WAL-name ENOENT, file type/mode/size, full/partial/windowed reads, multi-chunk pinned `sparse.duckdb` with committed zero gaps, unpinned overlapping-layer `unpinned.duckdb`, one-byte chunks/gaps `onebyte.duckdb`, legacy `duckdb`/`tmp`, real DuckDB `SELECT` results (`1,100`/`2,200`), direct-I/O existing-fd read after out-of-band Head switch (`rv1`→`rv2`, `3,300` row; sparse `V1`→`V2`), `epoll`/`poll → ENOSYS`, Head-pinned write `EROFS` (30), `setattr` chmod/truncate no-op, clean `fusermount3 -u` unmount + exit 0, and canonical PostgreSQL rows + S3 bucket contents. S3 object bytes/SHA-256 and request semantics are covered by the Blood S3 stub/LocalStack tests; SigV4 by the published AWS SigV4 vector + independent vector/stub tests (LocalStack 4.14.0 does not enforce signatures).
  - **Reads cover pinned/unpinned, overlapping layers, sparse gaps, one-byte/full/partial windows, real DuckDB bytes, Head switch without remount, concurrent readers:** **PASS** via `mount-core`, storage integration tests (`pinned Head…`, `capped pool…`, `small window…`), and TSan stress repeats.
  - **Cancellation/interrupt acceptance:** **PASS** (18/18 assertions, twice standalone and once inside parity):
    - HTTP stalled headers → client-visible `EINTR` (errno 4, eintr=1, sig=2) while an unrelated `fast.duckdb` read succeeds with `FAST`; HTTP stalled body → `EINTR`; `pg_stat_activity` shows 0 `idle in transaction`.
    - Withheld PostgreSQL reply after server produced it (PG wire proxy): `held=true`, unrelated `fast.duckdb` read succeeds during hold, client `EINTR`, held connection closed/discarded, 0 `idle in transaction`, fresh read `SLOW` succeeds.
    - Real active PostgreSQL lock wait (`LOCK TABLE snapshot_layers IN ACCESS EXCLUSIVE MODE` held by a still-open transaction): backend `Lock` wait observed, client `EINTR`, lease cleanup clean, fresh read after release succeeds.
    - Saturation (`QUACKFS_SLOTS=2 QUACKFS_WORKERS=2 QUACKFS_READERS=1`, two distinct stalled files): overload probe rejects with `EAGAIN` (11) before backend work; both admitted stalled clients receive `EINTR`; recovery read returns `FAST`; refilling slots then `SIGTERM` exits 0 within 3 s with mountpoint unmounted.
  - **Parity exceptions / allowlist:** **NOT PASSED / pending approval.** The three proposed read exceptions remain unapproved; `tests/parity/allowlist/` is empty (only `.gitkeep`). `strict-range-200` records Go accepting HTTP 200 with requested bytes vs Blood returning `EIO` (10 field diffs); `signal-shutdown` records Go terminating by signal (`-15`/`-2`) with stale mount vs Blood exiting 0 and unmounting (4 field diffs); `queue-full-eagain` is observed and recorded by acceptance (Blood `EAGAIN`; Go has no explicit queue-full errno). Per SPEC, unallowlisted diffs fail the gate until the maintainer approves exact scenario-level allowlist entries with decision links. No self-approval performed.
  - **TSan / concurrency / stress:** **PASS.** Native Clang 16 TSan suite and 5 repeated stress runs pass with 0 failures.
  - **CI workflow:** `.github/workflows/blood.yml` added for pushes/PRs to `blood` with PostgreSQL 12 (SCRAM), LocalStack 4.14.0, FUSE, Clang 16 + matching `libclang-rt-16-dev`, `libfuse3-dev`, `pkg-config`, DuckDB v1.2.1, Blood v0.0.23, Go oracle cache and Blood cache; runs `make check-blood`, `make build-blood`, `make test-blood`, `make test-blood-tsan`, `make parity SLICE=read-mount`. **No remote CI run/checksum link exists in this local Dev Container environment**; native-runner TSan verification remains to be confirmed by the workflow run when pushed.
  - **Ledger coverage:** `tests/parity/ledger.json` covers all 123 Go test names found under `internal/` and `cmd/` (`43 mapped`, `47 deferred to write-and-checkpoint #87`, `31 out-of-scope`, `1 retired`). Scope exclusions record Go CLI/op/interactive browser/CLI-only clone workflows and write-slice deferral.
- **Compiler/manifest authority adjustments (semantics preserved):**
  - Local PostgreSQL adapter package is named `qpg` (`namespace qpg`) to avoid the official `pg` dependency name collision (`pkg/pg` vs local `pg`); workspace manifest pins `toolchain: "0.0.23"` and members `["apps/*", "packages/*"]`.
  - `fuse3.Shim` is a public `shareable extern service` so the root app can `provide { fuse3.Shim }`; all libfuse3 callbacks and `fuse_reply_*` calls remain in `shim.c`, with C `_Static_assert`s matching `@repr(C) Desc` (328 bytes).
  - `op_init` is a no-op (setting `conn->max_read`/`max_write` caused libfuse `init() and fuse_session_new() requested different maximum read size (1048576 vs 0)`); the 1 MiB write ceiling is enforced in both C admission and Blood.
  - Mount options are `fsname=quackfs` (rw) with test-only `subtype`; removing prototype `ro` is required for Go oracle parity of mount flags and DB `setattr` no-op behavior (Head-pinned writes still return `EROFS` from the backend). Root directory `nlink` is 1 to match oracle attrs.
- **Allowlist state:** empty (`tests/parity/allowlist/.gitkeep`); stale-allowlist check not applicable (0 entries). Three proposed exceptions remain pending decision: `queue-full-eagain`, `strict-range-206`, `clean-signal-shutdown`.
- **Evidence:** `.parity-artifacts/read-mount-20261226-164932/` (gitignored local artifact directory) containing `parity-summary.json` (SHA-256 `390ce208e03570cd60e970cdb40833fe90a5a607bc57d8aaae39ceeca250b3e2`), `acceptance.json` (SHA-256 `e2a6d74d14b82a8ee44ae568a8aadf2deec82f7f5e8cdcdbe9445fa4466300c3`), `observations-go.json`, `observations-blood.json`, `gate-check-blood.log`, `gate-test-blood.log`, `gate-test-blood-tsan.log`, `gate-stress-{1..5}.log`, `gate-acceptance-{1,2}.log`, `gate-parity.log`, per-mount logs, and `SHA256SUMS` covering all included logs/observations/`blood-binary.sha256`. Artifact checksum manifest content is available in `SHA256SUMS`; artifact directory is outside git by design.
- **Acceptance walkthrough:** real DuckDB queries through the mount: `real.duckdb` pinned `rv1` → rows `1,100;2,200`; out-of-band Head switch without remount → `rv2` rows `1,100;2,200;3,300`, including through an already-open direct-I/O fd. `sparse.duckdb` pinned v1 = `V1HD` + 12 zero bytes + `V1TL` (20 bytes) and switches to v2 = `V2HD` + 12 zero bytes + `V2TL` + 2 zero bytes + `V2EX` (26 bytes). `unpinned.duckdb` = `AA` + `CCCCCC` + `BBBB` + 2 zero bytes + `DD` (16 bytes). `onebyte.duckdb` = `A B C` (5 bytes) with one-byte reads/windows. Sparse window, one-byte chunk, overlapping-layer, legacy-name, missing/invalid/WAL-name ENOENT, poll/ENOSYS, Head-pinned `EROFS`, setattr no-op, and unmount checks all matched Go exactly. Interrupt/lease-cleanup/withheld-reply/saturation walkthrough results are recorded under cancellation/interrupt acceptance above.
- **User decision:** **none recorded** — no `go` or `stop` from vinimdocarmo yet. Per authority/silence rule, default remains stop and `write-and-checkpoint` (#87) is not started. Proposed read exceptions require explicit prior approval and scenario-level allowlist entries before the gate can be re-run to pass.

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
