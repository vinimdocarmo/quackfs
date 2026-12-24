# MC-5 — Phase 1 Investigation (round 3, source revision 3884302)

Finding: "Restart after commit-before-unlink republishes the same WAL generation (MC-5, D-5)".
Invariant: `OnePublicationPerWALGeneration`. Counterexample: `spec/output/MC_hunt_1_nounlink_bfs.out`
(config `MC_hunt_1_durable_publication.cfg`, first witness 48 states, `faults.crash = 1`).
This file records evidence only. The verdict is decided after Phase 2.

## Step 1: Code audit (facts, current worktree at 3884302)

### Cited sites

- `internal/storage/wal/wal.go:246-292` — `WALManager.Remove`:
  - line 273: `wm.mgr.CheckpointWAL(ctx, databaseFilename)` — the durable publication (its SQL
    transaction commits inside `snapshotcommit.Writer.tryCommit`).
  - line 281: `os.Remove(filePath)` — the WAL companion unlink. **The commit-before-unlink window
    is the gap between wal.go:273 and wal.go:281.**
  - `failedRemovals` (wal.go:32, in-memory `map[string]*[sha256.Size]byte`): consulted only for
    removal retries within the same process (wal.go:259-271) and populated only when
    `CheckpointWAL` or `os.Remove` *returns an error* (wal.go:275, 283) — never on the
    success-then-crash path. A fresh process starts with an empty map.
- `internal/storage/storage.go:490-492` — `CheckpointWAL` calls
  `mgr.checkpoint(ctx, filename, uuid.NewString(), true)`: a **fresh UUID Version Tag per call**,
  so the tag-uniqueness guard can never fire for WAL checkpoints.
- `internal/storage/snapshotcommit/snapshotcommit.go` — the commit protocol:
  - `uncertainCommits` (line 162, in-memory map): set only when `tx.Commit()` *fails*
    (lines 343-351), consulted only via `lockAndReconcile` (lines 381-402) in the same process.
    Lost on process death; never set on the success path.
  - Reservation protocol: `tryCommit` reserves in tx1 (lines 279-292); the commit tx2 does
    `FindReservation` (line 284) → `objectKey = "snapshot_layers/"+reservationID` →
    `InsertVersionTag` → `InsertSnapshotLayer` → `PutObject` (313) → `AddLayerReference` (319) →
    `InsertChunk`s (331) → **`DeleteReservation` (line 337) → `tx.Commit()` (line 343)**.
    A *successful* publication therefore **consumes** its reservation in the same transaction.
- Entry path (public interface): DuckDB `CHECKPOINT` → FUSE `fsx.Dir.Remove`
  (`internal/fsx/fsx.go:209`, calls `dir.wm.Remove` at fsx.go:226) → `wm.Remove` (wal.go:246) →
  `wm.mgr.CheckpointWAL` (wal.go:273) → `os.Remove` (wal.go:281).
  README.md:101 shows the normal client flow (`INSERT ...; CHECKPOINT;` on the mounted database).

### Reachability

Every DuckDB CHECKPOINT on a database whose WAL companion is present enters `wm.Remove`. The
window between the publication commit (wal.go:273 returning success) and the unlink
(wal.go:281) is real and unsynchronized: process death (kill/OOM/power loss), or an unlink
failure (EPERM — locked file, failing disk, immutable flag). Post-restart: DuckDB replays the
still-present `.wal` companion at open (writing its effects into the Database File through the
mount, populating the new Manager's Active Snapshot Layer), and the next CHECKPOINT removes the
companion again through the same `fsx.Dir.Remove → wm.Remove` path — re-entering
`CheckpointWAL` for the same WAL generation.

### Safeguards encountered (recorded; Phase 2 proves whether they fire)

1. Version-tag uniqueness check (snapshotcommit.go:256-264): cannot fire — `CheckpointWAL`
   mints a fresh UUID tag per call (storage.go:491).
2. Reservation reuse (`FindReservation`, snapshotcommit.go:284): the first successful
   publication *deletes* the reservation (line 337) in the same commit transaction → after a
   crash the lookup misses and `Reserve` (286) mints a brand-new reservation UUID → a new
   objectKey → a duplicate object and a second complete version.
3. Uncertain-commit reconciliation (`uncertainCommits` + `lockAndReconcile`): in-memory only;
   empty on the success path and after a restart (fresh `Writer`).
4. `failedRemovals` retry guard (wal.go:259-271): in-memory only; not populated on the
   success-then-crash path.
5. Head pinning (`CheckWALWritable`, storage.go:496-518; `GetHeadVersionTag` in tryCommit):
   only blocks checkpoints while a Head pins the file; the scenario has no Head.
6. No GC/dedup: grep over `internal/` and `cmd/` finds no code that deletes published
   snapshot layers, version tags, or uploaded objects outside test helpers — a duplicate
   version/object is permanent.

### Trigger scenario (from the CE, `MC_hunt_1_nounlink_bfs.out`, first witness)

1. Writer writes the generation's bytes through the mount into the Database File and mirrors
   them into the WAL companion (states 2-5; `replayed=1`).
2. CHECKPOINT: `fsx.Dir.Remove → wm.Remove(gen 1)` → `CheckpointWAL` → the publication commits:
   reservation consumed, object 1 uploaded, one version published (state 24:
   `result="published"`, `pc="commitReply"`, `rows` has one gen-1 entry, `reservations={}`).
3. **Crash** before the unlink (state 25: `live={}`, `faults.crash=1`; the companion is still
   on disk, the version and object persist, `active` is lost with the process).
4. Restart (state 26: `live={m1}`); DuckDB replays the still-present companion (state 29:
   `replayed=1`).
5. The next CHECKPOINT removes the companion again (state 30: `remove gen=1`) → a second
   complete publication: fresh reservation, object 2 holding the same bytes, a new Version
   Tag (state 48: `result="published"`, `id=2`, `upload=2`; `rows` has TWO gen-1 entries with
   tags `w2` and `w1`; `objects` has two identical entries; `links={1,2}`) →
   **`OnePublicationPerWALGeneration` violated**.

## Step 2: Developer-knowledge search (evidence only)

- `docs/adr/0001-snapshot-commit-module-contract.md`: records the single-threaded contract and
  the persisted Candidate digest; the "Consequences" section discusses *same-process* uncertain
  commit reconciliation. Nothing about the commit-before-unlink crash window or cross-restart
  republication.
- Commit `b81438c` (#17 "fix(storage): reuse checkpoint uploads after a failed commit"):
  introduced the reservation mechanism — intent is same-process retry reuse after a *failed*
  commit. That the *successful* publication deletes its reservation (defeating cross-crash
  dedup) is not discussed.
- Commit `8d0ee01` ("fix(wal): preserve changed companions across removal retries"): the
  `failedRemovals` guard, again same-process retry scope.
- Commits `e17e773` (#60), `2e120bd` (#62), `3884302` (#63, glossary refactor incl. the
  `snapshotcommit` extraction): none touches the unlink ordering, the reservation lifecycle on
  success, or any durable companion→version marker.
- Tests: `internal/storage/snapshotcommit/snapshotcommit_test.go` covers same-process uncertain
  commit paths; `internal/storage/wal/wal_test.go` covers removal-retry preservation. No test
  asserts the restart-after-crash republication scenario.
- No TODO/FIXME/known-issue comment near `WALManager.Remove` about the crash window.

## Step 3: Known-status / precedent

- Upstream issue tracker (github.com/vinimdocarmo/quackfs), searched "wal": 6 issues — #45
  (discussion "Define When a Change Is Saved"), #34 (MC-2: pinned reader replays WAL outside
  the selected version — different mechanism), #31 (MC-1: removal retry acknowledges an older
  checkpoint and unlinks a newer generation — different mechanism), #29 (CR-D-8 legacy
  companion misrouting), #9/#6 (features). **None reports this mechanism.**
- PRs (open and closed, incl. recently merged #63, #60, #52, #50, #25, #23/#22, #19, #17):
  none reports or fixes the cross-crash republication window.
- Prior Specular dataset entry: `spec/persistent-findings/MC-5.json` (origin run
  20261222-230105-6326, source revision 817cfd5, status REPRODUCED, reusable, with prior
  lineage runs 20261222-164803-778d) — reports THIS exact mechanism at these sites.
  → **Novelty: KNOWN (cite: dataset-id MC-5, spec/persistent-findings/MC-5.json; fix-status:
  unfixed — to be re-verified at 3884302 by this round's reproduction).**
- Source is model-checking **with an actual counterexample** → the code-review × known
  pre-filter drop does not apply → proceed to Phase 2.
