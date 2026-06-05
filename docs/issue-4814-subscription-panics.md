# multiScanNode.Close() ignores the actual close result and always returns n.err Issue #4814 — Subscription Panics: Root Cause Analysis

This document catalogues each distinct problem contributing to the panics reported in
[#4814](https://github.com/sourcenetwork/defradb/issues/4814).  They are listed in
trigger order — the first problem is what sets everything in motion; subsequent problems
describe what breaks once the wrong code path is entered.

A related crash was partially addressed by PR #4827 (issue #4826, merged 2026-06-03).
Where relevant, notes indicate which problems were fixed and what remains open.

---

## How the panic connects to the problems

The panic message is:

```
panic: Unclosed iterator at time of Txn.Discard.
```

It fires at `internal/db/subscriptions.go:118` when `txn.Discard()` is called after a
failed query.  The chain that leads there is:

```
Problem 1  →  subscription fires for a Command event
Problem 2  →  version fetcher tries to interpret a Command CID as Execution data → error
Problem 4  →  multiScanNode stores that error and returns it from all subsequent calls
Problem 3  →  a previous Close short-circuited on that error → iterator never closed
Problem 6  →  no recover(), so the panic kills the process
```

Problem 5 is a structural clone of part of Problem 3 in a different node.
Problem 7 is a separate observability gap.

---

## Problem 1 — Subscriptions fire for events from every collection

**Status:** Open (root trigger for the entire reported scenario)

### What happens

Every write to the database — to any collection — broadcasts an `event.Update`.  The
subscription goroutine receives all of them and applies two pre-query guards:

```go
// internal/db/subscriptions.go:71
if !subRequest.CheckDocIDFilter(evt.DocID) || !subRequest.CheckCIDFilter(evt.Cid.String()) {
    continue
}
```

Neither guard checks *which collection* the event came from.

```go
// client/request/select.go:153-163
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

func (s *Select) CheckCIDFilter(cid string) bool {
    return !s.CIDs.HasValue() || slices.Contains(s.CIDs.Value(), cid)
    // ← no CID filter set → always passes
}
```

The `Execution` subscription carries neither a docID nor a CID filter, so both
functions return `true` for every event in the entire database.

### Step-by-step trigger

1. User subscribes to `Execution(filter: {status: {_eq: "Scheduled"}}) { _docID command { command } workspace { path } }`.
2. `handleSubscription` registers a listener on `event.UpdateName`.
3. User (or application) deletes a `Command` document.
4. `event.Update{ DocID: commandDocID, Cid: commandCid, CollectionID: "command-root-id" }` is broadcast.
5. `handleSubscription.func1` receives the event.
6. `subRequest.CheckDocIDFilter(commandDocID)` → **true** (no filter set).
7. `subRequest.CheckCIDFilter(commandCid)` → **true** (no filter set).
8. The handler proceeds to create a transaction and run a full planner query.

### Key code locations

| File | Line | Note |
|------|------|------|
| `internal/db/subscriptions.go` | 59–73 | Event receive loop and pre-query guards |
| `client/request/select.go` | 146–163 | `CheckCIDFilter` / `CheckDocIDFilter` implementations |
| `event/event.go` | 82–101 | `Update` struct — `CollectionID` is already present but unused here |

### Proposed fix

Add `CheckCollectionFilter(collectionID string) bool` to the `subscriptionSelector`
interface.  `Select` can implement it by resolving `s.Field.Name` (the subscribed
collection name) to its root `CollectionID` and comparing against `evt.CollectionID`.
This eliminates the wrong-collection fan-out before any transaction is created.

---

## Problem 2 — Version fetcher processes CID blocks from the wrong collection

**Status:** Open (directly triggered by Problem 1; mitigated if Problem 1 is fixed)

### What happens

`ToSubscriptionSelect` always injects the event's CID into the subscription select,
which causes `scanNode.initFetcher` to choose a `MultiVersioned` fetcher:

```go
// client/request/select.go:117-141
func (s *Select) ToSubscriptionSelect(docID, cid string) Selection {
    return &Select{
        // ...
        CIDFilter: CIDFilter{immutable.Some([]string{cid})},  // ← always injected
        // ...
    }
}
```

```go
// internal/planner/scan.go:164-174
func (n *scanNode) initFetcher(cid immutable.Option[[]string]) {
    if cid.HasValue() {
        f = new(fetcher.MultiVersioned)  // ← CID present → versioned path
    } else {
        f = fetcher.NewDocumentFetcher()
        // ...
    }
}
```

The prefix given to `VersionedFetcher.Start` is a bare `HeadstoreDocKey{Cid: commandCid}`.
The fetcher reads that block from the blockstore (it exists — the Command was just
modified), then calls `merge` to replay its delta into the target collection's schema.
Inside `merge`, the block's field name (`short`) does not exist on `Execution`:

```go
// internal/db/fetcher/versioned.go:391-393
field, ok := vf.col.Version().GetFieldByName(block.Delta.GetFieldName())
if !ok {
    return client.NewErrFieldNotExist(block.Delta.GetFieldName())
    // produces: "the given field does not exist. Name: short."
}
```

### Step-by-step trigger

1. Problem 1 passes the Command event through the filter.
2. `ToSubscriptionSelect(commandDocID, commandCid)` creates an `Execution` select with
   `CIDs = Some([commandCid])` and `DocIDs = Some([commandDocID])`.
3. `planner.MakePlan` builds a plan; `scanNode.initFetcher(Some([commandCid]))` allocates
   a `MultiVersioned`.
4. `select.go` converts the CID to `HeadstoreDocKey{Cid: commandCid}` and assigns it as
   the scan prefix (`internal/planner/select.go:294-311`).
5. `planNode.Init()` → `scanNode.Init()` → `MultiVersioned.Start()` →
   `VersionedFetcher.Start(ctx, HeadstoreDocKey{Cid: commandCid})`.
6. `seekTo(commandCid)` finds the block in the blockstore (it belongs to Command).
7. `merge(commandCid)` processes a field delta block; `vf.col` is the Execution
   collection → `GetFieldByName("short")` returns `!ok`.
8. Error propagates: `NewErrFieldNotExist` → `NewErrFailedToMergeState` →
   `NewErrFailedToSeek` → returned from `VersionedFetcher.Start` →
   `MultiVersioned.Start` → `scanNode.Init`.

### Key code locations

| File | Line | Note |
|------|------|------|
| `client/request/select.go` | 117–141 | `ToSubscriptionSelect` always injects the CID |
| `internal/planner/select.go` | 293–311 | CID converted to `HeadstoreDocKey` prefix |
| `internal/planner/scan.go` | 164–174 | `initFetcher` chooses `MultiVersioned` when CID present |
| `internal/db/fetcher/versioned.go` | 203–215 | `VersionedFetcher.Start` calls `seekTo` |
| `internal/db/fetcher/versioned.go` | 359–416 | `merge` — `GetFieldByName` fails for wrong-collection field |
| `internal/db/fetcher/errors.go` | 77–85 | `NewErrFailedToSeek` / `NewErrFailedToMergeState` constructors |

### Proposed fix

Two layers:

1. Fix Problem 1 so events from non-subscribed collections never reach this path.
2. As a defensive fallback: recognise `ErrFieldNotExist` inside `merge` as a "this block
   belongs to a different collection" signal and return a sentinel that the subscription
   handler treats as "no match" rather than a fatal error.

---

## Problem 3 — Iterator leak via sticky `multiScanNode.err` and short-circuit `Close`

**Status:** The specific crash path reported in #4814 was fixed by PR #4827.  The
structural root (`multiScanNode.err` never being cleared — see Problem 4) remains.

### What happens

When the subscription query includes related type fields (e.g. `command { ... }`,
`workspace { ... }`), the planner builds a `parallelNode` containing one
`typeIndexJoin` per relation, all sharing a single `multiScanNode` over the primary
(`Execution`) scan.

**Pre-#4827 crash sequence:**

#### Phase 1 — Init

```
parallelNode.applyToPlans(Init)
  └─ typeIndexJoin (command)
       └─ invertibleTypeJoin.Init()
            ├─ childSide.plan.Init()          ← Command scan opens iterator on main txn
            │                                    numIterators = 1
            └─ parentSide.plan.Init()
                 └─ multiScanNode.Init()
                      └─ scanNode.Init()
                           └─ MultiVersioned.Start()
                                └─ VersionedFetcher.Start() → "field not exist" error
                      multiScanNode stores: n.err = "field not exist"
                      returns n.err  ← error
            OLD invertibleTypeJoin.Init():
              return join.parentSide.plan.Init()   ← returns error, childSide NEVER closed
                                                     numIterators still = 1
  OLD applyToPlans: returns early on first error → workspace join Init never called
```

#### Phase 2 — planNode.Close() (deferred in RunRequest)

```
parallelNode.applyToPlans(Close)
  └─ typeIndexJoin (command)
       └─ invertibleTypeJoin.Close()
            OLD:
              parentSide.plan.Close()
                └─ multiScanNode.Close()
                     └─ n.planNode.Close() succeeds (returns nil)
                     n.err is still "field not exist" (never cleared — Problem 4)
                     returns n.err  ← error
              if err != nil { return err }   ← exits early!
              childSide.plan.Close() NEVER CALLED
                                             numIterators still = 1

  OLD applyToPlans: returns error early → workspace join Close also skipped
```

#### Phase 3 — txn.Discard() at subscriptions.go:118

```go
// github.com/dgraph-io/badger/v4@v4.9.1/txn.go:512
if txn.numIterators.Load() > 0 {
    panic("Unclosed iterator at time of Txn.Discard.")   ← PANIC
}
```

### What #4827 fixed

```go
// internal/planner/type_join.go (post-#4827)
func (join *invertibleTypeJoin) Close() error {
    parentErr := join.parentSide.plan.Close()
    childErr := join.childSide.plan.Close()   // ← always called now
    return errors.Join(parentErr, childErr)
}

func (join *invertibleTypeJoin) Init() error {
    if err := join.childSide.plan.Init(); err != nil {
        return err
    }
    if err := join.parentSide.plan.Init(); err != nil {
        return errors.Join(err, join.childSide.plan.Close())  // ← cleanup on failure
    }
    return nil
}

// internal/planner/multi.go (post-#4827)
func (p *parallelNode) applyToPlans(fn func(n planNode) error) error {
    var errs []error
    for _, plan := range p.children {
        if err := fn(plan); err != nil {
            errs = append(errs, err)   // ← accumulate, don't short-circuit
        }
    }
    return errors.Join(errs...)
}
```

### Key code locations

| File | Line | Note |
|------|------|------|
| `internal/planner/multi.go` | 74–82 | `applyToPlans` — now accumulates errors (post-#4827) |
| `internal/planner/type_join.go` | 535–568 | `invertibleTypeJoin.Init/Start/Close` — fixed by #4827 |
| `internal/planner/scan.go` | 443–448 | `multiScanNode.Close` — still returns sticky `n.err` |
| `internal/db/subscriptions.go` | 118 | `txn.Discard()` — the panic site |
| `github.com/dgraph-io/badger/v4@v4.9.1/txn.go` | 512–513 | badger's iterator check inside `Discard` |

---

## Problem 4 — `multiScanNode.err` is sticky across lifecycle phases

**Status:** Open (structural issue; was the enabling condition for Problem 3's crash)

### What happens

`multiScanNode` uses a single `err` field and a shared `countAndCall` helper for every
lifecycle operation (Init, Start, Next, Close):

```go
// internal/planner/scan.go:400-413
func (n *multiScanNode) countAndCall(count *int, f func() error) {
    if *count == 0 {
        err := f()
        if err != nil {
            n.err = err  // set once on first error...
        }
    }
    *count++
    if *count == n.numReaders {
        *count = 0
    }
    // n.err is NEVER cleared
}
```

If `Init()` fails and stores `"field not exist"` in `n.err`, every subsequent operation
on the same node — including `Close()` — returns that error even when the operation
itself succeeds:

```go
func (n *multiScanNode) Close() error {
    n.countAndCall(&n.closeCount, func() error {
        return n.planNode.Close()  // succeeds, returns nil
    })
    return n.err  // ← returns the Init error, not the Close result
}
```

### Step-by-step trigger

1. `multiScanNode.Init()` calls `scanNode.Init()` → fails → `n.err = "field not exist"`.
2. `multiScanNode.Close()` calls `n.planNode.Close()` → succeeds.
3. `n.err` is still `"field not exist"` → returned as the Close error.
4. Any caller that checks the Close error sees a failure even though the close succeeded.

This is exactly the condition that pre-#4827 `invertibleTypeJoin.Close()` tripped on:
it read that error, short-circuited, and left iterators open (Problem 3).

### Key code locations

| File | Line | Note |
|------|------|------|
| `internal/planner/scan.go` | 365–414 | `multiScanNode` struct and `countAndCall` |
| `internal/planner/scan.go` | 381–386 | `Init` — stores error in `n.err` |
| `internal/planner/scan.go` | 443–448 | `Close` — returns `n.err` regardless of actual Close result |

### Proposed fix

Use separate error accumulators per phase, or clear `n.err` at the start of each
phase's first execution (`*count == 0`).  Example sketch:

```go
func (n *multiScanNode) countAndCall(count *int, f func() error) {
    if *count == 0 {
        n.err = f()  // replaces any previous phase error
    }
    // ...
}
```

---

## Problem 5 — `topLevelNode.Close()` short-circuits on error

**Status:** Open (structural mirror of the parallelNode issue fixed by #4827)

### What happens

```go
// internal/planner/top.go:96-113
func (n *topLevelNode) Close() error {
    // ...
    for _, child := range n.children {
        err := child.Close()
        if err != nil {
            return err  // ← stops, remaining children are not closed
        }
    }
    return nil
}
```

The same early-return pattern that was fixed in `parallelNode.applyToPlans` by #4827
exists unchanged in `topLevelNode.Close()`.  If the first child's `Close()` returns an
error (which Problem 4 makes likely), any remaining children are skipped.

### Step-by-step trigger

1. `topLevelNode.Close()` iterates over its children.
2. First child returns an error from `Close()` (e.g. a `multiScanNode` returning its
   sticky Init error via the child join node).
3. `topLevelNode.Close()` returns immediately.
4. Any remaining children that hold open iterators on the main transaction are never
   closed.
5. `txn.Discard()` panics.

In practice `topLevelNode` typically has one child (`selectTopNode`), so this path is
not triggered in the standard single-subscription scenario.  It becomes a risk if the
plan tree is constructed with multiple top-level children.

### Key code locations

| File | Line | Note |
|------|------|------|
| `internal/planner/top.go` | 96–113 | `topLevelNode.Close()` — early-return pattern |
| `internal/planner/multi.go` | 74–82 | Comparison: same pattern fixed in `parallelNode` by #4827 |

### Proposed fix

Same as the `parallelNode` fix: accumulate errors, visit all children.

```go
func (n *topLevelNode) Close() error {
    // ...
    var errs []error
    for _, child := range n.children {
        if err := child.Close(); err != nil {
            errs = append(errs, err)
        }
    }
    return errors.Join(errs...)
}
```

---

## Problem 6 — No `recover()` in the subscription event goroutine

**Status:** Open (explicitly deferred as a post-v1 item in PR #4827's description)

### What happens

The goroutine body in `handleSubscription` has no panic recovery:

```go
// internal/db/subscriptions.go:47-143
go func() {
    defer func() {
        db.events.Unsubscribe(sub)
        close(resCh)
    }()
    // ...
    for {
        // ...
        result, err := p.RunSelection(ctx, s)  // any panic here kills the process
        // ...
        txn.Discard()  // badger panic here kills the process
    }
}()
```

Any unrecovered panic — whether from an iterator leak reaching `Discard`, or from a nil
dereference inside `RunSelection` or `planNode.Close()` — propagates out of the goroutine
and terminates the entire DefraDB process.  The subscription client receives no error;
the connection simply drops.

### Key code locations

| File | Line | Note |
|------|------|------|
| `internal/db/subscriptions.go` | 47 | Goroutine start — no `recover()` |
| `internal/db/subscriptions.go` | 93 | `RunSelection` — panic propagates from here |
| `internal/db/subscriptions.go` | 118 | `txn.Discard()` — original panic site |

### Proposed fix

```go
go func() {
    defer func() {
        if r := recover(); r != nil {
            log.ErrorContext(ctx, "Subscription event handler panicked", "panic", r)
        }
        db.events.Unsubscribe(sub)
        close(resCh)
    }()
    // ...
}()
```

This turns a process-killing panic into a logged error and a graceful subscription close.

---

## Problem 7 — Errors from `RunSelection` are silently discarded

**Status:** Open (independent observability issue)

### What happens

When `RunSelection` returns `(nil, err)` — as it does when the version fetcher fails
with "field not exist" (Problem 2) — the subscription handler reaches the empty-result
guard and discards the transaction without ever logging or reporting the error:

```go
// internal/db/subscriptions.go:93-119
result, err := p.RunSelection(ctx, s)
if err == nil && len(result) == 0 {     // ← only skips when err IS nil
    txn.Discard()
    continue
}

// result is nil, so the loop below is a no-op
for op, data := range result { ... }

if len(result) == 0 {
    txn.Discard()     // ← reached when err != nil AND result is empty
    continue          // ← err is silently dropped here
}

// The err check at line 127 is unreachable when result is empty:
if err != nil && !errors.Is(err, planner.ErrIncorrectOrMissingCID) {
    res.Errors = append(res.Errors, err)
}
```

The error from Problem 2 is never surfaced: not logged, not sent to the subscription
client, not returned anywhere.  This makes the problem nearly invisible in production
unless an operator explicitly instruments the version fetcher (as the reporter did).

### Step-by-step trigger

1. Problem 2 causes `RunSelection` to return `(nil, "field not exist")`.
2. `err != nil`, so the first guard (`err == nil && len(result) == 0`) is skipped.
3. The `for op, data := range result` loop iterates over a nil map — no iterations.
4. `len(result) == 0` → `txn.Discard(); continue` — error never examined.
5. Execution resumes waiting for the next event.

### Key code locations

| File | Line | Note |
|------|------|------|
| `internal/db/subscriptions.go` | 94–96 | First empty-result guard (requires `err == nil`) |
| `internal/db/subscriptions.go` | 117–120 | Second empty-result guard — discards error silently |
| `internal/db/subscriptions.go` | 127–129 | Error reporting — unreachable when `result` is empty |

### Proposed fix

Log the error before the second discard so it is at least visible in operator logs:

```go
if len(result) == 0 {
    if err != nil {
        log.ErrorContextE(ctx, "Subscription RunSelection error on empty result", err)
    }
    txn.Discard()
    continue
}
```

---

## Summary table

| # | Problem | Directly causes panic? | Status |
|---|---------|----------------------|--------|
| 1 | Subscriptions fire for events from every collection | Indirectly (triggers the chain) | Open |
| 2 | Version fetcher interprets wrong-collection CID | Indirectly (produces the Init error) | Open |
| 3 | Iterator leak via short-circuit Close + sticky error | **Yes** (direct panic cause) | Fixed by #4827 for type-join scenario |
| 4 | `multiScanNode.err` sticky across lifecycle phases | Enabling condition for Problem 3 | Open |
| 5 | `topLevelNode.Close()` short-circuits on error | Yes, in multi-child edge cases | Open |
| 6 | No `recover()` in subscription goroutine | Amplifies all panics to process death | Open |
| 7 | `RunSelection` errors silently discarded | No — observability only | Open |

I believe #4827, fixes this, I took at shot here and found a couple of interesting things.

Whenever an `event.Update` the goroutine receives the events and pre-guards them:

```go
// internal/db/subscriptions.go:71
if !subRequest.CheckDocIDFilter(evt.DocID) || !subRequest.CheckCIDFilter(evt.Cid.String()) {
    continue
}
```

However these guards don't check which collection came from

```go
// client/request/select.go:153-163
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

func (s *Select) CheckCIDFilter(cid string) bool {
    return !s.CIDs.HasValue() || slices.Contains(s.CIDs.Value(), cid)
    // ← no CID filter set → always passes
}
```

Once we have passed our guards we call onto:

```go
// internal/db/subscriptions.go:91
  s := subRequest.ToSubscriptionSelect(evt.DocID, evt.Cid.String())
  result, err := p.RunSelection(ctx, s)
```

This then injects the event's CID into subscription select, which in turn causes `scanNode.initFetcher` to choose a `MultiVersioned` fetcher

```go
// client/request/select.go:117-141
func (s *Select) ToSubscriptionSelect(docID, cid string) Selection {
    return &Select{
        // ...
        CIDFilter: CIDFilter{immutable.Some([]string{cid})},  // ← always injected
        // ...
    }
}
```

```go
// internal/planner/scan.go:164-174
func (n *scanNode) initFetcher(cid immutable.Option[[]string]) {
    if cid.HasValue() {
        f = new(fetcher.MultiVersioned)  // ← CID present → versioned path
    } else {
        f = fetcher.NewDocumentFetcher()
        // ...
    }
}
```

The VersionedFetcher calls, and returns an error

```go
  func (vf *VersionedFetcher) Start(ctx context.Context, prefixes ...keys.Walkable) error {
      prefix := prefixes[0].(keys.HeadstoreDocKey)   // HeadstoreDocKey{Cid: authorCid}
      vf.seekTo(prefix.Cid)                          // fetches the Author block, calls merge()
                                                     // merge() hits "name" not in Book schema
                                                     // → ErrFieldNotExist 
  }
```

Error goes back up the call trace:

```go
// internal/planner/scan.go:400-413
  func (n *multiScanNode) Init() error {
      n.countAndCall(&n.initCount, func() error {
          return n.planNode.Init()   // ← goes here next (this is the scanNode)
      })
      return n.err   // returns whatever countAndCall stored
  }
```

This then calls `multiScanNode.Close()` and this executes `planNode.Close()` -> `invertibleTypeJoin.Close()`

```go
// internal/planner/scan.go:443-448
func (n *multiScanNode) Close() error {
 n.countAndCall(&n.closeCount, func() error {
  return n.planNode.Close()
 })
 return n.err
}
```

```
  func (join *invertibleTypeJoin) Close() error {
      if err := join.parentSide.plan.Close(); err != nil {
          return err  // ← err is the stuck P4 error, so it returns here
      }
      return join.childSide.plan.Close()  // ← never reached
  }
```

this then goes onto `txn.Discard()`:

```
func (txn *Txn) Discard() {
      if txn.discarded {
          return
      }
      if txn.numIterators.Load() > 0 {
          panic("Unclosed iterator at time of Txn.Discard.")  // ← here
      }
      ...
  }
```

However after the fix:

```
 if err := join.parentSide.plan.Init(); err != nil {
      return errors.Join(err, join.childSide.plan.Close())  // ← closes child immediately
  }
```

By the time the defer planNode.Close() fires later, the child is already closed. And Close() itself is also fixed as a belt-and-suspenders measure, when txn.Discard() is called on line 118 of the subscription handler, numIterators is already zero and Badger proceeds cleanly.

```go
  func (join *invertibleTypeJoin) Close() error {
      parentErr := join.parentSide.plan.Close()
      childErr := join.childSide.plan.Close()  // always runs, even if parentErr != nil
      return errors.Join(parentErr, childErr)
  }
```
