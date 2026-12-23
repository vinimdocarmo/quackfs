# QuackFS

QuackFS is a FUSE filesystem whose file contents live in object storage, with metadata in PostgreSQL and DuckDB database files served from the mount with versioning and time travel.

## Language

**Active Layer**:
The layer being accumulated in memory for a file since its last **Publication**. Writes land here before they are published.
_Avoid_: memtable entry, working set, dirty layer

**Candidate**:
An immutable snapshot of an **Active Layer**'s contents, eligible for **Publication**.
_Avoid_: pending layer, upload payload

**Publication**:
The committed result of publishing a **Candidate**: its version tag, layer, and object. The unit of durability for a file's history.
_Avoid_: checkpoint result, snapshot commit

**Checkpoint**:
The trigger for publishing a file's **Active Layer** — by an explicit version tag, or by DuckDB writing its WAL.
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
A pointer pinning a file to one **Publication**, making the file read-only. Removing it re-enables writes.
_Avoid_: branch, tag pointer

**Version Tag**:
The caller-chosen name identifying a **Publication** of a file.
_Avoid_: version number, revision

**Snapshot Layer**:
An immutable layer of a file's contents attached to one or more **Publications**. Reads assemble **Snapshot Layers** plus the **Active Layer**.
_Avoid_: chunk set, file version data

**Visible Chunks**:
The set of chunks a read assembles: all chunks in **Snapshot Layers** up to and including a bounding layer — or, when the read is unversioned, every **Snapshot Layer** plus the **Active Layer**'s chunks.
_Avoid_: overlapping chunks, visible layers

**Database File**:
A DuckDB file in the mount whose contents are assembled from **Snapshot Layers** plus the **Active Layer**. Its name ends in `.duckdb` or is one of the legacy names `duckdb` and `tmp`.
_Avoid_: db file, main file

**WAL Companion**:
The file DuckDB writes alongside a **Database File**, named by appending `.wal` to the database filename. DuckDB's `CHECKPOINT` removes it, which triggers a **Checkpoint**.
_Avoid_: WAL sidecar, journal
