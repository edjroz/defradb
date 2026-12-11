# Doc Pruning — Design

- **Issue:** [sourcenetwork/defradb#5047](https://github.com/sourcenetwork/defradb/issues/5047) — "Doc pruning"
- **Date:** 2026-07-17
- **Branch:** `feature/doc-pruning`
- **Status:** Approved design, pre-implementation

## Problem

We can already `truncate` a full collection, but there is no way to remove **a
filtered subset** of documents from the local node. We want a `prune` operation
that physically removes selected documents from local storage.

Per the issue, pruning:

- **Does not mutate the document** — it writes no CRDT delta.
- **Does not delete it from the network's perspective** — no tombstone
  propagates to peers.
- **Only removes documents from the local node.**

Target GraphQL shape from the issue:

```graphql
mutation {
  prune_User(filter: { name: { _eq: "John" } }) {
    _docID
  }
}
```

## Key insight: prune ≈ filtered truncate, not filtered delete

The two adjacent operations differ fundamentally, and this is what makes the
design straightforward:

| Aspect            | `delete`                                             | `truncate`                                          |
| ----------------- | ---------------------------------------------------- | --------------------------------------------------- |
| Mechanism         | Writes a CRDT delete-delta block (`DeleteDelta()`)   | Physical local key wipe across all stores           |
| Network           | Emits `event.Update` → **propagates a tombstone**    | **Local only**, no event, no propagation            |
| Reference file    | `internal/db/document_delete.go:applyDelete`         | `internal/db/collection_truncate.go`                |

`prune` must match **truncate's local-only physical removal**, but scoped to a
**filtered document set** (like delete's selection). So it borrows selection
from `delete` and teardown from `truncate`.

## Decisions (locked)

1. **Semantics: best-effort local wipe.** Prune removes local keys exactly like
   a filtered truncate. No new suppression keyspace. See *Re-sync caveat* below.
2. **Surface: both GraphQL and interface.** A `prune_User(filter/docIDs)` GraphQL
   mutation *and* a `client.Collection.Prune` method reused by CLI / HTTP /
   cbindings / js.
3. **Permission: node-level admin.** A dedicated `NodePruneDocumentsPerm`
   mirroring `NodeTruncateCollectionPerm`. Per-doc ACP is **not** consulted; the
   filter alone scopes which docs are pruned. Rationale: prune is local storage
   management ("it's my disk"), consistent with truncate.

### Assumptions (flagged, not separately clarified)

- **Dedicated `NodePruneDocumentsPerm`** rather than reusing truncate's
  permission — cleaner audit trail. Trivial to switch to reuse.
- **Filter *and* docIDs both supported** (mirrors delete), not filter-only. The
  issue's filter example is the common case; docIDs are a cheap superset.

## Re-sync caveat (documented, not a bug)

Best-effort wipe means: if the node is **subscribed** to a pruned doc or its
collection over P2P (`/p2p/document/<docID>` or `/p2p/collection/<id>` in the
systemstore), the **next merge event re-fetches the doc from peers and rewrites
every key** (`internal/db/merge.go` → `mergeProcessor.processBlock`). The
experimental reconcile-index store (`r`) is a second re-introduction channel.

Truncate sidesteps this in practice because collections are usually truncated
when not actively subscribed. Prune is more likely to run on a live collection,
so this behavior is **explicitly documented and covered by a test** so it is not
later filed as a bug. Suppressing re-sync (a "pruned" marker or unsubscribe) is
deliberately **out of scope** and noted as possible future work.

## Architecture & data flow

```
prune_User(filter/docIDs)          Collection.Prune(filter/docIDs)
      │  (GraphQL path)                   │  (interface path: CLI/HTTP/cbindings/js)
      ▼                                   ▼
  parser → PruneObjects → pruneNode ──────┴──→ (*collection).PruneDocumentsWithFilter
      builds a Select sub-plan (respects filter + docIDs)
              │
              ▼  for each matched doc (docID + loaded field values):
        1. deleteIndexedDocWithID(doc)            ← per-doc index + SE cleanup (delete path)
        2. hardDeleteDocument(colShortID, docID)  ← data/headstore/block wipe (truncate path)
              │
              ▼
        NO CRDT delta, NO event.Update  → nothing propagates to peers
        return { _docID } list
```

### The two-source teardown (the one non-obvious detail)

Physical removal comes from **two different** existing code paths:

- **Data keys + headstore heads + DAG blocks** (including linked encryption /
  signature blocks): reuse **truncate's** machinery.
- **Secondary-index + search-encryption (SE) keys:** truncate wipes these by
  *whole-collection prefix*, which is useless per-doc — index keys place the
  docID **last** (`/<col>/<indexID>/<fieldVal>/<docID>`), so a single doc's index
  entries cannot be prefix-deleted. The **delete path's `deleteIndexedDocWithID`**
  already removes one doc's index entries by computing its index keys from the
  doc's field values. So prune borrows index cleanup from *delete* and data/block
  cleanup from *truncate*.

**Ordering matters:** compute/remove index keys **before** wiping data keys,
because index keys are derived from field values. The selection plan has already
loaded those values, so they are in hand at teardown time.

## Components & files to change

### The one refactor — shared teardown extraction

Extract `hardDeleteDocument(ctx, store, colShortID, docID)` out of
`internal/db/collection_truncate.go` (currently inlined in
`hardDeleteDocKeysAndHeadstore`'s loop body + `hardDeleteDocumentBlocks`).

- Truncate's collection loop calls it per docID.
- Prune calls it per matched docID.
- **Guarded by** the existing `tests/integration/collection/truncate/` suite, so
  the refactor is provably behavior-preserving.

### Selection, planner node, collection method

- `client/request/mutation.go` — add `PruneObjects` to the `MutationType` iota +
  reuse the `ObjectMutation` Filter/DocIDs fields.
- `internal/planner/mapper/mutation.go` — mirror `PruneObjects`.
- `internal/request/graphql/parser/mutation.go` — add `case "prune"` +
  `parsePruneMutationArgs` (reads filter + docIDs like delete).
- `internal/request/graphql/schema/generate.go` (~1291) — add the `prune_<T>`
  field (filter + docID args) + description constants.
- `internal/planner/planner.go` (~146) — dispatch `mapper.PruneObjects` →
  `p.PruneDocs(stmt)`.
- `internal/planner/prune.go` (**new**) — `pruneNode` mirroring `deleteNode`:
  Select sub-plan → per-doc teardown → set `currentValue.Status` + `_docID`
  return field.
- `client/collection.go` — new `Prune(ctx, filter/docIDs, opts) (*PruneResult, error)`
  interface method + `PruneResult{DocIDs, Count}` (mirrors `DeleteResult`).
- `internal/db/document_prune.go` (**new**) — `PruneDocumentsWithFilter` →
  `pruneWithFilter` builds selection plan, iterates matches, runs the two-source
  teardown.
- `internal/db/txn_collection.go` — `txnCollection` delegate.

### Permissions & transaction semantics

- Add `NodePruneDocumentsPerm` (mirroring `NodeTruncateCollectionPerm`), checked
  at entry like truncate. Filter scopes which docs; ACP not consulted per-doc.
- **Transactions:** selection runs in-txn to collect docIDs; physical teardown
  follows truncate's **non-transactional, chunked (`hardDeleteChunkSize`)
  hard-delete under a collection write-lock** to avoid store txn-size limits on
  large prunes. **No `event.Update` is ever emitted.**

### Error handling

New typed errors mirroring truncate's family (`NewErrPrune…` for iterator /
datastore / headstore / block failures) in `internal/db/errors.go`. Teardown
order is resumable (blocks before datastore key), so a mid-prune failure leaves
no orphaned keys — the same guarantee truncate provides.

### Full-parity bindings (the "both" cost)

Because the surface is GraphQL **and** interface, mirror the truncate equivalents
across: HTTP handler + route, HTTP client, cbindings, js/wasm, and test-client
wrappers (`tests/clients/{cli,js}`).

## Testing (TDD-first)

- GraphQL mutation tests mirroring `tests/integration/mutation/delete/`: simple
  filter, docID list, both, no-match.
- Interface tests mirroring `tests/integration/collection/truncate/`:
  index_filter, encrypted, branchable, dac/permission, parallel, txn.
- **One explicit re-sync caveat test:** prune a *subscribed* doc, show it can
  return on next merge → documents best-effort semantics.
- Verify index + SE keys are actually gone after prune (the two-source teardown's
  most bug-prone part).

## Documentation

- GoDoc on the `Prune` interface method + `doc.go` note.
- `.plans/doc-pruning-solution.md` writeup (bug / fix / decisions / risks /
  verification) before requesting push.

## Incremental slice order (each a buildable green commit)

1. Extract `hardDeleteDocument` helper; truncate suite stays green (pure refactor).
2. db `PruneDocumentsWithFilter` + `PruneResult` + docID-only path + tests.
3. Add filter selection to the db method + tests.
4. GraphQL wiring (enum → parser → schema → pruneNode) + mutation tests.
5. Interface method + CLI + HTTP route/client + tests.
6. cbindings + js + test-client wrappers.
7. Docs + `.plans` writeup.

## Out of scope

- Re-sync suppression (pruned-marker keyspace, unsubscribe-on-prune).
- Per-document ACP enforcement on prune.
- Network-propagating removal (that is what `delete` already does).
