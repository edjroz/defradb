I believe #4827 fixes this. I took a shot at tracing the exact chain here.

```mermaid
flowchart LR
    A["No collection filter on subscription event loop\nCommand event passes guards, Command CID injected into query"]
    B["VersionedFetcher.merge() applies Command block\nagainst Execution schema → ErrFieldNotExist"]
    C["multiScanNode stores ErrFieldNotExist in n.err\nand returns it from every subsequent call"]
    D["invertibleTypeJoin.Close() sees non-nil error\nfrom parent side, short-circuits, child iterator never closed"]
    E["txn.numIterators > 0 at txn.Discard()\npanic kills process"]

    A -->|"wrong collection CID reaches planner"| B
    B -->|"error flows up into multiScanNode.Init()"| C
    C -->|"Close() returns stuck error instead of close result"| D
    D -->|"Badger iterator left open on txn"| E
```

Whenever an `event.Update` is received, the goroutine pre-guards it:

```go
// https://github.com/sourcenetwork/defradb/blob/e8a2e72137bdb2e506455534bbad499908a9fe20/internal/db/subscriptions.go#L71-L73
if !subRequest.CheckDocIDFilter(evt.DocID) || !subRequest.CheckCIDFilter(evt.Cid.String()) {
    continue
}
```

However these guards don't check which collection the event came from:

```go
// https://github.com/sourcenetwork/defradb/blob/e8a2e72137bdb2e506455534bbad499908a9fe20/client/request/select.go#L146-L163
func (s *Select) CheckCIDFilter(cid string) bool {
    return !s.CIDs.HasValue() || slices.Contains(s.CIDs.Value(), cid)
    // ← no CID filter set → always passes
}

func (s *Select) CheckDocIDFilter(docID string) bool {
    if s.DocIDs.HasValue() {
        for _, id := range s.DocIDs.Value() {
            if id == docID {
                return true
            }
        }
        return false
    }
    return true  // ← no docID filter set → always passes
}
```

Once the guards pass, we call:

```go
// https://github.com/sourcenetwork/defradb/blob/e8a2e72137bdb2e506455534bbad499908a9fe20/internal/db/subscriptions.go#L91-L93
s := subRequest.ToSubscriptionSelect(evt.DocID, evt.Cid.String())
result, err := p.RunSelection(ctx, s)
```

`ToSubscriptionSelect` always injects the event's CID into the selection, which causes `scanNode.initFetcher` to choose `MultiVersioned`:

```go
// https://github.com/sourcenetwork/defradb/blob/e8a2e72137bdb2e506455534bbad499908a9fe20/client/request/select.go#L117-L141
func (s *Select) ToSubscriptionSelect(docID, cid string) Selection {
    return &Select{
        ...
        CIDFilter: CIDFilter{
            immutable.Some([]string{cid}),  // ← always injected
        },
        ...
    }
}
```

```go
// https://github.com/sourcenetwork/defradb/blob/e8a2e72137bdb2e506455534bbad499908a9fe20/internal/planner/scan.go#L164-L173
func (n *scanNode) initFetcher(cid immutable.Option[[]string]) {
    if cid.HasValue() {
        f = new(fetcher.MultiVersioned)  // ← CID present → versioned path
    } else {
        f = fetcher.NewDocumentFetcher()
        ...
    }
}
```

`VersionedFetcher.Start` fetches the wrong collection's block and `merge()` fails with `ErrFieldNotExist`:

```go
// https://github.com/sourcenetwork/defradb/blob/e8a2e72137bdb2e506455534bbad499908a9fe20/internal/db/fetcher/versioned.go#L203-L214
func (vf *VersionedFetcher) Start(ctx context.Context, prefixes ...keys.Walkable) error {
    prefix := prefixes[0].(keys.HeadstoreDocKey)
    vf.seekTo(prefix.Cid)  // fetches the wrong collection's block, calls merge()
                            // merge() hits a field not in this collection's schema
                            // → ErrFieldNotExist
}
```

That error is stored permanently in `multiScanNode.n.err` via `countAndCall` (note: `multiScanNode` is only present when the subscribed type has **two or more** relation fields):

```go
// https://github.com/sourcenetwork/defradb/blob/e8a2e72137bdb2e506455534bbad499908a9fe20/internal/planner/scan.go#L381-L385
func (n *multiScanNode) Init() error {
    n.countAndCall(&n.initCount, func() error {
        return n.planNode.Init()
    })
    return n.err  // returns the stuck error from countAndCall
}
```

```go
// https://github.com/sourcenetwork/defradb/blob/e8a2e72137bdb2e506455534bbad499908a9fe20/internal/planner/scan.go#L400-L413
func (n *multiScanNode) countAndCall(count *int, f func() error) {
    if *count == 0 {
        err := f()
        if err != nil {
            n.err = err  // ← stored, never cleared
        }
    }
    ...
}
```

`multiScanNode.Close()` then returns that stuck error even though the actual close succeeded:

```go
// https://github.com/sourcenetwork/defradb/blob/e8a2e72137bdb2e506455534bbad499908a9fe20/internal/planner/scan.go#L443-L448
func (n *multiScanNode) Close() error {
    n.countAndCall(&n.closeCount, func() error {
        return n.planNode.Close()  // succeeds fine
    })
    return n.err  // ← returns the old Init error, not the Close result
}
```

Before #4827, `invertibleTypeJoin.Close()` saw that non-nil error and short-circuited, leaving the child scan's Badger iterator open on the txn:

```go
// https://github.com/sourcenetwork/defradb/blob/f75e62bf09e3b26ec9e4fee50fd73fb2f26e11be/internal/planner/type_join.go#L553-L562
func (join *invertibleTypeJoin) Close() error {
    if err := join.parentSide.plan.Close(); err != nil {
        return err  // ← short-circuits here, childSide never closed
    }
    return join.childSide.plan.Close()
}
```

With an open iterator on the txn, `txn.Discard()` at `subscriptions.go:118` panics:

```go
// https://github.com/dgraph-io/badger/blob/v4.9.1/txn.go#L508-L513
func (txn *Txn) Discard() {
    if txn.numIterators.Load() > 0 {
        panic("Unclosed iterator at time of Txn.Discard.")
    }
    ...
}
```

After #4827, `invertibleTypeJoin.Init()` closes the child immediately when the parent fails:

```go
// https://github.com/sourcenetwork/defradb/blob/e8a2e72137bdb2e506455534bbad499908a9fe20/internal/planner/type_join.go#L543-L548
if err := join.parentSide.plan.Init(); err != nil {
    return errors.Join(err, join.childSide.plan.Close())  // ← closes child immediately
}
```

And `Close()` now closes both sides unconditionally:

```go
// https://github.com/sourcenetwork/defradb/blob/e8a2e72137bdb2e506455534bbad499908a9fe20/internal/planner/type_join.go#L562-L568
func (join *invertibleTypeJoin) Close() error {
    parentErr := join.parentSide.plan.Close()
    childErr := join.childSide.plan.Close()  // always runs, even if parentErr != nil
    return errors.Join(parentErr, childErr)
}
```

By the time `txn.Discard()` is called, `numIterators` is zero and Badger proceeds cleanly. I wrote a regression test that confirms the panic on the pre-fix code and passes cleanly after.
