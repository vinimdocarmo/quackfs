# Blood cutover

QuackFS now builds and tests only the Blood implementation. The Go mount, Go
`op`, `sqlc` workflow, and Go-oriented CI/Dev Container/editor setup were removed.

## Provenance

The rewrite comparison record stays in the repository:

- `tests/parity/oracle.lock` pins the read-mount (`3884302...`) and write/checkpoint
  (`0d3875a...`) Go oracle commits.
- `tests/parity/slices/`, `tests/parity/allowlist/`, and `tests/parity/ledger.json`
  record the final slice manifests, approved read-mount differences, and test mapping.
- `tests/parity/provenance/op_cli.py` is the historical Go-vs-Blood `op` comparison
  harness. It is not part of the live build or test targets.
- `blood/GATES.md` and `docs/bfuser-integration-spike.md` retain the slice gate and
  bfuser integration evidence, including the final Go-vs-Blood mount comparisons.

Before removing Go, the Blood `op` port was checked against the Go `op` on shared
PostgreSQL, S3, and WAL state: argv/help/exit-status validation, byte-identical plain
history output, Head set/clear and rejection paths, PTY navigation and mutation
success/failure, live narrow-terminal resize fallback, and bidirectional Clone
interoperability with unchanged object inventory at Clone time. The stands now run
as fixture-backed Blood assertions in `tests/parity/blood_suite.py`.

## Approved mount differences preserved

- Queue-full admission rejects with `EAGAIN` before backend work.
- Ranged S3 reads require HTTP `206`; ignoring `Range` with `200` returns `EIO`.
- `SIGINT`/`SIGTERM` cancel admitted work, unmount, and exit `0` within the bound.

`tests/parity/blood_suite.py` covers these together with the read-mount fixtures,
persisted write/checkpoint, lost-reply, reservation-reuse, saturation, Head/WAL
serialization, Blood-to-Blood restart handoff, and `op` Clone/TUI workflows.

## Verification

From a clean Linux Dev Container with FUSE enabled, no Go compiler, and no oracle
cache:

```bash
make check
make build
make test
make test-tsan
```

`make build` produces the Blood mount (`quackfs.exe`) and CLI (`op.exe`). The
`verify-quackfs` skill launches those binaries, verifies the canonical schema
including `wal_generations`, and drives the documented mount, history, time-travel,
and Clone workflows.
