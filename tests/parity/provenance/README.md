# Provenance

Historical Go-vs-Blood comparison artifacts kept for the rewrite record:

- `op_cli.py` is the differential `op` comparison harness used before the Go implementation was removed.
  It is not built or run by the current test targets.
- Oracle pins live in `../oracle.lock`; slice manifests in `../slices/`, the ledger in `../ledger.json`,
  and the approved read-mount allowlist in `../allowlist/`.

Live fixture-backed Blood tests run through `../blood_suite.py` and `make test`.
