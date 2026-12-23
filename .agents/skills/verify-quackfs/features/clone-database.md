# Clone database

Clone a writable Database File from a selected committed Snapshot. The clone shares stored Snapshot Layers and then develops its own history, rows, and Head.

## Sub-features

- Clone at an older Snapshot without copying stored objects.
- Write to both Database Files and change their Heads independently.
- Fork from a clone's new Snapshot and write independently again.
- Clone from a pinned source at a Snapshot other than its current Head.
- Reject invalid names, a missing source or Version Tag, and an existing target.

## How to get to it (user POV)

Checkpoint a DuckDB Database File and use `op log -file <name> -plain` to find the Version Tag. Run `op clone -source <source> -target <target> -version-tag <tag>`. Open the target in DuckDB on the same mount or inspect its Snapshot history with `op log`. Use [time travel](time-travel.md) to pin the source through `op head set` or interactive `op log`.

## Driving it with control-quackfs

Preconditions: `qfs doctor` succeeds and none of the recipe's `.duckdb` files exist. The launched build provides `op clone`; if `qfs op --help` lacks that command, report the missing entry point and the build reported by `doctor`.

**Seed, clone at the older UUID, and check storage.** `source-before` contains two Version Tags; `clone-log` has only the older UUID and no Head. The bucket listings must be identical, the mount must show both `.duckdb` files, and `clone-read` must return only `1,100` and `2,200`.

```bash
qfs capture clone-database cli seed-base -- 'duckdb "$QUACKFS_MOUNT_DIR/source.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; CREATE TABLE items (id INTEGER, amount INTEGER); INSERT INTO items VALUES (1, 100), (2, 200); CHECKPOINT;"'
qfs capture clone-database cli seed-later -- 'duckdb "$QUACKFS_MOUNT_DIR/source.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; INSERT INTO items VALUES (3, 300); CHECKPOINT;"'
qfs capture clone-database cli source-before -- 'op log -file source.duckdb -plain'
qfs capture clone-database storage objects-before -- 'docker exec "$QUACKFS_LOCALSTACK_CONTAINER" awslocal s3 ls --recursive "s3://$QUACKFS_BUCKET"'
qfs capture clone-database cli create -- 'tag=$(op log -file source.duckdb -plain | grep -E "^[0-9a-f]{8}-" | awk "{print \$1}" | tail -n 1); op clone -source source.duckdb -target clone.duckdb -version-tag "$tag"'
qfs capture clone-database storage objects-after -- 'docker exec "$QUACKFS_LOCALSTACK_CONTAINER" awslocal s3 ls --recursive "s3://$QUACKFS_BUCKET"'
qfs capture clone-database mount list-after-clone -- 'ls -la "$QUACKFS_MOUNT_DIR"'
qfs capture clone-database cli clone-log -- 'op log -file clone.duckdb -plain'
qfs capture clone-database duckdb clone-read -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/clone.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
```

**Write on both sides, then pin only the clone.** The source reads `1,100`, `3,300`, `4,400`; the clone reads `1,100`, `2,250`, `5,500`. The source has three Version Tags with no Head. The clone has two Version Tags with only its inherited UUID pinned, and its pinned read shows `1,100`, `2,200`. Clear the clone's Head to read its latest rows in the next step.

```bash
qfs capture clone-database cli write-source -- 'duckdb "$QUACKFS_MOUNT_DIR/source.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; INSERT INTO items VALUES (4, 400); DELETE FROM items WHERE id = 2; CHECKPOINT;"'
qfs capture clone-database cli write-clone -- 'duckdb "$QUACKFS_MOUNT_DIR/clone.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; INSERT INTO items VALUES (5, 500); UPDATE items SET amount = 250 WHERE id = 2; CHECKPOINT;"'
qfs capture clone-database duckdb source-after-fork -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/source.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
qfs capture clone-database duckdb clone-after-fork -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/clone.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
qfs op-tui clone-database tui pin-clone down,enter,q clone.duckdb
qfs capture clone-database cli source-while-clone-pinned -- 'op log -file source.duckdb -plain'
qfs capture clone-database cli clone-pinned-log -- 'op log -file clone.duckdb -plain'
qfs capture clone-database duckdb clone-pinned-read -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/clone.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
qfs op-tui clone-database tui unpin-clone d,q clone.duckdb
qfs capture clone-database cli clone-unpinned-log -- 'op log -file clone.duckdb -plain'
```

**Fork the clone and Checkpoint the second generation.** The new Database File inherits both clone Version Tags without a Head, and the same three rows. Only the second-generation file gains `6,600` and a third Version Tag after its Checkpoint.

```bash
qfs capture clone-database cli second-fork -- 'tag=$(op log -file clone.duckdb -plain | grep -E "^[0-9a-f]{8}-" | awk "{print \$1}" | head -n 1); op clone -source clone.duckdb -target clone-2.duckdb -version-tag "$tag"'
qfs capture clone-database cli second-inherited-log -- 'op log -file clone-2.duckdb -plain'
qfs capture clone-database duckdb second-inherited-read -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/clone-2.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
qfs capture clone-database cli write-second -- 'duckdb "$QUACKFS_MOUNT_DIR/clone-2.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; INSERT INTO items VALUES (6, 600); CHECKPOINT;"'
qfs capture clone-database cli second-after-write-log -- 'op log -file clone-2.duckdb -plain'
qfs capture clone-database duckdb second-after-write-read -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/clone-2.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
qfs capture clone-database cli first-after-second-write-log -- 'op log -file clone.duckdb -plain'
qfs capture clone-database duckdb first-after-second-write-read -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/clone.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
```

**Fork a pinned source at a different Snapshot.** Pin the middle UUID, then explicitly clone the newest Version Tag. The source still shows its middle Head and rows `1,100`, `2,200`, `3,300`. The new Database File inherits all three Version Tags with no Head and reads `1,100`, `3,300`, `4,400`.

```bash
qfs op-tui clone-database tui pin-source down,enter,q source.duckdb
qfs capture clone-database cli source-pinned-before -- 'op log -file source.duckdb -plain'
qfs capture clone-database cli from-pinned -- 'tag=$(op log -file source.duckdb -plain | grep -E "^[0-9a-f]{8}-" | awk "{print \$1}" | head -n 1); op clone -source source.duckdb -target from-pinned.duckdb -version-tag "$tag"'
qfs capture clone-database cli source-pinned-after -- 'op log -file source.duckdb -plain'
qfs capture clone-database duckdb source-pinned-read -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/source.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
qfs capture clone-database cli from-pinned-log -- 'op log -file from-pinned.duckdb -plain'
qfs capture clone-database duckdb from-pinned-read -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/from-pinned.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
qfs op-tui clone-database tui unpin-source d,q source.duckdb
qfs capture clone-database cli source-unpinned-log -- 'op log -file source.duckdb -plain'
```

**Reject invalid requests.** Each attempt exits `1` with an invalid filename, existing target, missing source, or missing Version Tag error. Compare the final mount listing and histories with the baseline immediately before the attempts. No file appears and neither source nor existing clone history or contents change.

```bash
qfs capture clone-database mount validation-before -- 'LC_ALL=C ls -1A "$QUACKFS_MOUNT_DIR"'
qfs capture clone-database cli reject-extension -- 'op clone -source source.duckdb -target notes.txt -version-tag 00000000-0000-0000-0000-000000000000'
qfs capture clone-database cli reject-hidden -- 'op clone -source source.duckdb -target .hidden.duckdb -version-tag 00000000-0000-0000-0000-000000000000'
qfs capture clone-database cli reject-separator -- 'op clone -source source.duckdb -target subdir/bad.duckdb -version-tag 00000000-0000-0000-0000-000000000000'
qfs capture clone-database cli reject-long -- 'printf -v name "%0245d.duckdb" 0; op clone -source source.duckdb -target "$name" -version-tag 00000000-0000-0000-0000-000000000000'
qfs capture clone-database cli reject-existing -- 'tag=$(op log -file source.duckdb -plain | grep -E "^[0-9a-f]{8}-" | awk "{print \$1}" | tail -n 1); op clone -source source.duckdb -target clone.duckdb -version-tag "$tag"'
qfs capture clone-database cli reject-missing-source -- 'op clone -source ghost.duckdb -target ghost-clone.duckdb -version-tag 00000000-0000-0000-0000-000000000000'
qfs capture clone-database cli reject-missing-version-tag -- 'op clone -source source.duckdb -target bad-version-tag.duckdb -version-tag 00000000-0000-0000-0000-000000000000'
qfs capture clone-database mount validation-after -- 'LC_ALL=C ls -1A "$QUACKFS_MOUNT_DIR"'
qfs capture clone-database cli source-after-rejections-log -- 'op log -file source.duckdb -plain'
qfs capture clone-database cli clone-after-rejections-log -- 'op log -file clone.duckdb -plain'
qfs capture clone-database duckdb source-after-rejections-read -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/source.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
qfs capture clone-database duckdb clone-after-rejections-read -- 'duckdb -readonly -csv -noheader "$QUACKFS_MOUNT_DIR/clone.duckdb" -c "SELECT id, amount FROM items ORDER BY id;"'
```

## Gotchas

- The limit is 251 bytes, leaving space for the `.wal` suffix. NUL is rejected by the filename validator but cannot be sent through OS argument vectors.
- Quote names containing spaces to preserve them, including leading spaces. Use `-source=-name.duckdb` or `-target=-name.duckdb` for names starting with a dash.
- Bare names such as `duckdb` and `tmp` are rejected as clone targets.
- Uncheckpointed writes and WAL Files are outside the requested committed Snapshot.
- The expected rejection commands return nonzero. Continue to the checks after recording each failure.
