# Prune transaction-conflict — RESOLVED design decision

Date: 2026-07-19. Supersedes the open question in `prune-txn-conflict-options.md`.

## The bug (recap)

`prune()` mixed a transactional read of a doc's indexed value-key with an
out-of-band (txn-bypassing) hard-delete of that same key. Committing the driving
txn then raised Badger SSI `ErrTxnConflict`, leaving the index entry orphaned
(partial teardown). The planned Task-5 selection-plan caller would hit the same
class of conflict.

## Empirical verification (probe, 2026-07-19)

- **Concurrent writable txns:** Badger ✅, Memory ✅, **Leveldb ❌ (blocks
  indefinitely — one txn at a time, store-wide).** Leveldb is LIVE and CI-tested
  (`node/store_level.go`, `test-coverage-leveldb`, open **GH #4983**). So a
  *nested* inner-writable-txn design (original "Option 2") would DEADLOCK on
  leveldb.
- **Ordering logic is sound** (Badger + Memory): an index txn that commits while
  the value-key still exists, with the driving txn read-only and discarded,
  avoids the conflict. Verified trigger: a writable txn that BOTH read an
  out-of-band-invalidated key AND performed its own write, then commits.
- **Inner-txn API:** `db.NewTxn(readonly bool) (client.Txn, error)`
  (`internal/db/db.go:238`) → independent txn off the rootstore.

## Decision: collect-then-teardown with single-txn-at-a-time teardown

**Never hold two open transactions at once** (leveldb constraint). Concretely:

### Interface path — `PruneDocumentsWithFilter` / `PruneDocument` (portable across ALL backends)

1. **Collect phase** — open a **read-only** txn, run the selection plan, collect
   all matching `(docID, primaryKey)` into a slice, then **discard** the read
   txn. No live txn remains. (Chunk the collection for very large result sets —
   deferred; v1 collects all, docIDs are small.)
2. **Teardown phase** — for each collected doc, call `prune()`, which owns **one**
   transaction at a time:
   - open its own writable txn (`db.NewTxn(false)`), run `deleteIndexedDocWithID`
     through it, **commit** it (value-keys still present → clean commit);
   - then out-of-band hard-delete blocks, ID mappings, datastore field keys, and
     the primary key (rootstore, txn-bypass), under the collection write-lock.
   Only one txn is ever live → leveldb-safe (sequential), no SSI conflict, and
   `deleteIndexedDocWithID` is reused (no index-key duplication).

The driving/selection txn is read-only and discarded — it performs no writes and
is never committed, so it cannot conflict.

### GraphQL path — `prune_<T>` mutation: **gated on leveldb**

The mutation runs inside the planner's request txn and prunes per-doc while that
txn is live; opening prune's own index txn there would deadlock on leveldb.
Truncate never faces this (interface-only, and itself leveldb-skipped per #4983).
Decision: the GraphQL `prune_<T>` mutation is **gated/skipped on the leveldb
backend** (same stance as truncate-family ops; reference GH #4983), rather than
incur out-of-band index-key duplication. The CLI/HTTP interface path remains
fully portable. Revisit alongside #4983.

## Consequences for the plan

- **Task 3** — restructure `prune()` to own its own index txn (commit before the
  out-of-band value-key deletes); it must be called with NO other txn live.
- **Task 5** — `PruneDocumentsWithFilter` becomes two-phase (collect under a
  read-only txn, discard, then per-doc teardown); acquire the collection
  write-lock for the out-of-band deletes. `PruneDocument` mirrors (single doc).
- **Task 8/9** — GraphQL mutation tests skip leveldb (`skipIfUnsupportedLevelDBAction`
  or equivalent), referencing #4983.
- Rejected: nested inner-txn (Option 2, deadlocks leveldb); fully out-of-band
  index deletion (Option 3 duplication) — not needed for the interface path.

## Addendum (2026-07-19, from Task-3 revision implementation)

**Discovered:** the lock system's per-op `collectionRLock` requires SOME live
`datastore.Txn` identity on ctx even for the txn-bypass hard-deletes. So `prune()`
opens two txns **strictly sequentially** (never concurrent, so leveldb-safe):
1. `idxTxn` (writable) — index removal, committed early per the design;
2. `lockTxn` (disposable, read-only) — opened only AFTER `idxTxn` closes, used
   purely as lock identity; the actual writes still bypass to the rootstore via
   `corekv.SetCtxTxn(ctx, nil)`.

**OPEN QUESTION FOR TASK 5 (must resolve before implementing):** lock
re-entrancy keys on `txn.ID()` (`lock_set.go` `hasAnyLock`). If the Task-5 caller
holds the collection write-lock on its OWN (shim) txn and `prune()` then opens its
own `lockTxn` with a different ID, prune's RLock will NOT no-op — it will block on
the caller's write lock, self-deadlocking on the same goroutine.

Candidate resolutions (pick during Task 5):
- (a) Caller does NOT take the collection lock; `prune()` owns locking per doc via
  its `lockTxn`. Simplest, self-contained; lock churn per doc, and other ops can
  interleave between docs (acceptable for best-effort prune).
- (b) Caller holds the lock and threads its txn identity into `prune()`, which
  reuses it instead of opening its own `lockTxn` (prune uses the ctx txn if one
  already holds the lock, else opens its own). Batch-wide lock, more coupling.
- (c) Hybrid: `prune()` detects an existing lock-holding txn on ctx and skips
  `lockTxn`.

The Task-5 plan note's "Phase B acquires the collection lock on a shim txn, then
loops prune()" is therefore NOT yet safe as written — it is exactly the (b) shape
without the identity threading. Resolve before coding Task 5.

## Task-5 locking: RESOLVED (2026-07-19) — option (a)

**Decision: `prune()` owns collection locking per document; the Task-5 caller
acquires NO collection lock.**

Rationale: lock re-entrancy keys on `txn.ID()`, so a caller-held write-lock under a
different txn identity would not be seen as re-entrant by `prune()`'s internal
`lockTxn` — prune would block on the caller's own lock and self-deadlock on the
same goroutine. Option (a) removes the mismatch entirely and keeps `prune()`
self-contained (no caller-supplied lock state in its contract).

Accepted trade-off: the collection lock is taken/released per document, so other
operations may interleave between documents. Acceptable for a best-effort local
prune — each document's teardown remains individually protected.

Consequence: `PruneDocumentsWithFilter` Phase B is a plain loop over the collected
targets. Do NOT wrap it in `ensureContextTxnShim` + `CollectionLock` (that was the
superseded sketch, and is exactly the (b) shape that deadlocks without identity
threading). Rejected: (b) caller-locks-and-threads-identity, (c) hybrid auto-detect.
