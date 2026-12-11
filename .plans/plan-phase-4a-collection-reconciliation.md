# Phase 4a (M2) — Per-collection full-block-set reconciliation (correctness-first slice)

> Companion: `.plans/plan-phase-4b-maintained-index-and-triggers.md` (the perf/automation fast-follow),
> `.plans/negentropy-phase-status.md` (rollout status), RFC `.plans/rfc-negentropy-set-reconciliation-sync.md` (M2).
> Branch base: `feat/set-reconciliation-reconciler` (Phase 3 landed). Default-off behind `EnableSetReconciliation`.

## Context

Phase 3 (M1) shipped per-**document heads** reconciliation: it converges divergence when peers already
share most history, but does **not** fix cold-start — at collection scope with little shared history,
feeding heads into the DAG walk degenerates to walking the whole DAG (`internal/db/p2p/sync_dag.go`).
The measured M1 benchmark confirmed per-document scale is overhead-dominated (~44× the control bytes of
broadcast doc-sync). The asymptotic O(diff) win needs **collection-scope, full-block-set** reconciliation.

Phase 4 reconciles the **full set of composite block-CIDs in a collection**, fetches the missing blocks
directly by CID, and converges through the existing merge machinery — true `O(diff)` cold-start/catch-up.

**This is the correctness-first slice** (user-confirmed). The maintained O(log n) segment-tree `Storage`
and on-connect auto-trigger are Phase 4b. The win (O(diff) cold-start) lands here; the tree is a compute
optimisation Phase 5's cross-device gate measures.

### Decisions (confirmed with user)
1. **Correctness-first slice** — persisted ordered index + per-collection reconcile + direct fetch +
   reuse existing merge + manual `ReconcileCollection` API. Storage built as a `Vector` from the index
   per session. Maintained segment tree + auto-trigger → 4b.
2. **DB-layer index hooks** — maintain the index at `merge.go` (remote composite merge) and
   `document.go` (local composite commit), gated by the flag, in the same txn. No core/block change.

### Key architectural insight (verified)
`db.Merge`/`executeMerge` (`merge.go:76`) already topo-merges: `loadComposites` (`:226`) loads blocks
via the link system (local blockstore first) and front-inserts parent-first. So Phase 4 **reuses the
existing merge** by pre-fetching the reconciled missing blocks into the blockstore, turning the merge
into a **local-only walk** — no new topological-merge code. `executeMerge` already supports
**collection-scope** merge (`:90-97`, `DocID==""` → `keys.NewHeadstoreColKey`). The accumulator is
associative/commutative (`accumulator.go:49`), the sort key already supports real heights
(`sortkey.go:29`), and the blockstore `AllKeysChan` is global (no per-collection enumeration) — which is
exactly why the index is needed.

---

## Workstream A — Persisted ordered index (maintained, gated)

Durable per-collection sorted set of composite block-CIDs, keyed so a prefix scan yields negentropy sort
order (`heightBE8 || cid`).

- **Namespace** — `internal/datastore/multi.go` (4-change pattern, mirrors `headStoreKey`):
  add `reconcileIndexStoreKey = byte('r')`, struct field `reconcileIndex corekv.ReaderWriter`, constructor
  `namespace.Wrap(rootstore, []byte{reconcileIndexStoreKey})`, accessor `ReconcileIndex() corekv.ReaderWriter`.
- **Key type** — `internal/keys/reconcile_index.go` (mirror `headstore_collection.go`):
  `ReconcileIndexKey{CollectionShortID uint32, SortKey []byte}` where `SortKey` = negentropy
  `SortKey(height, cid.Bytes())`. `ToString`/`Bytes` → `"/ri/<shortID>/" + sortkeyBytes`; value = raw CID
  bytes (enumeration yields both sort key and id). Prefix `RECONCILE_INDEX = "/ri"`.
- **Index writer** — `internal/db/reconcile_index.go`:
  `insertReconcileIndex(ctx, txn, shortID, height, cid)` (gated by `db.setReconciliationEnabled`);
  `reconcileIndexItems(ctx, store, shortID) ([]indexItem, error)` returns sorted (height,cid) items via a
  prefix scan (already in sort order).
- **Maintenance hooks** (gated; same txn):
  - Remote: `internal/db/merge.go` `processBlock`/`mergeComposites` — after a composite block is processed,
    `insertReconcileIndex(shortID, block.Delta.GetPriority(), blockCid)`.
  - Local: `internal/db/document.go` after the composite `AddDelta` (~`:584`) — same insert.
  - `shortID` from `col.Version().CollectionID` via `id.GetShortCollectionID` (both sites have `col`).
- **Backfill / rebuild** — `internal/db/reconcile_index.go` `ensureReconcileIndex(ctx)`, called from the
  startup recovery path (`db.go:~230`, next to `recoverIndexStates`): if enabled and a `/ri` "built"
  sentinel is absent, walk each collection's composite DAG from its heads and insert every composite block,
  then set the sentinel. Idempotent (deterministic keys) → crash mid-backfill recovered by re-run. Off ⇒ no-op.

**Tests:** index round-trip (insert → sorted enumeration matches `SortKey` order); maintenance on local
create/update and on remote merge; backfill idempotent and matches incremental state.

## Workstream B — Collection-scope reconcile session

- **Protocol** — `internal/db/p2p/protocol/reconcile.go`: add `ScopeCollectionBlocks uint8 = 2`. Add an
  optional `ScopeHeads [][]byte` field to `ReconcileMessage` (raw CID bytes), populated by the responder
  for collection scope so the initiator knows where to start the merge walk (see C).
- **Storage source** — `internal/db/p2p/reconcile.go` `localVectorForCollection(ctx, collectionID)`:
  resolve shortID, `reconcileIndexItems(...)`, build a `negentropy.Vector` with **real heights**
  (`builder.Add(height, cid)`).
- **Responder** — extend `reconcileCommProcessor.ProcessRequest`: on `ScopeCollectionBlocks`, build
  `localVectorForCollection`, respond, and attach `ScopeHeads` = the collection's current heads
  (`coreblock.NewHeadSet(headstore, NewHeadstoreColKey(shortID)).List`).
- **Driver** — `ReconcileCollection(ctx, peerID, collectionName)`: mirror `ReconcileDocument`'s round loop
  with collection scope; collect the responder's `ScopeHeads`; then run Workstream C. **Pull-only** this
  slice (the initiator converges via its need-set); bidirectional push deferred — the peer converges by
  running its own `ReconcileCollection` (integration test runs both directions or asserts the initiator).

## Workstream C — Direct fetch + merge reuse

In `internal/db/p2p/reconcile.go`, after the session:
- **Fetch** each `it.Need()` CID directly via the link system (`makeLinkSystem(p.host.IPLDStore())`,
  `linkSys.Load` per CID — single-block fetch, no DAG walk), writing into the local blockstore; preserve
  signature verification (`coreblock.VerifyBlockSignature`, as `sync_dag.go:78-86`).
- **Merge** from the peer's `ScopeHeads`: for each, `p.db.Merge(event.Merge{CollectionID, Cid: head})` — a
  collection-scope merge (`executeMerge` `DocID==""` path). With all Need blocks now local, `loadComposites`
  walks locally (no network) and merges parent-first. `IsMerged` keeps it diff-proportional.
- Composite-blocks-only by design: field blocks are pulled by the merge walk from each fetched composite, so
  the index/reconcile set stays the composite spine.

## Workstream D — `client.P2P` surface for `ReconcileCollection`

Mirror Phase-3's `ReconcileDocument` end-to-end: `client/p2p.go` + `client/options/p2p.go`
(`ReconcileCollectionOptions`) + `internal/db/p2p.go` + `internal/db/txn.go` + `http/handler_p2p.go`
(handler + route `/p2p/collections/reconcile` + OpenAPI) + `http/client_p2p.go` +
`cli/p2p_collection_reconcile.go` + `tests/clients/{http,cli,js}` + `cbindings/wrapper.go` stub +
hand-edited `client/mocks/txn.go`.

## Workstream E — Integration tests (`tests/integration/net/sync/reconcile/`)

Add a `ReconcileCollection` action (mirror the `ReconcileDocument` action). Tests (Go client only):
- **Cold-start:** node0 has a collection with several docs + history; node1 empty; `ReconcileCollection` on
  node1 → node1 has every doc (query equality on both nodes).
- **Partial catch-up:** large shared base + small divergence → converge.
- **Already-converged no-op.**
- Index correctness asserted indirectly (convergence) + a unit test for the index (A).

## Workstream F — Benchmark (real nodes)

`tests/bench/sync/` — add `Benchmark_Reconcile_Collection_*` (cold-start + large-base/small-tail at
collection scope) contrasted with `Benchmark_Sync_ColdStart_*`. `CountingHost` captures `/defradb/reconcile_*`
automatically. Emit measured data + extend `tests/bench/reconcile/plot.py`/README: this is where the
**measured asymptotic win** should appear (control ∝ diff at collection scope), graduating the Phase-2
modelled curve to measured.

## Implementation order (TDD-first)
1. A — index namespace + key + writer/enumerator + maintenance hooks + backfill (unit tests).
2. B — protocol scope + `localVectorForCollection` + responder.
3. C — fetch + merge reuse (the convergence core).
4. D — `client.P2P` surface.
5. E — integration tests.
6. F — benchmark + plots.

## Verification
- `gofmt`/`go build ./...`/`go vet`/`golangci-lint` clean on changed packages.
- `go test ./internal/datastore/... ./internal/keys/... ./internal/db/... ./internal/db/p2p/...`.
- `go test ./tests/integration/net/sync/reconcile/` (real nodes): cold-start + partial converge.
- `DEFRA_BENCH_SYNC=1 ... -bench 'Benchmark_(Sync_ColdStart|Reconcile_Collection)'` then `plot.py`.
- Flag-OFF: index hooks skipped (single bool); Phase-0 sync benches still match baselines.

## Risks
- **Index hook coverage** — must capture every composite block on BOTH local commit and remote merge, or the
  reconciled set is incomplete. Mitigate: index-vs-reality consistency test (index == DAG-from-heads walk).
- **"Peer heads to merge from"** — handled via the `ScopeHeads` reply field. Pivot: compute heads locally
  post-fetch (block has no child in local∪fetched) if the wire field proves awkward.
- **Backfill cost / crash** — idempotent re-run; large existing DBs pay a one-time walk on first enable.
- **Pull-only convergence** — only the initiator converges per session; test runs both directions. Bidir = 4b.
- **Field-block assumption** — composites-only relies on the merge walk to pull field blocks; verify a doc
  with field-level divergence still converges (integration test).

## Decisions & pivot routes

| # | Decision (chosen) | Why | Pivot & trigger |
|---|---|---|---|
| 1 | Correctness-first slice (Vector-from-index, manual API) | O(diff) cold-start at low risk; tree is pure perf | → Full M2 (segment tree + auto-trigger) when Phase 5 shows per-session O(n) build is the bottleneck |
| 2 | DB-layer index hooks (merge.go + document.go) | Clean gating, no core/block coupling | → Core chokepoint (`core/block` ProcessBlock) if a third write path bypasses both sites |
| 3 | Reuse existing merge via pre-fetch | Zero new topo-merge code; merge already parent-first | → Explicit topo-sort+merge if pre-fetch-then-walk shows redundant work at scale |
| 4 | Composite-blocks-only reconciled set | Half the index size; field blocks ride the merge walk | → Full block set (incl. field blocks) if field-divergence convergence needs it |
| 5 | `ScopeHeads` reply field for merge start | Tiny, self-contained | → Compute heads locally post-fetch for zero wire change |
| 6 | Pull-only initiator | Simplest; mirrors engine's initiator-learns-diff topology | → Bidirectional push (4b) for single-call mutual convergence |
