# Publication module is single-threaded by contract, and its candidate digest is a persisted format

When the checkpoint commit protocol was extracted from the storage Manager into the publication module, we decided two things that look wrong on first read. First, the publication module does no locking of its own: callers serialize calls (the Manager holds its mutex around `Publish`), so the S3 upload still happens inside the publication transaction, under the Manager mutex and the Postgres advisory lock. Second, the candidate digest moved verbatim from the old `checkpointDigest` — a hand-rolled, big-endian, length-prefixed hash — rather than being redesigned.

Both were deliberate. The locking shape preserves the cross-manager safety argument (reservation + advisory lock + upload ordering) that fixed failed-commit reuse, so the extraction changes no concurrency semantics; relaxing it is a separate decision with its own correctness proof. The digest is written into reservation rows in Postgres, so any two managers in a deployment must compute it identically — redefining it orphans reservations and silently breaks cross-manager reservation reuse.

## Considered Options

- Module manages its own locking and overlaps work: rejected — changes concurrency semantics as part of what must be a behavior-preserving extraction.
- Digest v2 (e.g. version byte, separately hashed chunk list): rejected — a persisted-format migration with its own failure modes, needed by nothing; if ever wanted, it comes with an expiry/GC story for reservations.

## Consequences

One behavior diverges from the pre-extraction code, deliberately. Previously, when an uncertain commit for tag "v1" actually landed, a subsequent `Checkpoint("v2")` with no new writes silently no-op'd: reconciliation confirmed the landing and dropped the memtable entry, and the next checkpoint then found no active layer ("no active layer or data to checkpoint"). Because the Manager now snapshots a Candidate before calling `Publish`, the same sequence publishes v2 with the unchanged data. That is the correct outcome — the caller asked for v2, and now v2 exists — whereas the old silent no-op was a latent bug (a requested version silently never materialized). This divergence is a deliberate fix, not an accidental semantic change; `TestPublishAfterReconciledUncertainCommitRepublishesUnderNewTag` in the publication package pins it.
