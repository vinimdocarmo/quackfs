# QuackFS feature map

Set up the `qfs` command and pass `doctor` using the [verification skill](../SKILL.md). Start each recipe on fresh filenames in a disposable run. Each recipe gives the user entry points, capture commands, and expected results.

- [Mounted databases](mounted-databases.md): create, write, reopen, list, and validate filenames through FUSE.
- [Version history](version-history.md): checkpoint history, plain and interactive listings, and missing or empty history.
- [Time travel](time-travel.md): set and clear the head with `op head`, check historical reads, and try a checkpoint while pinned.
- [Clone database](clone-database.md): fork a committed version, check zero-copy, and verify independent rows, histories, and heads.
