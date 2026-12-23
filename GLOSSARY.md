# QuackFS

QuackFS is a FUSE filesystem whose file contents live in object storage, with metadata in PostgreSQL and DuckDB database files served from the mount with versioning and time travel.

## Language

**Active Snapshot Layer**:
The mutable layer accumulating writes for a **Database File** since its last **Snapshot Commit**.
_Avoid_: active layer, memtable entry, working set, dirty layer

**Candidate**:
The immutable contents of an **Active Snapshot Layer** captured for a **Snapshot Commit**.
_Avoid_: pending layer, upload payload

**Snapshot Commit**:
The durable entry a **Checkpoint** adds to a **Database File**'s history. It defines a **Snapshot** and associates it with a **Version Tag** and a **Snapshot Layer**, even when the file's contents have not changed.
_Avoid_: publication, checkpoint result

**Snapshot**:
The logical contents of a **Database File** through one **Snapshot Commit**, assembled from its ordered **Snapshot Layers**. A read sees the **Head**'s **Snapshot** when the file has a **Head**; otherwise it sees the latest **Snapshot** plus the **Active Snapshot Layer**.
_Avoid_: version state, view, point-in-time copy

**Checkpoint**:
The operation that attempts a **Snapshot Commit** for a **Database File**, triggered by a request with an explicit **Version Tag** or by DuckDB checkpointing its **WAL File**.
_Avoid_: flush, save, persist

**Reservation**:
A claim that a **Candidate** may be uploaded, allowing a retried **Checkpoint** to reuse the upload.
_Avoid_: upload lock, lease

**Uncertain Commit**:
An attempt to create a **Snapshot Commit** whose outcome is unknown. Resolved by **Reconciliation**.
_Avoid_: failed commit

**Reconciliation**:
Determining whether an **Uncertain Commit** actually landed, and acting on the answer.
_Avoid_: recovery, cleanup

**Head**:
A pointer pinning a Database File to one **Snapshot**, making the file read-only. Removing it re-enables writes.
_Avoid_: branch, tag pointer

**Version Tag**:
The file-scoped name of a **Snapshot Commit** and the **Snapshot** it defines. A **Checkpoint** accepts a caller-supplied name or generates one when DuckDB checkpoints its **WAL File**.
_Avoid_: version number, revision

**Snapshot Layer**:
An immutable layer of a **Database File**'s contents created by one **Snapshot Commit** and shared by clones through **Layer References**.
_Avoid_: chunk set, file version data, layer

**Layer Reference**:
The inclusion of a **Snapshot Layer** in a Database File's history. Clones copy **Layer References**; retiring one Database File removes only its own.
_Avoid_: attachment, association, link

**Visible Chunks**:
The set of chunks a read assembles: all chunks in the **Snapshot Layers** of the **Snapshot** it sees, plus the **Active Snapshot Layer**'s chunks when the Database File has no **Head**.
_Avoid_: overlapping chunks, visible layers

**Database File**:
A named DuckDB database whose contents QuackFS assembles from **Snapshot Layers** plus the **Active Snapshot Layer**. A Database File is either **Live** or **Retired**. Its name ends in `.duckdb` or is one of the legacy names `duckdb` and `tmp`.
_Avoid_: db file, main file

**Live Database File**:
A **Database File** currently served from the mount, so it can be read, cloned, and checkpointed.
_Avoid_: active file, open file

**Retired Database File**:
A **Database File** permanently withdrawn from use: hidden from the mount, lookups, listings, and version commands, with its name reserved. Its **Snapshot Layers** stay available to other Database Files that hold **Layer References** to them.
_Avoid_: deleted file, dropped file, tombstone

**WAL File**:
The file DuckDB writes alongside a **Database File**, named by appending `.wal` to the database filename. DuckDB's `CHECKPOINT` removes it, which triggers a **Checkpoint**.
_Avoid_: WAL sidecar, WAL companion, journal

**Merged Base**:
An immutable representation of a complete **Snapshot**, created by merge to serve reads from that **Snapshot** onward. It creates no **Snapshot Commit** and is not a **Snapshot Layer**.
_Avoid_: merged layer, snapshot file, checkpoint object

**Anchor Snapshot**:
The **Snapshot** a **Merged Base** materializes, identified by its **Snapshot Commit** rather than by its **Version Tag** text.
_Avoid_: merge point

**Root Set**:
The committed holds that keep **Snapshot Layers** **Reachable**: **Layer References** of **Live Database Files**, **Heads**, **Reservations**, and **Anchor Snapshots** of existing **Merged Bases**.
_Avoid_: pins, owners

**Reachable**:
A **Snapshot Layer** kept by at least one hold in the **Root Set**.
_Avoid_: live layer, in use

**Unreachable**:
A **Snapshot Layer** no hold in the **Root Set** keeps.
_Avoid_: collectable, dead, orphan

**Garbage Collection (GC)**:
The process that reclaims the storage and metadata of **Unreachable Snapshot Layers**.
_Avoid_: cleanup, vacuum

**Reclamation Queue**:
The durable worklist of **Unreachable Snapshot Layers** whose storage awaits reclamation. Only retirement adds entries, and a queued **Snapshot Layer** cannot be reattached to a Database File.
_Avoid_: deletion job, gc task

**Reachability Check**:
Re-verifying, before reclamation, that a queued **Snapshot Layer** is still **Unreachable**.
_Avoid_: reachability recheck

**Reclaimed**:
A **Snapshot Layer** whose metadata is removed after confirming that it has no remaining object.
_Avoid_: collected, deleted, freed
