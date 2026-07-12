// Copyright 2025 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

// Session memory: what does a peer have to HOLD to run one reconciliation?
//
// This is the axis a constrained device decides on, and the two protocols sit on
// opposite sides of it. Negentropy's responder seals its set into a SegmentTree —
// []Item plus 2n Accumulators — so its session storage is O(n) and is paid whether
// the difference is 2 items or 2000. RIBLT's decoder holds only the residual coded
// symbols, which is O(d) and independent of n.
//
// The honest counterweight, which belongs in the caption and not in a footnote:
// RIBLT's *encoder* pays the same O(n) tax unless it maintains a standing sketch,
// and a maintained sketch is a per-commit write cost directly comparable to our
// measured ~4.6% ordered-index tax (chart 10). Neither side gets this for free.
//
// We measure our side (retained heap of a real SegmentTree) and model theirs.
package reconcile

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	ng "github.com/sourcenetwork/defradb/internal/db/p2p/negentropy"
)

// measureTreeHeap builds a real SegmentTree over n items and returns the heap it
// retains. GC runs on both sides of the build and the tree is kept alive across
// the second read, so this is retained memory rather than allocation churn.
func measureTreeHeap(t *testing.T, n int) uint64 {
	t.Helper()

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	b := ng.NewSegmentTreeBuilder(n)
	for i := 0; i < n; i++ {
		b.Add(0, tid(i))
	}
	tree, err := b.Build()
	if err != nil {
		t.Fatalf("build segment tree (n=%d): %v", n, err)
	}

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	// Keep the tree reachable across the second reading, or the GC above may have
	// already collected the very thing we are trying to weigh.
	runtime.KeepAlive(tree)

	if after.HeapAlloc < before.HeapAlloc {
		return 0
	}
	return after.HeapAlloc - before.HeapAlloc
}

// TestGenerateMemoryData writes data/measured_memory.csv.
// Enable with DEFRA_RECONCILE_REPORT=1.
func TestGenerateMemoryData(t *testing.T) {
	if os.Getenv("DEFRA_RECONCILE_REPORT") == "" {
		t.Skip("set DEFRA_RECONCILE_REPORT=1 to regenerate the memory dataset")
	}

	var b strings.Builder
	b.WriteString("approach,side,n,heap_bytes,bytes_per_item\n")

	// Start at 1000: below that the tree is smaller than the GC's allocation
	// granularity and the delta reads as 0, which is noise rather than a result.
	for _, n := range []int{1000, 3000, 10000, 30000, 100000} {
		heap := measureTreeHeap(t, n)
		perItem := float64(heap) / float64(n)

		fmt.Fprintf(&b, "negentropy,responder_storage,%d,%d,%.1f\n", n, heap, perItem)
		t.Logf("SegmentTree n=%-7d retained heap=%9d B  (%.1f B/item)", n, heap, perItem)
	}

	out := filepath.Join("data", "measured_memory.csv")
	if err := os.WriteFile(out, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write %s: %v", out, err)
	}
	t.Logf("wrote %s", out)
}
