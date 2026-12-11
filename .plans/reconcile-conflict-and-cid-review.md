# Code Review — Transaction Conflicts, "invalid cid" Logs, and Document-State Correctness

**Date:** 2026-06-28 · **Branch:** `feat/set-reconciliation-reconciler`
**Trigger:** During a cross-device benchmark (`tests/bench/crossdevice/`), the **default-sync**
pass flooded one node's log with `transaction conflict. Please retry` and `invalid cid ... got:
109` errors, and that node's `/blockstats` stopped responding. This review answers: are these
errors correctness problems, and do the two nodes end up with the same document state?

> **Headline:** Both errors are **benign**. No data loss, no partial/corrupt state, no
> divergence. The default run aborted *mid-seed*, so its node inequality is **incompleteness, not
> divergence**. One real (non-correctness) weakness exists: `syncDAG` logs-and-drops a block on
> conflict instead of retrying in-call. Reconciliation was **OFF** on the affected nodes, so none
> of this originates in the set-reconciliation feature.

---

## 1. Context

The cross-device tool ran a `pair / tiny-diff / docs50` contrast across two Apple-Silicon Macs on
one LAN:

- **ranges pass** (reconciliation ON): converged cleanly — **both nodes identical at 307 blocks /
  65,818 bytes**, `converged=True`, 8,588 control bytes (reproducing the prior committed result
  exactly).
- **default pass** (reconciliation OFF): aborted during base seeding. One node logged a storm of
  `transaction conflict` errors; the orchestrator's `/blockstats` poll exceeded its 60 s timeout
  and threw.

The default-mode nodes were started **without** `--reconciliation`, and the bench node only calls
`SetEnableSetReconciliation(true)` when that flag is set (`benchnode/main.go:105-106`). So the
feature's index hooks early-return and the entire reconciliation code path is inert — **these are
baseline `SyncDocuments` characteristics.**

---

## 2. `transaction conflict. Please retry` — benign retryable noise

### Origin
- `corekv.ErrTxnConflict = errors.New("transaction conflict. Please retry")` —
  `corekv@v0.3.1/error.go:11`.
- Badger maps `badger.ErrConflict → corekv.ErrTxnConflict` (`corekv/badger@v0.3.1/badger.go:216,
  242`), surfaced from badger's single-op `Set` (`badger.go:69-83`): a `Set` made **outside** a
  context transaction opens its own implicit txn + commit, which can fail under badger's SSI
  optimistic concurrency when concurrent commits touch overlapping keys.

### Why P2P sync triggers it
- The host DAG store is `P2PBlockstoreFrom(rootstore, chunkSize)` (`node/node_p2p.go:45`),
  wrapping the **raw rootstore** (`internal/datastore/multi.go:112-126`). When the block service
  writes a fetched block during the DAG walk it calls `bs.store.Set` (`blockstore.go:98,102`)
  with **no context txn** — each store is its own implicit badger commit, conflict-prone under
  the bidirectional 50-doc load. On loopback these drain in milliseconds; across a real LAN
  (ping spiked to ~96 ms) each retry stretches and they pile into a storm.
- Error wrapping reproduces all three observed log variants: `NewErrStoreBlock`
  (`blockstore.go:100/104`) → `NewErrLoadLinkedBlock` ("failed to load linked block during DAG
  sync", `sync_dag.go:107`) / `NewErrStoreBlockDAGSync` (`sync_dag.go:53`) / via
  `NewErrVerifyBlockSig` (`sync_dag.go:84`); final log at `sync_doc.go:230`.

### Why it is not a correctness problem
1. **Atomic-or-nothing writes.** A conflicting implicit commit is rolled back cleanly
   (`badger.go:79-83`) — nothing is partially written.
2. **Idempotent, content-addressed storage.** `Put` short-circuits if the CID already exists
   (`blockstore.go:94-97`); a re-fetch is free and safe.
3. **`IsMerged` gate drives re-fetch, not loss.** Both sync entry points skip already-merged CIDs
   (`sync_dag.go:68-74`, `p2p.go:596-602`) and re-walk only still-missing blocks. A block that
   failed to store this round is simply re-requested next round; the to-merge marker +
   `IsMerged` (`blockstore.go:62-75`) keep a stored-but-unmerged block flagged as not-done.
4. **Atomic merge txn with retry.** `executeMerge` does getHeads → merge composites → maintain
   index → set heads → commit, all in one txn with `defer txn.Discard()` (`merge.go:76-142`), and
   the outer loop **retries conflicts up to `MaxTxnRetries`** (`merge.go:63-72`). You never get a
   committed "blocks merged but heads not advanced" state.
5. **Order-independent CRDT merge.** Final state is a function of the *set* of blocks present, not
   their arrival order (`merge.go:232-348`).

---

## 3. `invalid cid ... got: 109` — pure log spam

- `109 == 'm'`, the to-merge marker prefix (`blockstore.go:51`, `newToMergeKey` `:54-60`). Markers
  share the blockstore key namespace with real block CIDs.
- The log comes from corekv's `AllKeysChan` (`blockstore@v0.3.1/blockstore.go:164-168`): on a
  `cid.Cast` failure it logs and **`continue`s** — it skips the key, never aborts the iteration,
  never emits a garbage CID. Skipping the markers is the *correct* behavior (they are not blocks).
- **Only two callers exist, both benchmark counters** (`benchnode/main.go:343`,
  `tests/bench/sync/metrics.go:35`). **No production code uses `AllKeysChan`.** Merge/storage do
  exact-CID point reads; the reconcile `'r'` index uses clean prefix scans only
  (`reconcile_index.go` `reconcileIndexItems` prefix `ReconcileIndexScopePrefix`; the backfill
  `backfillReconcileIndex` scans the **headstore** prefix then point-loads composites — it never
  enumerates the blockstore keyspace). So the markers cannot corrupt the index either.
- Marker lifecycle is transient: written on store (`blockstore.go:98/116`), deleted on merge
  (`MarkAsMerged` `:78`). They never cause a real block to be dropped from storage or merge.

---

## 4. Do the nodes have the same document state?

**By mechanism — yes, convergence is guaranteed.** Re-fetch + idempotent content-addressed
storage + order-independent atomic CRDT merge means two peers that both hit conflicts cannot end
with different *committed* state. Worst case is a transiently incomplete local copy completed on
the next sync round.

**Empirically — confirmed on the ranges pass:** both nodes reached an **identical 307 blocks /
65,818 bytes**, `converged=True` (verified via `/blockstats` on both).

**The default pass cannot confirm it** because it **aborted mid-seed** (local stuck at 304, remote
never finished). That inequality is *incompleteness, not divergence* — the orchestrator threw
before the seed loop converged. (Note: the bench node exposes no document-query endpoint; block
count + bytes is the only state signal today — see §6.)

---

## 5. The one genuine weakness (availability, not correctness)

`syncDAG`/`loadBlockLinks` **logs-and-drops** a block on `ErrTxnConflict` — no in-call retry,
unlike `db.Merge` ("returns immediately on the first error", `sync_dag.go:61`; drop at
`sync_doc.go:228-234`). So convergence relies on a *subsequent* sync round being issued. Under
heavy concurrent load a doc can lag on a node until the next sync trigger — a **latency /
availability gap, not data loss or divergence**.

**Targeted fix:** wrap the `syncDAG` block-store writes in a retry-on-`ErrTxnConflict` loop, or
batch them into a single context transaction, mirroring the existing `merge.go:63-72` retry.
This is a pre-existing default-path improvement, independent of the reconciliation feature.

---

## 6. Operational notes & recommendations

- **Remote `/blockstats` indefinite hang.** The remote stayed alive (`/counters` instant) but
  `/blockstats` would not return even after the storm ended. That points to a stuck/slow
  blockstore reader (a contended/leaked txn under the storm, or simply a weaker device walking the
  store slowly) — it blocks *measurement*, not correctness. Worth pinning down as the Phase 5
  weaker-ARM data point (criterion 3): confirm CPU use and whether `/blockstats` recovers after a
  fresh restart.
- **Harness robustness.** The orchestrator aborts on a single slow `/blockstats` poll. Two cheap
  hardenings: (a) make `/blockstats` skip `'m'`-prefixed keys so it is cheaper under load, and
  (b) retry the poll instead of aborting on one timeout. Both are out of the feature branch.
- **Add a document-correctness measurement.** Block count + bytes proves *block-set* equality but
  not *document* equality. A `/query` endpoint on the bench node (run a GraphQL query, return
  results) would let the orchestrator assert identical document state across nodes — the direct
  correctness signal this review had to infer from block counts.

---

## 7. Bottom line

| Item | Verdict |
|---|---|
| `transaction conflict. Please retry` | Benign, expected optimistic-concurrency noise on the un-batched P2P block store under concurrent load. No partial state, no loss. |
| `invalid cid ... got: 109` | Pure log spam from `AllKeysChan` skipping `'m'` to-merge markers. No effect beyond noise + a (correct) marker exclusion in bench counters. |
| Same document state? | Guaranteed by mechanism; empirically confirmed on the ranges pass (307/65818 identical). Default pass aborted mid-seed → incompleteness, not divergence. |
| Originates in the reconciliation feature? | No — reconciliation was OFF; these are baseline `SyncDocuments` behaviors. |
| Real weakness found | `syncDAG` has no in-call retry on conflict (availability gap). Fix: retry/batch the block-store writes. |
</content>
