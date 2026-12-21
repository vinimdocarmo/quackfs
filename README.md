![CI](https://github.com/vinimdocarmo/quackfs/actions/workflows/ci.yml/badge.svg)

# QuackFS

![QuackFS Logo](./quackfs-logo.png)

QuackFS is a FUSE-based filesystem that uses PostgreSQL and S3 as a backend for persistence. Its storage model is based on Differential Storage, meaning that it only stores the differences between write operations, which allows for time-travel, zero-copy sharing and efficient versioning.

## Purpose

QuackFS is specialized for DuckDB database files and their associated Write-Ahead Log (WAL) files. It is not intended as a general-purpose filesystem. Checkout the [architecture diagram](./architecture-diagram.jpg) for more details.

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

To run the QuackFS process (storage backend), you can use the following command:

```bash
$ make run
```

In another terminal you can run DuckDB CLI to open/create a database in the FUSE mountpoint (default is `/tmp/fuse`):

```bash
$ duckdb /tmp/fuse/db.duckdb
```

Alternatively, you can run our "load" test script (make sure `make run` is running in another terminal), because this script will run against the Differential Storage implementation:

```bash
$ make load
```

To run all the tests, run following command:

```bash
$ make test
```

For other commands, check the Makefile.

### Time Travel

To time travel, you can use the `log` command to see the version history of a file and select a version to time travel to by pressing `Enter` on a version row. Press `d` to clear the head pointer and return to the latest version.

```bash
$ LOG_LEVEL=error go run cmd/op/main.go log -file db.duckdb
```

A new snapshot (version) is created every time you checkpoint a DuckDB database. Try running the following command:

```bash
$ duckdb /tmp/fuse/db.duckdb -c "CREATE TABLE test (id INTEGER, data TEXT); INSERT INTO test (id, data) VALUES (1, 'data1'), (2, 'data2'); CHECKPOINT; INSERT INTO test (id, data) VALUES (3, 'data3'), (4, 'data4'); CHECKPOINT;"
```

You should now see two versions listed in the logs. Keep in mind that you won't be able to checkpoint new writes to the database while time traveling.

You can also set or clear the head pointer from scripts, without the interactive UI:

```bash
$ LOG_LEVEL=error go run cmd/op/main.go head set -file db.duckdb -version <tag>
$ LOG_LEVEL=error go run cmd/op/main.go head clear -file db.duckdb
```

Use `op log -file db.duckdb -plain` to list version tags. `head set` pins the mounted file to the selected version and blocks new checkpoints. `head clear` restores the latest writable version.

### Cloning

You can create a new writable database file from a specific point in time with zero-copy sharing of committed snapshot layers:

```bash
$ LOG_LEVEL=error go run cmd/op/main.go clone -source db.duckdb -target db-clone.duckdb -version <tag>
```

`-source`, `-target`, and `-version` are all required. The clone shares all committed snapshot layers up to and including the requested version and starts writable with no head set. Uncommitted writes and WAL files are not included. Both the source and clone (and clones of clones) can be written to and checkpointed independently, and `op log` on a clone shows both inherited and post-fork versions.

Clone targets must be non-hidden `.duckdb` filenames without path separators or NUL bytes and at most 251 bytes long, so DuckDB's companion `.wal` file fits within the 255-byte filename limit. Leading spaces in target names are preserved verbatim when passed as a quoted argument. Legacy bare names such as `tmp` and `duckdb` remain readable if they already exist, but cannot be used as clone targets.

## Status

This project is currently in development. Some of planned features are:

- [x] Use PostgreSQL for metadata and data persistence
- [x] Use S3 for data storage instead of Postgres
- [x] Time travel: be able to query the database from old versions
- [x] Creating new databases from a specific point in time (sharing data with zero copy)
- [ ] Merging of snapshot layers
- [ ] Garbage collection of snapshot layers
- [x] Add proper database indexing

## License

MIT, see [LICENSE](LICENSE).
