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
// Ordering matters and mirrors truncate's resumability guarantee:
//  1. index entries are removed first (they are computed from field values that
//     must still be present in the datastore);
//  2. DAG blocks + headstore keys are removed before the datastore keys that
//     index them, so a failed run leaves no orphaned datastore key.
//
// Transaction model (see .plans/prune-txn-conflict-decision.md): index removal
// runs in prune's OWN dedicated writable txn, opened here and COMMITTED before
// the out-of-band value-key deletes in steps 2-5. Committing while the value
// keys it read still exist is what avoids a stale read-set and the resulting
// Badger SSI ErrTxnConflict that would otherwise orphan the index entry once a
// caller-held txn spanning the same keys is later committed. Steps 2-5 hard-
// delete straight to the root stores, bypassing any txn, and persist
// immediately - they open a second, short-lived txn purely to satisfy the
// lock system's per-operation bookkeeping (see (*datastore).collectionRLock);
// no reads or writes are actually routed through that txn's own KV session.
//
// Caller contract: prune holds at most ONE txn open AT A TIME (the index txn,
// then - strictly after it has closed - the throwaway lock txn) and MUST be
// called with NO other txn live on ctx: leveldb permits only one open txn
// store-wide, so a live caller txn would deadlock against prune's own txn(s).
// Callers that resolved primaryKey/docID via a selection or read txn MUST
// discard that txn before calling prune. The caller must already hold the
// collection write-lock for this collection. Hard-deletes bypass the lock
// system's read-lock checks via Unsafe(), but still require a live datastore.Txn
// identity on ctx for lock bookkeeping—hence the disposable lockTxn opened
// after idxTxn closes.
//
// DEADLOCK HAZARD: Lock re-entrancy is keyed on txn.ID(). If the caller holds
// the write-lock under a different txn identity than prune's internal lockTxn,
// prune's lock acquisition will NOT get the re-entrant no-op. Instead, it will
// block on the caller's own write lock, causing self-deadlock on the same
// goroutine. This is an open issue to resolve when the first production caller
// is written (see .plans/prune-txn-conflict-decision.md).
func (c *collection) prune(
	ctx context.Context,
	primaryKey keys.PrimaryDataStoreKey,
	docID client.DocID,
) error {
	// 1. Secondary-index entries, in prune's own txn (needs the doc's indexed
	//    field values still present), committed before the out-of-band
	//    value-key deletes below remove those same values.
	idxTxn, err := c.db.NewTxn(false)
	if err != nil {
		return err
	}
	// InitContext (rather than the lower-level datastore.CtxSetFromClientTxn)
	// is required here: deleteIndexedDocWithID fetches the document to read its
	// indexed field values, and that fetch path resolves field/collection
	// short-IDs through caches that InitContext also seeds on ctx.
	idxCtx := InitContext(ctx, idxTxn)
	if err := c.deleteIndexedDocWithID(idxCtx, docID); err != nil {
		idxTxn.Discard()
		return err
	}
	// Commit while the doc's value keys still exist -> no stale read-set.
	if err := idxTxn.Commit(); err != nil {
		return err
	}

	systemstore := datastore.NewMultistore(c.db.rootstore, c.db.lockSet, c.db.blockStoreChunkSize).Systemstore()

	// The hard-delete helpers below route their actual reads/writes straight to
	// the root stores (via Unsafe()/corekv.SetCtxTxn(ctx, nil) below), due to
	// store-level transaction size limits (mirrors truncate). They do, however,
	// still touch the lock system's per-operation collection-lock bookkeeping
	// for any keys.CollectionedKey they handle (see (*datastore).collectionRLock),
	// which requires a live datastore.Txn identity on ctx. idxTxn cannot be
	// reused here: it is already committed, and its lock-release hooks already
	// fired, so re-registering them on a closed txn would leak the lock forever.
	// A second, throwaway txn is opened strictly after idxTxn has closed (never
	// concurrently with it), so "at most one open txn" still holds.
	lockTxn, err := c.db.NewTxn(true)
	if err != nil {
		return err
	}
	defer lockTxn.Discard()

	hardCtx := InitContext(ctx, lockTxn)
	// Physical hard-deletes go through the root stores, outside any txn, due to
	// store-level transaction size limits (mirrors truncate). Safe because the
	// caller holds the collection write-lock.
	hardCtx = corekv.SetCtxTxn(hardCtx, nil)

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
