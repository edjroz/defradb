# Algorithm Walkthrough — Negentropy Range-Based Set Reconciliation

This document walks through the algorithm step by step, from the data model up to a full
worked session. It is implementation-grounded: every concept maps to a symbol in
`internal/db/p2p/negentropy/`.

---

## 1. The problem in one sentence

Two peers each hold a set of block CIDs; find the symmetric difference `A △ B` (what each one
is missing) while exchanging data proportional to the *size of that difference*, not the size of
the sets.

A naive approach — "send me all your CIDs, I'll tell you which I lack" — costs `O(n)` regardless
of how similar the sets are. Negentropy costs `O(diff · log n)`.

---

## 2. Three ingredients

Range-based reconciliation needs exactly three things over the item set:

1. **A total order** over item IDs, so a "range" `[lo, hi)` is well-defined.
2. **An associative, commutative fingerprint** over any range, so two peers can compare a whole
   range in 16 bytes and so a range's fingerprint can be *combined* from its sub-ranges.
3. **A stateless responder**, so a session is just a function of the incoming message.

### 2.1 Total order — the sort key (`sortkey.go`)

```
SortKey(height, cid) = heightBE8 || cid          // 8-byte big-endian height, then raw CID
```

Ordering by height first groups items into causal layers (useful when we later fetch in
DAG order); appending the full CID breaks height ties and guarantees a **strict total order**.
Two sentinels bound the keyspace:

- `MinBound` = empty-but-non-nil slice — orders before every real key.
- `MaxBound` = `nil` slice — the exclusive "+infinity" upper bound.

All comparisons go through `CompareBound`, which treats `nil` as greater than everything. Real
keys are always ≥ 8 bytes and non-nil, so `nil` is unambiguously the max sentinel.

> Heads-only sessions pass `height = 0`, collapsing the sort key to plain CID-byte order. Both
> peers compute identical keys for any shared CID *without loading the block*, which is why the
> heads MVP needs no height lookup.

### 2.2 Fingerprint — additive accumulator (`accumulator.go`, `fingerprint.go`)

```
Accumulator = ( Σ SHA256(id)  mod 2^256 ,  count )
fp(range)   = SHA256( sum32 || uvarint(count) )[:16]
```

Why this exact shape:

- **`Σ … mod 2^256` is associative and commutative.** Folding the same IDs in any order yields
  the same sum, and `acc(A ∪ B) = acc(A) ⊕ acc(B)` via `Accumulator.Merge` in `O(1)`. This is
  the combinability that lets the responder split a range and the segment tree answer range
  fingerprints in `O(log n)`.
- **The count fold defeats cancellation.** Plain XOR (or a bare additive sum) can be tricked: two
  distinct sets can share a sum. Folding `uvarint(count)` into the outer hash makes such
  collisions produce different fingerprints.
- **Truncation to 16 bytes** keeps the wire form compact; collision odds are negligible at
  realistic range sizes.

`EmptyFingerprint()` = `Accumulator{}.Finalize()` is the identity element (the fingerprint of an
empty range).

### 2.3 Stateless responder

The responder never stores per-session state. Each request is answered purely from its own local
set over the bounds carried in the message. A malicious initiator can therefore only burn its own
(capped) round budget — a core Negentropy security property.

---

## 3. The message format (`message.go`)

A `Message` is an ordered list of `Range`s that **tiles** `[MinBound, MaxBound)` — i.e. each
range's `UpperBound` is the next range's implicit lower bound, and the last range's upper bound
is `MaxBound`. Each `Range` carries a `Mode`:

| Mode          | Meaning                                                        | Payload         |
|---------------|---------------------------------------------------------------|-----------------|
| `Skip`        | This range is settled — both sides agree, drop it.            | —               |
| `Fingerprint` | "Here is my 16-byte fingerprint for this range."              | `Fingerprint`   |
| `IDList`      | "This range is small and we disagree — here are its exact IDs." | `[][]byte` CIDs |

A message where every range is `Skip` (`IsAllSkip()`) means **converged**.

---

## 4. The two roles

### 4.1 Initiator (`reconciler.go` — `Initiator`)

The initiator drives the session and is the only side that *learns the answer* (its `need` and
`have` sets). It is single-use. Its key invariant: **it never changes the range tiling.** Each
round it maps every incoming range to exactly one outgoing range:

- incoming `Skip` → outgoing `Skip`
- incoming `Fingerprint`: recompute its own fingerprint over the same window; if equal →
  `Skip`, else echo its own `Fingerprint` back (still disagreeing — let the responder refine).
- incoming `IDList` → consume it (`resolveLeaf`), then emit `Skip`.

`resolveLeaf` is where the difference is recorded: for the responder's IDs not held locally →
add to `need`; for local IDs the responder didn't list → add to `have`.

### 4.2 Responder (`reconciler.go` — `Respond`)

Stateless. For each incoming range it recomputes its own fingerprint over the window and decides:

```
incoming Skip / IDList            -> Skip                      (initiator already settled it)
Fingerprint matches               -> Skip                      (range agrees, dismissed wholesale)
Fingerprint mismatch, small range -> IDList (the window's IDs) (j - i <= IDListThreshold)
Fingerprint mismatch, large range -> split into BranchingFactor sub-ranges, each a Fingerprint
frame guard (too many ranges)     -> echo Fingerprint unsplit  (defer; keeps message bounded)
```

`splitRanges` divides a window `[i, j)` into up to `BranchingFactor` contiguous buckets. Each
bucket's upper bound lands on a **real item sort key** (exclusive), so the peer derives an
identical window via `Seek`. The output always tiles the same keyspace as the input.

---

## 5. Why it converges — and why it's cheap

- **Convergence.** Every disagreeing `Fingerprint` range is either listed (if ≤
  `IDListThreshold`) or split into `BranchingFactor` pieces. So each round the size of any
  still-disagreeing range divides by the branching factor → `O(log_B n)` rounds. A `MaxRounds`
  cap (32) backstops adversarial non-convergence.
- **Bandwidth ∝ diff.** A range whose fingerprints match becomes one `Skip` and is *never
  enumerated* — the entire shared majority is dismissed in a single 16-byte comparison. Only
  ranges straddling a real difference keep splitting, and they bottom out at small `IDList`s.
  Total bytes therefore scale with `|A △ B| · log n`, not `|A ∪ B|`.

### Caps (`caps.go`) — the guardrails

| Constant               | Value | Role                                              |
|------------------------|-------|---------------------------------------------------|
| `BranchingFactor`      | 16    | sub-ranges per split → `log_16 n` rounds          |
| `MaxRounds`            | 32    | hard session cap (anti round-amplification)       |
| `IDListThreshold`      | 64    | switch from split to id-list                      |
| `MaxIDsPerRange`       | 64    | id-list never exceeds this                        |
| `MaxRangesPerMessage`  | 16384 | frame guard; defer refinement past this           |
| `MaxFrameBytes`        | 16MiB | matches the message-layer frame cap               |

---

## 6. A worked session

Sets (heads-only, height 0, IDs shown as letters in sort order):

```
Initiator A = [ c1 c2 c3 c4 c5 c6 c7 ]
Responder B = [ c1 c2 c3 c4 c5 c6 c7  c8 ]   // B has one extra block, c8
```

**Round 0 — initiate.** A sends one range `[Min, Max)` with `fp(A)`.

```
A → B:  [ (Max, Fingerprint=fp(A)) ]
```

**Round 1 — responder compares.** `fp(A) ≠ fp(B)` (B has c8). The range (8 items) exceeds
`IDListThreshold`? No — 8 ≤ 64, so B lists. (With a large set it would *split* here instead.)

```
B → A:  [ (Max, IDList=[c1..c8]) ]
```

**Round 1 (cont) — A resolves the leaf.** `resolveLeaf` compares B's `[c1..c8]` against A's
`[c1..c7]`: c8 is in B but not A → `need = [c8]`. Nothing in A is missing from B → `have = []`.
A emits `Skip` for the range. The outgoing message is all-`Skip` → **done**.

```
A → B:  [ (Max, Skip) ]      // converged
```

A now holds `need = [c8]`, `have = []`. It hands `c8` to the existing `syncDAG`/`Merge` path,
which fetches c8 (and any of its ancestors it lacks, stopping at `IsMerged`) and merges
parent-first.

### The large-set case (where the win shows)

If A and B each held 100,000 blocks differing only in c8, round 1 would **split** `[Min, Max)`
into 16 buckets; 15 of them fingerprint-match → `Skip` (dismissed, never listed); only the
bucket containing c8 disagrees and splits again. After `log_16(100000) ≈ 5` rounds the
disagreeing range is ≤ 64 items and is listed. Total exchanged: a few KB — vs ~3.3 MB to ship
all 100k CIDs. (Measured: **188× reduction** at n = 100k, d = 2.)

---

## 7. From need-set to converged state (the hand-off)

Reconciliation stops at "here is the set of missing CIDs." Causal ordering is *not* re-derived
in the engine — it is re-imposed by the existing merge:

- **Heads scope.** Each `need` head is handed to `syncDocumentDAG → syncDAG`, which recurses its
  parents, stops at `IsMerged` blocks, and `db.Merge`s parent-first.
- **Collection (full-set) scope.** Missing composite blocks are fetched directly by CID (no DAG
  walk), persisted, then merged from the **tips** of the fetched set — blocks not referenced as a
  parent by any other fetched block. In a Merkle-CRDT, lacking a parent implies lacking all its
  descendants, so the need-set's tips are exactly the peer's new heads. Merging from a tip walks
  the now-local blocks parent-first; field blocks ride that walk on demand.

Signature verification is preserved on both paths; content forgery is impossible because fetches
are content-addressed (a CID mismatch is rejected at the exchange layer).

---

## 8. The `O(log n)` fingerprint index (`segment_tree.go`)

The session asks for *many* range fingerprints (one per range, per round). Scanning the set for
each (`Vector`, `O(n)`) is fine for the small heads set but not for a 100k-block collection. The
`SegmentTree` is an iterative segment tree of combinable `Accumulator`s over the sorted items: a
range fingerprint is the `Merge` of `O(log n)` node accumulators. It is a drop-in `Storage`,
proven equivalent to the `Vector` across all ranges. Measured: full-range fingerprint at n=100k
is **~280 ns (flat)** vs the Vector's **~5.8 ms (linear)** — ~21,000× at that size. It is built
once per session from the sorted index; a maintained-across-writes tree is a future option.
</content>
