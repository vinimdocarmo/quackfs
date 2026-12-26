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
| `read-mount` ([#86](https://github.com/vinimdocarmo/quackfs/issues/86)) | `tests/parity/slices/read-mount.json` (to be created in slice) | Not run | **Go to start** via [#81](https://github.com/vinimdocarmo/quackfs/issues/81#issuecomment-8079854965); gate decision pending evidence |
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
