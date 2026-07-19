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

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/event"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/keys"
)

// prune must physically remove ALL local state for the targeted document and
// nothing for its siblings, and must not emit any propagating delete.
func TestPrune_RemovesTargetDocKeepsSibling(t *testing.T) {
	ctx := context.Background()
	db, col := newPruneTestCollection(t, ctx, `type User { name: String }`)

	targetID := mustAddDoc(t, ctx, col, `{"name": "John"}`)
	siblingID := mustAddDoc(t, ctx, col, `{"name": "Jane"}`)

	// Establish a txn-bearing context: getPrimaryKeyFromDocIDString and
	// deleteIndexedDocWithID (called internally by prune) both resolve
	// short-IDs via id.GetCollectionShortID/id.GetDocShortID, which require
	// a txn to be present on the context (datastore.CtxMustGetTxn).
	pruneCtx, txn, err := ensureContextTxn(ctx, db, true)
	require.NoError(t, err)

	primaryKey, err := col.getPrimaryKeyFromDocIDString(pruneCtx, targetID.String())
	require.NoError(t, err)
	require.NotZero(t, primaryKey.DocShortID)

	err = col.prune(pruneCtx, primaryKey, targetID)
	require.NoError(t, err)
	txn.Discard()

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
	defer txn.Discard()

	primaryKey, err := col.getPrimaryKeyFromDocIDString(pruneCtx, docID.String())
	require.NoError(t, err)
	require.NoError(t, col.prune(pruneCtx, primaryKey, docID))

	select {
	case msg := <-sub.Message():
		t.Fatalf("prune must not emit an update event, got %#v", msg)
	case <-time.After(100 * time.Millisecond):
		// success: no event
	}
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
