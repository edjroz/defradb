# Doc pruning (#5047): the `prune_<T>` GraphQL mutation is not implementable as specified

**Status:** implementation paused pending a scope decision.
**Branch:** `feature/doc-pruning` (not pushed).

## TL;DR

The interface path (`Collection.PruneDocument` / `PruneDocumentsWithFilter`, for
CLI/HTTP) **works and is tested across badger, memory, and leveldb.** The GraphQL
mutation from the issue —

```gql
mutation { prune_User(filter: { name: { _eq: "John" } }) { _docID } }
```

— **cannot work without modifying `ExecRequest`**, a core path shared by every
query and mutation in the system. We need a decision on whether that change is
worth making, or whether prune ships interface-only like its sibling `truncate`.

## Why prune can't run inside a transaction

Prune physically removes a document's local state (datastore keys, headstore,
DAG blocks, ID mappings, secondary-index entries). Like `truncate`, the deletes
must be **non-transactional**: store-level txn size limits, and leveldb permits
only one open txn store-wide.

That forces an ordering constraint. Prune internally:
1. removes index entries in its **own** short-lived txn, **committed before**
   the physical deletes (committing while the value keys it read still exist);
2. then performs the out-of-band (txn-bypassing) hard deletes.

Running prune inside someone else's open transaction breaks this, and we
confirmed both failure modes empirically:
- **leveldb:** deadlock. Prune's internal txn blocks forever on the caller's,
  because leveldb allows only one open transaction store-wide.
- **badger:** silent corruption. Prune deletes documents out from under the
  caller's still-open txn and returns `nil`; committing that txn then hits an
  SSI conflict which orphans index entries.

So `PruneDocument`/`PruneDocumentsWithFilter` now reject being called with a live
txn on the context (`ErrPruneWithExplicitTxn`) rather than misbehave.

## Why that blocks the GraphQL mutation

`ExecRequest` wraps **every** request in a transaction, unconditionally:

- `internal/db/store.go:44` — `ExecRequest` calls `ensureContextTxn(ctx, db, false)`
  for every request, mutation or query, regardless of whether the caller used
  `db.WithTxn(...)`.
- `internal/db/txn.go:35-66` — `ensureContextTxn` binds that txn onto the ctx via
  `InitContext` / `datastore.CtxSetFromClientTxn`.
- That ctx flows unchanged into `planner.New` (`internal/db/request.go:59,61`;
  `internal/planner/planner.go:107,133`), so the planner's `p.ctx` always carries
  a live txn.
- `internal/db/collection.go:306-314` — the guard's check (`CtxTryGetTxn`) sees it.

Verified empirically with a throwaway probe reproducing that exact state (no
`WithTxn` involved): `PruneDocument` returned `ErrPruneWithExplicitTxn`.

**This is not a false positive.** The request-scoped txn is a real open store txn
on the same handle for the request's duration. Relaxing the guard to permit it
(e.g. only rejecting `explicit` caller txns) would reintroduce precisely the
deadlock / silent-corruption behaviour above — just gated on the wrong flag.

Consequence: `pruneNode` cannot be a thin mirror of `deleteNode` calling a
per-document method against `p.ctx`. Prune's call must happen on a **txn-free**
context.

## Notable precedent

`truncate` has the same non-transactional physical-delete semantics and is
**interface-only** — CLI/HTTP/cbindings/js, with no GraphQL mutation. Plausibly
for exactly this reason. (`truncate` is also currently skipped on leveldb, per
the open GH #4983.)

## Options

**A. Ship prune interface-only (mirror `truncate`).**
Drop the mutation; keep `client.Collection` + CLI/HTTP/cbindings/js.
*Pros:* safe, consistent with `truncate`, no core-path risk; the feature is fully
usable today. *Cons:* not the shape the issue asked for. Requires reverting the
already-landed parser + schema-field work (shipping a `prune_<T>` field that
always errors would be worse than omitting it).

**B. Special-case prune in `ExecRequest`.**
Detect prune mutations and skip the per-request txn wrapping for them, letting
`PruneDocumentsWithFilter` manage its own transactions (as it already does for
direct Go-API callers).
*Pros:* delivers the requested mutation. *Cons:* touches a core path shared by
every query and mutation — the largest blast radius in this work by far — and
breaks the uniform "one txn per request" model.

**C. Something else** — e.g. an async/deferred prune, or reframing prune as an
admin action (like `truncate`'s action-status model) rather than a mutation.

## The question for the team

Is the GraphQL mutation shape a hard requirement for #5047, or is interface
parity with `truncate` acceptable? If the mutation is required, is modifying
`ExecRequest`'s per-request transaction wrapping an acceptable change?

## State of the work

- **Landed & reviewed:** the teardown, the public `Prune*` API, options type,
  node-level permission, explicit-txn guard, and the parser + schema field.
- **Tested:** filter/docID selection, index-entry removal, blockstore/headstore/
  datastore removal, sibling-doc survival, no-propagation (no CRDT delta, no
  update event), not-found handling, explicit-txn rejection, and a **leveldb
  no-deadlock regression** (indexed and non-indexed).
- **Not started:** planner node, mutation tests, CLI/HTTP, cbindings/js,
  test-client wrappers, docs.
