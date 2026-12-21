# Version history

List committed DuckDB versions with full UUIDs, timestamps, and a head marker.

## Sub-features

- Display history with `-plain`, redirected stdout, a narrow TTY, or an interactive table.
- Distinguish an empty history, an unknown file, and invalid CLI arguments.

## How to get to it (user POV)

Create a DuckDB checkpoint on the mount and run `op log -file <name>`. Navigate with arrow keys in a wide terminal; in scripts use `-plain` or redirect stdout. A terminal narrower than 77 columns shows the plain table.

## Driving it with control-quackfs

Preconditions: `qfs doctor` succeeds; `history.duckdb`, `empty-history.duckdb`, and `missing-history.duckdb` are absent from the mount.

**Seed and list two versions.** All four listings contain the same full UUIDs, newest first, with timestamps and no head marker. The narrow PTY transcript shows `pty_size: 60x40` and plain output with no alternate screen. The interactive transcript shows the help line and the selected row moving down, then up.

```bash
qfs capture version-history cli seed-first -- 'duckdb "$QUACKFS_MOUNT_DIR/history.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; CREATE TABLE items (id INTEGER); INSERT INTO items VALUES (1); CHECKPOINT;"'
qfs capture version-history cli seed-second -- 'duckdb "$QUACKFS_MOUNT_DIR/history.duckdb" -c "PRAGMA disable_checkpoint_on_shutdown; INSERT INTO items VALUES (2); CHECKPOINT;"'
qfs capture version-history cli plain -- 'op log -file history.duckdb -plain'
qfs capture version-history cli redirected -- 'op log -file history.duckdb'
qfs op-tui version-history tty narrow --plain history.duckdb
qfs op-tui version-history tui navigate down,up,q history.duckdb
```

**Check empty, missing, and invalid inputs.** An existing empty file exits `0` and reports `No versions found for file: empty-history.duckdb`. An unknown file exits `1` with a not-found error; omitting `-file` exits `1` with `Missing required flag: -file` and usage.

```bash
qfs capture version-history mount create-empty -- 'touch "$QUACKFS_MOUNT_DIR/empty-history.duckdb"'
qfs capture version-history cli empty -- 'op log -file empty-history.duckdb -plain'
qfs capture version-history cli missing-file -- 'op log -file missing-history.duckdb -plain'
qfs capture version-history cli missing-flag -- 'op log'
```

## Gotchas

- Version UUIDs are generated on checkpoint. Compare artifacts from the same file and run.
- A `capture` command redirects stdout; only `op-tui ... --plain` exercises the narrow-TTY fallback.
- Use `-file=-name` for a filename starting with a dash.
