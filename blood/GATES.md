# Blood Rewrite Gate Log

Gate records for the rewrite defined by [SPEC.md](./SPEC.md) (locked via
[Lock the Blood Rewrite Spec and Go/No-Go](https://github.com/vinimdocarmo/quackfs/issues/81))
and the map [Rewrite QuackFS in Blood](https://github.com/vinimdocarmo/quackfs/issues/67).

## Authority

- Only vinimdocarmo records the `go` or `stop` decision for a slice gate. The agent
  records evidence and links the decision; the agent never self-approves a `go`.
- No slice starts without a recorded `go` for the previous slice.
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
| `read-only-mount` | `tests/parity/slices/read-only-mount.json` (to be created in slice) | Not yet run | **Go to start** recorded 2026-12-25 via #81; gate decision pending evidence |
| `write-commit` | `tests/parity/slices/write-commit.json` | Blocked on `read-only-mount` go | — |
| `op-plain` | `tests/parity/slices/op-plain.json` | Blocked on `write-commit` go | — |
| `interactive-log` | `tests/parity/slices/interactive-log.json` | Blocked on `op-plain` go | — |

## Slice Gate Records

Copy the template below for each gate run.

```markdown
### <slice id> — <pass | fail | stopped>

- **Commit SHA:** `<sha>`
- **Manifest:** `tests/parity/slices/<id>.json`
- **Commands run:** `make check-blood`, `make test-blood`, `make parity SLICE=<id>` (plus `blood test --release --tsan` + stress runs where concurrency/native)
- **Result per requirement:** (list each mandatory manifest item with pass/fail)
- **Ledger coverage:** (slice Go tests mapped to Blood tests/differential scenarios/retirements)
- **Allowlist state:** (empty, or entries with decision links; stale check)
- **Evidence:** `.parity-artifacts/<id>-<timestamp>/` or CI link + checksum
- **Acceptance walkthrough:** (recorded items and result)
- **User decision:** `go | stop` by vinimdocarmo on `<date>` — link (or `none = stop`)
```
