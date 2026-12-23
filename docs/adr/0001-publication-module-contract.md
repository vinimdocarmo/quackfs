# Publication module is single-threaded by contract, and its Candidate digest is a persisted format

When the Checkpoint commit protocol was extracted from the storage Manager into the Publication module, we decided two things that look wrong on first read. First, the Publication module does no locking of its own: callers serialize calls (the Manager holds its mutex around `Publish`), so the S3 upload still happens inside the Publication transaction, under the Manager mutex and the Postgres advisory lock. Second, the Candidate digest moved verbatim from the old `checkpointDigest` — a hand-rolled, big-endian, length-prefixed hash — rather than being redesigned.

Both were deliberate. The locking shape preserves the cross-manager safety argument (reservation + advisory lock + upload ordering) that fixed reuse after an Uncertain Commit, so the extraction changes no concurrency semantics; relaxing it is a separate decision with its own correctness proof. The digest is written into Reservation rows in Postgres, so any two Managers in a deployment must compute it identically — redefining it strands Reservations and silently breaks cross-Manager Reservation reuse.

## Considered Options

- Module manages its own locking and overlaps work: rejected — changes concurrency semantics as part of what must be a behavior-preserving extraction.
- Digest v2 (e.g. version byte, separately hashed chunk list): rejected — a persisted-format migration with its own failure modes, needed by nothing; if ever wanted, it comes with an expiry/Garbage Collection story for Reservations.

## Consequences

One behavior diverges from the pre-extraction code, deliberately. Previously, when an **Uncertain Commit** for Version Tag "v1" actually landed, a subsequent `Checkpoint("v2")` with no new writes silently no-op'd: **Reconciliation** confirmed the landing and dropped the **Active Snapshot Layer**, and the next **Checkpoint** then found no **Active Snapshot Layer**. Because the Manager now captures a **Candidate** before calling `Publish`, the same sequence publishes a new **Snapshot** under v2 with the unchanged data. That is the correct outcome — the caller asked for v2, and now v2 exists — whereas the old silent no-op was a latent bug (a requested **Version Tag** silently never materialized). This divergence is a deliberate fix, not an accidental semantic change; `TestPublishAfterReconciledUncertainCommitRepublishesUnderNewTag` in the publication package pins it.
