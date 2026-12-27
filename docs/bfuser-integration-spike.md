# QuackFS on bfuser: integration spike

**No bfuser change was required for the tested QuackFS mount contract.** The
normal Blood CLI ran the existing read-mount and write-and-checkpoint gates
against exact bfuser `main`, with real FUSE, PostgreSQL, LocalStack S3, and
DuckDB 1.2.1. The QuackFS adapter also recovered the exact failed entry/create
lookup reference through the public `Connection` interface. The libfuse3
adapter remains the CLI default; `QUACKFS_FUSE_BACKEND=bfuser` selects the spike.

## Pins and worktrees

`$S` below is the scratch directory
`/private/var/folders/cj/df4ptzn97d7254n_hqkhqwm80000gn/T/opencode`.

| Repository | Revision and location |
|---|---|
| QuackFS | `origin/blood` confirmed at `aafb44fd4312867e06dd929e9fbd9e4aeed76b60`; no bfuser adapter at that revision. `spike/quackfs-bfuser-adapter` in `$S/quackfs-bfuser-adapter`, implementation `dbdec7a26318e9db93c7132887e0f48b69d08a60`, finalized proof test at `c7756479ff078a7c3c8d0dbff9e34242f6ebb1d7`. |
| bfuser | `origin/main` confirmed at `b5dc836105b64090d45bfe0178c4832e454807e5`; `spike/quackfs-bfuser-seams` in `$S/quackfs-bfuser-seams` is still at that exact revision. No library commits or remote pushes. |
| Rust fuser | `b5b0f1d681914755582087bfe8b86bf754ff6509` in `/Users/viniciusdocarmo/dev/fuser`. |
| Go oracles | Unchanged `tests/parity/oracle.lock`: read `388430245322a23799eaab1acc2b7a6e2bd0e2f5`; write `0d3875af14af9d274f106fdd95d4d27dbd61f09b`. |

Blood 0.0.23 on Linux arm64, in a fresh QuackFS devcontainer instantiated from
the cached QuackFS image. The container has its own PostgreSQL and `/dev/fuse`;
parity used scratch LocalStack `quackfs-bfuser-spike-s3` on the isolated
`quackfs-bfuser-spike` network. The dependency is a rev-pinned `file://` mirror
mounted into the container; `.Clock` and `.Scheduler` are granted on the `Dep`
along with `.Env`, `.Fs`, `.Process`, `.Stdio`, and `allow_ffi: true`.
Anonymous fetching of the private repository was not exercised; this is a
packaging constraint, independent of the FUSE contract.

## Results on exact, unmodified bfuser

| Hypothesis | Result and QuackFS-side solution |
|---|---|
| Full queue stops progress or admits a mutation | **Pass.** `SyncFilesystem` callbacks copy borrowed inputs and try admission to a bounded queue; kernel receive tasks stay separate from the fixed backend workers. A slot covers queued work, execution and the transport send. The read saturation probe got `EAGAIN`, both interrupted reads completed, and the next read recovered. With two slots/workers and one reader, the write gate rejected Database File write, WAL write/create/fsync, and WAL-unlink Checkpoint with `EAGAIN` before PostgreSQL traffic or mutation. All retried successfully. More session threads or a larger kernel queue cannot supply this reject-before-backend policy on their own. |
| Active or early interrupt cannot wake the storage operation | **Pass.** The public interrupt callback latches the request ID; the existing QuackFS watcher pattern cancels the worker's request scope. Keeping the token itself in the shared request map was refused by Blood's `Portable` check; the scoped watcher avoids that lifetime problem. The read gate observed `EINTR` on S3 header/body stalls, a PostgreSQL lock wait, and a withheld PostgreSQL response, plus lease cleanup and recovery. The native proof sends `INTERRUPT` before `CREATE` dispatch and verifies that the worker answers `EINTR` without calling create. A separate live WAL proof withheld `ROLLBACK` after the local `pwrite` had mutated the WAL File. The client received SIGINT; a separate PostgreSQL connection could not acquire the WAL Head lock until `ROLLBACK` was forwarded. The client then reported one byte written and the mutation remained. |
| Signal or external unmount leaves workers or mount behind | **Pass.** App-owned `sigaction` handlers latch SIGINT/SIGTERM. The supervisor closes admission, cancels and drains admitted requests while the session can still send, then joins and unmounts using the public mount owner. Both idle signals exited zero with no mount left; full-queue SIGTERM drained in **0.017 s** against a three-second bound. Explicit `fusermount3 -u` also passed. The handler preserves inherited `SIG_IGN`; the gates exercise the default disposition. `SessionControl.stop` alone would neither handle a process signal nor cancel the app's outstanding storage scopes. |
| Failed entry/create delivery leaks a lookup reference | **Stock `Connection.Linux` control retains a reference; app-owned `Connection` passes on the same bfuser.** The native proof dispatches typed replies through the real bfuser `Session` and `flush_replies`, using Linux `writev` with `/dev/null` for a successful initial lookup and an invalid fd for deterministic `EBADF`. The app takes its bookkeeping record before the write, keeps the reference counted for concurrent kernel `FORGET`, and on an unsuccessful send subtracts exactly one reference. Both a failed `LOOKUP` and a failed `CREATE` left the earlier reference intact; `FORGET` removed it. The create callback still ran once. Each failing request took one send attempt; a second flush found no reply. With the stock transport plus the same adapter callbacks, `FlushReport` counted the failed write but the live app inode reference remained. |

The transport wrapper uses the public `LinuxConnection` receive, timeout and
vectored write operations over one shared descriptor. `Reply.complete()`
reports enqueue, and `Reply.abandon()` produces an `EIO` completion; neither
reports a device write. The wrapper distinguishes full writes accepted by the
device from errno, short writes and encoded error replies. Acceptance by the
device does not prove that the calling process consumed the result. A closed mount can end the
session with an unsent reply; its entire inode table is mount-local and is
released after joining QuackFS workers. The app does not infer non-delivery
from an enqueue result or attempt a second reply on send failure.

**Parity impact:** no library API, default, routing, ordering, or interrupt
policy changed. The shim-specific admission, signal, and lookup accounting
belong to QuackFS. Rust fuser hands early interrupts back to the handler after
callback return ([`src/request.rs:118–171`][request]) and registers cancellation
per interruptible operation ([`src/asynchronous.rs:1160–1180`][async]).
Its raw reply consumes the sender, marks the request answered before send, and
uses `EIO` for abandonment; public entry and create return `()`
([`src/reply.rs:139–181,293–305,607–642`][reply]). An optional public post-send
result would be an additive Blood extension, not a prerequisite here.

## Evidence and rerun

- Read: `.parity-artifacts/read-mount-20261227-220103/{parity-summary,acceptance}.json`.
  All **18** acceptance assertions passed; the existing three allowlist entries
  accounted for the strict-range and clean signal differences.
- Write: `.parity-artifacts/write-and-checkpoint-20261227-220112/parity-summary.json`.
  All **8** cases passed: write-core, DuckDB checkpoint, lost replies, reservation
  reuse, mutation saturation, Head/WAL serialization, and both handoffs. The
  existing harness normalization and allowlists were unchanged.
- Native send and early-interrupt proof:
  `blood/apps/quackfs/bfuser_mount_tests.blood`; `$S/quackfs-bfuser-proof-final.log`
  shows the three intentional kernel write failures and the passing test.
- Live WAL cleanup shielding: `.parity-artifacts/bfuser-wal-shield.py` and
  `$S/quackfs-bfuser-wal-shield.log`. Rerun after building:
  `devcontainer exec --workspace-folder . --config "$cfg" env QUACKFS_FUSE_BACKEND=bfuser python3 .parity-artifacts/bfuser-wal-shield.py`.
- `$S/quackfs-bfuser-make-parity.log`: `make parity`, exit 0.
  `$S/quackfs-bfuser-make-test.log`: `make test` with FUSE enabled, exit 0.
  `$S/quackfs-bfuser-test-blood.log`: `make test-blood`, **51/51**.
  `blood check`, `blood lint` (0 findings) and native build passed.

From the spike worktree, using its retained devcontainer:

```sh
cfg="$(cd .. && pwd -P)/quackfs-bfuser-config/devcontainer.json"
devcontainer exec --workspace-folder . --config "$cfg" bash -lc '
  (cd blood && blood test apps/quackfs/bfuser_mount_tests.blood --engine native --show-output) &&
  QUACKFS_FUSE_BACKEND=bfuser PYTHONUNBUFFERED=1 make parity
'
```

The setup, if needed again, is in `$S/quackfs-bfuser-config/devcontainer.json`
and `$S/quackfs-bfuser-devcontainer.log`. The exact startup and dependency lock
commands were:

```sh
git clone --bare --no-hardlinks --single-branch --branch main \
  /Users/viniciusdocarmo/dev/bfuser "$S/quackfs-bfuser-baseline.git"
docker network create quackfs-bfuser-spike
docker run -d --name quackfs-bfuser-spike-s3 --network quackfs-bfuser-spike \
  -e SERVICES=s3 -e DEFAULT_REGION=us-east-1 localstack/localstack:4.14.0
TMPDIR="$(mktemp -d "$S/qfs-devcontainer.XXXXXX")" \
  devcontainer up --workspace-folder . --config "$cfg" \
  --mount "type=bind,source=$S/quackfs-bfuser-baseline.git,target=/opt/quackfs-bfuser-baseline.git"
devcontainer exec --workspace-folder . --config "$cfg" bash -lc 'cd blood && blood pkg lock'
```

The worktree's Git metadata is outside the container. To preseed the Go oracle
cache from the host, run the following for each of the two pinned Go revisions
above; the parity driver builds the binaries from these archives if needed:

```sh
dest=".parity-artifacts/.oracle-cache/$sha/src"
mkdir -p "$dest"
git archive "$sha" | tar -xf - -C "$dest"
```

[request]: https://github.com/cberner/fuser/blob/b5b0f1d681914755582087bfe8b86bf754ff6509/src/request.rs#L118-L171
[async]: https://github.com/cberner/fuser/blob/b5b0f1d681914755582087bfe8b86bf754ff6509/src/asynchronous.rs#L1160-L1180
[reply]: https://github.com/cberner/fuser/blob/b5b0f1d681914755582087bfe8b86bf754ff6509/src/reply.rs#L139-L181
