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
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv"
	"github.com/sourcenetwork/corekv/leveldb"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/event"
	"github.com/sourcenetwork/defradb/internal/datastore"
	acpDB "github.com/sourcenetwork/defradb/internal/db/acp"
	"github.com/sourcenetwork/defradb/internal/keys"
)

// prune must physically remove ALL local state for the targeted document and
// nothing for its siblings, and must not emit any propagating delete.
func TestPrune_RemovesTargetDocKeepsSibling(t *testing.T) {
	ctx := context.Background()
	db, col := newPruneTestCollection(t, ctx, `type User { name: String }`)

	targetID := mustAddDoc(t, ctx, col, `{"name": "John"}`)
	siblingID := mustAddDoc(t, ctx, col, `{"name": "Jane"}`)

	// Resolve short-IDs via a short-lived read-only txn: getPrimaryKeyFromDocIDString
	// resolves them via id.GetCollectionShortID/id.GetDocShortID, which require a
	// txn to be present on the context (datastore.CtxMustGetTxn).
	pruneCtx, txn, err := ensureContextTxn(ctx, db, true)
	require.NoError(t, err)

	primaryKey, err := col.getPrimaryKeyFromDocIDString(pruneCtx, targetID.String())
	require.NoError(t, err)
	require.NotZero(t, primaryKey.DocShortID)

	siblingPrimaryKey, err := col.getPrimaryKeyFromDocIDString(pruneCtx, siblingID.String())
	require.NoError(t, err)
	require.NotZero(t, siblingPrimaryKey.DocShortID)

	// Capture each doc's DAG block CIDs before prune, via the same
	// HeadstoreDocKey prefix that hardDeleteDocumentBlocks
	// (internal/db/collection_truncate.go) iterates when hard-deleting blocks.
	// This lets us prove the blockstore itself is cleaned up (not just the
	// headstore keys that index it), and that the sibling's blocks survive.
	targetCIDs := docBlockCIDs(t, ctx, db, primaryKey.DocShortID)
	require.NotEmpty(t, targetCIDs, "target doc must have at least one DAG block")
	siblingCIDs := docBlockCIDs(t, ctx, db, siblingPrimaryKey.DocShortID)
	require.NotEmpty(t, siblingCIDs, "sibling doc must have at least one DAG block")

	// The selection/read txn must be discarded before calling prune: prune owns
	// its own dedicated index transaction internally and must be called with no
	// other txn live on ctx (leveldb permits only one open txn store-wide).
	txn.Discard()

	err = col.prune(ctx, primaryKey, targetID)
	require.NoError(t, err)

	// The hard-deletes inside prune bypass the txn and write straight to the
	// root stores, so a fresh read (rather than the txn used to drive prune,
	// whose snapshot predates the hard-deletes) is required to observe them.
	readCtx, readTxn, err := ensureContextTxn(ctx, db, true)
	require.NoError(t, err)
	defer readTxn.Discard()

	// Target doc is gone from every keyspace.
	require.True(t, docFullyAbsent(t, readCtx, col, targetID),
		"pruned doc must have no datastore/headstore/block keys remaining")

	// Sibling is untouched and still queryable.
	require.False(t, docFullyAbsent(t, readCtx, col, siblingID),
		"sibling doc must survive an adjacent prune")

	// Blockstore assertions: the target doc's blocks must be physically gone
	// (guards against orphaned block bytes surviving a cleared headstore key),
	// while the sibling's blocks must remain present (guards against
	// over-deletion of blocks that are not exclusively owned by the target).
	blockstore := datastore.NewMultistore(db.rootstore, db.lockSet, db.blockStoreChunkSize).Blockstore()
	for _, c := range targetCIDs {
		has, err := blockstore.Has(ctx, c)
		require.NoError(t, err)
		require.False(t, has, "pruned doc's block %s must be removed from the blockstore", c)
	}
	for _, c := range siblingCIDs {
		has, err := blockstore.Has(ctx, c)
		require.NoError(t, err)
		require.True(t, has, "sibling doc's block %s must survive an adjacent prune", c)
	}
}

// prune must not enqueue any update event: it is a local-only physical
// teardown and must never propagate to peers.
func TestPrune_EmitsNoUpdateEvent(t *testing.T) {
	ctx := context.Background()
	db, col := newPruneTestCollection(t, ctx, `type User { name: String }`)
	docID := mustAddDoc(t, ctx, col, `{"name": "John"}`)

	sub, err := db.events.Subscribe(event.UpdateName)
	require.NoError(t, err)
	defer db.events.Unsubscribe(sub)
	drain(sub) // discard the create event

	pruneCtx, txn, err := ensureContextTxn(ctx, db, true)
	require.NoError(t, err)

	primaryKey, err := col.getPrimaryKeyFromDocIDString(pruneCtx, docID.String())
	require.NoError(t, err)
	txn.Discard()

	require.NoError(t, col.prune(ctx, primaryKey, docID))

	select {
	case msg := <-sub.Message():
		t.Fatalf("prune must not emit an update event, got %#v", msg)
	case <-time.After(100 * time.Millisecond):
		// success: no event
	}
}

// prune must durably remove a pruned document's secondary-index entries. It
// must own its own dedicated writable txn for index removal and commit it
// before the out-of-band value-key deletes (see
// .plans/prune-txn-conflict-decision.md) - otherwise the caller's later
// commit of an overlapping txn raises Badger SSI ErrTxnConflict and leaves
// the index entry orphaned. prune must therefore be callable with no other
// txn live on ctx.
func TestPrune_RemovesIndexEntryDurably(t *testing.T) {
	ctx := context.Background()
	db, col := newPruneTestCollection(t, ctx, `type User { name: String }`)

	indexDesc, err := col.NewIndex(ctx, client.NewIndexRequest{
		Fields: []client.IndexedFieldDescription{{Name: "name"}},
	})
	require.NoError(t, err)

	targetID := mustAddDoc(t, ctx, col, `{"name": "John"}`)
	siblingID := mustAddDoc(t, ctx, col, `{"name": "Jane"}`)

	// Resolve the short-IDs under a short-lived read-only txn, then discard it
	// before calling prune: prune owns its own index txn and must be called
	// with no other txn live on ctx.
	selectCtx, selectTxn, err := ensureContextTxn(ctx, db, true)
	require.NoError(t, err)

	primaryKey, err := col.getPrimaryKeyFromDocIDString(selectCtx, targetID.String())
	require.NoError(t, err)
	require.NotZero(t, primaryKey.DocShortID)

	require.Equal(t, 2, countIndexEntries(t, selectCtx, db, primaryKey.CollectionShortID, indexDesc.ID),
		"sanity check: both docs must be indexed before prune")

	selectTxn.Discard()

	err = col.prune(ctx, primaryKey, targetID)
	require.NoError(t, err, "prune must not surface a transaction conflict")

	// Fresh, independent read (a new txn, not the selection txn's stale
	// snapshot): proves the index entry was durably removed, not merely
	// invisible through the txn that drove the prune.
	readCtx, readTxn, err := ensureContextTxn(ctx, db, true)
	require.NoError(t, err)
	defer readTxn.Discard()

	require.Equal(t, 1, countIndexEntries(t, readCtx, db, primaryKey.CollectionShortID, indexDesc.ID),
		"pruned doc's secondary-index entry must be durably removed")

	require.True(t, docFullyAbsent(t, readCtx, col, targetID),
		"pruned doc must have no datastore/headstore/block keys remaining")
	require.False(t, docFullyAbsent(t, readCtx, col, siblingID),
		"sibling doc must survive an adjacent prune, index entry included")
}

// PruneDocumentsWithFilter must physically tear down every document matching the
// filter, and leave a non-matching sibling fully intact and queryable. It exercises
// the interface-level two-phase implementation (collect under a discarded read-only
// txn, then teardown with no txn/lock held across the loop) described in
// .plans/prune-txn-conflict-decision.md.
func TestPruneDocumentsWithFilter_RemovesMatching(t *testing.T) {
	ctx := context.Background()
	db, col := newPruneTestCollection(t, ctx, `type User { name: String }`)
	_ = mustAddDoc(t, ctx, col, `{"name": "John"}`)
	keepID := mustAddDoc(t, ctx, col, `{"name": "Jane"}`)

	res, err := col.PruneDocumentsWithFilter(ctx, map[string]any{"name": map[string]any{"_eq": "John"}})
	require.NoError(t, err)
	require.Equal(t, int64(1), res.Count)
	require.Len(t, res.DocIDs, 1)

	// Jane remains queryable (i.e. not torn down). docFullyAbsent needs a txn on ctx
	// (it resolves the docID's short-ID mapping), hence the fresh read-only txn.
	readCtx, readTxn, err := ensureContextTxn(ctx, db, true)
	require.NoError(t, err)
	defer readTxn.Discard()
	require.False(t, docFullyAbsent(t, readCtx, col, keepID))
}

// A filter matching no documents must succeed with an empty, non-nil result rather
// than erroring.
func TestPruneDocumentsWithFilter_NoMatch_ReturnsEmptyResult(t *testing.T) {
	ctx := context.Background()
	db, col := newPruneTestCollection(t, ctx, `type User { name: String }`)
	keepID := mustAddDoc(t, ctx, col, `{"name": "Jane"}`)

	res, err := col.PruneDocumentsWithFilter(ctx, map[string]any{"name": map[string]any{"_eq": "NoSuchName"}})
	require.NoError(t, err)
	require.Equal(t, int64(0), res.Count)
	require.Empty(t, res.DocIDs)

	readCtx, readTxn, err := ensureContextTxn(ctx, db, true)
	require.NoError(t, err)
	defer readTxn.Discard()
	require.False(t, docFullyAbsent(t, readCtx, col, keepID))
}

// PruneDocument on a docID that does not exist locally must return a not-found error
// rather than panicking (getPrimaryKeyFromDocIDString returns a zero DocShortID, not
// an error, for an absent doc - see internal/db/document.go).
func TestPruneDocument_MissingDocID_ReturnsNotFound(t *testing.T) {
	ctx := context.Background()
	_, col := newPruneTestCollection(t, ctx, `type User { name: String }`)

	missingDoc, err := client.NewDocFromJSON(ctx, []byte(`{"name": "Ghost"}`), col.Version())
	require.NoError(t, err)

	ok, err := col.PruneDocument(ctx, missingDoc.ID())
	require.ErrorIs(t, err, client.ErrDocumentNotFoundOrNotAuthorized)
	require.False(t, ok)
}

// This is the regression test the whole two-phase design exists for: pruning an
// indexed collection through the filter interface must leave no index entry behind
// and must not raise a transaction conflict (Badger SSI ErrTxnConflict), because
// prune() commits its own dedicated index-removal txn before Phase B's hard-deletes,
// and Phase A's read-only collection txn is discarded (never committed) before Phase
// B begins.
func TestPruneDocumentsWithFilter_IndexedCollection_NoConflict(t *testing.T) {
	ctx := context.Background()
	db, col := newPruneTestCollection(t, ctx, `type User { name: String }`)

	indexDesc, err := col.NewIndex(ctx, client.NewIndexRequest{
		Fields: []client.IndexedFieldDescription{{Name: "name"}},
	})
	require.NoError(t, err)

	targetID := mustAddDoc(t, ctx, col, `{"name": "John"}`)
	keepID := mustAddDoc(t, ctx, col, `{"name": "Jane"}`)

	pruneCtx, txn, err := ensureContextTxn(ctx, db, true)
	require.NoError(t, err)
	primaryKey, err := col.getPrimaryKeyFromDocIDString(pruneCtx, targetID.String())
	require.NoError(t, err)
	require.NotZero(t, primaryKey.DocShortID)
	require.Equal(t, 2, countIndexEntries(t, pruneCtx, db, primaryKey.CollectionShortID, indexDesc.ID),
		"sanity check: both docs must be indexed before prune")
	txn.Discard()

	res, err := col.PruneDocumentsWithFilter(ctx, map[string]any{"name": map[string]any{"_eq": "John"}})
	require.NoError(t, err, "PruneDocumentsWithFilter must not surface a transaction conflict")
	require.Equal(t, int64(1), res.Count)
	require.Equal(t, []string{targetID.String()}, res.DocIDs)

	readCtx, readTxn, err := ensureContextTxn(ctx, db, true)
	require.NoError(t, err)
	defer readTxn.Discard()

	require.Equal(t, 1, countIndexEntries(t, readCtx, db, primaryKey.CollectionShortID, indexDesc.ID),
		"pruned doc's secondary-index entry must be durably removed")
	require.True(t, docFullyAbsent(t, readCtx, col, targetID))
	require.False(t, docFullyAbsent(t, readCtx, col, keepID))
}

// Portability regression: leveldb permits only ONE open store txn at a time
// (github.com/sourcenetwork/corekv/leveldb doc comment). The two-phase design exists
// specifically so PruneDocumentsWithFilter never holds two txns concurrently; this
// proves it completes on a real leveldb-backed DB rather than deadlocking.
func TestPruneDocumentsWithFilter_LevelDB_NoDeadlock(t *testing.T) {
	ctx := context.Background()
	db, col := newPruneLevelDBTestCollection(t, ctx, `type User { name: String }`)

	_ = mustAddDoc(t, ctx, col, `{"name": "John"}`)
	keepID := mustAddDoc(t, ctx, col, `{"name": "Jane"}`)

	done := make(chan struct{})
	var res *client.PruneResult
	var pruneErr error
	go func() {
		defer close(done)
		res, pruneErr = col.PruneDocumentsWithFilter(ctx, map[string]any{"name": map[string]any{"_eq": "John"}})
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("PruneDocumentsWithFilter deadlocked against the leveldb single-txn constraint")
	}

	require.NoError(t, pruneErr)
	require.Equal(t, int64(1), res.Count)

	readCtx, readTxn, err := ensureContextTxn(ctx, db, true)
	require.NoError(t, err)
	defer readTxn.Discard()
	require.False(t, docFullyAbsent(t, readCtx, col, keepID))
}

// Portability regression, indexed path: TestPruneDocumentsWithFilter_LevelDB_NoDeadlock
// above proves the two-phase design doesn't deadlock on real leveldb, but it uses a
// non-indexed collection, so it never exercises prune()'s own dedicated index-removal
// txn (see the prune() doc comment and .plans/prune-txn-conflict-decision.md) against
// leveldb's one-open-txn-store-wide constraint. This test adds a secondary index so that
// constraint is actually exercised, and additionally proves the index entry is durably
// removed - not just that the call completes without deadlocking.
func TestPruneDocumentsWithFilter_LevelDB_IndexedCollection_NoDeadlock(t *testing.T) {
	ctx := context.Background()
	db, col := newPruneLevelDBTestCollection(t, ctx, `type User { name: String }`)

	indexDesc, err := col.NewIndex(ctx, client.NewIndexRequest{
		Fields: []client.IndexedFieldDescription{{Name: "name"}},
	})
	require.NoError(t, err)

	targetID := mustAddDoc(t, ctx, col, `{"name": "John"}`)
	keepID := mustAddDoc(t, ctx, col, `{"name": "Jane"}`)

	// Resolve the collection short-ID under a short-lived read-only txn, discarded
	// before any other leveldb txn is opened: leveldb's NewTxn ignores its readonly
	// parameter and always opens a genuine, store-wide, single-writer transaction (see
	// the prune() doc comment), so holding this txn open while also calling
	// countIndexEntries (which opens its own txn) would itself deadlock.
	pruneCtx, txn, err := ensureContextTxn(ctx, db, true)
	require.NoError(t, err)
	primaryKey, err := col.getPrimaryKeyFromDocIDString(pruneCtx, targetID.String())
	require.NoError(t, err)
	require.NotZero(t, primaryKey.DocShortID)
	txn.Discard()

	require.Equal(t, 2, countIndexEntries(t, ctx, db, primaryKey.CollectionShortID, indexDesc.ID),
		"sanity check: both docs must be indexed before prune")

	done := make(chan struct{})
	var res *client.PruneResult
	var pruneErr error
	go func() {
		defer close(done)
		res, pruneErr = col.PruneDocumentsWithFilter(ctx, map[string]any{"name": map[string]any{"_eq": "John"}})
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("PruneDocumentsWithFilter (indexed) deadlocked against the leveldb single-txn constraint")
	}

	require.NoError(t, pruneErr, "PruneDocumentsWithFilter must not surface a transaction conflict")
	require.Equal(t, int64(1), res.Count)
	require.Equal(t, []string{targetID.String()}, res.DocIDs)

	require.Equal(t, 1, countIndexEntries(t, ctx, db, primaryKey.CollectionShortID, indexDesc.ID),
		"pruned doc's secondary-index entry must be durably removed on leveldb, with no deadlock")

	readCtx, readTxn, err := ensureContextTxn(ctx, db, true)
	require.NoError(t, err)
	defer readTxn.Discard()

	require.True(t, docFullyAbsent(t, readCtx, col, targetID))
	require.False(t, docFullyAbsent(t, readCtx, col, keepID))
}

// PruneDocumentsWithFilter must refuse to run inside a caller-held explicit
// transaction (the db.WithTxn-style path exposed via txnCollection). prune()
// manages its own transaction(s) internally and commits index removal before
// its out-of-band hard-deletes (see .plans/prune-txn-conflict-decision.md and
// the prune() doc comment); reusing the caller's txn would invert that
// ordering and reintroduce the Badger SSI ErrTxnConflict the design exists to
// avoid, while opening a second, independent txn deadlocks leveldb (only one
// open txn store-wide) and silently defeats the caller's txn on badger/memory.
// No document may be pruned when this guard fires.
func TestPruneDocumentsWithFilter_ExplicitTxn_ReturnsError(t *testing.T) {
	ctx := context.Background()
	db, col := newPruneTestCollection(t, ctx, `type User { name: String }`)
	targetID := mustAddDoc(t, ctx, col, `{"name": "John"}`)

	txn, err := db.NewTxn(false)
	require.NoError(t, err)
	dbTxn, ok := txn.(*Txn)
	require.True(t, ok)
	defer dbTxn.Discard()

	// Mirrors the real db.WithTxn(txn) path: the collection returned via the
	// explicit txn is a txnCollection, whose PruneDocumentsWithFilter must
	// reject the call outright rather than opening a second, independent txn.
	txnCol, err := dbTxn.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	res, err := txnCol.PruneDocumentsWithFilter(ctx, map[string]any{"name": map[string]any{"_eq": "John"}})
	require.ErrorIs(t, err, NewErrPruneWithExplicitTxn())
	require.Nil(t, res)

	// Nothing was pruned: the target doc must still be fully present.
	readCtx, readTxn, err := ensureContextTxn(ctx, db, true)
	require.NoError(t, err)
	defer readTxn.Discard()
	require.False(t, docFullyAbsent(t, readCtx, col, targetID),
		"no document may be torn down when prune refuses an explicit-txn call")
}

// PruneDocument must refuse to run inside a caller-held explicit transaction, for the
// same reasons as TestPruneDocumentsWithFilter_ExplicitTxn_ReturnsError above.
func TestPruneDocument_ExplicitTxn_ReturnsError(t *testing.T) {
	ctx := context.Background()
	db, col := newPruneTestCollection(t, ctx, `type User { name: String }`)
	targetID := mustAddDoc(t, ctx, col, `{"name": "John"}`)

	txn, err := db.NewTxn(false)
	require.NoError(t, err)
	dbTxn, ok := txn.(*Txn)
	require.True(t, ok)
	defer dbTxn.Discard()

	txnCol, err := dbTxn.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	pruned, err := txnCol.PruneDocument(ctx, targetID)
	require.ErrorIs(t, err, NewErrPruneWithExplicitTxn())
	require.False(t, pruned)

	readCtx, readTxn, err := ensureContextTxn(ctx, db, true)
	require.NoError(t, err)
	defer readTxn.Discard()
	require.False(t, docFullyAbsent(t, readCtx, col, targetID),
		"no document may be torn down when prune refuses an explicit-txn call")
}

// newPruneTestCollection creates an in-memory badger-backed DB with the given
// schema and returns the single collection it defines, ready for document
// mutation.
func newPruneTestCollection(t *testing.T, ctx context.Context, sdl string) (*DB, *collection) {
	t.Helper()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	t.Cleanup(db.Close)

	_, err = db.AddCollection(ctx, sdl)
	require.NoError(t, err)

	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	c, ok := col.(*collection)
	require.True(t, ok)
	return db, c
}

// newPruneLevelDBTestCollection mirrors newPruneTestCollection but backs the DB with a
// real, disk-backed leveldb store (github.com/sourcenetwork/corekv/leveldb) instead of
// an in-memory badger one. leveldb permits only ONE open store transaction at a time
// (store-wide, not per-key), which is the exact constraint the two-phase prune design
// (.plans/prune-txn-conflict-decision.md) exists to respect. Badger/Memory allow
// concurrent txns and so cannot, by themselves, prove that constraint is honored.
func newPruneLevelDBTestCollection(t *testing.T, ctx context.Context, sdl string) (*DB, *collection) {
	t.Helper()
	rootstore, err := leveldb.NewDatastore(t.TempDir(), nil)
	require.NoError(t, err)

	adminInfo, err := acpDB.NewNACInfo(ctx, "", false)
	require.NoError(t, err)

	db, err := newDB(ctx, rootstore, adminInfo)
	require.NoError(t, err)
	t.Cleanup(db.Close)

	_, err = db.AddCollection(ctx, sdl)
	require.NoError(t, err)

	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	c, ok := col.(*collection)
	require.True(t, ok)
	return db, c
}

// mustAddDoc creates and saves a new document from the given JSON, returning its docID.
func mustAddDoc(t *testing.T, ctx context.Context, col *collection, jsonDoc string) client.DocID {
	t.Helper()
	doc, err := client.NewDocFromJSON(ctx, []byte(jsonDoc), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, doc))
	return doc.ID()
}

// docFullyAbsent returns true iff the doc has zero keys across datastore
// (value/priority/deleted + primary) and headstore, and no resolvable
// short-ID mapping. It derives the stores from col.db directly (bypassing any
// transaction) so it proves physical removal, not just query-invisibility.
func docFullyAbsent(t *testing.T, ctx context.Context, col *collection, docID client.DocID) bool {
	t.Helper()
	primaryKey, err := col.getPrimaryKeyFromDocIDString(ctx, docID.String())
	require.NoError(t, err)
	if primaryKey.DocShortID == 0 {
		return true // short-ID mapping already gone
	}
	return countPrefix(t, ctx, col.db, primaryKey) == 0
}

// countPrefix counts every key that a pruned doc could leave behind: the
// three datastore field-value prefixes (value/priority/deleted), the primary
// key, and the headstore doc-head entries. It builds the exact same per-doc
// prefixes that the production hard-delete path (document_prune.go) uses, and
// reads them directly off the root stores.
func countPrefix(t *testing.T, ctx context.Context, db *DB, primaryKey keys.PrimaryDataStoreKey) int {
	t.Helper()
	multistore := datastore.NewMultistore(db.rootstore, db.lockSet, db.blockStoreChunkSize)
	ds := multistore.Datastore()
	headstore := multistore.Headstore()

	total := 0

	dsPrefixes := []keys.Key{
		keys.DataStoreKey{
			CollectionShortID: primaryKey.CollectionShortID,
			InstanceType:      keys.ValueKey,
			DocShortID:        primaryKey.DocShortID,
		},
		keys.DataStoreKey{
			CollectionShortID: primaryKey.CollectionShortID,
			InstanceType:      keys.PriorityKey,
			DocShortID:        primaryKey.DocShortID,
		},
		keys.DataStoreKey{
			CollectionShortID: primaryKey.CollectionShortID,
			InstanceType:      keys.DeletedKey,
			DocShortID:        primaryKey.DocShortID,
		},
		primaryKey,
	}

	for _, prefix := range dsPrefixes {
		iter, err := ds.Iterator(ctx, datastore.IterOptions{Prefix: prefix, KeysOnly: true})
		require.NoError(t, err)
		for {
			hasNext, err := iter.Next()
			require.NoError(t, err)
			if !hasNext {
				break
			}
			total++
		}
		require.NoError(t, iter.Close())
	}

	headPrefix := keys.HeadstoreDocKey{DocShortID: primaryKey.DocShortID}
	hIter, err := headstore.Iterator(ctx, corekv.IterOptions{Prefix: headPrefix.Bytes(), KeysOnly: true})
	require.NoError(t, err)
	for {
		hasNext, err := hIter.Next()
		require.NoError(t, err)
		if !hasNext {
			break
		}
		total++
	}
	require.NoError(t, hIter.Close())

	return total
}

// docBlockCIDs returns the DAG block CIDs owned by the given doc short-ID, by
// reading its headstore doc-keys under the same HeadstoreDocKey prefix that
// hardDeleteDocumentBlocks (internal/db/collection_truncate.go) iterates when
// hard-deleting blocks. Call this before prune to capture the CIDs whose
// removal (or survival) needs to be verified against the blockstore afterward.
func docBlockCIDs(t *testing.T, ctx context.Context, db *DB, docShortID uint64) []cid.Cid {
	t.Helper()
	headstore := datastore.NewMultistore(db.rootstore, db.lockSet, db.blockStoreChunkSize).Headstore()

	prefix := keys.HeadstoreDocKey{DocShortID: docShortID}
	iter, err := headstore.Iterator(ctx, corekv.IterOptions{Prefix: prefix.Bytes(), KeysOnly: true})
	require.NoError(t, err)

	var cids []cid.Cid
	for {
		hasNext, err := iter.Next()
		require.NoError(t, err)
		if !hasNext {
			break
		}
		key, err := keys.NewHeadstoreDocKey(string(iter.Key()))
		require.NoError(t, err)
		cids = append(cids, key.Cid)
	}
	require.NoError(t, iter.Close())

	return cids
}

// drain discards any messages currently pending (or arriving within a short
// window) on the given subscription, without asserting on their contents.
func drain(sub event.Subscription) {
	for {
		select {
		case _, ok := <-sub.Message():
			if !ok {
				return
			}
		case <-time.After(50 * time.Millisecond):
			return
		}
	}
}
