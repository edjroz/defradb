# Doc Pruning Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add a local-only `prune` operation that physically removes filter/docID-selected documents from a node's storage without propagating any deletion to peers.

**Architecture:** Prune composes existing per-document primitives — it selects docs with the delete-mutation's selection plan, removes secondary-index entries via the delete path's `deleteIndexedDocWithID`, and hard-deletes datastore keys / DAG blocks / headstore keys / ID-mappings via truncate's per-document primitives (`hardDeleteDocumentBlocks`, `id.DeleteDocIDMappings`, `hardDeleteDatastorePrefix`). Unlike `delete`, it writes **no** CRDT delta and emits **no** `event.Update`, so nothing replicates. It is exposed on both the GraphQL mutation layer (`prune_<T>(filter/docIDs)`) and the `client.Collection` interface (with CLI / HTTP / cbindings / js bindings).

**Tech Stack:** Go, DefraDB internal `db`/`planner`/`keys`/`id` packages, gqlgen-style schema generation (`internal/request/graphql`), corekv multistore, cobra CLI, DefraDB integration test harness (`tests/action` + `tests/integration`).

**Spec:** `docs/superpowers/specs/2026-07-17-doc-pruning-design.md`
**Issue:** [sourcenetwork/defradb#5047](https://github.com/sourcenetwork/defradb/issues/5047)

## Global Constraints

- **Local-only, non-propagating.** Prune MUST NOT call `coreblock.AddDelta`/`AddDeltaWithOptions`, MUST NOT construct `merkleCRDT.DeleteDelta()`, and MUST NOT emit any `event.Update`/`c.db.sendUpdate`. Any test must assert no peer propagation.
- **Node-level admin permission.** Every entry point checks `acpTypes.NodePruneCollectionPerm` via `c.db.checkNodeAccess(ctx, opt.Identity, ...)`. Per-document ACP is NOT consulted; the filter alone scopes which docs are pruned.
- **Physical hard-deletes run outside any store transaction**, under a collection write-lock, using the root-store multistore (mirrors truncate). Order MUST be block-deletion-before-datastore-key-deletion so a failed run is resumable with no orphaned keys.
- **Never hold two open transactions at once** (verified constraint: leveldb — a live, CI-tested backend, GH #4983 — permits only ONE open txn store-wide; a second concurrent txn blocks indefinitely). Prune owns at most one txn at a time, opened only AFTER any selection/read txn has been discarded.
- **Index removal commits its own dedicated txn BEFORE the out-of-band value-key hard-deletes** (clean commit while the keys still exist). The selection/driving txn is **read-only and discarded** — it performs no writes and is never committed, so it cannot raise `ErrTxnConflict`. (Verified: this ordering avoids the conflict on badger + memory; committing a writable driving txn that read-then-invalidated a key is the reproduced trigger.)
- **Backend portability:** the interface path (`PruneDocumentsWithFilter`/`PruneDocument` → CLI/HTTP) MUST work on badger, memory, AND leveldb (single-txn-at-a-time teardown makes this hold). The **GraphQL `prune_<T>` mutation is gated/skipped on leveldb** (it prunes per-doc inside the live request txn; opening prune's own index txn there would deadlock on leveldb) — mirror the truncate-family leveldb skip and reference GH #4983. See `.plans/prune-txn-conflict-decision.md`.
- **Filter AND docIDs both supported** (mirrors delete). Empty/no-match selections succeed with an empty result.
- **SE (search-encryption) key cleanup is out of scope for v1** — documented as a known limitation; no-op for collections without encrypted indexes.
- **Naming:** GraphQL mutation `prune_<CollectionName>`; interface method `PruneDocumentsWithFilter` + `PruneDocument`; result type `client.PruneResult`; action/permission/error identifiers use the `Prune` stem mirroring the `Truncate`/`Delete` families.
- **Commit style:** short subject, no `Co-Authored-By` trailer. Run `gofmt -l` + `go build ./...` before every commit.
- **Branch:** `feature/doc-pruning` (worktree `/Users/edjroz/Repos/defradb-doc-pruning`).

## Key reference sites (verbatim, current worktree)

- Truncate per-doc block+mapping teardown: `internal/db/collection_truncate.go:229` (`hardDeleteDocumentBlocks`) + `:233` (`id.DeleteDocIDMappings`).
- Per-doc reusable primitives: `hardDeleteDocumentBlocks` (`collection_truncate.go:328`), `hardDeleteDatastorePrefix` (`:258`), `deleteBlocks` (`:480`).
- Index removal (per-doc): `c.deleteIndexedDocWithID` (`internal/db/collection_index.go:130`) — index entries only, needs field values (fetches doc internally).
- ID bridge: `c.getPrimaryKeyFromDocIDString` (`internal/db/document.go:835`) returns `keys.PrimaryDataStoreKey{CollectionShortID, DocShortID}`; `DocShortID == 0` when not found.
- Selection: `c.makeSelectionPlan(ctx, filter)` (`internal/db/document_update.go:161`).
- Delete wiring to mirror: `client/request/mutation.go:13`, `internal/planner/mapper/mutation.go:13`, `internal/request/graphql/parser/mutation.go:82` & `:154`, `internal/request/graphql/schema/generate.go:1270`, `internal/request/graphql/schema/descriptions.go:164`, `internal/planner/planner.go:138`, `internal/planner/delete.go` (full), `internal/db/document_delete.go:30/65`, `internal/db/txn_collection.go:110/156`, `client/collection.go:62/94/185`.
- Truncate bindings to mirror: `client/collection.go:158`, `cli/collection_truncate.go`, `cli/cli.go:150`, `http/handler_collection.go:235/499`, `http/client_collection.go:203`, `cbindings/collection_truncate.go`, `cbindings/wrapper_collection.go:25/296`, `js/client_collection.go:53/159`, `tests/clients/{cli,js}/wrapper_collection.go`, `tests/action/truncate.go`.
- Permission enum: `acp/types/types.go:70` (`NodeResourcePermission` iota — **append `NodePruneCollectionPerm` at the END of the block** to avoid renumbering persisted values). `checkNodeAccess`: `internal/db/db_nac.go:284`.
- Key structs: `keys.DataStoreKey` (`internal/keys/datastore_doc.go:36`), `keys.PrimaryDataStoreKey` (`internal/keys/datastore_primary_doc.go:26`) — both key on `DocShortID uint64`, no string `DocID` field.

---

# Phase 1 — Physical teardown core (the risky heart, built test-first)

This phase delivers `(*collection).prune`, an internal per-document physical teardown, verified at the db layer against all keyspaces before any wiring exists. If this is correct, the rest is mechanical.

### Task 1: Add the `PruneResult` type and node permission

**Files:**
- Modify: `client/collection.go` (add `PruneResult` near `DeleteResult` at :185)
- Modify: `acp/types/types.go` (append `NodePruneCollectionPerm` to the `NodeResourcePermission` iota block)

**Interfaces:**
- Produces: `client.PruneResult{Count int64; DocIDs []string}`; `acpTypes.NodePruneCollectionPerm`.

- [ ] **Step 1: Add `PruneResult`** to `client/collection.go` immediately after the `DeleteResult` struct (currently ends ~:191):

```go
// PruneResult wraps the result of a prune call.
type PruneResult struct {
	// Count contains the number of documents pruned from the local node.
	Count int64
	// DocIDs contains the DocIDs of all the documents pruned by the prune call.
	DocIDs []string
}
```

- [ ] **Step 2: Append the permission** to the `NodeResourcePermission` iota in `acp/types/types.go`. Add it as the LAST entry of the const block (after the final existing permission, before the closing `)`), so no existing value renumbers:

```go
	// NodePruneCollectionPerm is the permission required to prune documents from a collection locally.
	NodePruneCollectionPerm
```

- [ ] **Step 3: Verify it builds**

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go build ./client/... ./acp/...`
Expected: no output (success).

- [ ] **Step 4: Commit**

```bash
git add client/collection.go acp/types/types.go
git commit -m "feat(prune): add PruneResult type and node prune permission"
```

---

### Task 2: ~~Prune error constructors~~ — DROPPED after plan review

**No action / no commit.** The teardown in Task 3 reuses truncate's existing helpers (`hardDeleteDocumentBlocks`, `hardDeleteDatastorePrefix`) verbatim, which already wrap failures with the `NewErrTruncate*` / `NewErrCreateTruncateIterator` constructors. Prune introduces **no** new key-iteration code of its own, so no prune-specific error constructors are needed. Teardown errors surfacing under truncate-named wrappers is acceptable (internal, cosmetic). Skip straight to Task 3.

---

### Task 3: Per-document teardown `(*collection).prune` (test-first)

**Files:**
- Create: `internal/db/document_prune.go`
- Test: driven via integration test in Task 6 AND a focused db-package test here.
- Create: `internal/db/document_prune_test.go`

**Interfaces:**
- Consumes: `c.deleteIndexedDocWithID(ctx, client.DocID)` (`collection_index.go:130`); `c.hardDeleteDocumentBlocks(ctx, corekv.ReaderWriter, uint64)` (`collection_truncate.go:328`); `c.hardDeleteDatastorePrefix(ctx, keys.Key)` (`collection_truncate.go:258`) — **reused directly** (handles `Unsafe()` + untyped-key deletion; both `keys.DataStoreKey` and `keys.PrimaryDataStoreKey` satisfy `keys.Key`); `id.DeleteDocIDMappings(ctx, corekv.ReaderWriter, uint64)`; `c.getPrimaryKeyFromDocIDString(ctx, string)` (`document.go:835`).
- Produces: `func (c *collection) prune(ctx context.Context, primaryKey keys.PrimaryDataStoreKey, docID client.DocID) error`.

> **Review finding (applied):** the doc short-ID encoding (`encoding.EncodeUvarintAscending`) is **prefix-free** — single-byte values occupy bytes 137–245, multi-byte encodings start with markers 246–253 — so a per-doc `DataStoreKey`/`PrimaryDataStoreKey` prefix can never over-match an adjacent doc's keys, with or without a trailing `/`. Therefore prune reuses `hardDeleteDatastorePrefix` with per-doc-scoped keys rather than hand-rolling a chunked sweep.

**What "failing/incomplete" looks like first:** a db-layer test that creates a document, calls `prune`, and asserts that every keyspace for that doc is empty. Before implementation the symbol `prune` does not exist → compile failure.

- [ ] **Step 1: Write the failing test** in `internal/db/document_prune_test.go`.

This test creates two docs with adjacent short-IDs (to catch prefix-boundary bugs), prunes one, and asserts the pruned doc's datastore/headstore/block keys are gone while the sibling survives. Use the existing db test harness patterns (see other `internal/db/*_test.go` for `newTestDB`/`newTestCollection` helpers — reuse whatever the package already uses; do NOT invent a new harness).

```go
package db

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
)

// prune must physically remove ALL local state for the targeted document and
// nothing for its siblings, and must not emit any propagating delete.
func TestPrune_RemovesTargetDocKeepsSibling(t *testing.T) {
	ctx := context.Background()
	_, col := newPruneTestCollection(t, ctx, `type User { name: String }`)

	targetID := mustAddDoc(t, ctx, col, `{"name": "John"}`)
	siblingID := mustAddDoc(t, ctx, col, `{"name": "Jane"}`)

	primaryKey, err := col.getPrimaryKeyFromDocIDString(ctx, targetID.String())
	require.NoError(t, err)
	require.NotZero(t, primaryKey.DocShortID)

	err = col.prune(ctx, primaryKey, targetID)
	require.NoError(t, err)

	// Target doc is gone from every keyspace.
	require.True(t, docFullyAbsent(t, ctx, col, targetID),
		"pruned doc must have no datastore/headstore/block keys remaining")

	// Sibling is untouched and still queryable.
	require.False(t, docFullyAbsent(t, ctx, col, siblingID),
		"sibling doc must survive an adjacent prune")
}
```

> Helpers `newPruneTestCollection`, `mustAddDoc`, `docFullyAbsent` are defined in Step 1b. `docFullyAbsent` must inspect the raw stores directly (datastore value/priority/deleted prefixes, headstore, blockstore) so it proves physical removal, not just query-invisibility.

- [ ] **Step 1b: Write the test helpers** in the same file. Inspect raw stores by resolving the doc's `PrimaryDataStoreKey` and iterating each keyspace prefix:

```go
func newPruneTestCollection(t *testing.T, ctx context.Context, sdl string) (*DB, *collection) {
	t.Helper()
	// Reuse the package's existing constructor. If the package exposes
	// newDefraMemoryDB / newTestDB, use it; then add the schema and fetch the collection.
	db := newMemoryDB(t, ctx) // replace with the package's actual helper
	_, err := db.AddSchema(ctx, sdl)
	require.NoError(t, err)
	cols, err := db.GetCollections(ctx, client.CollectionFetchOptions{})
	require.NoError(t, err)
	require.Len(t, cols, 1)
	return db, cols[0].(*collection)
}

func mustAddDoc(t *testing.T, ctx context.Context, col *collection, jsonDoc string) client.DocID {
	t.Helper()
	doc, err := client.NewDocFromJSON([]byte(jsonDoc), col.Definition())
	require.NoError(t, err)
	require.NoError(t, col.Create(ctx, doc))
	return doc.ID()
}

// docFullyAbsent returns true iff the doc has zero keys across datastore
// (value/priority/deleted + primary), headstore, and no resolvable short-ID mapping.
// It derives the store from col.db, so no separate *DB argument is needed.
func docFullyAbsent(t *testing.T, ctx context.Context, col *collection, docID client.DocID) bool {
	t.Helper()
	primaryKey, err := col.getPrimaryKeyFromDocIDString(ctx, docID.String())
	require.NoError(t, err)
	if primaryKey.DocShortID == 0 {
		return true // short-ID mapping already gone
	}
	// Count keys under each per-doc datastore instance prefix + headstore.
	return countPrefix(t, ctx, col.db, primaryKey) == 0
}
```

> `newMemoryDB`, `countPrefix`: implement `countPrefix` by building the same per-doc prefixes the production code uses (Step 3 below) and iterating them via `datastore.NewMultistore(db.rootstore, db.lockSet, db.blockStoreChunkSize)`. Match the exact constructor helper name the `db` test package already uses for `newMemoryDB` (grep `func newMemoryDB`/`func newDefraMemoryDB` in `internal/db/*_test.go`).

- [ ] **Step 2: Run the test to verify it fails**

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go test ./internal/db/ -run TestPrune_RemovesTargetDocKeepsSibling -v`
Expected: FAIL — `col.prune undefined` (compile error).

- [ ] **Step 3: Implement `document_prune.go`**. The per-doc datastore-key deletion **reuses the existing `c.hardDeleteDatastorePrefix`** (verified after review: it handles the `Unsafe()`/untyped-key deletion, and the short-ID encoding is prefix-free so per-doc prefixes are unambiguous). No new sweep/iterator or error constructors are introduced.

```go
// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package db

import (
	"context"

	"github.com/sourcenetwork/corekv"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/keys"
)

// prune physically removes all local state for a single document, mirroring the
// per-document teardown that Truncate performs collection-wide. It writes no CRDT
// delta and emits no update event, so the removal never propagates to peers.
//
// Transaction model (see .plans/prune-txn-conflict-decision.md):
//   - Index removal runs in prune's OWN dedicated writable txn, COMMITTED before
//     the out-of-band value-key deletes. Committing while the value keys it read
//     still exist is what avoids the Badger SSI ErrTxnConflict.
//   - Steps 2-5 are out-of-band (rootstore, txn-bypass) and persist immediately.
//   - prune holds at most ONE txn at a time and MUST be called with no other txn
//     live on ctx: leveldb permits only one open txn store-wide, so a concurrent
//     caller txn would deadlock here.
//
// Ordering (mirrors truncate's resumability guarantee):
//  1. index entries first (computed from field values that must still be present);
//  2. DAG blocks + headstore keys before the datastore keys that index them.
//
// Caller contract: the caller MUST hold the collection write-lock (the hard-deletes
// bypass the lock system via Unsafe()) and MUST have discarded any selection/read txn.
func (c *collection) prune(
	ctx context.Context,
	primaryKey keys.PrimaryDataStoreKey,
	docID client.DocID,
) error {
	// 1. Secondary-index entries, in prune's own txn, committed before the
	//    out-of-band value-key deletes below.
	idxTxn, err := c.db.NewTxn(false)
	if err != nil {
		return err
	}
	idxCtx := datastore.CtxSetFromClientTxn(ctx, idxTxn)
	if err := c.deleteIndexedDocWithID(idxCtx, docID); err != nil {
		idxTxn.Discard()
		return err
	}
	// Commit while the doc's value keys still exist -> no stale read-set.
	if err := idxTxn.Commit(); err != nil {
		return err
	}

	systemstore := datastore.NewMultistore(c.db.rootstore, c.db.lockSet, c.db.blockStoreChunkSize).Systemstore()

	// Physical hard-deletes go through the root stores, outside any txn, due to
	// store-level transaction size limits (mirrors truncate). Safe because the
	// caller holds the collection write-lock.
	hardCtx := corekv.SetCtxTxn(ctx, nil)

	// 2. DAG blocks + headstore keys (owner-edge aware: blocks still owned by
	//    other docs are preserved).
	if err := c.hardDeleteDocumentBlocks(hardCtx, systemstore, primaryKey.DocShortID); err != nil {
		return err
	}

	// 3. docID short-ID mappings.
	if err := id.DeleteDocIDMappings(hardCtx, systemstore, primaryKey.DocShortID); err != nil {
		return err
	}

	// 4. Datastore field keys (value/priority/deleted) — one prefix per instance type.
	//    The short-ID encoding is prefix-free, so each per-doc prefix matches only
	//    this doc's field keys and never a sibling's.
	for _, instanceType := range []keys.InstanceType{keys.ValueKey, keys.PriorityKey, keys.DeletedKey} {
		fieldPrefix := keys.DataStoreKey{
			CollectionShortID: primaryKey.CollectionShortID,
			InstanceType:      instanceType,
			DocShortID:        primaryKey.DocShortID,
		}
		if err := c.hardDeleteDatastorePrefix(hardCtx, fieldPrefix); err != nil {
			return err
		}
	}

	// 5. Primary key.
	if err := c.hardDeleteDatastorePrefix(hardCtx, primaryKey); err != nil {
		return err
	}

	return nil
}
```

> Implementation notes for the executor:
> - `keys.DataStoreKey` and `keys.PrimaryDataStoreKey` both satisfy `keys.Key` (`ToString`/`Bytes`/`ToDS`), so they pass directly to `hardDeleteDatastorePrefix(ctx, keys.Key)`.
> - Match imports/aliases already used in `internal/db` (grep the top of `collection_truncate.go` for the exact `datastore`, `id`, `keys`, `corekv` import paths).
> - `keys.ValueKey`/`PriorityKey`/`DeletedKey` are the `InstanceType` constants used by truncate (`hardDeleteDocKeysAndHeadstore`, `collection_truncate.go:176`).

- [ ] **Step 4: Run the test to verify it passes**

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go test ./internal/db/ -run TestPrune_RemovesTargetDocKeepsSibling -v`
Expected: PASS.

- [ ] **Step 5: Add a no-propagation assertion test.** Prune must not enqueue any update event. Add `TestPrune_EmitsNoUpdateEvent` that subscribes to the db event bus (`db.events`) for `event.UpdateName`, prunes a doc, and asserts no event is received within a short window. Model the subscription on existing event-bus tests (grep `events.Subscribe` in `internal/db/*_test.go`).

```go
func TestPrune_EmitsNoUpdateEvent(t *testing.T) {
	ctx := context.Background()
	db, col := newPruneTestCollection(t, ctx, `type User { name: String }`)
	docID := mustAddDoc(t, ctx, col, `{"name": "John"}`)

	sub, err := db.events.Subscribe(event.UpdateName)
	require.NoError(t, err)
	defer db.events.Unsubscribe(sub)
	drain(sub) // discard the create event

	primaryKey, err := col.getPrimaryKeyFromDocIDString(ctx, docID.String())
	require.NoError(t, err)
	require.NoError(t, col.prune(ctx, primaryKey, docID))

	select {
	case msg := <-sub.Message():
		t.Fatalf("prune must not emit an update event, got %#v", msg)
	case <-time.After(100 * time.Millisecond):
		// success: no event
	}
}
```

- [ ] **Step 6: Run both tests, then gofmt + build**

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go test ./internal/db/ -run 'TestPrune_' -v && gofmt -l internal/db/document_prune.go internal/db/document_prune_test.go && go build ./...`
Expected: tests PASS; `gofmt -l` prints nothing; build succeeds.

- [ ] **Step 7: Commit**

```bash
git add internal/db/document_prune.go internal/db/document_prune_test.go
git commit -m "feat(prune): per-document physical teardown"
```

---

# Phase 2 — Collection interface methods

### Task 4: `PruneCollectionOptions` + options constructor

**Files:**
- Create: `client/options/prune.go` (or add to the existing options file that defines `DeleteDocumentsWithFilterOptions` — grep `DeleteDocumentsWithFilterOptions` under `client/options/` and mirror its file).

**Interfaces:**
- Produces: `options.PruneDocumentsWithFilterOptions` (carries `Identity immutable.Option[acpIdentity.Identity]`), `options.PruneDocuments() options.Enumerable[options.PruneDocumentsWithFilterOptions]`, and the `WithIdentity` composability used elsewhere.

- [ ] **Step 1:** Locate the delete-with-filter options definition: `grep -rn "DeleteDocumentsWithFilterOptions" client/options/`. Open that file and copy the full pattern (struct + constructor + any `SetIdentity`/`GetIdentity` glue + `Enumerable` wiring).

- [ ] **Step 2:** Create the prune analog by mirroring it verbatim, renaming `Delete`→`Prune`. Ensure `options.WithIdentity(options.PruneDocuments(), ident)` compiles the same way `options.WithIdentity(options.TruncateCollection(), ident)` does.

- [ ] **Step 3: Verify build**

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go build ./client/...`
Expected: success.

- [ ] **Step 4: Commit**

```bash
git add client/options/
git commit -m "feat(prune): add prune options type"
```

---

### Task 5: `Collection` interface methods + db implementation

> **REVISED DESIGN (2026-07-19) — supersedes the code sketched below in this task.**
> See `.plans/prune-txn-conflict-decision.md`. `PruneDocumentsWithFilter` is **two-phase**, and never holds two real store txns at once (leveldb permits only one):
>
> - **Phase A — collect.** Open a **read-only** real txn (`ensureContextTxn(ctx, c.db, true)`), run `makeSelectionPlan`, drain it into a `[]pruneTarget{docID, primaryKey}` slice, then **discard** the txn (never commit — it writes nothing, so it cannot raise `ErrTxnConflict`). Resolve each `primaryKey` here, while the read txn is live, so `prune()` never needs to.
> - **Phase B — teardown.** No real txn is live. **The caller acquires NO collection lock** (decision (a), 2026-07-19). Simply loop the targets calling `c.prune(ctx, t.primaryKey, t.docID)`; each `prune()` is self-contained — it opens its own short-lived real txn for index removal (committed before its out-of-band deletes), then its own disposable `lockTxn` for the collection lock covering that document's hard-deletes.
>   **Why not a batch lock:** lock re-entrancy keys on `txn.ID()` (`lock_set.go` `hasAnyLock`). A caller-held write-lock on a *different* txn identity would NOT be seen as re-entrant by prune's internal `lockTxn`, so prune would block on the caller's own lock and self-deadlock on the same goroutine. Do NOT wrap the loop in `ensureContextTxnShim` + `CollectionLock`.
>   **Accepted trade-off:** the collection lock is taken/released per document, so other operations may interleave between documents. That is acceptable for a best-effort local prune (each document's teardown is still individually protected).
> - The old single-txn structure below (`ensureContextTxn(..., false)` + `pruneWithFilter` iterating the plan and pruning inline + `txn.Commit()`) is **wrong** — it both deadlocks on leveldb and reproduces the SSI conflict. Do not implement it.
> - `PruneDocument` (single doc) mirrors Phase B: resolve the primaryKey in a short read-only txn that is **discarded first**, then a single `prune()` call with no caller-held collection lock.
> - Acceptance additions: an integration test for the interface path that runs on the **leveldb** backend (proves portability), plus an indexed-collection test asserting the index entry is durably gone with no conflict.

**Files:**
- Modify: `client/collection.go` (add `PruneDocument` + `PruneDocumentsWithFilter` to the `Collection` interface, near delete at :62–102)
- Modify: `internal/db/document_prune.go` (add the two exported methods + shared `pruneWithFilter`)
- Modify: `internal/db/txn_collection.go` (delegates, near :110/:156)

**Interfaces:**
- Consumes: `c.prune` (Task 3); `c.makeSelectionPlan`; `c.getPrimaryKeyFromDocIDString`; `c.db.checkNodeAccess`; `c.db.lockSet.CollectionLock`; `id.GetUncachedCollectionShortID`.
- Produces:
  - `PruneDocument(ctx, docID client.DocID, opts ...options.Enumerable[options.PruneDocumentsWithFilterOptions]) (bool, error)`
  - `PruneDocumentsWithFilter(ctx, filter any, opts ...options.Enumerable[options.PruneDocumentsWithFilterOptions]) (*client.PruneResult, error)`

- [ ] **Step 1: Write the failing interface test.** Extend `internal/db/document_prune_test.go` with a filter-path test at the interface level:

```go
func TestPruneDocumentsWithFilter_RemovesMatching(t *testing.T) {
	ctx := context.Background()
	_, col := newPruneTestCollection(t, ctx, `type User { name: String }`)
	_ = mustAddDoc(t, ctx, col, `{"name": "John"}`)
	keepID := mustAddDoc(t, ctx, col, `{"name": "Jane"}`)

	res, err := col.PruneDocumentsWithFilter(ctx, map[string]any{"name": map[string]any{"_eq": "John"}})
	require.NoError(t, err)
	require.Equal(t, int64(1), res.Count)
	require.Len(t, res.DocIDs, 1)

	// Jane remains queryable.
	require.False(t, docFullyAbsent(t, ctx, col, keepID))
}
```

- [ ] **Step 2: Run — expect fail** (`PruneDocumentsWithFilter undefined`).

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go test ./internal/db/ -run TestPruneDocumentsWithFilter -v`
Expected: FAIL (compile).

- [ ] **Step 3: Add interface declarations** to `client/collection.go` after `DeleteDocumentsWithFilter` (:102):

```go
	// PruneDocument physically removes a single document's state from the local node.
	//
	// Unlike DeleteDocument this does not write a CRDT delete and does not propagate to
	// other nodes. Returns true if a document was pruned.
	PruneDocument(
		ctx context.Context,
		docID DocID,
		opts ...options.Enumerable[options.PruneDocumentsWithFilterOptions],
	) (bool, error)

	// PruneDocumentsWithFilter physically removes all documents matching the given filter
	// from the local node, without propagating any deletion to other nodes.
	PruneDocumentsWithFilter(
		ctx context.Context,
		filter any,
		opts ...options.Enumerable[options.PruneDocumentsWithFilterOptions],
	) (*PruneResult, error)
```

- [ ] **Step 4: Implement the methods** in `internal/db/document_prune.go`. `pruneWithFilter` mirrors `deleteWithFilter` (`document_delete.go:65`) but calls `c.prune` instead of `c.applyDelete`, and acquires the collection write-lock required by the non-transactional hard-deletes:

```go
// PruneDocumentsWithFilter prunes every document matching filter from the local node.
func (c *collection) PruneDocumentsWithFilter(
	ctx context.Context,
	filter any,
	opts ...options.Enumerable[options.PruneDocumentsWithFilterOptions],
) (*client.PruneResult, error) {
	ctx, _, _ = getTxnAndSetCtxForCollection(ctx, c)

	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)
	if err := c.db.checkNodeAccess(ctx, opt.Identity, acpTypes.NodePruneCollectionPerm); err != nil {
		return nil, err
	}
	ctx = identity.WithContext(ctx, opt.Identity)

	ctx, txn, err := ensureContextTxn(ctx, c.db, false)
	if err != nil {
		return nil, err
	}
	defer txn.Discard()

	collectionShortID, err := id.GetCollectionShortID(ctx, c.Version().CollectionID)
	if err != nil {
		return nil, err
	}
	c.db.lockSet.CollectionLock(txn, collectionShortID)

	res, err := c.pruneWithFilter(ctx, filter)
	if err != nil {
		return nil, err
	}
	return res, txn.Commit()
}

func (c *collection) pruneWithFilter(ctx context.Context, filter any) (*client.PruneResult, error) {
	selectionPlan, err := c.makeSelectionPlan(ctx, filter)
	if err != nil {
		return nil, err
	}
	if err := selectionPlan.Init(); err != nil {
		return nil, err
	}
	if err := selectionPlan.Start(); err != nil {
		return nil, err
	}
	defer func() {
		if err := selectionPlan.Close(); err != nil {
			log.ErrorContextE(ctx, "Failed to close the request plan, after filter prune", err)
		}
	}()

	results := &client.PruneResult{DocIDs: make([]string, 0)}
	for {
		next, err := selectionPlan.Next()
		if err != nil {
			return nil, err
		}
		if !next {
			break
		}
		docIDStr := selectionPlan.Value().GetID()
		docID, err := client.NewDocIDFromString(docIDStr)
		if err != nil {
			return nil, err
		}
		primaryKey, err := c.getPrimaryKeyFromDocIDString(ctx, docIDStr)
		if err != nil {
			return nil, err
		}
		if primaryKey.DocShortID == 0 {
			continue // not found locally; nothing to prune
		}
		if err := c.prune(ctx, primaryKey, docID); err != nil {
			return nil, err
		}
		results.DocIDs = append(results.DocIDs, docIDStr)
	}
	results.Count = int64(len(results.DocIDs))
	return results, nil
}

// PruneDocument prunes a single document by DocID.
func (c *collection) PruneDocument(
	ctx context.Context,
	docID client.DocID,
	opts ...options.Enumerable[options.PruneDocumentsWithFilterOptions],
) (bool, error) {
	ctx, _, _ = getTxnAndSetCtxForCollection(ctx, c)

	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)
	if err := c.db.checkNodeAccess(ctx, opt.Identity, acpTypes.NodePruneCollectionPerm); err != nil {
		return false, err
	}
	ctx = identity.WithContext(ctx, opt.Identity)

	ctx, txn, err := ensureContextTxn(ctx, c.db, false)
	if err != nil {
		return false, err
	}
	defer txn.Discard()

	collectionShortID, err := id.GetCollectionShortID(ctx, c.Version().CollectionID)
	if err != nil {
		return false, err
	}
	c.db.lockSet.CollectionLock(txn, collectionShortID)

	primaryKey, err := c.getPrimaryKeyFromDocIDString(ctx, docID.String())
	if err != nil {
		return false, err
	}
	if primaryKey.DocShortID == 0 {
		return false, client.ErrDocumentNotFoundOrNotAuthorized
	}
	if err := c.prune(ctx, primaryKey, docID); err != nil {
		return false, err
	}
	return true, txn.Commit()
}
```

> Executor notes:
> - Match imports/aliases already used in `internal/db` (e.g. identity import alias — `document_delete.go` uses `identity`, `document.go` uses `iIdentity`; pick whichever the new file's other imports use and stay consistent).
> - Confirm `getTxnAndSetCtxForCollection`, `ensureContextTxn`, `utils.NewOptions`, `tracer`, `log`, `id.GetCollectionShortID`, `identity.WithContext`, `acpTypes` are the exact symbols/imports used in `document_delete.go`; copy that import block as the baseline.
> - The collection write-lock scoped to `txn` is required so the non-transactional `Unsafe()`-style deletes in the teardown are safe (same contract truncate relies on).

- [ ] **Step 5: Add `txnCollection` delegates** to `internal/db/txn_collection.go`, mirroring the delete delegates (:110/:156):

```go
func (col *txnCollection) PruneDocument(
	ctx context.Context,
	docID client.DocID,
	opts ...options.Enumerable[options.PruneDocumentsWithFilterOptions],
) (bool, error) {
	ctx, unlock := lockForTxn(ctx, col.txn)
	defer unlock()
	if col.txn.isClosed {
		return false, client.ErrTransactionNotFound
	}
	return col.inner.PruneDocument(ctx, docID, opts...)
}

func (col *txnCollection) PruneDocumentsWithFilter(
	ctx context.Context,
	filter any,
	opts ...options.Enumerable[options.PruneDocumentsWithFilterOptions],
) (*client.PruneResult, error) {
	ctx, unlock := lockForTxn(ctx, col.txn)
	defer unlock()
	if col.txn.isClosed {
		return nil, client.ErrTransactionNotFound
	}
	return col.inner.PruneDocumentsWithFilter(ctx, filter, opts...)
}
```

- [ ] **Step 6: Build to surface any other `Collection` implementers.** The `client.Collection` interface is implemented in several places (http, cbindings, js, test clients). Adding methods will break their builds until Phase 4–5. To keep this task independently green, build ONLY the db + client packages now:

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go build ./internal/db/... ./client/... && go test ./internal/db/ -run 'TestPrune' -v`
Expected: db/client build succeeds; prune tests PASS.

> `go build ./...` will FAIL here because http/cbindings/js/test-client `Collection` implementations don't yet have the methods. That is expected and resolved in Phases 4–5. Note this in the commit body.

- [ ] **Step 7: gofmt + commit**

Run: `gofmt -l internal/db/document_prune.go internal/db/txn_collection.go client/collection.go`
```bash
git add internal/db/document_prune.go internal/db/txn_collection.go client/collection.go
git commit -m "feat(prune): collection PruneDocument and PruneDocumentsWithFilter

Interface implementers in http/cbindings/js/test-clients are added in later
commits; ./... build is intentionally red until then."
```

---

# Phase 3 — GraphQL `prune_<T>` mutation

### Task 6: Request + mapper enums and parser

**Files:**
- Modify: `client/request/mutation.go:16` (add `PruneObjects`)
- Modify: `internal/planner/mapper/mutation.go:15` (add `PruneObjects`)
- Modify: `internal/request/graphql/parser/mutation.go:82` (add `case "prune"`) + new `parsePruneMutationArgs`

**Interfaces:**
- Produces: `request.PruneObjects`, `mapper.PruneObjects` (must share the same ordinal position relative to their siblings so `MutationType(mutationRequest.Type)` cast stays correct); `parsePruneMutationArgs(mut *request.ObjectMutation, args map[string]any)`.

> **Ordinal-consistency constraint:** `mapper.go:1510` casts `Type: MutationType(mutationRequest.Type)`. The `request` and `mapper` iotas MUST keep identical ordering. Append `PruneObjects` at the SAME position in BOTH iotas (e.g. after `UpsertObjects` in both).

- [ ] **Step 1:** Add `PruneObjects` as the last entry of the `request` iota (`client/request/mutation.go`, after `UpsertObjects`):

```go
	UpsertObjects
	PruneObjects
```

- [ ] **Step 2:** Add `PruneObjects` as the last entry of the `mapper` iota (`internal/planner/mapper/mutation.go`, after `UpsertObjects`):

```go
	UpsertObjects
	PruneObjects
```

- [ ] **Step 3:** Add the parser case in `parseMutation`'s switch (`internal/request/graphql/parser/mutation.go:82`), after the `upsert` case:

```go
	case "prune":
		mut.Type = request.PruneObjects
		parsePruneMutationArgs(mut, arguments)
```

- [ ] **Step 4:** Add `parsePruneMutationArgs` (clone of `parseDeleteMutationArgs` at :154 — reads docIDs + filter):

```go
func parsePruneMutationArgs(mut *request.ObjectMutation, args map[string]any) {
	for name, value := range args {
		switch name {
		case request.DocIDArgName:
			v, ok := value.([]any)
			if !ok {
				continue
			}
			docIDs := make([]string, len(v))
			for i, v := range v {
				docIDs[i] = v.(string)
			}
			mut.DocIDs = immutable.Some(docIDs)

		case request.FilterClause:
			if v, ok := value.(map[string]any); ok {
				mut.Filter = immutable.Some(request.Filter{Conditions: v})
			}
		}
	}
}
```

- [ ] **Step 5: Verify build**

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go build ./client/... ./internal/planner/... ./internal/request/...`
Expected: success.

- [ ] **Step 6: Commit**

```bash
git add client/request/mutation.go internal/planner/mapper/mutation.go internal/request/graphql/parser/mutation.go
git commit -m "feat(prune): parse prune_<T> mutations into PruneObjects"
```

---

### Task 7: Schema field + descriptions

**Files:**
- Modify: `internal/request/graphql/schema/descriptions.go` (add prune descriptions near :164)
- Modify: `internal/request/graphql/schema/generate.go:1270` (add `prune` field + include in return slice)

**Interfaces:**
- Produces: a `prune_<T>` mutation field exposing `docID` (list of ID) + `filter` args, returning `[<T>]`.

- [ ] **Step 1:** Add descriptions to `descriptions.go` (near the delete descriptions ~:164):

```go
	pruneDocumentsDescription string = `
Prunes documents in this collection matching any provided criteria, physically
 removing them from the local node only. Pruning does not propagate to other
 nodes and does not delete the document from the network's perspective.
`
	pruneFilterArgDescription string = `
An optional filter for this prune that will limit the prune to documents
 matching the given criteria.
`
	pruneIDsArgDescription string = `
An optional set of docID values that will limit the prune to documents with a
 matching docID.
`
```

- [ ] **Step 2:** Add the `prune` field in `GenerateMutationInputForGQLType` (`generate.go`, alongside `delete` ~:1270) and include it in the return slice:

```go
	prune := &gql.Field{
		Name:        "prune_" + obj.Name(),
		Description: pruneDocumentsDescription,
		Type:        gql.NewList(obj),
		Args: gql.FieldConfigArgument{
			request.DocIDArgName: schemaTypes.NewArgConfig(gql.NewList(gql.NewNonNull(gql.ID)), pruneIDsArgDescription),
			"filter":             schemaTypes.NewArgConfig(filterInput, pruneFilterArgDescription),
		},
	}
```

Change the return (`generate.go:1291`) from:

```go
	return []*gql.Field{add, update, delete, upsert}, nil
```
to:
```go
	return []*gql.Field{add, update, delete, upsert, prune}, nil
```

- [ ] **Step 3: Verify build**

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go build ./internal/request/...`
Expected: success.

- [ ] **Step 4: Commit**

```bash
git add internal/request/graphql/schema/descriptions.go internal/request/graphql/schema/generate.go
git commit -m "feat(prune): expose prune_<T> mutation field in schema"
```

---

### Task 8: Planner `pruneNode`

**Files:**
- Create: `internal/planner/prune.go`
- Modify: `internal/planner/planner.go:138` (dispatch `mapper.PruneObjects`)

**Interfaces:**
- Consumes: `n.collection.PruneDocument(ctx, docID, opts...)`; `p.Select(&parsed.Select)`; `options.WithIdentity(options.PruneDocuments(), p.identity)`.
- Produces: `func (p *Planner) PruneDocs(parsed *mapper.Mutation) (planNode, error)`; `pruneNode` type.

- [ ] **Step 1:** Add dispatch to `newObjectMutationPlan` (`planner.go`, after the `UpsertObjects` case):

```go
	case mapper.PruneObjects:
		return p.PruneDocs(stmt)
```

- [ ] **Step 2:** Create `internal/planner/prune.go` by cloning `delete.go` and swapping the per-doc call from `DeleteDocument` (soft, propagating) to `PruneDocument` (local hard-delete). Full file:

```go
// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package planner

import (
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/planner/mapper"
)

type pruneNode struct {
	documentIterator
	docMapper

	p *Planner

	collection client.Collection
	source     planNode

	filter *mapper.Filter
	docIDs []string

	execInfo pruneExecInfo
}

type pruneExecInfo struct {
	iterations uint64
}

func (n *pruneNode) Next() (bool, error) {
	n.execInfo.iterations++

	next, err := n.source.Next()
	if err != nil {
		return false, err
	}
	if !next {
		return false, nil
	}

	n.currentValue = n.source.Value()
	docID, err := client.NewDocIDFromString(n.currentValue.GetID())
	if err != nil {
		return false, err
	}
	pruneOpts := options.WithIdentity(options.PruneDocuments(), n.p.identity)
	_, err = n.collection.PruneDocument(n.p.ctx, docID, pruneOpts)
	if err != nil {
		return false, err
	}

	n.currentValue.Status = client.Deleted
	n.documentMapping.TrySetFirstOfName(&n.currentValue, request.DeletedFieldName, true)

	return true, nil
}

func (n *pruneNode) Prefixes(prefixes []keys.Walkable) { n.source.Prefixes(prefixes) }
func (n *pruneNode) Kind() string                      { return "pruneNode" }
func (n *pruneNode) Init() error                       { return n.source.Init() }
func (n *pruneNode) Start() error                      { return n.source.Start() }
func (n *pruneNode) Close() error                      { return n.source.Close() }
func (n *pruneNode) Source() planNode                  { return n.source }

func (n *pruneNode) simpleExplain() (map[string]any, error) {
	simpleExplainMap := map[string]any{}
	simpleExplainMap[request.DocIDArgName] = n.docIDs
	if n.filter == nil {
		simpleExplainMap[filterLabel] = nil
	} else {
		simpleExplainMap[filterLabel] = n.filter.ToMap(n.documentMapping)
	}
	return simpleExplainMap, nil
}

func (n *pruneNode) Explain(explainType request.ExplainType) (map[string]any, error) {
	switch explainType {
	case request.SimpleExplain:
		return n.simpleExplain()
	case request.ExecuteExplain:
		return map[string]any{"iterations": n.execInfo.iterations}, nil
	default:
		return nil, ErrUnknownExplainRequestType
	}
}

func (p *Planner) PruneDocs(parsed *mapper.Mutation) (planNode, error) {
	col, err := p.db.GetCollectionByName(
		p.ctx,
		parsed.Name,
		options.WithIdentity(options.GetCollectionByName(), p.identity),
	)
	if err != nil {
		return nil, err
	}

	slctNode, err := p.Select(&parsed.Select)
	if err != nil {
		return nil, err
	}

	return &pruneNode{
		p:          p,
		filter:     parsed.Filter,
		docIDs:     parsed.DocIDs.Value(),
		collection: col,
		source:     slctNode,
		docMapper:  docMapper{parsed.DocumentMapping},
	}, nil
}
```

> `PruneDocument` on `client.Collection` accepts `options.Enumerable[options.PruneDocumentsWithFilterOptions]`; `options.PruneDocuments()` must return that enumerable (Task 4). If the node needs a distinct single-doc options type, reconcile by having Task 4 expose one constructor usable in both the node and the filter method (mirror how delete reuses `options.DeleteDocument()` vs the filter options — check `delete.go:56` uses `options.DeleteDocument()`, a DIFFERENT options type from the filter path; if you prefer exact symmetry, add `options.PruneDocument()` too and widen `PruneDocument`'s signature accordingly). Keep ONE options type if simpler; adjust the interface signature in Task 5 to match whatever Task 4 provides. Ensure consistency across Tasks 4/5/8 before building.

- [ ] **Step 3: Verify build**

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go build ./internal/planner/... ./internal/db/... ./client/...`
Expected: success.

- [ ] **Step 4: Commit**

```bash
git add internal/planner/prune.go internal/planner/planner.go
git commit -m "feat(prune): planner pruneNode drives per-doc prune"
```

---

### Task 9: GraphQL mutation integration tests

**Files:**
- Create: `tests/integration/mutation/prune/simple_test.go`
- Create: `tests/integration/mutation/prune/with_filter_test.go`
- Create: `tests/integration/mutation/prune/with_ids_test.go`

**Interfaces:**
- Consumes: `testUtils.TestCase`, `action.AddCollection`, `action.AddDoc`, `action.Request` (see `tests/action/request.go:40`).

> Mutation results: `prune_<T>` returns the pruned docs' selected fields (the node sets `currentValue` from the source before pruning), so a `{ name }` selection returns the pruned docs' names — mirror the delete `with_filter` assertions exactly (`tests/integration/mutation/delete/with_filter_test.go`).

- [ ] **Step 1: Write the filter test** `tests/integration/mutation/prune/with_filter_test.go`:

```go
package prune

import (
	"testing"

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

func TestMutationPrune_WithFilter(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{SDL: `type User { name: String }`},
			&action.AddDoc{Doc: `{"name": "Shahzad"}`},
			&action.AddDoc{Doc: `{"name": "John"}`},
			&action.Request{
				Request: `mutation {
					prune_User(filter: {name: {_eq: "Shahzad"}}) {
						name
					}
				}`,
				Results: map[string]any{
					"prune_User": []map[string]any{
						{"name": "Shahzad"},
					},
				},
			},
			// Confirm the pruned doc is gone and the other remains.
			&action.Request{
				Request: `query { User { name } }`,
				Results: map[string]any{
					"User": []map[string]any{
						{"name": "John"},
					},
				},
			},
		},
	}
	testUtils.ExecuteTestCase(t, test)
}
```

- [ ] **Step 2: Write `simple_test.go`** (prune with no criteria prunes all — mirror delete `simple_test.go` semantics; confirm empty-filter behavior against the delete description "if no criteria are provided all documents ... deleted") and **`with_ids_test.go`** (prune a specific `docID: [...]` set). Use the delete equivalents (`tests/integration/mutation/delete/simple_test.go`, `with_ids_test.go`) as exact templates, renaming `delete_`→`prune_`.

- [ ] **Step 3: Run the prune mutation tests**

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go test ./tests/integration/mutation/prune/... -v`
Expected: PASS (all).

- [ ] **Step 4: Commit**

```bash
git add tests/integration/mutation/prune/
git commit -m "test(prune): GraphQL prune_<T> mutation integration tests"
```

---

# Phase 4 — Interface bindings (CLI + HTTP)

### Task 10: `tests/action.Prune` harness action + interface integration test

**Files:**
- Create: `tests/action/prune.go`
- Create: `tests/integration/collection/prune/simple_test.go`

**Interfaces:**
- Produces: `action.Prune{CollectionIndex int; Filter any; DocIDs []string; Identity immutable.Option[state.Identity]; ExpectedError string; TransactionID immutable.Option[int]; NodeID immutable.Option[int]}` invoking `collection.PruneDocumentsWithFilter`.

- [ ] **Step 1:** Create `tests/action/prune.go` by cloning `tests/action/truncate.go` and swapping the executed call. Add a `Filter any` field; `Execute()` calls `collection.PruneDocumentsWithFilter(a.s.Ctx, a.Filter, opts)` (opts built from identity via `options.PruneDocuments()`):

```go
package action

import (
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/tests/state"
	"github.com/sourcenetwork/immutable"
)

type Prune struct {
	stateful

	NodeID          immutable.Option[int]
	Identity        immutable.Option[state.Identity]
	CollectionIndex int
	// Filter selects which documents to prune (map[string]any or a filter string).
	Filter any
	ExpectedError string
	TransactionID immutable.Option[int]
}

var _ Action = (*Prune)(nil)
var _ Stateful = (*Prune)(nil)

func (a *Prune) Execute() {
	hadTxn := a.TransactionID.HasValue()
	nodeIDs, nodes := getNodesWithIDs(a.NodeID, a.s.Nodes)
	for index, node := range nodes {
		var txn client.Txn
		txnOption := immutable.None[client.Txn]()
		if hadTxn {
			var err error
			txn, err = a.s.GetTransaction(node, a.TransactionID)
			require.NoError(a.s.T, err)
			txnOption = immutable.Some(txn)
		}

		nodeID := nodeIDs[index]
		collections := MustGetCanonicallyOrderedCollections(a.s, node, txnOption)
		collection := collections[a.CollectionIndex]

		opts := options.PruneDocuments()
		identOption := getIdentityForRequestSpecificToNode(a.s, a.Identity, nodeID)
		if identOption.HasValue() {
			opts.SetIdentity(identOption.Value())
		}
		_, err := collection.PruneDocumentsWithFilter(a.s.Ctx, a.Filter, opts)

		expectedErrorRaised := assertError(a.s.T, err, a.ExpectedError)
		assertExpectedErrorRaised(a.s.T, a.ExpectedError, expectedErrorRaised)
	}
}
```

> If `options.PruneDocuments()` returns an enumerable without a `SetIdentity` method, mirror exactly how `tests/action/truncate.go` sets identity on `options.TruncateCollection()` — copy that idiom.

- [ ] **Step 2:** Create `tests/integration/collection/prune/simple_test.go` (mirror `tests/integration/collection/truncate/simple_test.go`) exercising the interface path:

```go
package prune

import (
	"testing"

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

func TestPruneCollection_WithFilter(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{SDL: `type Users { name: String }`},
			&action.CreateDoc{CollectionID: 0, Doc: `{"name": "John"}`},
			&action.Prune{
				CollectionIndex: 0,
				Filter:          map[string]any{"name": map[string]any{"_eq": "John"}},
			},
			&action.Request{
				Request: `query { Users { name } }`,
				Results: map[string]any{"Users": []map[string]any{}},
			},
		},
	}
	testUtils.ExecuteTestCase(t, test)
}
```

> Confirm the exact add-doc action name used by the collection test suite (`action.CreateDoc` vs `action.AddDoc`) by checking a sibling test in `tests/integration/collection/`.

- [ ] **Step 3: Run**

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go test ./tests/integration/collection/prune/... -v`
Expected: PASS.

- [ ] **Step 4: Commit**

```bash
git add tests/action/prune.go tests/integration/collection/prune/
git commit -m "test(prune): interface-path prune action and integration test"
```

---

### Task 11: HTTP handler + client

**Files:**
- Modify: `http/handler_collection.go` (add `Prune` handler + OpenAPI op + route, near truncate at :235/:499/:521)
- Modify: `http/client_collection.go` (add `Prune` method near :203)

**Interfaces:**
- Produces: HTTP route `POST /collections/{name}/prune` (body: `{filter?, docIDs?}`) returning `PruneResult`; `http.Collection.PruneDocument`/`PruneDocumentsWithFilter` implementing the interface.

> Truncate takes no filter so it uses `DELETE /collections/{name}/truncate` with no body. Prune carries a filter → use `POST` with a JSON body `{ "filter": ..., "docIDs": [...] }`. Check `http/handler_collection.go` for how other filter-carrying collection endpoints (e.g. delete-with-filter, if present) accept bodies, and mirror the request-decoding idiom. If no such precedent exists, decode with the same `json.NewDecoder(req.Body)` pattern used by create/update handlers in the same file.

- [ ] **Step 1:** Add `PruneDocument` + `PruneDocumentsWithFilter` to `http.Collection` in `http/client_collection.go`. `PruneDocumentsWithFilter` POSTs the filter to the new route and decodes a `client.PruneResult`. `PruneDocument` may be implemented by delegating to the filter method with a docID filter, OR its own path; simplest is a docID-scoped route. Mirror `http/client_collection.go` create/delete-with-filter methods for body encoding + `c.http.request`.

- [ ] **Step 2:** Add the `Prune` handler + route registration in `http/handler_collection.go` mirroring the `Truncate` handler (:235) and route block (:521), but reading the filter/docIDs from the request body and writing the `PruneResult` as JSON via `responseJSON`.

- [ ] **Step 3: Build http**

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go build ./http/...`
Expected: success (http.Collection now satisfies the interface).

- [ ] **Step 4: Commit**

```bash
git add http/handler_collection.go http/client_collection.go
git commit -m "feat(prune): HTTP prune endpoint and client"
```

---

### Task 12: CLI command

**Files:**
- Create: `cli/collection_prune.go`
- Modify: `cli/cli.go:150` (register `MakeCollectionPruneCommand`)

**Interfaces:**
- Produces: `client collection prune --filter '<json>'` (and/or `--docID`) command calling `col.PruneDocumentsWithFilter`.

- [ ] **Step 1:** Create `cli/collection_prune.go` mirroring `cli/collection_truncate.go` but adding a `--filter` string flag (and optional `--docID` repeated flag), passing the filter to `col.PruneDocumentsWithFilter`. Check an existing filter-accepting CLI command (e.g. a delete or query command under `cli/`) for the exact `--filter` flag idiom and reuse it.

- [ ] **Step 2:** Register in `cli/cli.go` `collection.AddCommand(...)` block (:150):

```go
		MakeCollectionPruneCommand(ctx),
```

- [ ] **Step 3: Build + smoke test**

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go build ./cli/... && go run ./cmd/defradb client collection prune --help`
Expected: build succeeds; help text prints for the prune command.

- [ ] **Step 4: Commit**

```bash
git add cli/collection_prune.go cli/cli.go
git commit -m "feat(prune): client collection prune CLI command"
```

---

# Phase 5 — Remaining bindings (cbindings, js, test clients)

### Task 13: cbindings

**Files:**
- Create: `cbindings/collection_prune.go`
- Modify: `cbindings/wrapper_collection.go` (extern decl near :25 + `Prune*` wrapper methods near :296)

- [ ] **Step 1:** Create `cbindings/collection_prune.go` with `//export PruneCollection` (and, if needed, a filter-carrying variant) mirroring `cbindings/collection_truncate.go`. Since prune carries a filter, thread the filter string through the C struct the same way other filter-carrying cbindings calls do (check `cbindings/` for an existing filter param; if none, add a `filter *C.char` argument).
- [ ] **Step 2:** Add the extern declaration + `Prune*` wrapper methods in `cbindings/wrapper_collection.go` mirroring the truncate wrapper (:25/:296), implementing the `client.Collection` prune methods.
- [ ] **Step 3: Build (cbindings has build tags — match how the repo builds them).**

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go build ./cbindings/...` (add the build tag used by the package if `go build` skips it — check the file header `//go:build` directives).
Expected: success.

- [ ] **Step 4: Commit**

```bash
git add cbindings/collection_prune.go cbindings/wrapper_collection.go
git commit -m "feat(prune): cbindings prune support"
```

---

### Task 14: js/wasm binding

**Files:**
- Modify: `js/client_collection.go` (method-map entry near :53 + `prune` method near :159)

- [ ] **Step 1:** Add `"prune": goji.Async(c.prune),` to the method map (:53) and a `prune` method mirroring `truncate` (:159), decoding a filter argument and calling `c.col.PruneDocumentsWithFilter`.
- [ ] **Step 2: Build js (wasm target).**

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && GOOS=js GOARCH=wasm go build ./js/...`
Expected: success.

- [ ] **Step 3: Commit**

```bash
git add js/client_collection.go
git commit -m "feat(prune): js/wasm prune binding"
```

---

### Task 15: Test-client wrappers + full build green

**Files:**
- Modify: `tests/clients/cli/wrapper_collection.go` (add `Prune*` near :227)
- Modify: `tests/clients/js/wrapper_collection.go` (add `Prune*` near :152)

- [ ] **Step 1:** Add `PruneDocument` + `PruneDocumentsWithFilter` to both test-client wrappers, mirroring their `Truncate` methods so the `client.Collection` interface is satisfied by the test clients (CLI wrapper shells out to `client collection prune`; js wrapper calls the `prune` method).

- [ ] **Step 2: Full build + full prune test sweep — the whole tree must now be green.**

Run:
```bash
cd /Users/edjroz/Repos/defradb-doc-pruning && go build ./... && \
go test ./internal/db/ -run TestPrune -v && \
go test ./tests/integration/mutation/prune/... ./tests/integration/collection/prune/... -v
```
Expected: `go build ./...` succeeds (the Phase 2 red is now resolved); all prune tests PASS.

- [ ] **Step 3: Run the full lint + targeted regression (truncate + delete unaffected).**

Run:
```bash
cd /Users/edjroz/Repos/defradb-doc-pruning && gofmt -l . | grep -v vendor && \
go test ./tests/integration/collection/truncate/... ./tests/integration/mutation/delete/... 
```
Expected: `gofmt -l` prints nothing; truncate + delete suites still PASS.

- [ ] **Step 4: Commit**

```bash
git add tests/clients/cli/wrapper_collection.go tests/clients/js/wrapper_collection.go
git commit -m "feat(prune): test-client prune wrappers; ./... build green"
```

---

# Phase 6 — Coverage, docs, and the re-sync caveat

### Task 16: Index-cleanup + SE-limitation + re-sync caveat tests

**Files:**
- Create: `tests/integration/collection/prune/index_test.go`
- Create: `tests/integration/collection/prune/resync_caveat_test.go`

- [ ] **Step 1: Index-cleanup test.** Create a collection with an indexed field, add docs, prune one via filter, and assert (a) the pruned doc no longer appears in an index-backed query and (b) a non-pruned doc with an adjacent indexed value still resolves through the index. Mirror `tests/integration/collection/truncate/index_filter_test.go` for the index SDL/query idiom.

- [ ] **Step 2: Re-sync caveat test.** Two nodes, both subscribed to the collection; a doc synced to both; prune it on node A; then trigger a merge from node B and assert the doc REAPPEARS on node A. This documents best-effort semantics as intended behavior. Model the P2P two-node setup on an existing `tests/integration/.../p2p` test (grep for `action.ConnectPeers`/`SubscribeToCollection` idioms). Name the test `TestPrune_SubscribedDocResyncsFromPeer` and add a top-of-file comment stating this is intended best-effort behavior, not a bug.

> If a full two-node P2P assertion proves too heavy for this task's budget, downgrade to a documented db-layer test asserting only that prune leaves no local suppression marker (i.e. re-adding the same doc via merge would not be blocked), and record the P2P scenario as a follow-up in the solution writeup. Do NOT silently omit the caveat — it must be captured somewhere.

- [ ] **Step 3: Run**

Run: `cd /Users/edjroz/Repos/defradb-doc-pruning && go test ./tests/integration/collection/prune/... -run 'Index|Resync' -v`
Expected: PASS.

- [ ] **Step 4: Commit**

```bash
git add tests/integration/collection/prune/index_test.go tests/integration/collection/prune/resync_caveat_test.go
git commit -m "test(prune): index cleanup and re-sync caveat coverage"
```

---

### Task 17: GoDoc, doc.go note, and solution writeup

**Files:**
- Modify: `client/collection.go` (ensure the `PruneDocument`/`PruneDocumentsWithFilter` GoDoc clearly states local-only + no propagation + SE limitation)
- Modify: `internal/db/document_prune.go` (package/file-level comment summarizing the teardown ordering + non-propagation invariant)
- Create: `.plans/doc-pruning-solution.md` (untracked writeup: bug/feature, fix, decisions, risks, verification)

- [ ] **Step 1:** Expand the interface GoDoc to explicitly document: local-only, non-propagating, node-level permission, best-effort re-sync caveat, and the **SE-key limitation** (pruning a doc in a collection with encrypted search indexes leaves orphaned SE entries — out of scope for v1).

- [ ] **Step 2:** Add the file-level doc comment to `document_prune.go` capturing the teardown order and the "no CRDT delta / no event" invariant (the reviewer's quick orientation).

- [ ] **Step 3:** Write `.plans/doc-pruning-solution.md` covering: what prune is and why (issue #5047), the delete-vs-truncate distinction, the composed-primitives approach, decisions (best-effort, both surfaces, node perm, SE out-of-scope), risks (re-sync, SE orphans, prefix-boundary), and the verification matrix (which tests cover which keyspace + no-propagation + regression).

- [ ] **Step 4:** Full lint + build + prune suite one final time:

Run:
```bash
cd /Users/edjroz/Repos/defradb-doc-pruning && gofmt -l . | grep -v vendor && go build ./... && \
go test ./internal/db/ -run TestPrune ./tests/integration/mutation/prune/... ./tests/integration/collection/prune/... 
```
Expected: clean gofmt, build ok, all prune tests PASS.

- [ ] **Step 5: Commit** (docs only; the `.plans/` writeup stays untracked per workflow — do NOT git add it):

```bash
git add client/collection.go internal/db/document_prune.go
git commit -m "docs(prune): document local-only semantics and SE limitation"
```

---

## Verification matrix (self-check)

| Spec requirement | Task(s) |
|---|---|
| Local-only physical teardown (no CRDT delta / no event) | 3 (incl. `TestPrune_EmitsNoUpdateEvent`) |
| Filter selection | 5, 9 |
| docID selection | 6, 9 |
| GraphQL `prune_<T>` surface | 6, 7, 8, 9 |
| Interface surface (`Collection.Prune*`) | 5, 10 |
| CLI | 12 |
| HTTP | 11 |
| cbindings / js / test-clients | 13, 14, 15 |
| Node-level permission | 1, 5 |
| Index cleanup (per-doc) | 3, 16 |
| Prefix-boundary safety (sibling survives) | 3 |
| Re-sync caveat documented + tested | 16 |
| SE limitation documented | 17 |
| Truncate/delete regression intact | 15 |
| GoDoc + solution writeup | 17 |

## Deferred / out of scope (YAGNI)

- SE (search-encryption) per-doc key removal.
- Re-sync suppression (pruned marker / unsubscribe on prune).
- Per-document ACP enforcement.
- Action-status tracking for prune (truncate has it for long-running resumability; prune relies on the collection write-lock only). Revisit if large-filter prunes need progress/resumability.
