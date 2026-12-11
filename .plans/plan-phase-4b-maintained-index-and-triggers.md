# Phase 4b — Maintained segment-tree index + auto-trigger (fast-follow)

> Companion: `.plans/plan-phase-4a-collection-reconciliation.md` (the correctness slice this builds on),
> `.plans/negentropy-phase-status.md`, RFC `.plans/rfc-negentropy-set-reconciliation-sync.md` (M2/M3).
> Builds on 4a; default-off behind `EnableSetReconciliation`.

## Context

4a delivers correctness — true O(diff) cold-start at collection scope — but builds the `Storage` as an
O(n) `Vector` from the persisted index per session, and reconciliation is manually triggered. 4b is the
performance + automation layer: O(log n) fingerprint compute via a maintained tree, and automatic
on-connect reconciliation. Nothing in 4b changes the wire protocol or convergence semantics; it swaps the
`Storage` implementation and adds a trigger.

---

## 4b-A — Maintained in-memory segment-tree `Storage`

Replace the per-session `Vector` build with a maintained tree implementing the SAME `negentropy.Storage`
interface (drop-in; no reconciler change). The combinable `Accumulator.Merge` (`accumulator.go:49`) is the
load-bearing property: internal nodes cache their subtree's `Accumulator` (sum + count), so a range query
merges O(log n) cached accumulators.

- **New file** `internal/db/p2p/negentropy/tree.go` — a balanced ordered structure (segment tree over sorted
  items, or an order-statistics balanced BST) keyed by `SortKey`. Operations:
  - `Insert(height, cid)` — O(log n), updates cached accumulators up the path; rejects duplicates.
  - `Fingerprint(lo, hi)` / `Accumulate(lo, hi)` — O(log n) by combining node accumulators.
  - `Seek(bound)`, `ItemSortKey(i)`, `ItemID(i)` — O(log n) via subtree sizes (order-statistics).
  - Implements `Storage`; passes the existing reconciler property/convergence tests unchanged.
- **Lifecycle** — one tree per active collection scope, held in memory:
  - Built from the persisted index (`reconcileIndexItems`) on first use for a scope (lazy), then
    **maintained incrementally** — the 4a index-maintenance hooks also call `tree.Insert` for the scope's
    loaded tree (local commit + remote merge).
  - Rebuilt from the persisted index on startup (the index is the durable source of truth; the tree is a RAM
    accelerator). Eviction policy for idle scopes (LRU/cap) so memory is bounded.
- **Tests** — tree vs `Vector` equivalence (same fingerprints for the same set, random inserts); reuse the
  wire-session convergence tests with the tree as `Storage`; extend `BenchmarkVectorFingerprintScan` with a
  tree variant to show O(log n) vs O(n) at n=1e3..1e5.

## 4b-B — On-connect auto-trigger

- Subscribe to `event.TopicPeerEventName` (`event/event.go:178`; published by `peerEventHandler`,
  `p2p.go:~531`) for `EventType == "JOINED"`.
- On join, for each collection shared/replicated with that peer, schedule a `ReconcileCollection` session.
  **Gated to replicators/public** via the `replicators` map / `hasAccess` (`p2p.go:~341/373`) — never
  auto-reconcile a scope the peer can't read (ACP-aware filtering stays Phase 7).
- **Debounce / schedule** — coalesce bursts (a peer rejoining, many collections) behind a small scheduler
  with a cap on concurrent sessions, so connects don't storm the network. (This is also the seam Phase 6's
  periodic anti-entropy scheduler reuses.)
- **Tests** — two nodes, divergent collection, connect (no manual call) → converge; gating test
  (non-replicator peer not auto-reconciled); debounce under repeated joins.

## 4b-C — Bidirectional push (single-session mutual convergence)

- After the initiator computes `Need`/`Have` at collection scope, push the have-set composite blocks the
  peer lacks so ONE session converges both nodes (4a is pull-only; the peer otherwise converges only when it
  initiates). Reuse the pushlog path per head, or a batched block push.
- **Tests** — single `ReconcileCollection` call converges BOTH nodes (replaces the 4a "run both directions"
  test).

## Implementation order
1. 4b-A — tree.go + Storage equivalence/convergence tests + bench (swap Vector→tree behind a config/seam).
2. 4b-B — on-connect trigger + scheduler/debounce + gating.
3. 4b-C — bidirectional push.

## Verification
- Tree equivalence + reconciler property tests green with the tree as `Storage`.
- `BenchmarkVectorFingerprintScan` (tree variant) shows O(log n) vs O(n).
- Two-node auto-trigger integration test converges without a manual call; gating + debounce tests pass.
- Phase 5 cross-device gate: O(log n) fingerprint compute + index-write cost within budget on weaker HW.

## Deferred-further
ACP-aware fingerprints (Phase 7), periodic anti-entropy scheduler (Phase 6 — reuses 4b-B's scheduler),
cross-device O(log n) sign-off (Phase 5 gate).

## Decisions & pivot routes

| # | Decision (chosen) | Why | Pivot & trigger |
|---|---|---|---|
| 1 | In-memory tree, persisted index as source of truth | Simple durability; tree is a rebuildable RAM accelerator | → Persisted tree (nodes in KV) if startup rebuild cost is prohibitive for huge collections |
| 2 | Lazy per-scope trees + LRU eviction | Bounded memory; only active scopes pay | → Always-on trees for hot scopes if eviction churn hurts session latency |
| 3 | On-connect trigger with debounce/cap | Automatic without storming | → Periodic-only (Phase 6) if connect-storms prove hard to tame |
| 4 | Bidirectional push reuses pushlog | No new transfer path | → Batched block push if per-head pushlog is too chatty at collection scale |
