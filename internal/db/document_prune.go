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
// Durability: step 1 (index-entry removal) is written through the caller-supplied
// ctx txn and only becomes durable once the caller commits that txn; steps 2-5
// hard-delete straight to the root stores and persist immediately regardless.
//
// Caller contract: the caller MUST already hold the collection write-lock for
// this collection (the hard-deletes bypass the lock system via Unsafe()).
func (c *collection) prune(
	ctx context.Context,
	primaryKey keys.PrimaryDataStoreKey,
	docID client.DocID,
) error {
	// 1. Secondary-index entries (needs the doc's indexed field values still present).
	if err := c.deleteIndexedDocWithID(ctx, docID); err != nil {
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
