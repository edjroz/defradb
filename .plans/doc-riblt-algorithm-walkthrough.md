# Algorithm Walkthrough — RIBLT (Rateless Invertible Bloom Lookup Tables) Set Reconciliation

This document walks through RIBLT step by step, from the data model up to a full worked
session, mirroring `.plans/doc-algorithm-walkthrough.md` (our Negentropy/RBSR walkthrough) so
the two can be read side by side. Unlike that document it is **not** grounded in our code —
we have no RIBLT implementation — it is grounded in the paper it comes from and its reference
implementation:

> Lei Yang, Yossi Gilad, Mohammad Alizadeh — *"Practical Rateless Set Reconciliation"*,
> ACM SIGCOMM 2024. Reference Go implementation: `github.com/yangl1996/riblt`.

Where a concept has a direct counterpart in `internal/db/p2p/negentropy/`, the contrast is
called out inline. Section 9 collects the pros/cons.

---

## 1. The problem in one sentence

Same problem, same sentence: two peers each hold a set of block CIDs; find the symmetric
difference `A △ B` while exchanging data proportional to the *size of that difference*.

The difference is the cost model. Negentropy costs `O(d · log n)` bytes over `O(log n)`
interactive rounds. RIBLT costs `O(d)` bytes — **independent of n** — over what is essentially
**half a round trip**: one side streams, the other side decodes and says "stop".

---

## 2. Three ingredients

Where RBSR needs *a total order, a combinable fingerprint, and a stateless responder*, RIBLT
needs exactly three different things:

1. **Fixed-width item symbols with a XOR group structure**, so any subset of items can be
   summed into one cell and any item can later be *subtracted back out*.
2. **A deterministic, infinite index mapping** from each item to the coded symbols it
   participates in, with density decaying as `~1/i` — the "rateless" part.
3. **Sketch subtraction**: the coded stream of `A` minus the locally-computed coded stream of
   `B` is itself a coded stream of `A △ B` — shared items cancel *algebraically*, before any
   decoding happens.

### 2.1 Item symbols — fixed width XOR cells

Every item must be a fixed-width bit string so XOR is well defined. For DefraDB this is
convenient: our reconciled items are CIDv1 `dag-cbor/sha2-256` CIDs, which are a uniform
36 bytes — the raw CID can *be* the symbol. (If item widths ever varied, the symbol would have
to be `H(item)` and recovered hashes would need an extra resolve round to map hash → CID for
`need` items we don't hold. Worth pinning as an implementation precondition.)

> Contrast: RBSR never needs fixed width — IDs travel in explicit `IDList`s — but it *does*
> need `SortKey`'s strict total order. RIBLT needs no order at all: there is no analogue of
> `sortkey.go`, `MinBound`/`MaxBound`, or the sorted `'r'`-namespace index.

### 2.2 The coded symbol — the accumulator analogue

A **coded symbol** is one cell of the sketch:

```
CodedSymbol = ( sum      = XOR of member item symbols      // 36 B for our CIDs
              , checksum = XOR of H(item) for members       // e.g. 8 B
              , count    = signed number of members )       // varint
```

This is RIBLT's counterpart to our `Accumulator = (Σ SHA256(id) mod 2^256, count)`:

- **XOR is associative, commutative, and self-inverse.** The self-inverse part is what our
  additive accumulator does *not* give us and is the heart of RIBLT: adding an item twice
  removes it, so `sketch(A) ⊕ sketch(B)` cancels every shared item and leaves a sketch of
  `A △ B` alone. Our accumulator can only *compare* ranges; a XOR cell can be *inverted*.
- **The checksum defeats false peels.** A cell whose `count = ±1` should contain exactly one
  item; that is trusted only if `checksum == H(sum)`. This plays the role our
  `uvarint(count)` fold plays against cancellation — with an 8-byte checksum a false peel is
  a `~2^-64` event per check.
- **The count is signed.** After subtraction, `count = +1` means "in the remote set only",
  `count = -1` means "in mine only" — which is exactly how the decoder recovers both `need`
  and `have`, the same two outputs our `resolveLeaf` produces.

### 2.3 The rateless mapping — why no size estimate is needed

Classic (fixed-size) IBLT has a fatal flaw for our use case: the table must be sized
`~1.35 × d` cells *before* you know `d`. Undersize it and decoding fails entirely — restart
with a bigger table. Every deployment grows an "estimator" protocol bolted on the front.

RIBLT deletes the estimator by making the sketch an **infinite stream**. Coded symbols are
indexed `0, 1, 2, …` and each item participates in an infinite, deterministic, pseudo-random
subset of indices (seeded by the item's hash) whose density decays as `~1/i`:

- coded symbol 0 contains **every** item;
- an item participates in only `Θ(log m)` of the first `m` coded symbols;
- the low-index prefix of the stream *is* a well-proportioned IBLT for small `d`, and every
  longer prefix is one for a larger `d`.

The encoder just keeps emitting symbols until the decoder says stop. Expected symbols to
decode a difference of size `d`: **≈ 1.35 × d** for large `d` (somewhat higher constants at
very small `d`), with high probability.

> Contrast: RBSR needs no estimate either, but achieves it *interactively* — each round
> halves in on the difference. RIBLT achieves it *obliviously* — the encoder learns nothing
> and adapts to nothing; the decoder alone decides when enough has arrived.

---

## 3. The wire format

A session is a single stream in one direction plus a terminator in the other:

```
B → A:  CodedSymbol(0), CodedSymbol(1), CodedSymbol(2), ...   // ~50 B each for our CIDs
A → B:  STOP                                                   // after successful decode
```

There is no range tiling, no modes, no `Skip`/`Fingerprint`/`IDList` — the entire message
grammar of `message.go` has no counterpart. One symbol shape, streamed.

Per-symbol size for DefraDB items: `36 (CID) + 8 (checksum) + ~1 (count)` ≈ **45–50 bytes**
framed. So a `d = 2` difference decodes after a handful of symbols — a few hundred bytes,
regardless of whether `n` is 100 or 100,000.

---

## 4. The two roles

The role structure *inverts* ours. In RBSR the **responder** is stateless and the initiator
holds session state. In RIBLT the **encoder** is (nearly) stateless and oblivious, and all the
working state lives in the **decoder**.

### 4.1 Encoder (the remote peer, B)

For each requested index `i`, XOR together the item symbols, checksums, and counts of every
local item whose mapping includes `i`, and send the cell. That's the whole role. It never
learns what A holds, never sees a fingerprint, never branches. With a **maintained sketch**
(a stored prefix of `m` cells, updated on every local add/delete at `O(log m)` XORs per
commit), producing the stream is a read; without one, the encoder pays an `O(n log m)`
enumeration per session — the analogue of our per-session `SegmentTree` build.

### 4.2 Decoder (the initiator, A)

1. Compute the same coded symbols over its *own* set (same deterministic mapping).
2. **Subtract**: for each received cell `i`, XOR B's cell with its own cell `i` (counts
   subtract). The residual stream now sketches only `A △ B`.
3. **Peel**: find any residual cell with `count = ±1` and `checksum == H(sum)` — a *pure*
   cell. Its `sum` **is** one missing item. Record it (`need` if `+1`, `have` if `-1`), then
   XOR it back out of every other residual cell its mapping touches — which typically makes
   new cells pure, cascading.
4. If peeling stalls (no pure cells, nonzero residual), wait for more symbols and resume.
5. When every residual cell is zero, the difference is fully recovered → send `STOP`.

> Contrast with `Initiator`/`resolveLeaf`: same outputs (`need`, `have`), but ours are read
> directly off explicit `IDList`s after log-rounds of narrowing; RIBLT's are *solved for*
> from a linear system by peeling, all client-side.

---

## 5. Why it decodes — and why it's cheap

- **Cancellation does the discovery.** RBSR spends its round-trips *locating* the difference
  inside the keyspace. RIBLT never locates anything: the shared majority annihilates itself
  in the subtraction step at zero communication cost. What remains on the wire is only ever
  about the difference — hence `O(d)` with no `log n` factor.
- **Peeling converges w.h.p.** The `~1/i` density is engineered so that, once
  `≈ 1.35 d` cells arrive, the "pure cell" cascade consumes the whole residual with high
  probability — same mathematics family as LT/fountain-code decoding. It is *probabilistic*:
  an unlucky prefix just means reading a few more symbols; a corrupted or adversarial stream
  means it may never terminate (see caps below).
- **Bandwidth ∝ diff, exactly.** Not `d · log n` — just `~1.35 d` cells. At our headline
  scenario (`n = 100k, d = 2`) that is ~few hundred bytes vs Negentropy's measured 17.5 KB
  vs the 3.3 MB naive baseline.

### Caps — the guardrails a DefraDB implementation would need

RBSR's guardrails (`caps.go`) bound an *interactive* protocol; RIBLT's must bound an
*open-ended stream*. Proposed mirrors:

| Guardrail (proposed)   | Role                                                             | RBSR counterpart      |
|------------------------|------------------------------------------------------------------|-----------------------|
| `MaxCodedSymbols`      | hard cap on cells per session — a decoder that never says STOP (or a difference far larger than expected) can't pull unbounded traffic | `MaxRounds`           |
| `SymbolBatchSize`      | cells per frame, so the stream is chunked and flow-controlled    | `MaxRangesPerMessage` |
| checksum width (8 B)   | false-peel probability                                           | count-fold in `fp()`  |
| `MaxFrameBytes` (16MiB)| frame guard, shared with the message layer                       | same                  |
| decode timeout         | stalled-peel sessions terminate                                  | `MaxRounds` backstop  |

Note the trust inversion: in RBSR a malicious **initiator** can only burn its own capped
round budget against a stateless responder. In RIBLT a malicious **decoder** ("keep
streaming, I'm not done") attacks the encoder's bandwidth, and a malicious **encoder**
(garbage cells) attacks the decoder's memory/CPU — both sides need caps.

---

## 6. A worked session

Same sets as the RBSR walkthrough:

```
Decoder  A = [ c1 c2 c3 c4 c5 c6 c7 ]
Encoder  B = [ c1 c2 c3 c4 c5 c6 c7  c8 ]   // B has one extra block, c8
```

**Step 0 — B streams cell 0.** Coded symbol 0 contains *every* item:

```
B → A:  cell₀ = ( c1⊕c2⊕…⊕c8 ,  H(c1)⊕…⊕H(c8) ,  count=8 )
```

**Step 1 — A subtracts.** A computes its own cell 0 over `[c1..c7]` and XORs:

```
residual₀ = ( c8 ,  H(c8) ,  count = 8−7 = +1 )
```

**Step 2 — A peels.** `count = +1` and `checksum == H(sum)` → pure. The cell's `sum` **is**
`c8`, sign `+1` → in B only → `need = [c8]`, `have = []`. Residual is now all-zero →

```
A → B:  STOP        // converged after ONE coded symbol (~50 bytes), zero narrowing rounds
```

Compare the RBSR session for the same sets: 3 messages (fingerprint → id-list of all 8 CIDs
→ skip), ~1.5 round trips. Both tiny in absolute terms — the shapes differ, not the verdict.

### The large-set case (where the contrast shows)

`n = 100,000` shared blocks, `d = 2` (one missing on each side). RBSR: ~5 rounds of
16-way splitting, 17.5 KB (measured). RIBLT: the shared 100k items cancel in subtraction;
after a handful of cells both residual items peel out — **a few hundred bytes, half a round
trip**, and the encoder never even enumerated a range. This regime — small diff, large shared
set, and especially *high-latency links* where RBSR's rounds hurt — is RIBLT's home turf.

### The case that flips it

Reconcile *only the recent history* — say, blocks at height > h. RBSR does this natively:
`[SortKey(h,·), MaxBound)` is just a range; the ordered index makes any sub-window a
first-class session. RIBLT has no order and no ranges: a sketch covers the *whole* set, so
partial reconciliation needs a separately maintained sketch per predicate. Likewise `d ≈ n`
(cold start): `1.35 × n` cells at ~50 B each is *worse* than shipping the plain CID list, and
both lose to our M2 full-set path.

---

## 7. From decoded difference to converged state (the hand-off)

Identical to RBSR — and this is deliberate, because it's the boundary that makes either
protocol safe in DefraDB. RIBLT stops at "here is `need` / `have`". Because our symbols are
raw CIDs, the recovered `need` items are directly fetchable content-addressed blocks: hand
them to the existing `syncDAG` + `db.Merge` machinery (heads scope) or the composite-fetch +
tips-merge path (collection scope), exactly as `.plans/doc-algorithm-walkthrough.md` §7
describes. Signature verification and parent-first causal ordering are enforced by that
layer, not the reconciler; content forgery remains impossible because fetches are
content-addressed. **Discovery-only** stays the design principle regardless of which
discovery engine runs.

---

## 8. Costs where RBSR keeps an index (`segment_tree.go` mirror)

Our `SegmentTree` exists because sessions ask many range-fingerprint queries. RIBLT asks no
queries — its standing-state question is different: *how fast can the encoder produce cells?*

- **No maintained sketch**: encode-on-demand costs `O(n log m)` hashing/XOR per session —
  cheap CPU-wise but touches the whole set every sync (the very thing our maintained `'r'`
  index avoids on the RBSR side).
- **Maintained sketch**: store a prefix of `m` cells; each local add/delete XORs into the
  `O(log m)` cells that item maps to — a per-commit write tax directly comparable to our
  measured ~4.6% ordered-index write (chart 10), and it must live in the same transaction as
  block persistence, same as the `'r'` namespace. If a session ever needs cells beyond `m`,
  extension requires one full enumeration.

Either way there is no sorted structure, no seek, no bounds arithmetic — the whole
`sortkey.go`/`segment_tree.go` axis of our implementation simply doesn't exist, replaced by
hash-map + XOR arithmetic.

---

## 9. Pros and cons — the honest table

| Axis | RBSR / Negentropy (ours) | RIBLT |
|---|---|---|
| Control bytes | `O(d · log n)` — measured 17.5 KB @ n=100k, d=2 | **`O(d)`**, ~1.35·d cells — hundreds of bytes at same point |
| Round trips | 2–4 interactive rounds (log n) | **~½ round trip** (stream + STOP) — dominant win on high-RTT links |
| Determinism | **Deterministic** convergence, fixed round bound | Probabilistic peel; tail variance in symbols needed (p99 matters) |
| Partial / range sync | **Native** — any `[lo, hi)` window (e.g. height > h) | None — whole-set sketches only; per-predicate sketches otherwise |
| Standing cost | Ordered `'r'` index, ~4.6% write tax; per-session tree build | Either O(n log m) encode per sync **or** maintained sketch with its own per-commit XOR tax |
| Item requirements | Total order over IDs | **Fixed-width IDs** (fine for our uniform 36-B CIDs) |
| Multi-peer | One interactive session per edge | **Broadcastable** — one stream serves every behind peer simultaneously |
| DoS surface | Stateless responder; initiator burns own capped rounds | Both sides need caps: unbounded-pull vs garbage-stream attacks |
| Membership privacy | Fingerprints/id-lists leak set info pre-ACP | Equivalent leak: an empty-set decoder recovers the entire remote set from ~1.35·n cells |
| Cold start (d ≈ n) | Loses to flat exchange; M2 full-set path is the answer | Also loses (~1.35·n cells > plain CID list) — neither replaces M2 |
| Maturity here | Implemented, benchmarked, gated (Phases 0–4) | Paper + teammate's implementation; nothing wired to our harness |

**Rule of thumb:** RIBLT dominates when the difference is small, the link is slow, or one
stream must serve many peers. RBSR dominates when you need determinism, range-scoped
sessions, or an already-maintained ordered index doing double duty. Neither wins cold start.
They are not mutually exclusive: both stop at a need-set and share the same merge hand-off,
so they could coexist behind the same discovery interface — which is exactly what the
comparison benchmarks (`.plans/riblt-comparison-charts.md`) are scoped to inform.
