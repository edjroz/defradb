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
