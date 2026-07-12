// Copyright 2025 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

// Recovery curves: how many of the d differing items has the initiator actually
// recovered after each round, as a function of the control bytes spent so far?
//
// This answers a question none of the other charts can: what do you *keep* if you
// abort a half-finished session? It matters because the two protocols fail very
// differently. Negentropy's need/have grow only in resolveLeaf, i.e. only when a
// range collapses to an IdList — so the curve is flat through the fingerprint-
// splitting rounds and then steps up. RIBLT's peel recovers nothing at all until
// ~1.35*d coded symbols have arrived, at which point the cascade yields everything
// at once; an aborted RIBLT session below that threshold yields literally zero.
//
// Whether negentropy's curve is a genuine staircase or (at small d) just a later,
// more expensive cliff of its own is exactly what this generator measures. We
// sweep d so the shape can be read off rather than assumed.
package reconcile

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ng "github.com/sourcenetwork/defradb/internal/db/p2p/negentropy"
)

// recoveryPoint is one sample of the recovery curve, taken after an initiator
// round completes. cumBytes counts every message in both directions so far —
// the same accounting comparison.csv's control_bytes uses.
type recoveryPoint struct {
	round    int
	cumBytes int
	items    int // len(need) + len(have) recovered so far
}

// measureRecovery drives the same session loop as measureNegentropy, sampling
// (bytes-so-far, items-recovered-so-far) after every Reconcile. The initiator
// returns to us between rounds, so no engine hook is needed: Round(), Need() and
// Have() are all readable mid-session.
func measureRecovery(t *testing.T, a, b *ng.Vector) []recoveryPoint {
	t.Helper()
	it := ng.NewInitiator(a)
	msg := it.Initiate()
	bytes := msg.EncodedSize()

	// The origin: the initiate message is on the wire, nothing is recovered yet.
	pts := []recoveryPoint{{round: 0, cumBytes: 0, items: 0}}

	for {
		resp, err := ng.Respond(b, msg)
		if err != nil {
			t.Fatalf("responder: %v", err)
		}
		bytes += resp.EncodedSize()

		next, done := it.Reconcile(resp)
		if err := it.Err(); err != nil {
			t.Fatalf("initiator: %v", err)
		}

		// Sample here: the initiator has now folded in everything round k told it.
		pts = append(pts, recoveryPoint{
			round:    it.Round(),
			cumBytes: bytes,
			items:    len(it.Need()) + len(it.Have()),
		})

		if done {
			break
		}
		bytes += next.EncodedSize()
		msg = next
	}
	return pts
}

// recoveryScenarios sweeps the difference size at a fixed set size. The shape of
// the negentropy curve is expected to change with d: at small d every id arrives
// in one final IdList (a cliff), while at large d many ranges resolve across
// different rounds (a staircase). Emitting all three lets the chart show that
// rather than assert it.
func recoveryScenarios() []scenario {
	var out []scenario
	for _, d := range []int{2, 100, 1000} {
		out = append(out, scenario{sweep: "recovery", shared: 10000, aOnly: d / 2, bOnly: d - d/2})
	}
	return out
}

// TestGenerateRecoveryData writes data/measured_recovery.csv.
// Enable with DEFRA_RECONCILE_REPORT=1.
func TestGenerateRecoveryData(t *testing.T) {
	if os.Getenv("DEFRA_RECONCILE_REPORT") == "" {
		t.Skip("set DEFRA_RECONCILE_REPORT=1 to regenerate the recovery dataset")
	}

	var b strings.Builder
	b.WriteString("approach,n,d,round,cum_bytes,items_recovered\n")

	for _, sc := range recoveryScenarios() {
		a := vecOf(t, append(seedRange(sharedBase, sc.shared), seedRange(aOnlyBase, sc.aOnly)...))
		bb := vecOf(t, append(seedRange(sharedBase, sc.shared), seedRange(bOnlyBase, sc.bOnly)...))

		pts := measureRecovery(t, a, bb)

		// Correctness guard, same as comparison_test: the session must end having
		// recovered exactly the symmetric difference, or the curve is meaningless.
		final := pts[len(pts)-1]
		if final.items != sc.d() {
			t.Fatalf("scenario %+v: recovered %d items, want d=%d", sc, final.items, sc.d())
		}

		for _, p := range pts {
			fmt.Fprintf(&b, "negentropy,%d,%d,%d,%d,%d\n",
				sc.nA(), sc.d(), p.round, p.cumBytes, p.items)
		}

		// Log the shape so a regression in "is it a staircase?" is visible in CI
		// output without opening the chart.
		firstRecovery := -1
		for _, p := range pts {
			if p.items > 0 {
				firstRecovery = p.round
				break
			}
		}
		t.Logf("recovery n=%-6d d=%-5d rounds=%d  first item at round %d  final=%dB",
			sc.nA(), sc.d(), final.round, firstRecovery, final.cumBytes)
	}

	out := filepath.Join("data", "measured_recovery.csv")
	if err := os.WriteFile(out, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write %s: %v", out, err)
	}
	t.Logf("wrote %s", out)
}
