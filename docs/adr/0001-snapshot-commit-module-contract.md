# Snapshot Commit module is single-threaded by contract, and its Candidate digest is a persisted format

The Snapshot Commit module owns the Checkpoint commit protocol. It does no locking of its own: callers serialize calls (the Manager holds its mutex around `Writer.Commit`), so the S3 upload happens inside the transaction that creates the Snapshot Commit, under the Manager mutex and the Postgres advisory lock. The module retains the Candidate digest verbatim from the old `checkpointDigest` — a hand-rolled, big-endian, length-prefixed hash.

Both were deliberate. The locking shape preserves the cross-manager safety argument (reservation + advisory lock + upload ordering) that fixed reuse after an Uncertain Commit, so the extraction changes no concurrency semantics; relaxing it is a separate decision with its own correctness proof. The digest is written into Reservation rows in Postgres, so any two Managers in a deployment must compute it identically — redefining it strands Reservations and silently breaks cross-Manager Reservation reuse.

## Considered Options

- Module manages its own locking and overlaps work: rejected — changes concurrency semantics as part of what must be a behavior-preserving extraction.
- Digest v2 (e.g. version byte, separately hashed chunk list): rejected — a persisted-format migration with its own failure modes, needed by nothing; if ever wanted, it comes with an expiry/Garbage Collection story for Reservations.

## Consequences

Previously, when an **Uncertain Commit** for Version Tag `v1` had actually landed, `Checkpoint("v2")` with no new writes silently did nothing: **Reconciliation** confirmed `v1` and dropped the **Active Snapshot Layer** before the new **Checkpoint** could capture it. The Manager now captures a **Candidate** before calling `Writer.Commit`, so `v2` gets its own **Snapshot Commit** even though the file contents are unchanged. `TestCheckpointWithNewTagCreatesSnapshotCommitAfterReconciliation` in the `snapshotcommit` package covers this behavior.
