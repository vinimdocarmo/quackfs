---
name: verify-quackfs
description: Verify QuackFS through DuckDB on a real FUSE mount and the op CLI. Use for mounted Database File behavior, Snapshot history, time travel, and cloning backed by PostgreSQL and LocalStack in the Dev Container.
---

# Verify QuackFS

## Launch

From the repository root on the host or in the worktree’s Dev Container:

```bash
run="verify-$(date -u +%Y%m%d-%H%M%S)-$$"
qfs() { ./.agents/skills/verify-quackfs/scripts/control-quackfs --run-id "$run" "$@"; }
qfs launch
qfs doctor
```

Keep the same shell or set `run` to the printed ID when resuming. `--run-id` takes precedence over `QUACKFS_VERIFY_RUN_ID`; commands without either target the latest launch until it is cleaned up. Use explicit IDs for parallel runs. Each run has its own Linux FUSE mount, WAL home, binaries, PostgreSQL database, and LocalStack bucket. The helper starts the worktree's Dev Container when needed (install the CLI as described in the [README](../../../README.md#terminal-or-coding-agent)), uses the shared services without touching their default QuackFS database or bucket, and applies `db/schema.sql` to a new database. Each feature recipe seeds its own data. Launch is ready when it exits `0` and `doctor` passes.

## Doctor

Run `qfs doctor` before driving a feature and when anything looks off. This read-only check verifies the recorded process, mount and backend identity, launched binary hashes, live directory listing, authenticated database access and schema, and bucket access. If the code changed since launch, start a new run to verify the new build. The doctor's `git_rev`/`clean|dirty` are captured on the host at launch — not inside the container — so a git-worktree checkout (whose `.git` points at a host path the container cannot see) is still reported honestly.

## Drive

Choose a recipe from the [feature map](features/README.md) and use the `qfs` function defined above.

- `qfs op log -file db.duckdb -plain` uses the run's `op` binary and backend. Read Version Tag values from this output.
- `qfs duckdb db.duckdb -c 'CHECKPOINT;'` starts DuckDB in the run mount.
- `qfs capture <feature> <entry> <name> -- '<shell command>'` runs Bash from the repository root with the run's `op` on `PATH`. Use `$QUACKFS_MOUNT_DIR` for mounted files, `$QUACKFS_BUCKET` and `$QUACKFS_LOCALSTACK_CONTAINER` for S3, or `$QUACKFS_DB_NAME` and `$PGPASSWORD` for a read-only database check.
- `qfs op-tui <feature> <entry> <name> <keys|--plain> <file>` drives `op log` in a real PTY. In the 120-column TUI, send comma-separated `up`, `down`, `enter`, `d`, and `q`; append `!` to `enter` or `d` (for example `enter!`) to expect a Head mutation error while staying open, and send `narrow` to resize the live 120-column TUI to 60 columns and expect plain fallback. Each action must change the expected screen state; end with `q`. Use `--plain` to check automatic fallback at 60 columns without sending keys.

## Evidence

Artifacts live at `.verify-artifacts/<run-id>/<feature>/<entry>/<name>.txt`. `capture` records the command, separate stdout and stderr, and exit status. `op-tui` records the requested and successfully sent keys, confirmed screen states, and exit status; its adjacent `.raw` file contains the combined terminal stream. Use a new name for each capture, including each retry.

- Drive DuckDB on the FUSE mount and the real `op` CLI. Use read-only backend observations for side effects; use mocks only at existing external-system boundaries.
- Capture each action and its resulting state separately. Use a fresh DuckDB process for visible rows and `op log -plain` for committed Snapshots and Head markers. WAL rows can be visible even when a checkpoint failed.
- For explicit checkpoints, use `PRAGMA disable_checkpoint_on_shutdown;` before writes to avoid an extra shutdown checkpoint. Check the Snapshot history when the number of commits matters.
- Preserve the output and status of failed paths. Check what actually changed, including WAL Files, Snapshots, or objects. Report any unmet precondition and the attempted action.

## Cleanup

```bash
qfs cleanup
ls ".verify-artifacts/$run"
```

Cleanup stops the verified run process, unmounts its mount, releases only backend resources created by that run, and removes its scratch directory. The shared services and evidence stay in place. If cleanup fails, the helper reports the blocker and retains state; resolve it and retry with the same run ID. Launch failures use the same cleanup. Use a new ID when starting a run after recording evidence.

## Helpers

`./.agents/skills/verify-quackfs/scripts/control-quackfs --help` lists the commands. `qfs op-tui` invokes the executable `scripts/op_tui.py` with the run's build and backend.

Use `/maintain-verification-skill` when user entry points or expected outcomes change.
