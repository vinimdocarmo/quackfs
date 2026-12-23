# QuackFS

QuackFS is a FUSE filesystem whose file contents live in object storage, with metadata in PostgreSQL and DuckDB database files served from the mount with versioning and time travel.

## Language

**Active Snapshot Layer**:
The Snapshot Layer being accumulated in memory for a Database File since its last **Publication**. Writes land here before they are published, and a **Checkpoint** turns it into an immutable **Snapshot Layer**.
_Avoid_: active layer, memtable entry, working set, dirty layer

**Candidate**:
The immutable contents of an **Active Snapshot Layer** captured for **Publication**.
_Avoid_: pending layer, upload payload

**Publication**:
The committed result of publishing a **Candidate**: its **Version Tag**, **Snapshot Layer**, and, when there are new bytes, its object. Each **Publication** defines a new **Snapshot** and is the unit of durability for a Database File's history.
_Avoid_: checkpoint result, snapshot commit

**Snapshot**:
The logical contents of a Database File through one **Publication**, assembled from its ordered **Snapshot Layers**. A read sees the **Head**'s **Snapshot** when the file has a **Head**; otherwise it sees the latest **Snapshot** plus the **Active Snapshot Layer**.
_Avoid_: version state, view, point-in-time copy

**Checkpoint**:
The trigger for publishing a Database File's **Active Snapshot Layer** as a new **Snapshot** — by an explicit **Version Tag**, or by DuckDB checkpointing its WAL.
_Avoid_: flush, save, persist

**Reservation**:
A claim, recorded in metadata, that a **Candidate** may be uploaded. Enables reuse of an upload after a failed **Publication**.
_Avoid_: upload lock, lease

**Uncertain Commit**:
A **Publication** whose commit outcome is unknown — the reply was lost. Resolved by **Reconciliation**.
_Avoid_: failed commit, pending publication

**Reconciliation**:
Determining whether an **Uncertain Commit** actually landed, and acting on the answer.
_Avoid_: recovery, cleanup

**Head**:
A pointer pinning a Database File to one **Snapshot**, making the file read-only. Removing it re-enables writes.
_Avoid_: branch, tag pointer

**Version Tag**:
The name identifying a **Publication**, and therefore the **Snapshot** it defines, for a Database File. A **Checkpoint** can take a caller-supplied name or generate one when DuckDB checkpoints its **WAL File**. Names are scoped to a Database File: unrelated files may reuse the same tag.
_Avoid_: version number, revision

**Snapshot Layer**:
An immutable layer of a Database File's contents created by one **Publication** and shared by clones through **Layer References**. A **Snapshot** is an ordered sequence of **Snapshot Layers**.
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
An immutable object holding the complete bytes of one **Snapshot**, created by merge to serve reads from that **Snapshot** onward. It creates no **Publication** and is not a **Snapshot Layer**.
_Avoid_: merged layer, snapshot file, checkpoint object

**Anchor Snapshot**:
The **Snapshot** a **Merged Base** materializes, identified by that **Snapshot**'s **Publication** rather than by its **Version Tag** text.
_Avoid_: merge point, anchor publication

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
