# Mounted databases

Create, write, reopen, and list DuckDB Database Files on the QuackFS mount.

## Sub-features

- Checkpoint a Database File and read committed rows in a fresh DuckDB process.
- List nonempty and empty Database Files from the mount.
- Reject hidden and non-DuckDB filenames.

## How to get to it (user POV)

Open `<mount>/items.duckdb` in DuckDB, write SQL, then run `CHECKPOINT;`. Reopen the Database File read-only or run `ls` on the mount. File creation through the mount also accepts empty `.duckdb` files.

## Driving it with control-quackfs

Preconditions: `qfs doctor` succeeds; `items.duckdb`, `empty.duckdb`, `notes.txt`, and `.hidden.duckdb` are absent from this run's mount.

**Create and reopen.** The log shows one committed Snapshot. The read-only query returns `1,100` and `2,200`.

```bash
qfs capture mounted-databases cli create -- 'duckdb "$QUACKFS_MOUNT_DIR/items.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; CREATE TABLE items (id INTEGER, amount INTEGER); INSERT INTO items VALUES (1, 100), (2, 200); CHECKPOINT;"'
qfs capture mounted-databases cli log-initial -- 'op log -file items.duckdb -plain'
qfs capture mounted-databases duckdb read-initial -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/items.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
```

**Add a row and reopen.** The log shows two committed Snapshots. The second query also returns `3,300`.

```bash
qfs capture mounted-databases cli insert -- 'duckdb "$QUACKFS_MOUNT_DIR/items.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; INSERT INTO items VALUES (3, 300); CHECKPOINT;"'
qfs capture mounted-databases cli log-after-insert -- 'op log -file items.duckdb -plain'
qfs capture mounted-databases duckdb read-after-insert -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/items.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
```

**Check allowed and rejected names.** Each redirection exits `1` with `Invalid argument`. The final listing shows nonzero `items.duckdb`, zero-byte `empty.duckdb`, and neither rejected file. The empty Database File's log reports no Snapshots.

```bash
qfs capture mounted-databases mount create-empty -- 'touch "$QUACKFS_MOUNT_DIR/empty.duckdb"'
qfs capture mounted-databases mount reject-non-duckdb -- 'echo x > "$QUACKFS_MOUNT_DIR/notes.txt"'
qfs capture mounted-databases mount reject-hidden -- 'echo x > "$QUACKFS_MOUNT_DIR/.hidden.duckdb"'
qfs capture mounted-databases mount list-after-name-checks -- 'ls -la "$QUACKFS_MOUNT_DIR"'
qfs capture mounted-databases cli empty-log -- 'op log -file empty.duckdb -plain'
```

## Gotchas

- DuckDB uses a `.duckdb.wal` WAL File for uncheckpointed operations. A successful Checkpoint removes it.
- The mount's filename validator accepts the legacy bare names `duckdb` and `tmp`. Use `.duckdb` filenames for checkpoint recipes. [Clone targets](clone-database.md) follow stricter naming rules.
- Use shell redirection for rejected names: `touch` can surface a misleading timestamp error.
- This filesystem does not support deleting Database Files. Use a fresh run to repeat the recipe.
