# Phase 4a (M2) — Per-collection reconciliation: implementation writeup

**Date:** 2026-06-25 · **Branch:** `feat/set-reconciliation-reconciler` (Phase 3 base)
**Status:** implemented, local-green, lint-clean. **Not committed/pushed** — awaiting go/no-go.
Plan: `.plans/plan-phase-4a-collection-reconciliation.md`. RFC milestone M2 (correctness slice).

## What & why

Phase 3 (M1) reconciled per-document **heads** — good for divergence when peers share most
history, but it does **not** fix cold-start, and the measured benchmark showed per-document scale is
overhead-dominated (one session per doc). Phase 4a reconciles a collection's **full composite
block-CID set in one session**, fetches the missing blocks directly, and converges via the existing
merge — true **O(diff) cold-start**. Default-off behind `EnableSetReconciliation`.

## Changes (TDD-first; each landed red→green)

- **Persisted ordered index** — new Multistore namespace `'r'` (`internal/datastore/multi.go` +
  `Txn` interface + `TxnShim` + cbindings `Transaction`); binary key `shortIDBE4 || heightBE8 || cid`
  (`internal/keys/reconcile_index.go`) so a prefix scan yields sort order; writer/enumerator
  (`internal/db/reconcile_index.go`). **Maintained by gated DB-layer hooks** in the same txn:
  remote merge (`merge.go executeMerge` → `indexMergedComposites`) and local create/update
  (`document.go`) + delete (`document_delete.go`) → `indexLocalComposite`. Unit tests:
  round-trip + sorted-order + scope isolation + idempotency.
- **Collection-scope session** — `protocol.ScopeCollectionBlocks=2`; `localVectorForCollection`
  builds a `negentropy.Vector` from the index at **real heights**; responder dispatches by scope.
- **Direct fetch + merge reuse** — `fetchAndMergeCollectionNeed`: fetch each need CID by CID (no DAG
  walk), persist, compute the need-set **tips** (blocks with no child in need — provably the new
  heads), then `syncDocumentAndMerge` per tip (walks field blocks, stops at `IsMerged`, merges
  parent-first). No new topo-merge code.
- **Full `client.P2P` surface** — `ReconcileCollection` mirrored end-to-end (interface, options,
  db/txn delegates, HTTP handler/route/OpenAPI + client, CLI, http/cli/js wrappers, cbindings stub,
  hand-edited mock).
- **Integration tests** (`tests/integration/net/sync/reconcile/collection_test.go`, Go client):
  cold-start, partial catch-up, already-converged no-op — all green on real libp2p nodes.
- **Benchmark** — `Benchmark_Reconcile_Collection_*` + plots/README.

## Key design decisions (and why)

1. **Reuse the existing merge via pre-fetch + tips** — `executeMerge`/`loadComposites` already
   topo-merges parent-first from local blocks; pre-fetching turns the merge into a local walk.
2. **Compute merge-tips locally** (not a `ScopeHeads` wire field) — the collection headstore only
   exists for *branchable* collections, so it can't supply heads generally. In a Merkle-CRDT, lacking
   a parent ⟹ lacking all descendants, so the need-set's tips are exactly the peer's new heads. This
   is self-contained and works for branchable + non-branchable uniformly. (Pivot from plan Decision 5.)
3. **Field blocks ride the merge walk** — the reconciled set is composite-only; `syncDocumentAndMerge`
   fetches field blocks on demand, diff-proportional via `IsMerged`. (A first attempt that merged
   pre-fetched composites directly failed because the merge needs field blocks present — fixed by
   reusing `syncDocumentAndMerge`.)
4. **DB-layer index hooks, gated** — no core/block coupling; single bool check ⇒ off-path unchanged.

## Measured result (real nodes, 10-doc cold start)

| approach | ctrlBytes | ctrlMsgs | blocks |
|---|--:|--:|--:|
| default doc-sync | 1,509 | 3 | 60 |
| M1 per-document (10 sessions) | 18,970 | 42 | 60 |
| **M2 per-collection (1 session)** | **2,172** | **4** | 60 |

M2 **collapses M1's per-document overhead** (~10× fewer round-trips, ~9× fewer control bytes), at
~broadcast levels, identical payload. The deeper win is correctness: true O(diff) cold-start. Charts
+ data in `tests/bench/reconcile/` (07–08 measured M2; 01–04 modelled asymptotic).

## Known limitations / remaining (scoped follow-ups)

- **Backfill DONE** — `ensureReconcileIndex` (called from `db.initialize`) walks every document's
  composite DAG to populate the index when reconciliation is first enabled on an existing DB, and
  clears the built sentinel while disabled so re-enabling rebuilds (captures blocks written while off).
  Tested (`TestReconcileIndex_Backfill*`). *Follow-up:* the backfill runs in one init txn — very large
  pre-existing DBs would want a batched/async build.
- **Branchable collection-level DAG** not reconciled (only document composites). Doc data converges;
  the collection-level branch head is a separate follow-up.
- **Pull-only** — the initiator converges; the peer converges when it initiates. Bidirectional push
  is Phase 4b.
- **cbindings stub**; **mock hand-edited** (mockery v3.5.2 can't parse go1.25).

## Verification
- `gofmt`/`go build ./...`/`go vet`: clean. `golangci-lint --new-from-rev`: **0 new issues**.
- Unit: `internal/keys`, `internal/db` (index round-trip/order/idempotency), `internal/db/p2p`.
- Integration: `tests/integration/net/sync/reconcile/` — doc (Phase 3) + collection (cold-start,
  partial, no-op) all green.
- Benchmark: `DEFRA_BENCH_SYNC=1 ... -bench 'Benchmark_(Sync_ColdStart|Reconcile_Collection)'`.
- Flag-OFF: hooks early-return (single bool); existing db merge/document tests unchanged.
