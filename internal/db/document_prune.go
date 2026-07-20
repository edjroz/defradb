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

	acpTypes "github.com/sourcenetwork/defradb/acp/types"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/identity"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/utils"
)

// pruneTarget is a document identified for pruning during Phase A (collect), paired
// with the primaryKey prune() needs during Phase B (teardown). Both fields are resolved
// up front, while Phase A's read-only txn is still live, so Phase B never needs to
// re-resolve them once that txn has been discarded.
type pruneTarget struct {
	docID      client.DocID
	primaryKey keys.PrimaryDataStoreKey
}

// PruneDocument physically removes a single document's local state, identified by
// docID. It is local-only and non-propagating (see the Collection interface doc
// comment) and requires node-level prune permission.
//
// Transaction model: the primaryKey is resolved under a dedicated, read-only txn that
// is discarded (never committed) before prune() is called, so no txn is live on ctx
// when prune() runs its own internal txns (see .plans/prune-txn-conflict-decision.md
// and the prune() doc comment for why that invariant matters).
//
// PruneDocument cannot be executed within an explicit transaction: it manages its own
// transaction(s) internally, and its deletes are immediate and non-transactional. If
// this collection is bound to a caller-held explicit txn (or one is already present on
// ctx), it returns NewErrPruneWithExplicitTxn and prunes nothing.
func (c *collection) PruneDocument(
	ctx context.Context,
	docID client.DocID,
	opts ...options.Enumerable[options.PruneDocumentsWithFilterOptions],
) (bool, error) {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)
	if err := c.db.checkNodeAccess(ctx, opt.Identity, acpTypes.NodePruneCollectionPerm); err != nil {
		return false, err
	}

	// Prune cannot run inside a caller-held explicit transaction (see the doc comment
	// on prune() and .plans/prune-txn-conflict-decision.md): it manages its own
	// transaction(s) internally and its deletes are immediate and non-transactional.
	// getTxnAndSetCtxForCollection reports a txn as present both when one is already
	// on ctx and when this collection was itself resolved under an explicit txn (see
	// newCollection/getCollections' txnIsEphemeral handling) - the same idiom used by
	// Truncate and the other document mutators.
	if _, _, hadTxn := getTxnAndSetCtxForCollection(ctx, c); hadTxn {
		return false, NewErrPruneWithExplicitTxn()
	}

	ctx = identity.WithContext(ctx, opt.Identity)

	primaryKey, err := c.resolvePruneTarget(ctx, docID)
	if err != nil {
		return false, err
	}
	if primaryKey.DocShortID == 0 {
		// getPrimaryKeyFromDocIDString returns a zero DocShortID, not an error, when the
		// docID has no local short-ID mapping (see internal/db/document.go).
		return false, client.ErrDocumentNotFoundOrNotAuthorized
	}

	if err := c.prune(ctx, primaryKey, docID); err != nil {
		return false, err
	}
	return true, nil
}

// resolvePruneTarget resolves docID's primaryKey under a dedicated, read-only txn that
// is discarded (never committed) before returning, mirroring collectPruneTargets'
// single-document case.
func (c *collection) resolvePruneTarget(
	ctx context.Context,
	docID client.DocID,
) (keys.PrimaryDataStoreKey, error) {
	pruneCtx, txn, err := ensureContextTxn(ctx, c.db, true)
	if err != nil {
		return keys.PrimaryDataStoreKey{}, err
	}
	defer txn.Discard()

	return c.getPrimaryKeyFromDocIDString(pruneCtx, docID.String())
}

// PruneDocumentsWithFilter physically removes every document matching filter from
// this node's local state. It is local-only and non-propagating (see the Collection
// interface doc comment) and requires node-level prune permission.
//
// Two-phase, at-most-one-open-txn design (see .plans/prune-txn-conflict-decision.md):
//
//   - Phase A (collect): runs the selection plan under a dedicated, read-only txn and
//     drains it into a []pruneTarget, resolving every primaryKey while that txn is
//     still live. The txn is then discarded - never committed. It performed no writes,
//     so it can never raise ErrTxnConflict.
//   - Phase B (teardown): with no txn live on ctx, plainly loops the collected targets
//     calling prune() for each. prune() is fully self-contained: it owns its own short-
//     lived index txn (committed early) and its own disposable lock txn, strictly
//     sequentially, and never needs two open store txns at once - required for leveldb,
//     which permits only one open txn store-wide. The caller intentionally acquires NO
//     collection lock across the loop: lock re-entrancy is keyed on txn identity, so a
//     caller-held lock under a different txn than prune()'s own internal lock txn would
//     not be seen as re-entrant, and prune() would block on the caller's own lock,
//     self-deadlocking on the same goroutine. The collection lock is instead taken and
//     released per document by prune() itself; this is an accepted trade-off for a
//     best-effort local prune (other operations may interleave between documents, but
//     each document's teardown remains individually protected).
//
// PruneDocumentsWithFilter cannot be executed within an explicit transaction: it
// manages its own transaction(s) internally, and its deletes are immediate and
// non-transactional. If this collection is bound to a caller-held explicit txn (or one
// is already present on ctx), it returns NewErrPruneWithExplicitTxn and prunes nothing.
func (c *collection) PruneDocumentsWithFilter(
	ctx context.Context,
	filter any,
	opts ...options.Enumerable[options.PruneDocumentsWithFilterOptions],
) (*client.PruneResult, error) {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)
	if err := c.db.checkNodeAccess(ctx, opt.Identity, acpTypes.NodePruneCollectionPerm); err != nil {
		return nil, err
	}

	// Prune cannot run inside a caller-held explicit transaction (see the doc comment
	// on prune() and .plans/prune-txn-conflict-decision.md): it manages its own
	// transaction(s) internally and its deletes are immediate and non-transactional.
	// getTxnAndSetCtxForCollection reports a txn as present both when one is already
	// on ctx and when this collection was itself resolved under an explicit txn (see
	// newCollection/getCollections' txnIsEphemeral handling) - the same idiom used by
	// Truncate and the other document mutators.
	if _, _, hadTxn := getTxnAndSetCtxForCollection(ctx, c); hadTxn {
		return nil, NewErrPruneWithExplicitTxn()
	}

	ctx = identity.WithContext(ctx, opt.Identity)

	// Phase A - collect.
	targets, err := c.collectPruneTargets(ctx, filter)
	if err != nil {
		return nil, err
	}

	// Phase B - teardown. No txn is live on ctx here; see the doc comment above for why
	// no collection lock is held across this loop.
	result := &client.PruneResult{DocIDs: make([]string, 0, len(targets))}
	for _, target := range targets {
		if err := c.prune(ctx, target.primaryKey, target.docID); err != nil {
			return nil, err
		}
		result.DocIDs = append(result.DocIDs, target.docID.String())
	}
	result.Count = int64(len(result.DocIDs))

	return result, nil
}

// collectPruneTargets runs the selection plan for filter under a dedicated, read-only
// txn and drains every matching row into a []pruneTarget, resolving each primaryKey
// while that txn is still live. The txn is discarded (never committed) before this
// function returns: it performs no writes, so it can never raise ErrTxnConflict, and
// discarding it up front guarantees no txn is live on ctx once the caller moves on to
// Phase B (teardown), which prune() requires (see .plans/prune-txn-conflict-decision.md
// and the prune() doc comment).
func (c *collection) collectPruneTargets(ctx context.Context, filter any) ([]pruneTarget, error) {
	pruneCtx, txn, err := ensureContextTxn(ctx, c.db, true)
	if err != nil {
		return nil, err
	}
	defer txn.Discard()

	selectionPlan, err := c.makeSelectionPlan(pruneCtx, filter)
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

	var targets []pruneTarget
	for {
		next, err := selectionPlan.Next()
		if err != nil {
			return nil, err
		}
		if !next {
			break
		}

		doc := selectionPlan.Value()
		docIDStr := doc.GetID()
		docID, err := client.NewDocIDFromString(docIDStr)
		if err != nil {
			return nil, err
		}

		primaryKey, err := c.getPrimaryKeyFromDocIDString(pruneCtx, docIDStr)
		if err != nil {
			return nil, err
		}
		if primaryKey.DocShortID == 0 {
			// The doc matched the selection plan but has no local short-ID mapping -
			// nothing to prune. Not expected in practice (the plan just found it), but
			// guarded defensively rather than assumed.
			continue
		}

		targets = append(targets, pruneTarget{docID: docID, primaryKey: primaryKey})
	}

	return targets, nil
}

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
// discard that txn before calling prune.
//
// Locking: prune owns its own per-document collection write-lock (see
// .plans/prune-txn-conflict-decision.md, "Task-5 locking: RESOLVED" - option
// (a)); the caller acquires NO collection lock of its own. This avoids a lock
// re-entrancy mismatch: lock re-entrancy is keyed on txn.ID(), so a caller-held
// lock under a different txn identity than prune's internal lockTxn would not
// be seen as re-entrant, and prune would block on the caller's own lock,
// self-deadlocking on the same goroutine. The trade-off is that other
// operations may interleave between documents in a multi-document prune - each
// document's own teardown remains individually protected.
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
	// the root stores (via corekv.SetCtxTxn(ctx, nil) below), due to store-level
	// transaction size limits (mirrors truncate). They do, however, still touch
	// the lock system's per-operation collection-lock bookkeeping for any
	// keys.CollectionedKey they handle (see (*datastore).collectionRLock), which
	// requires a live datastore.Txn identity on ctx. idxTxn cannot be reused
	// here: it is already committed, and its lock-release hooks already fired,
	// so re-registering them on a closed txn would leak the lock forever.
	//
	// ensureContextTxnShim (NOT c.db.NewTxn) supplies that identity: a storeless
	// Txn shim that never opens a real underlying store transaction. That
	// distinction is required for leveldb: corekv/leveldb's Datastore.NewTxn
	// ignores its readonly parameter and always opens a genuine, store-wide,
	// single-writer transaction that holds leveldb's write lock for its entire
	// open lifetime - a *real* lockTxn left open across the bypassed writes
	// below would self-deadlock, since those writes would block waiting for
	// leveldb's write lock (held by lockTxn) to free, which only happens once
	// lockTxn is discarded, i.e. after the writes have already returned. This
	// mirrors Truncate's identical use of ensureContextTxnShim
	// (collection_truncate.go) for the same reason.
	hardCtx, lockTxn, err := ensureContextTxnShim(ctx, c.db)
	if err != nil {
		return err
	}
	defer lockTxn.Discard()

	// prune owns its own per-document collection write-lock (see the doc
	// comment above); the caller acquires none.
	c.db.lockSet.CollectionLock(lockTxn, primaryKey.CollectionShortID)

	// Physical hard-deletes go through the root stores, outside any txn, due to
	// store-level transaction size limits (mirrors truncate). Safe because
	// prune itself now holds the collection write-lock (immediately above).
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
