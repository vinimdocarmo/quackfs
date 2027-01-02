# QuackFS on bfuser: integration spike

**No bfuser change was required for the tested QuackFS mount contract.** The
normal Blood CLI ran the existing read-mount and write-and-checkpoint gates
against exact bfuser v0.0.7, with real FUSE, PostgreSQL, LocalStack S3, and
DuckDB 1.2.1. The QuackFS adapter also recovered the exact failed entry/create
lookup reference through the public `Connection` interface. bfuser is now
the only FUSE backend for the Blood executable. `fusermount3` remains available
as a helper for unprivileged mounts and external unmounts.

## Pins

| Repository | Revision |
|---|---|
| QuackFS | Blood baseline `aafb44fd4312867e06dd929e9fbd9e4aeed76b60`, adapter implementation `dbdec7a26318e9db93c7132887e0f48b69d08a60`, and proof test at `c7756479ff078a7c3c8d0dbff9e34242f6ebb1d7`. |
| bfuser | Initial spike tested unmodified `b5dc836105b64090d45bfe0178c4832e454807e5`. The first release-backed rerun used `v0.0.1` with Blood 0.0.23. The dependency now pins [`v0.0.8`](https://github.com/vinimdocarmo/bfuser/releases/tag/v0.0.8) at `41e1f1e84ff37ca812657eb28c788f221fe14992`, using Blood 0.0.30. |
| Rust fuser | `b5b0f1d681914755582087bfe8b86bf754ff6509`. |
| Go oracles | Unchanged `tests/parity/oracle.lock`: read `388430245322a23799eaab1acc2b7a6e2bd0e2f5`; write `0d3875af14af9d274f106fdd95d4d27dbd61f09b`. |

The original run used a commit-pinned local Git mirror in a Linux arm64
devcontainer with PostgreSQL, `/dev/fuse`, and disposable LocalStack state.
The manifest now uses the canonical HTTPS tag `v0.0.8`, with `allow_ffi: true`,
`allow_callbacks: ["bfuser_mount_helper_reap_entry"]`, and grants for `.Clock`,
`.Env`, `.Fs`, `.Process`, `.Scheduler`, and `.Stdio`.
Blood 0.0.27 also requires direct dependencies on packages the QuackFS code names
directly, so `http` is declared by the app, `objectstore`, and `wiring`, the app
also declares `s3` and `storage`, and `qpg`, `metadata`, `snapshotcommit`,
`storage`, and `wiring` declare the `crypto` and `tls` capabilities they use.
Root `Grant` entries declare `source: .Blood`.
The [bfuser v0.0.8 live Linux CI](https://github.com/vinimdocarmo/bfuser/actions/runs/53192711110),
[mount-free CI](https://github.com/vinimdocarmo/bfuser/actions/runs/53192711182),
and [post-tag fetched-consumer run](https://github.com/vinimdocarmo/bfuser/actions/runs/53197598196)
verified anonymous GitHub fetch, matching tag and commit locks, and real mounts
on x86-64 and arm64.

## Results on exact, unmodified bfuser

| Hypothesis | Result and QuackFS-side solution |
|---|---|
| Full queue stops progress or admits a mutation | **Pass.** `SyncFilesystem` callbacks copy borrowed inputs and try admission to a bounded queue; kernel receive tasks stay separate from the fixed backend workers. A slot covers queued work, execution and the transport send. The read saturation probe got `EAGAIN`, both interrupted reads completed, and the next read recovered. With two slots/workers and one reader, the write gate rejected Database File write, WAL write/create/fsync, and WAL-unlink Checkpoint with `EAGAIN` before PostgreSQL traffic or mutation. All retried successfully. More session threads or a larger kernel queue cannot supply this reject-before-backend policy on their own. |
| Active or early interrupt cannot wake the storage operation | **Pass.** The public interrupt callback latches the request ID; the existing QuackFS watcher pattern cancels the worker's request scope. Keeping the token itself in the shared request map was refused by Blood's `Portable` check; the scoped watcher avoids that lifetime problem. The read gate observed `EINTR` on S3 header/body stalls, a PostgreSQL lock wait, and a withheld PostgreSQL response, plus lease cleanup and recovery. The native proof sends `INTERRUPT` before `CREATE` dispatch and verifies that the worker answers `EINTR` without calling create. A separate live WAL proof withheld `ROLLBACK` after the local `pwrite` had mutated the WAL File. The client received SIGINT; a separate PostgreSQL connection could not acquire the WAL Head lock until `ROLLBACK` was forwarded. The client then reported one byte written and the mutation remained. |
| Signal or external unmount leaves workers or mount behind | **Pass.** A pure-Blood `std.sys.Signals` watcher (SIGINT/SIGTERM) is opened before background threads start and the supervisor waits on it. The supervisor closes admission, cancels and drains admitted requests while the session can still send, then joins and unmounts using the public mount owner. Both idle signals exited zero with no mount left; full-queue SIGTERM drained in **0.017 s** against a three-second bound. Explicit `fusermount3 -u` also passed. The watcher query preserves inherited `SIG_IGN`; the gates exercise the default disposition. `SessionControl.stop` alone would neither handle a process signal nor cancel the app's outstanding storage scopes. |
| Failed entry/create delivery leaks a lookup reference | **Stock `Connection.Linux` control retains a reference; app-owned `Connection` passes on the same bfuser.** The native proof dispatches typed replies through the real bfuser `Session` and `flush_replies`, using Linux `writev` with `/dev/null` for a successful initial lookup and an invalid fd for deterministic `EBADF`. The app takes its bookkeeping record before the write, keeps the reference counted for concurrent kernel `FORGET`, and on an unsuccessful send subtracts exactly one reference. Both a failed `LOOKUP` and a failed `CREATE` left the earlier reference intact; `FORGET` removed it. The create callback still ran once. Each failing request took one send attempt; a second flush found no reply. With the stock transport plus the same adapter callbacks, `FlushReport` counted the failed write but the live app inode reference remained. |

The transport wrapper uses the public `LinuxConnection` `read_request_into`,
`read_request_timeout_into`, and `write_encoded_frame` operations over one shared
descriptor. `Reply.complete()`
reports enqueue, and `Reply.abandon()` produces an `EIO` completion; neither
reports a device write. The wrapper distinguishes full writes accepted by the
device from errno, short writes and encoded error replies. Acceptance by the
device does not prove that the calling process consumed the result. A closed mount can end the
session with an unsent reply; its entire inode table is mount-local and is
released after joining QuackFS workers. The app does not infer non-delivery
from an enqueue result or attempt a second reply on send failure.

bfuser v0.0.8 moves session and timed-read timekeeping to `std.sys.Clock`.
The mount adapter uses the host clock already provided by QuackFS.

The shim-specific admission, signal, and lookup accounting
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
  `blood/apps/quackfs/bfuser_mount_tests.blood` passed with three intentional
  kernel write failures.
- Tagged-dependency rerun with bfuser `v0.0.7` and Blood 0.0.30:
  fresh `blood pkg fetch` and frozen lock verification passed. `make test`
  passed with FUSE enabled, `make check-blood build-blood` passed, and
  `make test-blood` and `make test-blood-tsan` each passed **50/50**. The
  unchanged parity gates passed: **18** read acceptance assertions and **8**
  write-and-checkpoint outcomes. Summaries are under
  `.parity-artifacts/read-mount-20270101-112715/` and
  `.parity-artifacts/write-and-checkpoint-20270101-112723/`.
- Tagged-dependency rerun with bfuser `v0.0.8` and Blood 0.0.30:
  `make check`, `make test` with FUSE enabled, and `make test-tsan` passed.
  The live `verify-quackfs` run checked DuckDB Checkpoints, Snapshot history,
  Head time travel, and cloning an older Snapshot without adding S3 objects.

From a [running QuackFS Dev Container](../README.md#terminal-or-coding-agent)
with PostgreSQL, LocalStack, DuckDB, and `/dev/fuse`, rerun the current suite:

```sh
devcontainer exec --workspace-folder . bash -lc '
  (cd blood && blood pkg fetch && blood --frozen pkg lock) &&
  make test
'
```

[request]: https://github.com/cberner/fuser/blob/b5b0f1d681914755582087bfe8b86bf754ff6509/src/request.rs#L118-L171
[async]: https://github.com/cberner/fuser/blob/b5b0f1d681914755582087bfe8b86bf754ff6509/src/asynchronous.rs#L1160-L1180
[reply]: https://github.com/cberner/fuser/blob/b5b0f1d681914755582087bfe8b86bf754ff6509/src/reply.rs#L139-L181
