# Specular findings — run 20261222-103656-974d

Reproduction evidence for the Specular verification run against `61c9c73b247d5ce1f007cc971a166d2a8436ee03` (= `main` when these issues were filed).

## Layout

- `<ID>.json` — the machine-readable persistent-finding record (cause, trigger, consequence, sites, premises).
- `<ID>/test_bug*` — the reproduction script/test, **normalized to run in the repo's Dev Container** with the standard services: PostgreSQL on `localhost:5432` (`POSTGRES_TEST_CONN=postgres://postgres:password@localhost/quackfs_test?sslmode=disable`), LocalStack S3 at `http://localhost:4566` (`S3_BUCKET_NAME=quackfs-bucket-test`). Where a finding needs isolation or its own lifecycle (e.g. a database restart), the script creates a dedicated database/bucket/ephemeral container and cleans up after itself. Every script auto-detects the checkout to run against (walks up from its own location to the `go.mod`); override with `REPO_ROOT`.
- `<ID>/evidence/` — the trimmed log of the original confirmation run (the authoritative proof; a `[PASS] BUG` marker or an assertion on the anomalous state means the test **passes when the bug is present**).

## Running a reproduction

Start the Dev Container per the repo README, fetch the script(s) from this branch into your checkout (e.g. `git fetch origin specular-evidence-20261222 && git show origin/specular-evidence-20261222:docs/findings/20261222-103656-974d/<ID>/<script> > <script>`), then follow the issue's *Reproduce* section — each issue states the exact commands and the expected bug markers.

Notes:

- Go-test repros are copied into the package directory the issue names (keeping/adding the `_test.go` suffix) so they compile inside the module.
- The scripts reproduce against the checkout's **committed HEAD** (`git archive HEAD`), so commit local changes before re-running one after a fix — the bug markers should disappear.

## Dispositions not filed as issues

- **MC-5** — FALSE POSITIVE: a buffered write from a pre-pin guard is excluded from the pinned view (reads, size, publication, post-pin writes); the success return is a valid linearization.
- **CR-D-5** — MASKED: the restart-replay double-publication window is real, but DuckDB 1.2.1's pre-unlink CHECKPOINT WAL flag masks the consequence. Revisit when supported DuckDB versions change.

## Post-merge verification

Each fix is tracked by an incremental Specular run in `~/dev/quackfs-ci` (baseline seeded at `61c9c73`); a finding closes when that run reports it `FIXED`.
