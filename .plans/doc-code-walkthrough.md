# Code Walkthrough — Set Reconciliation Implementation

A guided tour of the code, layered from the pure engine outward to the networked driver, the
persisted index, and the automation. File paths are relative to the repo root.

---

## Layer map

```
internal/db/p2p/negentropy/        ← pure engine (no net, no DefraDB deps)
internal/db/p2p/protocol/reconcile.go  ← CBOR wire DTO + stream protocol
internal/db/p2p/reconcile*.go      ← session driver, responder, scheduler, auto-trigger
internal/keys/reconcile_index.go   ← ordered-index key encoding
internal/db/reconcile_index.go     ← index writer/enumerator + maintenance hooks
internal/datastore/multi.go        ← new 'r' store namespace
client/p2p.go + http/cli/js/...    ← ReconcileDocument / ReconcileCollection surface
tests/integration/net/sync/reconcile/  ← integration tests
tests/bench/{sync,reconcile,crossdevice}/  ← benchmarks + cross-device tooling
```

The cardinal rule visible throughout: **the engine is net-free; everything DefraDB-specific
lives outside it.** The engine imports only `bytes`, `crypto/sha256`, `encoding/binary`, `sort`,
and `defradb/errors`.

---

## 1. The engine — `internal/db/p2p/negentropy/`

18 files, ~1060 LoC prod + tests + a 213-line README. Read them in this order:

| File | What it defines |
|---|---|
| `accumulator.go` | `acc256` — `[32]byte` add-with-carry (the `Σ mod 2^256`). |
| `fingerprint.go` | `Accumulator` (`sum`,`count`), `Add`/`Merge`/`Finalize`, `Fingerprint`, `EmptyFingerprint`, `FingerprintOf`. |
| `sortkey.go` | `SortKey = heightBE8‖cid`; `Min/MaxBound`, `IsMaxBound`, `CompareBound`. |
| `item.go` | `Item{SortKey, ID}`. |
| `storage.go` | `Storage` interface — the seam both `Vector` and `SegmentTree` satisfy. |
| `vector.go` | `Vector`/`VectorBuilder` — sorted, sealed, `O(n)`-scan fingerprint, dedup on build. |
| `segment_tree.go` | `SegmentTree`/`SegmentTreeBuilder` — `O(log n)` fingerprint, drop-in `Storage`. |
| `message.go` | `Mode`, `Range`, `Message`, `EncodedSize`, `IsAllSkip`. |
| `reconciler.go` | `Initiator` (driver) + stateless `Respond` + `window`/`idListRange`/`splitRanges`. |
| `caps.go` | All the guardrail constants. |
| `errors.go` | duplicate-item / round-cap / malformed-bound errors. |

### 1.1 `Storage` — the key abstraction (`storage.go`)

Everything the state machine needs from "the local set" is behind this interface: `Size()`,
`Seek(bound) int`, `ItemID(i)`, `ItemSortKey(i)`, and `Fingerprint(i, j)`. `Vector` implements it
with a linear scan; `SegmentTree` with a tree merge. The reconciler code is identical for both —
the tree was slotted in (Phase 4b) by changing one constructor call in the driver.

### 1.2 The state machine (`reconciler.go`)

This is the heart. Two entry points:

- **`Initiator.Initiate()`** → one full-range `Fingerprint` message over `[Min, Max)`.
- **`Initiator.Reconcile(incoming) (Message, done)`** → maps each incoming range to one outgoing
  range, *preserving the tiling* (see the role rules in the algorithm doc), accumulates
  `need`/`have` via `resolveLeaf`, and returns `done` when the outgoing message is all-`Skip` or
  `MaxRounds` is exceeded (then `Err()` is set).
- **`Respond(local, incoming)`** → the stateless responder: `Skip` on match, `IDList` on small
  mismatch, `splitRanges` on large mismatch, with a `MaxRangesPerMessage` frame guard.

`window(s, lo, hi)` converts a `[lo, hi)` bound pair into half-open indices via `Seek` (mapping
`MaxBound` → `Size()`), erroring on inverted bounds. `splitRanges` is careful to put bucket upper
bounds on real item sort keys so both peers derive identical windows.

Read the file-top comment in `reconciler.go` — it documents the *roles* and *topology*
(single-initiator-driven, stateless responder) precisely.

---

## 2. The wire layer — `internal/db/p2p/protocol/reconcile.go`

`ReconcileMessage{ MetaData, Scope, Ranges }` is the CBOR DTO. Two translation functions bridge
the net-free engine and the wire:

- `ToWire(scope, negentropy.Message)` → `ReconcileMessage`
- `FromWire(ReconcileMessage)` → `negentropy.Message`

One subtlety the DTO solves: CBOR cannot distinguish the `MaxBound` `nil` sentinel from an empty
`MinBound` slice, so each wire `Range` carries an explicit `IsMax` flag. `ReconcileScope{ Kind,
ID }` selects `ScopeDocHeads` or `ScopeCollectionBlocks`. The message embeds `MetaData` to
inherit the existing CBOR signing + 16 MiB frame cap. The protocol registers as
`/defradb/reconcile_req|resp/0.0.1`, exactly like pushlog (`"rep"`) and identity — *opt-in*, so
old peers that never register it fall back to pushlog / head-broadcast.

---

## 3. The driver — `internal/db/p2p/reconcile.go`

This is the glue between the engine, the network, and DefraDB's fetch/merge machinery. ~570 LoC.
Trace the two public entry points:

### 3.1 `ReconcileDocument(ctx, peerID, collectionName, docID)` — heads scope (M1)

1. Guard: `reconcileProtocol == nil` → `ErrSetReconciliationDisabled` (the default-off gate).
2. Resolve the collection (identity-scoped via `options.WithIdentity`).
3. `localVectorForDoc` builds the local set: the doc's composite **heads** via
   `coreblock.NewHeadSet(...).List`, sealed into a `Vector` at height 0 (`vectorFromCIDs`).
4. The **session loop**: `Initiate()` → `reconcileRound` (one signed request/reply, fresh
   `MessageID`) → `it.Reconcile(reply)` until `done`. `it.Err()` (e.g. round-cap) is surfaced —
   it never hangs.
5. Converge: `pullReconcileNeed` (each need head → `syncDocumentAndMerge`) + `pushReconcileHave`
   (each have head → `PushLogRequest` via the replicator protocol). Bidirectional from one
   initiator session, matching the engine's topology.

### 3.2 `ReconcileCollection(ctx, peerID, collectionName)` — full-block-set scope (M2)

Delegates to `reconcileCollectionScope(..., pushHave=true)`:

1. `localStorageForCollection` resolves the collection short ID, scans the **reconcile index**
   (`ReconcileIndex().Iterator` over `ReconcileIndexScopePrefix(shortID)`), and builds a
   `SegmentTree` (`O(log n)` fingerprints) at real heights.
2. Same session loop, but `ScopeCollectionBlocks`.
3. `fetchAndMergeCollectionNeed` — the cold-start core:
   - fetch each need CID **directly** via `linkSys.Load` (no DAG walk), verify signature, persist;
   - record which composite CIDs are referenced as a parent;
   - merge from the **tips** (blocks not referenced as anyone's parent) via
     `syncDocumentAndMerge`. Composites are already local from the pre-fetch, so only the
     divergent field blocks are fetched on the merge walk — diff-proportional.
4. `pushCollectionHave` (manual API only) pushes have-set tips via pushlog so one call converges
   both peers. The auto-trigger passes `pushHave=false` because both peers pull on connect.

### 3.3 The stateless responder side

`reconcileCommProcessor.ProcessRequest` is registered on the comm channel. It builds
`localStorageForScope` for the requested scope and calls `respondReconcile` → `negentropy.Respond`.
No per-session state; an internal `WithTimeout` bounds the `context.Background()` the stream
handler hands in (full context plumbing is a later milestone).

---

## 4. The persisted ordered index — `'r'` namespace (M2)

The blockstore is global and content-addressed (`AllKeysChan` returns *all* CIDs, not per-scope),
and the headstore stores only heads. A per-scope ordered CID set therefore cannot be derived
cheaply — it needs a maintained index.

- **`internal/datastore/multi.go`** — new store namespace byte `'r'` alongside `'h'`/`'b'`, with
  a `ReconcileIndex()` accessor (threaded through `Txn`, `TxnShim`, cbindings `Transaction`).
- **`internal/keys/reconcile_index.go`** — binary key `shortIDBE4 ‖ heightBE8 ‖ cid`, so a prefix
  scan yields sort order. `ReconcileIndexScopePrefix(shortID)` and `ReconcileIndexEntry(key)`
  (decode height+cid) are the read side.
- **`internal/db/reconcile_index.go`** — `indexMergedComposites` / `indexLocalComposite` writers,
  invoked by **gated DB-layer hooks in the same transaction** as block persistence:
  - remote merge: `merge.go executeMerge → indexMergedComposites`
  - local create/update: `document.go`; delete: `document_delete.go`
  Each hook is a single-bool early return when the flag is off → the off-path is untouched.
- **Backfill** — `ensureReconcileIndex` (called from `db.initialize`) walks every document's
  composite DAG to populate the index when reconciliation is first enabled on an existing DB, and
  clears the built sentinel while disabled so re-enabling rebuilds (capturing blocks written while
  off). Large pre-existing DBs would want a batched/async build (follow-up).

Writing the index in the merge/commit txn is what keeps it crash-consistent with the blockstore.

---

## 5. Automation — scheduler + auto-trigger (Phase 4b)

- **`reconcile_scheduler.go`** — a `(peer, collection)` dedup set + fixed worker pool. A job
  already pending/running is dropped (debounce). Race-tested.
- **`reconcile_autotrigger.go`** — subscribes to `TopicPeerEvent` JOINED; gates to shared P2P
  collections (`sharesP2PCollection`); enqueues to the scheduler; `autoReconcileCollection`
  resolves the name and runs `reconcileCollectionScope` with a short retry (a JOIN can precede
  stream readiness). Wired into `p2p.New` only when `reconcileProtocol != nil`.

**How auto-convergence works without push:** both peers receive a JOIN on the shared collection
topic, so each independently reconciles against the other and pulls its need-set — they converge
mutually. Per-block ACP is still enforced at merge/serve time.

---

## 6. The client surface

`ReconcileDocument` / `ReconcileCollection` are first-class on `client.P2P`, surfaced end-to-end:
interface + option structs, DB/Txn delegates (NAC `NodeSyncP2PDocumentsPerm` + identity), HTTP
handler/route/OpenAPI + HTTP client, CLI command, and http/cli/js test wrappers. The cbindings
entrypoint is a **stub** (not-implemented) and `client/mocks` is hand-edited (mockery v3.5.2
can't parse the go1.25 repo) — both documented deferrals.

---

## 7. Cross-cutting conventions worth noting

- **Default-off everywhere.** `reconcileProtocol == nil` (engine/driver) and a single bool in
  the index hooks gate the entire feature. The flag is `EnableSetReconciliation`, threaded
  `NodeDBOptions → config → DB → p2p`.
- **Reuse over reinvention.** Fetch = `linkSys.Load` / `syncDocumentAndMerge`; merge = `db.Merge`;
  push = the replicator's `PushLogRequest`. No new causal-ordering code.
- **One `message.go` fix benefits pushlog too.** `message.Send` checked the *request's*
  `GetErrMessage()` not the *response's*, silently turning a responder error into an empty
  (== converged) reply; fixed to read `respMessage`, plus a defensive guard in `reconcileRound`.
- **TDD-first, committed per green slice.** Each change landed red → green with its own commit.
</content>
