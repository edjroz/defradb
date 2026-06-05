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

	"github.com/sourcenetwork/defradb/client"
)

// Three-collection schema used to reproduce the cross-collection subscription panic.
// Book holds two relation fields (author, publisher) which forces the planner to
// build a multiScanNode wrapping the shared Book scanNode — required for the sticky
// error behaviour that triggers the iterator leak.
// Author is the "wrong" collection from the perspective of a Book subscription.
const bookAuthorSchema = `
type Book {
	title: String
	author: Author
	publisher: Publisher
}

type Author {
	name: String
	wrote: Book @primary
}

type Publisher {
	label: String
	published: Book @primary
}
`

// TestHandleSubscription_WrongCollectionEvent_NoPanic is a regression test for the
// iterator-leak panic reported in issue #4814 and fixed by #4827.
//
// The scenario:
//  1. Subscribe to Book with two relational sub-queries so the planner builds an
//     invertibleTypeJoin for each relation. Two relation fields are required because
//     the planner only wraps the shared scanNode in a multiScanNode on the second
//     addSubPlan call — without it the sticky-error path that causes the leak is
//     never reached.
//  2. Create an Author document. This fires an event.Update whose CollectionID is
//     Author, not Book.
//  3. The subscription event loop has no collection-level guard, so the Book
//     subscription goroutine receives and processes the Author event anyway.
//  4. ToSubscriptionSelect injects the Author CID into the query, forcing the planner
//     to use a MultiVersioned fetcher for Book.
//  5. The fetcher reads the Author block from the shared blockstore and calls merge()
//     against Book's schema. "name" is not a Book field, so merge() returns
//     ErrFieldNotExist.
//  6. multiScanNode.countAndCall stores that error in n.err and never clears it, so
//     multiScanNode.Close() returns the old Init error rather than the close result.
//  7. Pre-#4827: invertibleTypeJoin.Close() saw that non-nil return, short-circuited,
//     and never called childSide.plan.Close(). The child's Badger iterator remained
//     open on the txn, causing txn.Discard() to panic with
//     "Unclosed iterator at time of Txn.Discard".
//     Post-#4827: invertibleTypeJoin.Init() closes the child immediately when the
//     parent fails, and Close() closes both sides unconditionally. txn.Discard()
//     finds no open iterators and proceeds cleanly.
//
// If the fix were absent, the goroutine would panic and crash the test process.
// Completing this test without a crash proves the fix is in place.
func TestHandleSubscription_WrongCollectionEvent_NoPanic(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, bookAuthorSchema)
	require.NoError(t, err)

	authorCol, err := db.GetCollectionByName(ctx, "Author")
	require.NoError(t, err)

	// Two relational sub-queries are required. The planner only creates a multiScanNode
	// (and therefore the sticky-error path) when addSubPlan is called a second time for
	// the same select node.
	res := db.ExecRequest(ctx, `subscription { Book { _docID title author { name } publisher { label } } }`)
	require.Empty(t, res.GQL.Errors)
	subCh := res.Subscription
	require.NotNil(t, subCh)

	// Create an Author document. This fires an event.Update with CollectionID == Author.
	// The subscription event loop has no collection-level guard, so the Book goroutine
	// receives and processes it, triggering the wrong-collection fetch described above.
	authorDoc, err := client.NewDocFromJSON(ctx, []byte(`{"name": "Tolkien"}`), authorCol.Version())
	require.NoError(t, err)
	err = authorCol.AddDocument(ctx, authorDoc)
	require.NoError(t, err)

	// Allow the subscription goroutine time to receive and process the Author event.
	// Pre-#4827 this window contained the panic; post-#4827 the event is silently
	// discarded after both sides of the invertibleTypeJoin are properly closed.
	time.Sleep(100 * time.Millisecond)

	// Shut down the goroutine and drain its output channel.
	cancel()
	for range subCh {
	}

	// Reaching here without the process crashing confirms the fix is in place.
}
