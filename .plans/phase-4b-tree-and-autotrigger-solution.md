# Phase 4b — O(log n) segment tree + on-connect auto-trigger: writeup

**Date:** 2026-06-26 · **Branch:** `feat/set-reconciliation-reconciler` (4a base)
**Status:** implemented, local-green, lint-clean, **committed** (5 commits, not pushed). Default-off.
Plan: `.plans/plan-phase-4b-maintained-index-and-triggers.md`. RFC milestone M2 (perf + automation).

## What & why

4a delivered correctness (O(diff) cold-start) but built the session `Storage` as an O(n)-scan `Vector`
and was manually triggered. 4b is the perf + automation layer: O(log n) fingerprint compute and
automatic reconciliation on connect.

## Decisions (confirmed with user)
1. **Build-per-session segment tree** (not maintained-across-writes) — build it from the sorted index
   at session start; O(log n) fingerprints; no cross-layer maintenance. Maintained-across-sessions is a
   Phase-5-gated pivot.
2. **Defer 4b-C bidirectional push** — the auto-trigger makes both peers pull on connect, converging
   mutually; `ReconcileCollection` stays pull-only.

## Changes (5 commits, TDD-first, committed per green)
1. `feat: Add O(log n) segment-tree Storage` — `negentropy/segment_tree.go`: an iterative segment tree
   of combinable accumulators over the sorted items, a drop-in `Storage`. Tested **equivalent to
   `Vector` across all ranges** + in a full session.
2. `bench: Compare segment-tree O(log n) vs Vector O(n)` — at n=100k the tree's full-range fingerprint
   is **~280ns (flat)** vs the Vector's **~5.8ms (linear)** — ~21,000× at that size.
3. `feat: Use segment-tree Storage for collection reconciliation` — `localStorageForCollection` builds
   a `SegmentTree`; integration tests unchanged.
4. `feat: Add reconciliation scheduler (debounce + worker cap)` — `reconcile_scheduler.go`: a
   `(peer,collection)` dedup set + fixed worker pool; a job already pending/running is dropped. Unit +
   race tested (dedup-in-flight, distinct-jobs-run).
5. `feat: Auto-reconcile shared collections on peer connect` — `reconcile_autotrigger.go`: when enabled,
   subscribe to `TopicPeerEvent` JOINED, gate to shared P2P collections (`sharesP2PCollection`), enqueue
   to the scheduler; `autoReconcileCollection` resolves the name and runs `ReconcileCollection` with a
   short retry (the JOIN can precede stream-readiness → transient "promise channel closed"). Wired into
   `p2p.New` only when `reconcileProtocol != nil`.

## How auto-convergence works
Both peers receive a JOIN on the shared collection topic, so each independently runs
`ReconcileCollection` against the other and pulls its need-set — they converge mutually without push.
Per-block ACP is still enforced at merge/serve time (public/replicator scope; ACP-aware filtering is
Phase 7).

## Test coverage (gap now closed)
- Segment tree: exhaustive equivalence-vs-Vector + session convergence + O(log n) bench. ✅
- Scheduler: dedup-in-flight + distinct-jobs, race-clean. ✅
- **Auto-trigger e2e (added):** `WaitForState` poll helper (`tests/action/wait_for_state.go`) +
  `TestReconcileCollection_AutoTriggerOnConnect` — diverge before connect, both subscribe, connect, and
  the catch-up node auto-converges with **no manual call**. `WaitForState` re-queries until a predicate
  holds, the eventual-consistency assertion `WaitForSync` cannot express. (The earlier custom Go-harness
  attempt is abandoned — it hit collection-cache locking in a minimal node, a harness issue not a product
  bug; the action framework sets nodes up correctly.)
- **4b-C bidirectional push (added):** `pushCollectionHave` pushes the have-set tips via pushlog so one
  manual `ReconcileCollection` converges both peers. `TestReconcileCollection_Bidirectional_ConvergesBothNodes`
  (node0 John-only, node1 Andy-only → one call → both hold both). `ReconcileCollection` now resolves to
  `reconcileCollectionScope(..., pushHave)`: manual API pushes; the auto-trigger stays pull-only.

## Deferred (post-4b)
Maintained-across-sessions tree (Phase-5-gated); periodic anti-entropy scheduler (Phase 6 — reuses
4b-B's scheduler); ACP-aware fingerprints (Phase 7).

## Verification
- `gofmt`/`go build ./...`/`go vet`: clean. `golangci-lint --new-from-rev`: **0 new issues** (each commit).
- `go test ./internal/db/p2p/negentropy/` (segment tree), `./internal/db/p2p/` (scheduler, `-race`),
  `./tests/integration/net/sync/reconcile/` (4a collection tests, still green through the tree).
- Flag-off unchanged (auto-trigger only starts when `reconcileProtocol != nil`).
