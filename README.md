![CI](https://github.com/vinimdocarmo/quackfs/actions/workflows/ci.yml/badge.svg)

# QuackFS

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/header-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/header-light.svg">
  <img alt="quackfs" src="assets/header-light.svg" width="480">
</picture>

QuackFS is a FUSE-based filesystem that uses PostgreSQL and S3 as a backend for persistence. Its storage model is based on Differential Storage, meaning that it only stores the differences between write operations, which allows for time-travel, zero-copy sharing and efficient versioning. The mount and the `op` CLI are implemented in Blood.

## Purpose

QuackFS is specialized for DuckDB Database Files and their WAL Files. It is not intended as a general-purpose filesystem. Checkout the [architecture diagram](./architecture-diagram.jpg) for more details.

This project was created for learning purposes and to explore the idea of Differential Storage. It was greatly inspired by [this blog post](https://motherduck.com/blog/differential-storage-building-block-for-data-warehouse/) by MotherDuck 🦆. Do check it out to have a better understanding of what I've implemented here.

> [!WARNING]
> This project is not production-ready. It is a proof of concept and should not be used in production environments.

## Getting Started

Start Docker (Docker Desktop on macOS).

### Terminal or coding agent

Install the [Dev Container CLI](https://containers.dev/implementors/reference/) with `npm install -g @devcontainers/cli`. From your checkout or worktree root:

```bash
devcontainer up --workspace-folder .
devcontainer exec --workspace-folder . make test
```

Replace `make test` with `zsh` to open a shell. See [AGENTS.md](AGENTS.md) for coding agent instructions.

### VS Code or Cursor

Install Microsoft's [Dev Containers](https://marketplace.visualstudio.com/items?itemName=ms-vscode-remote.remote-containers) extension in VS Code or Anysphere's Remote Containers extension (`anysphere.remote-containers`) in Cursor. Open the repo folder, then choose **Dev Containers: Reopen in Container** from the command palette. Run project commands in the integrated terminal.

### Parallel worktrees

Open or start each worktree separately. Each gets its own container, PostgreSQL, and LocalStack.

For simultaneous first builds, run `TMPDIR="$(mktemp -d)" devcontainer up --workspace-folder .` from each worktree to give each CLI build its own temporary directory.

## Usage

Run the commands below inside the dev container.

Use a fresh PostgreSQL database and an empty WAL directory for this version.
There is no in-place migration from the earlier schema. New Snapshot Layer
objects use `snapshot_layers/<reservation-id>`; reads use the exact key stored
in metadata. Pass `-wal-path <directory>` when starting `quackfs` directly to
keep WAL Files separate from earlier runs.

To start a disposable development mount, run the following command. It builds
the Blood mount and `op` CLI, then drops and reinitializes the default `quackfs`
PostgreSQL database. Use it only when that database is disposable and your home
directory has no old QuackFS WAL Files:

```bash
$ make run
```

If the default database does not exist yet, create it and start with an
isolated WAL directory:

```bash
make build db.init localstack.init
mkdir -p /tmp/fuse
./quackfs.exe -mount /tmp/fuse -wal-path "$(mktemp -d)"
```

In another terminal you can run DuckDB CLI to open/create a database in the FUSE mountpoint (default is `/tmp/fuse`):

```bash
$ duckdb /tmp/fuse/db.duckdb
```

Alternatively, you can run our "load" test script (make sure `make run` is running in another terminal), because this script will run against the Differential Storage implementation:

```bash
$ make load
```

To run all the tests, run the following command. It runs the Blood unit and
integration tests plus the fixture-backed FUSE, PostgreSQL, LocalStack, and
`op` suite:

```bash
$ make test
```

The native ThreadSanitizer concurrency suite is available separately:

```bash
$ make test-tsan
```

For other commands, check the Makefile.

### Time Travel

Use `op log` to see the Snapshot history of a Database File. Press `Enter` on a Version Tag row to pin the Database File to that Snapshot. Press `d` to clear the Head and make the Database File writable again.

```bash
$ make build
$ ./op.exe log -file db.duckdb
```

A DuckDB Checkpoint that commits new contents creates a Snapshot Commit with a generated Version Tag. Try running the following command:

```bash
$ duckdb /tmp/fuse/db.duckdb -c "CREATE TABLE test (id INTEGER, data TEXT); INSERT INTO test (id, data) VALUES (1, 'data1'), (2, 'data2'); CHECKPOINT; INSERT INTO test (id, data) VALUES (3, 'data3'), (4, 'data4'); CHECKPOINT;"
```

You should now see two Version Tags listed in the logs. Keep in mind that you won't be able to checkpoint new writes to the database while time traveling.

You can also set or clear the Head from scripts, without the interactive UI:

```bash
$ ./op.exe head set -file db.duckdb -version-tag <tag>
$ ./op.exe head clear -file db.duckdb
```

Use `op log -file db.duckdb -plain` to list Version Tags. `head set` pins the mounted Database File to the selected Snapshot and blocks new Checkpoints. After `head clear`, the Database File is writable, and reads use the latest Snapshot plus any Active Snapshot Layer.

Scripts using `op clone` or `op head set` must use `-version-tag` in place of `-version`. Plain `op log` output now starts with `Snapshot history for Database File:` and labels the first column `VERSION TAG`.

### Cloning

You can create a new writable Database File from a specific point in time with zero-copy sharing of committed Snapshot Layers:

```bash
$ ./op.exe clone -source db.duckdb -target db-clone.duckdb -version-tag <tag>
```

`-source`, `-target`, and `-version-tag` are all required. The clone shares all committed Snapshot Layers up to and including the requested Version Tag and starts writable with no Head set. Uncommitted writes and WAL Files are not included. Both the source and clone (and clones of clones) can be written to and checkpointed independently, and `op log` on a clone shows both inherited and post-fork Version Tags.

Clone targets must be non-hidden `.duckdb` filenames without path separators or NUL bytes and at most 251 bytes long, so the WAL File DuckDB creates alongside the Database File fits within the 255-byte filename limit. Leading spaces in target names are preserved verbatim when passed as a quoted argument. Legacy bare names such as `tmp` and `duckdb` remain readable if they already exist, but cannot be used as clone targets.

## Status

This project is currently in development. Some of planned features are:

- [x] Use PostgreSQL for metadata and data persistence
- [x] Use S3 for data storage instead of Postgres
- [x] Time travel: be able to query the database from old Snapshots
- [x] Creating new Database Files from a specific point in time (sharing data with zero copy)
- [ ] Merging Snapshot Layers
- [ ] Garbage Collection of Snapshot Layers
- [x] Add proper database indexing

## License

MIT, see [LICENSE](LICENSE).
