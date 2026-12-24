# Specular findings — run 20261224-093625-6ab1

Reproduction evidence for the incremental Specular verification run against `388430245322a23799eaab1acc2b7a6e2bd0e2f5` (= `main` when the issue was filed).

## Layout

- `MC-5.json` — the machine-readable persistent-finding record (cause, trigger, consequence, sites, premises).
- `MC-5/test_bugMC-5_restart_republish_test.go` — the storage-layer reproduction test (Levels 0–3). It is dropped into `internal/storage/` (package `storage_test`) of the checkout under test.
- `MC-5/test_bugMC-5_level3_failpoint.patch` — env-gated failpoint used by Level 3 (real process death between the WAL Checkpoint commit and the unlink); apply before running Level 3 and revert afterwards.
- `MC-5/evidence/` — the trimmed logs of the confirmation runs (`MC-5-round3-L012.log`, `MC-5-round3-L3.log`) and the Phase 1 investigation (`investigation.md`).

## Running a reproduction

Start PostgreSQL 16 with the repository schema applied (`db/schema.sql`) and set `POSTGRES_TEST_CONN`; the test uses its own file-backed object store, so no LocalStack bucket is needed. Join the repo Dev Container, fetch the test into your checkout, and drop it into `internal/storage/`:

```
git fetch origin specular-evidence-20261224
git show origin/specular-evidence-20261224:docs/findings/20261224-093625-6ab1/MC-5/test_bugMC-5_restart_republish_test.go \
  > internal/storage/test_bugMC-5_restart_republish_test.go
```

Run the unpatched levels:

```
POSTGRES_TEST_CONN=postgres://postgres:password@localhost:5432/quackfs_test?sslmode=disable \
  GOEXPERIMENT=synctest go test ./internal/storage/ \
  -run 'TestMC5Level0|TestMC5Level1|TestMC5Level2' -v -count=1
```

- **Level 0** is the control: an ordinary WAL File removal publishes once and unlinks the file.
- **Level 1** uses `chflags uchg` to force a real `EPERM` unlink after the Snapshot Commit commits. It is **darwin-only** (the test skips on Linux); Level 2 covers the same sequence without source changes on Linux.
- **Level 2** calls `mgr.CheckpointWAL` directly (the statement `WALManager.Remove` executes at `wal.go:273`) without unlinking, then restarts, replays, and removes again.
- **Level 3** needs the patch:

```
git apply docs/findings/20261224-093625-6ab1/MC-5/test_bugMC-5_level3_failpoint.patch
POSTGRES_TEST_CONN=... GOEXPERIMENT=synctest go test ./internal/storage/ \
  -run 'TestMC5Level3' -v -count=1
git checkout -- internal/storage/wal/wal.go
```

**Passing when the bug is present** means the test logs `MC-5 REPRODUCED: one WAL generation published as two complete versions ... (duplicate objects: 2)`. After a fix, the regression assertion should instead see exactly one Snapshot Commit / Version Tag and one object.

## Notes

- This evidence branch is on top of `3884302`. The separate `specular-evidence-20261222` branch holds the initial run's findings at `61c9c73`; its `MC-5` is a different false positive and its `CR-D-5` is the same storage mechanism at the older revision.
- The round-3 confirmation's Level 1/2 tests simulate the post-restart replay with `Manager.WriteFile`; the pinned-DuckDB end-to-end replay path is discussed in the issue's Reachability note.
