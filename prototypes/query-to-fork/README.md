# Query-to-fork prototype

This throwaway prototype for [#48](https://github.com/vinimdocarmo/quackfs/issues/48) compares two ways to browse version history. Both use DuckDB Python 1.2.1, the Go FUSE mount, PostgreSQL, and LocalStack.

## Run the demo

Start the worktree's Dev Container as described in the [repository README](../../README.md#terminal-or-coding-agent). In the Dev Container, run:

```sh
prototypes/query-to-fork/run
```

Forward port `8048` from the Dev Container and open `http://localhost:8048/`. Pass a port to `run` to use a different local port. Each run creates a scratch mount, PostgreSQL database, and LocalStack bucket. The script prints their names and unmounts on exit. The scratch data remains for inspection.

1. Select `sales.duckdb`. Run the initial `SELECT`. The result names the working Database File.
2. Load the sample write and run it. Open **Version history**. Only the original Version Tag is available to fork.
3. Select **Publish version**. The Version Tag from the WAL Checkpoint appears in history. Select **Fork** for that tag.
4. Enter a new `.duckdb` filename. Confirm the source and Version Tag, then select **Create fork and switch**. Run the initial `SELECT` on the writable fork. It includes the published row.
5. To exercise the no-WAL path, select `bulk.duckdb`. Load and run its sample write. The editor shows **No WAL File**. Publish the change, fork the confirmed Version Tag, and run `SELECT count(*), max(i) FROM batch;` on the fork. Expect `10000, 9999`.
6. To exercise a lost reply instead, check **Drop next named Checkpoint reply** before publishing in step 5. The mount commits the exact request tag and drops its HTTP response. **Retry Publish version** looks for that tag in history. It confirms the existing commit without adding a version.

Use the **Layout** switcher to compare `?variant=beside` and `?variant=page`.

## Recommendation

Keep the editor and history side by side on wide screens. The editor names the query target on the Run button and credits it in results. History lists only confirmed Version Tags and gives each a Fork action. The dedicated history view has more room for long histories, but hides the editor while you choose a version.

Show the source Database File, exact Version Tag, and new filename in the fork confirmation. Switch targets only when the fork opens. Keep the source and Version Tag visible in the fork editor.

The prototype follows the [save contract in #45](https://github.com/vinimdocarmo/quackfs/issues/45). History shows metadata and Fork while [#44](https://github.com/vinimdocarmo/quackfs/issues/44) is open. Use one browser tab and autocommit SQL. The worker keeps one open connection per Database File. An older version stays selectable while Publish runs, and a submitted Fork waits its turn on the worker. The mount starts a private Unix socket for history, clone, and named Checkpoint. The named Checkpoint uses the same Manager that serves FUSE, as described in [#47](https://github.com/vinimdocarmo/quackfs/issues/47).
