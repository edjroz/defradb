## Status update: prune implementation + a blocker on the GraphQL surface

I've been implementing this and wanted to surface a design constraint before going further, since it affects the API shape proposed in the issue.

### Approach

Prune is closer to a **filtered `truncate`** than to a filtered `delete`. `delete` writes a CRDT delete-delta and emits an update event, so the tombstone replicates — exactly what pruning must *not* do. `truncate` does a local-only physical key wipe with no CRDT block and no network event, which is the right model here.

So prune reuses `truncate`'s per-document teardown primitives, and borrows per-document secondary-index removal from the `delete` path (`truncate` wipes indexes by whole-collection prefix, which can't work per-doc since index keys put the docID last).

```mermaid
flowchart TD
    CLI["CLI / HTTP<br/>client collection prune --filter"]
    API["Collection.PruneDocumentsWithFilter"]
    A["PHASE A - COLLECT<br/>read-only txn runs the selection plan<br/>collect docIDs and primary keys<br/>txn discarded, never committed"]
    B["PHASE B - TEARDOWN, no txn live<br/>loop each matched doc into prune"]
    P1["1. secondary-index entries<br/>in prune's own txn, committed first"]
    P2["2. DAG blocks and headstore keys"]
    P3["3. docID short-ID mappings"]
    P4["4. datastore field keys and primary key<br/>out-of-band via rootstore"]
    OUT["Document gone locally<br/>no CRDT delta, no update event<br/>nothing propagates to peers"]
    CLI --> API --> A --> B --> P1 --> P2 --> P3 --> P4 --> OUT
```

Two constraints drive that shape:

- **The physical deletes must be non-transactional** — store-level txn size limits, and leveldb permits only one open txn store-wide (the same reasons `truncate` works this way).
- **Index removal must commit *before* the physical deletes.** It reads the doc's field values transactionally; if those keys are then deleted out-of-band and that txn is committed afterward, Badger's SSI raises a conflict and the index entry is left orphaned.

Running prune inside *someone else's* open transaction breaks both. Confirmed empirically: **deadlock on leveldb** (prune's internal txn blocks on the caller's), and on **badger, silent corruption** — prune deletes documents out from under the caller's still-open txn and returns `nil`. So prune now rejects being called with a live txn on the context.

### The blocker

`ExecRequest` wraps **every** request in a transaction, unconditionally — `internal/db/store.go:44` calls `ensureContextTxn(ctx, db, false)` for every query and mutation, regardless of whether the caller used `db.WithTxn(...)`. That txn is bound onto the ctx and flows into the planner, so a `pruneNode` would always see a live txn:

```mermaid
flowchart TD
    GQL["mutation prune_User with filter"]
    EXEC["ExecRequest at store.go:44<br/>calls ensureContextTxn<br/>ALWAYS opens a txn"]
    CTX["txn bound onto ctx<br/>flows into planner.New"]
    NODE["pruneNode.Next"]
    CALL["Collection.PruneDocument using p.ctx"]
    ERR["FAILS with ErrPruneWithExplicitTxn<br/>every call, every backend"]
    GQL --> EXEC --> CTX --> NODE --> CALL --> ERR
```

Verified with a probe reproducing that exact state (no `WithTxn` involved).

**This isn't a false positive.** That request-scoped txn is a real open store txn on the same handle for the request's duration. Relaxing the guard to permit it would reintroduce precisely the deadlock and silent-corruption modes above — just gated on the wrong flag.

Worth noting: **`truncate` has identical semantics and no GraphQL mutation** — it's interface-only. Plausibly for this same reason.

### Options

1. **Ship prune interface-only**, mirroring `truncate` (`client.Collection` + CLI/HTTP/cbindings/js). Safe, consistent, no core-path risk — but not the shape proposed here.
2. **Special-case prune in `ExecRequest`** so its per-request txn wrapping is skipped, letting `PruneDocumentsWithFilter` manage its own transactions (as it already does for direct Go-API callers). Delivers the mutation, but touches a path shared by every query and mutation.
3. **Reframe prune as an admin action** (like `truncate`'s action-status model) rather than a mutation.

**Question:** is the `prune_<T>` mutation shape a hard requirement, or is interface parity with `truncate` acceptable? If the mutation is required, is modifying `ExecRequest`'s transaction wrapping acceptable?

The interface path is implemented and tested across badger, memory, and leveldb (including a no-deadlock regression), so option 1 is ready today.
