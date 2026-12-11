# Test Scenario Walkthrough — Set Reconciliation

How the feature is verified, from pure-engine property tests up to real two-node libp2p
integration and cross-device benchmarks. The suite is **TDD-first**: every slice landed with a
failing (red) test first, confirmed red, then implemented to green.

---

## The test pyramid at a glance

```
            cross-device benchmark gate (Phase 5)   ← real hardware, manual gate
          ┌──────────────────────────────────────┐
          │ integration: real libp2p two-node     │  tests/integration/net/sync/reconcile/
          ├──────────────────────────────────────┤
          │ driver/wire: full session over wire   │  internal/db/p2p/*_test.go
          ├──────────────────────────────────────┤
          │ engine: property + oracle + algebra   │  internal/db/p2p/negentropy/*_test.go
          └──────────────────────────────────────┘
```

The discipline: prove the *algorithm* in isolation against an oracle, prove the *wire path*
converges without a datastore, then prove *real nodes* converge — and finally prove the *byte
win* is real on hardware.

---

## 1. Engine property tests (`internal/db/p2p/negentropy/`)

31 tests, green under `-race`, layered red → green per file.

### 1.1 Fingerprint algebra (`fingerprint_test.go`, `accumulator_test.go`)
- **Order independence:** `fp` of the same IDs in any order is equal (the `Σ mod 2^256` property).
- **Combinability:** `fp(A ∪ B)` is derivable by `Merge`-ing `acc(A)` and `acc(B)` — the property
  the segment tree and range-split rely on.
- **Count-fold:** two distinct sets that share an additive sum still produce different
  fingerprints (cancellation resistance).
- **Empty identity:** `EmptyFingerprint() == Accumulator{}.Finalize()`.

### 1.2 Sort-key total order (`sortkey_test.go`)
`heightBE8 ‖ cid` is a strict total order; `CompareBound` honors the `Min`/`Max` sentinels
everywhere (never `bytes.Compare` directly).

### 1.3 The oracle test (`oracle_test.go`) — the cornerstone
`TestReconcileMatchesNaiveSetDiff` partitions a 200-element universe into two overlapping sets
(A-only / B-only / shared / absent) across **25 random seeds**, runs a full session, and asserts:

```
need == B \ A      (exactly the IDs the initiator must pull)
have == A \ B      (exactly the IDs the peer is missing)
```

The oracle is a plain in-memory map diff — the simplest possible ground truth. This proves
**correctness independent of the wire format or any datastore**.

### 1.4 Bandwidth-scales-with-diff (`transport_test.go`)
An in-memory transport sums `Message.EncodedSize()` over a session and asserts bytes scale with
`|A △ B|`, **constant for identical sets**, swept across diff sizes 0, 1, k, n.

### 1.5 Adversarial / convergence bounds (`reconciler_test.go`)
- A peer returning **garbage fingerprints** terminates at `MaxRounds` with `Err()` set — no hang,
  no unbounded allocation.
- **Every message tiles `[Min, Max)`** — checked on *every* message in *every* session.

### 1.6 Micro-benchmarks
`BenchmarkVectorFingerprintScan` (linear: 6µs→5.9ms at n=100→100k) and the segment-tree
comparison (~280 ns flat at n=100k → ~21,000× the Vector at that size).

---

## 2. Driver / wire-session unit tests (`internal/db/p2p/*_test.go`)

These drive a **full multi-round session over the real CBOR wire layer** but without a datastore
(`reconcile_test.go`), asserting exact convergence for empty / identical / disjoint / partial
sets. Plus:

- **`protocol/reconcile_test.go`** — `ToWire`/`FromWire` round-trips all three modes, the
  `MaxBound` sentinel (via the `IsMax` flag), and rejects a bad-length fingerprint.
- **`message_test.go`** — `TestSend_PropagatesResponderError`: the regression test for the
  responder-error bug (verified failing without the `m → respMessage` fix), so a responder error
  can never again masquerade as an empty (converged) reply.
- **`reconcile_scheduler_test.go`** — dedup-in-flight (a duplicate `(peer, collection)` job is
  dropped) and distinct-jobs-run, race-clean.

---

## 3. Integration tests — real libp2p nodes (`tests/integration/net/sync/reconcile/`)

Written on the test-action framework (`testUtils.TestCase` with `EnableSetReconciliation: true`).
Each scenario walks a real two-node topology.

### 3.1 `reconcile_test.go` — per-document heads (M1)
- **Pull a missing doc:** node 1 lacks a doc; `ReconcileDocument` pulls and merges it.
- **Divergent heads converge:** both nodes update the same doc independently → two heads →
  reconcile → identical heads on both.
- **Disabled-flag errors:** with the flag off, the call returns `ErrSetReconciliationDisabled`
  (proves the gate).

### 3.2 `collection_test.go` — per-collection full-set (M2). Three scenarios:

**`TestReconcileCollection_ColdStart` — the headline path.** Node 0 has two docs, one with a
multi-block history (an `UpdateDoc` so the set is more than just heads). Node 1 has the *schema
but none of the data*. After `ConnectPeers`, node 1 calls `ReconcileCollection` and a subsequent
GraphQL query returns both docs at their latest values:

```
John Age 22 (after the update)   ·   Andy Age 25
```

This exercises the whole O(diff) cold-start path: reconcile the full composite block set, fetch
missing blocks directly, merge from tips.

**`TestReconcileCollection_PartialCatchUp`.** Both nodes share a base doc; node 0 diverges
locally (no subscription → not propagated); node 1 reconciles and picks up *only* the divergent
block (`Age 60`).

**`TestReconcileCollection_AlreadyConverged`.** Identical nodes → the session settles with an
empty need-set → the query is unchanged (`Age 21`). Proves the no-op converges cleanly (all-Skip
first round).

### 3.3 `autotrigger_test.go` — convergence with *no manual call*
`TestReconcileCollection_AutoTriggerOnConnect` is the automation proof. Node 0 creates and
**diverges a doc before the peers connect** (so pubsub *cannot* carry it). Both subscribe to the
collection topic, then `ConnectPeers`. There is **no `ReconcileCollection` action** — the
on-connect auto-trigger fires it. Convergence is asserted with the new **`WaitForState`** poll
helper:

```go
&action.WaitForState{
    NodeID:  1,
    Request: `query { Users { Name Age } }`,
    Check:   dataContains(`"Age":30`),
}
```

`WaitForState` re-queries until a predicate holds — the eventual-consistency assertion that
`WaitForSync` cannot express (it was added precisely to close this gap).

### 3.4 `bidirectional_test.go` — one call converges both peers
`TestReconcileCollection_Bidirectional_ConvergesBothNodes`: node 0 holds John-only, node 1 holds
Andy-only; a **single** `ReconcileCollection` call (which pulls need *and* pushes have) ends with
**both** nodes holding **both** docs.

---

## 4. Index unit tests (`internal/keys`, `internal/db`)

The persisted `'r'`-namespace index has its own coverage: key **round-trip**, **sorted-order**
(prefix scan yields sort order), **scope isolation** (one collection's entries don't bleed into
another's), **idempotency** (re-indexing a block is a no-op), and **backfill**
(`TestReconcileIndex_Backfill*` — enabling on an existing DB walks every doc's composite DAG;
disabling clears the sentinel so re-enabling rebuilds).

---

## 5. Benchmarks & the cross-device gate (Phase 5)

### 5.1 Control-traffic contrast (`tests/bench/reconcile/`)
Negentropy numbers are **measured from the real engine** (session over an in-memory transport,
bytes summed via `EncodedSize()`, need/have asserted equal to the exact symmetric difference);
the default sync is a **conservative lower-bound model** (naive full-id exchange). At a fixed
2-item diff:

| set size n | negentropy | default sync | reduction |
|--:|--:|--:|--:|
| 1,000 | 6.4 KB | 33 KB | 5× |
| 10,000 | 10.4 KB | 330 KB | 32× |
| 100,000 | 17.5 KB | 3.3 MB | **188×** |

Negentropy grows logarithmically; the baseline grows linearly. The documented **crossover** is
`d ≈ 5–10 % of n` — beyond that a flat exchange is no worse (that regime is cold-start, Phase 4's
direct-block path).

### 5.2 Real-node M1/M2 measurements
On real libp2p nodes (Apple M4 Pro, 10-doc post-partition divergence):

| approach | ctrlBytes | ctrlMsgs | blocks |
|---|--:|--:|--:|
| default doc-sync (1 broadcast) | 1,509 | 3 | 60 |
| M1 per-document (10 sessions) | 18,970 | 42 | 60 |
| **M2 per-collection (1 session)** | **2,172** | **4** | 60 |

The *honest* M1 result: at per-document scale reconciliation costs ~44× the control bytes (one
session per doc) — expected, and exactly the overhead M2's per-collection batching collapses
(~10× fewer round-trips). Identical payload either way.

### 5.3 Cross-device gate (`tests/bench/crossdevice/`, `phase-5-cross-device-gate.md`)
Six pass/fail sign-off criteria (integration green, tiny-diff win materializes, compute is
network-bound, index-write overhead ≤ ~15%, flag-off unchanged, cross-device convergence
correct). Criteria 1/4/5/6 met on M4 Pro (index overhead **~4.6%**; tiny-diff crosses below the
default by 200 docs). A **real two-Mac LAN run** (Mac mini ↔ MacBook) measured **8,588 vs 17,984
control bytes (2.09× fewer)**, both converged — matching the in-process numbers exactly.
Criterion 3 (per-session tree build on weaker ARM) and a second-device run are the paused
hand-off to the user/team; x86 is out of scope.

---

## 6. What is deliberately *not* tested yet (documented gaps)

- **Mixed flag-on/flag-off live topology** — the integration framework applies DB options
  uniformly per test-case, so an old-peer-fallback two-node test isn't expressible; the
  disabled-flag test covers the precondition, and real deployments exercise the fallback via
  libp2p protocol rejection.
- **cbindings `Reconcile*`** — stubs (not-implemented), C-entrypoint parity deferred.
- **ACP-aware fingerprints & adversarial caps** — designed (RFC §6/§10) but built in Phase 6/7;
  the MVP is scoped to public/replicator collections, where the leak does not apply.
</content>
