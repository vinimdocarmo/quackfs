# Time travel

Pin a database to an older committed version, observe it from a new DuckDB process, then return to the latest writable version.

## Sub-features

- Set and clear the head with `op head` or interactive `op log`.
- Reject an unknown version tag without changing the head.
- Read historical rows and see the historical database size without remounting.
- Resume checkpointing after unpinning.
- Observe what a DuckDB checkpoint attempted while pinned actually changes.

## How to get to it (user POV)

Checkpoint a DuckDB database twice. Find the older tag with `op log -file <name> -plain`, then run `op head set -file <name> -version <tag>`. Open the same file in a fresh DuckDB process. Run `op head clear -file <name>` to return to the latest state.

In a wide terminal, `op log -file <name>` also lets you press `Enter` to pin the selected version and `d` to clear the head.

## Driving it with control-quackfs

Preconditions: `qfs doctor` succeeds and `travel.duckdb` is absent from the disposable run.

**Seed two versions and pin the older one without a TTY.** The second `stat` reports the latest size before pinning. After `op head set`, the plain log marks the older UUID with `<---`. A fresh DuckDB process sees only `1,100`, and the reported size matches the first version.

```bash
qfs capture time-travel cli seed-old -- 'duckdb "$QUACKFS_MOUNT_DIR/travel.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; CREATE TABLE items (id INTEGER, amount INTEGER); INSERT INTO items VALUES (1, 100); CHECKPOINT;"'
qfs capture time-travel mount size-old -- 'stat -c %s "$QUACKFS_MOUNT_DIR/travel.duckdb"'
qfs capture time-travel cli seed-new -- 'duckdb "$QUACKFS_MOUNT_DIR/travel.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; INSERT INTO items VALUES (2, 200); CHECKPOINT;"'
qfs capture time-travel mount size-latest -- 'stat -c %s "$QUACKFS_MOUNT_DIR/travel.duckdb"'
qfs capture time-travel cli log-before -- 'op log -file travel.duckdb -plain'
qfs capture time-travel cli set-head-old -- 'tag=$(op log -file travel.duckdb -plain | grep -E "^[0-9a-f]{8}-" | awk "{print \$1}" | tail -n 1); op head set -file travel.duckdb -version "$tag"'
qfs capture time-travel cli log-pinned -- 'op log -file travel.duckdb -plain'
qfs capture time-travel mount size-pinned -- 'stat -c %s "$QUACKFS_MOUNT_DIR/travel.duckdb"'
qfs capture time-travel duckdb read-pinned -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/travel.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
```

**Reject an unknown tag.** The command exits `1` with a version lookup error. The next log lists the same tags and marks the same head.

```bash
qfs capture time-travel cli reject-unknown-tag -- 'op head set -file travel.duckdb -version 00000000-0000-0000-0000-000000000000'
qfs doctor
qfs capture time-travel cli log-after-rejection -- 'op log -file travel.duckdb -plain'
```

**Clear the head and commit again.** The head marker disappears. The unpinned read shows `1,100` and `2,200`. The next checkpoint adds `3,300` and a third committed UUID.

```bash
qfs capture time-travel cli clear-head -- 'op head clear -file travel.duckdb'
qfs capture time-travel cli log-unpinned -- 'op log -file travel.duckdb -plain'
qfs capture time-travel duckdb read-unpinned -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/travel.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
qfs capture time-travel duckdb write-after-delete -- 'duckdb "$QUACKFS_MOUNT_DIR/travel.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; INSERT INTO items VALUES (3, 300); CHECKPOINT;"'
qfs capture time-travel duckdb read-after-checkpoint -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/travel.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
qfs capture time-travel cli log-after-checkpoint -- 'op log -file travel.duckdb -plain'
```

**Attempt a real DuckDB checkpoint while pinned.** Run this last because DuckDB may leave a WAL. The checkpoint must not add a fourth UUID or change the head. Record DuckDB's actual status and error, the WAL listing, and what the next reader sees.

```bash
qfs op-tui time-travel tui repin-oldest down,down,enter,q travel.duckdb
qfs capture time-travel cli log-before-blocked-checkpoint -- 'op log -file travel.duckdb -plain'
qfs capture time-travel mount before-blocked-checkpoint -- 'ls -la "$QUACKFS_MOUNT_DIR"'
qfs capture time-travel duckdb blocked-checkpoint -- 'duckdb "$QUACKFS_MOUNT_DIR/travel.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; INSERT INTO items VALUES (4, 400); CHECKPOINT;"'
qfs capture time-travel cli log-after-blocked-checkpoint -- 'op log -file travel.duckdb -plain'
qfs capture time-travel mount after-blocked-checkpoint -- 'ls -la "$QUACKFS_MOUNT_DIR"'
qfs capture time-travel duckdb read-after-blocked-checkpoint -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/travel.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
```

## Gotchas

- A blocked checkpoint can print `FATAL Error` and `Read-only file system` while DuckDB exits `0`. The retained WAL can make row `4,400` visible. Report that separately from the unchanged committed history; it is not proof of a read-only DuckDB session.
- The cursor starts on the head if one is set, and on the newest row otherwise. Pressing Enter on the current head does not change it.
