# The case for range-based set reconciliation — Phase 2 → Phase 3 gate

**Date:** 2026-06-25
**Status:** Phase 2 (reconciler core) complete. This is the benchmark-first
evidence gate before committing to Phase 3 (the per-document heads MVP).
**Artifacts:** `tests/bench/reconcile/` (generator, data, plots, `index.html`).

## The question

Before wiring Negentropy to the network, is the algorithmic win real and large
enough to justify Phase 3+? Concretely: how much **control traffic** does it take
to discover *which blocks two peers are missing*, default sync vs RBSR?

Both approaches transfer the same payload afterwards (the `d` blocks of the
symmetric difference). The contest is purely the **coordination cost of finding
the difference**.

## Method (one paragraph)

Negentropy numbers are **measured from the real Phase-2 engine**
(`internal/db/p2p/negentropy`): a full session is driven over an in-memory
transport, control bytes are summed `Message.EncodedSize()`, and the recovered
need/have set is asserted equal to the exact symmetric difference. The default
sync is **modelled** as a naive full-identifier exchange (initiator sends all `n`
ids; responder replies with the `d` ids of the difference) — a *generous lower
bound*, since the real DAG walk ships block headers with links, not bare CIDs. The
per-id byte unit is identical on both sides. Full methodology and caveats:
`tests/bench/reconcile/README.md`.

## Headline result

At a **fixed 2-item difference**, as the set grows:

| set size n | negentropy | default sync | reduction |
|--:|--:|--:|--:|
| 1,000 | 6.4 KB | 33 KB | 5× |
| 10,000 | 10.4 KB | 330 KB | 32× |
| 100,000 | 17.5 KB | 3.3 MB | **188×** |

Negentropy control bytes grow **logarithmically** (2.6 KB → 17.5 KB while the set
grows 1000×); the default grows **linearly**. See `plots/01_bytes_vs_n.svg` and
`plots/02_reduction_vs_n.svg`.

**Real-harness anchor:** the Phase-0 full-DAG-walk harness measures the default's
`ctrlBytes` at 1,509 B for 10 docs and 3,190 B for 50 docs — empirically `O(#docs)`,
matching the modelled baseline's shape. The `SyncDocuments` request literally
carries a per-document id list.

## The honest boundaries (so the case survives scrutiny)

1. **Crossover.** With the set fixed at `n=10k`, Negentropy scales with `d` and
   crosses the flat full-exchange line at **`d ≈ 5–10 % of n`**. When most of the
   set differs (e.g. cold-starting a large collection), full exchange is no worse —
   that regime is Phase 4's direct block-set reconciliation, not Phase 3's job.
   (`plots/03_bytes_vs_d.svg`.)
2. **Round-trips.** Negentropy spends a few more (logarithmic, ≤4 in these sweeps)
   round-trips to buy the byte savings; the default needs one. The byte win
   dominates wherever bandwidth/contention — not latency — is the constraint.
   (`plots/04_rounds_vs_n.svg`.)
3. **Model, not capture.** The baseline is a lower-bound model; the win is
   therefore *conservative*. `EncodedSize()` is the engine's stable size proxy, not
   the final CBOR wire codec (Phase 3).

## Recommendation

**Proceed to Phase 3.** The win is real, measured against the actual engine, and
large (1–2 orders of magnitude) precisely in the **small-difference / large-set**
regime — steady-state anti-entropy and incremental-tail catch-up between peers
that already share most history. That is exactly the MVP Phase 3 targets. The
crossover and round-trip costs are well-characterised and bound where RBSR should
*not* be used, which de-risks the rollout (default-off, opt-in) rather than
undermining it.

Phase 5's cross-device gate should re-confirm the engine-side compute cost
(fingerprint scan) holds on weaker hardware; this comparison covers control
traffic, not compute.
