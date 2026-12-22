# Specular findings — run 20261222-103656-974d

Reproduction evidence for the Specular verification run against `61c9c73b247d5ce1f007cc971a166d2a8436ee03`.

- `<ID>.json` — the machine-readable persistent-finding record (cause, trigger, consequence, sites, premises).
- `<ID>/test_bug*` — the reproduction script/test as originally executed. **Archival copy**: some defaults encode the parallel Specular run (isolated containers on nonstandard ports, worktree preambles). Reproduce in the repo's Dev Container with the standard env (`POSTGRES_TEST_CONN`, `AWS_ENDPOINT_URL=http://localhost:4566`, `S3_BUCKET_NAME=quackfs-bucket-test`) per the issue's Reproduce section.
- `<ID>/evidence/` — the trimmed original run log (the full log proves the bug; a `[PASS] BUG` marker means the test **passes when the bug is present**).

Dispositions not filed as issues:

- **MC-5** — FALSE POSITIVE: a buffered write from a pre-pin guard is excluded from the pinned view (reads, size, publication, post-pin writes); the success return is a valid linearization.
- **CR-D-5** — MASKED: the restart-replay double-publication window is real, but DuckDB 1.2.1's pre-unlink CHECKPOINT WAL flag masks the consequence. Revisit when supported DuckDB versions change.

Post-merge verification: each fix is tracked by an incremental Specular run in `~/dev/quackfs-ci` (baseline seeded at `61c9c73`); a finding closes when that run reports it `FIXED`.
