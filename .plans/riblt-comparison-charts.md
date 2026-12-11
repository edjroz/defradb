# RIBLT vs RBSR — extending the evidence report for a two-approach comparison

**Status: parked — blocked on the RIBLT implementation.** A team member has an
implementation of RIBLT (Rateless Invertible Bloom-Filter Lookup Tables) and wants
to run it through our reconciliation evidence report
(`tests/bench/reconcile/index.html`, regenerated with
`make test:bench-reconcile-report`). The approaches have different strengths, so a
fair comparison needs more than re-running the existing charts. This doc records
what to add, why, and what we need from their side — so the work is scoped and
ready once their implementation takes shape. **Nothing here is buildable today**
except the fairness prep noted at the end.

## The structural difference (why new charts are needed)

The two approaches don't just differ in constants — they differ in **which axis
they are insensitive to**:

| | RBSR (range-based, negentropy) | RIBLT (rateless IBLT) |
|---|---|---|
| Control bytes | O(d·log n) — grows with set size | **O(d)** — independent of n (≈1.35–1.7× d × symbol size) |
| Round-trips | 2–4 interactive rounds (log n) | **~one-way streaming** (symbols until decode + ack) |
| Determinism | Deterministic convergence | Probabilistic peeling decode — symbol count is a distribution |
| Standing cost | Per-commit ordered-index write (~4.6%, chart 10) | Either a maintained incremental sketch (per-commit) or O(n) encode per sync |
| Range/partial sync | Natural (prune subranges) | Not natural — whole-set sketch |
| Multi-peer | One interactive session per edge | **Coded symbols are broadcastable** — one stream can serve every behind peer |

Consequence: our current report is **structurally biased against RIBLT's main
strength**. Every bench runs at loopback RTT ≈ 0, so RBSR's extra round-trips cost
nothing and RIBLT's one-way streaming advantage is invisible. Bytes-only charts
also hide it.

## Tier 1 — existing charts, add an `approach=riblt` series

The plot machinery keys off the `approach` CSV column, so these are cheap once
their encoder runs behind our harness:

| Chart | What the RIBLT series shows |
|---|---|
| 01/02 — bytes vs n (d fixed) | **RIBLT's headline**: flat line (O(d), n-independent) vs RBSR's log growth vs default's linear. Three regimes, one chart. |
| 03 / 12 / 15 — bytes vs diff d | Head-to-head: both grow with d but with different constants; where they cross **each other** (not just default) is new information. |
| 11 — crossdevice star sweep | Broadcastability: one symbol stream can serve all behind peers in a star vs RBSR's per-edge sessions. Total network bytes vs node count may diverge sharply. |
| 13/14 — depth invariance | Sanity check RIBLT is also head-first (expected). Keeps the comparison honest. |

## Tier 2 — new charts the current report can't express

Ordered by decision value:

1. **Wall-clock vs link latency (RTT sweep).** Sweep simulated RTT
   (0/25/100/300 ms — `tc`/dummynet or artificial delay in the harness) and plot
   total sync time per approach. RBSR pays interactive rounds; RIBLT streams
   one-way. This is where the two intuitions actually collide — the single most
   decision-relevant addition.
2. **Regime map (heatmap).** 2D grid: n × d, cell color = winning approach on
   control bytes (or total time at a stated RTT). The verdict-shaped chart a
   decision meeting reads; everything else is evidence.
3. **Compute cost per sync, vs n and vs d.** RBSR: session tree build (~31ms @
   n=100k, amortised). RIBLT: encode touches the whole set per sync unless a
   sketch is maintained; decode scales with d. Matters on constrained devices —
   exactly the Phase-5 ARM story.
4. **Maintenance cost apples-to-apples (extend chart 10).** Grouped bar:
   *write-path tax vs sync-path tax*. RBSR: ~4.6% per-commit index write. RIBLT:
   maintained sketch (per-commit, measure the same way) or nothing maintained
   (zero write cost, O(n) encode per sync — the cost moves into item 3).
5. **Tail behavior / variance.** RBSR is deterministic; RIBLT's symbols-needed
   for fixed d is a distribution. Plot p50/p95/p99 overhead (CDF or percentile
   bands) over repeated runs. Mobile-sync decisions care about p99, not the mean.
6. **Bytes-per-differing-item (normalized efficiency).** y = control bytes ÷ d,
   vs n. RIBLT ≈ flat ~1.5×symbol-size band; RBSR a log curve. Good summary chart
   for APPROVAL.md.

## Fairness guardrails (state them in the report, don't just apply them)

- **Same item universe**: both reconcile the same set (collection block/doc CID
  set), same serialization, measured by the same `CountingHost`
  (`tests/bench/sync.Decorator`) — otherwise the comparison is dead on arrival.
- **Same convergence check**: identical block/document sets (`stateMatch`), so
  "finished" means the same thing.
- **Symbol size disclosed**: RIBLT bytes are proportional to symbol size; pin it
  in the report key.
- **Payload identity**: keep the existing discipline — only *discovery* cost
  differs; payload must match across approaches in every measured run.

## What we need from the RIBLT implementation

To wire it into the harness the way RBSR is wired:

1. An encoder/decoder callable behind the bench harness (`tests/bench/sync`
   pattern) over our CID/docID sets — so runs are **measured, not modelled**.
2. Its transport traffic on a distinguishable libp2p protocol ID (so
   `CountingHost` attributes control bytes automatically).
3. Symbol size + any tunables (checksum width, mapping density) fixed and
   documented per run.
4. If a maintained incremental sketch mode exists: a hook on the local-commit
   path so item 4's write-tax measurement is symmetrical with chart 10.
5. Statement of decode-failure handling (keep streaming? restart?) — feeds the
   tail-variance chart.

## Data/schema impact (when it happens)

- `data/comparison.csv` and the `measured_*.csv` files gain `approach=riblt`
  rows — schema otherwise unchanged.
- `plot.py` grows a third series color + the Tier-2 renderers (RTT sweep,
  heatmap, percentile bands). Pure-stdlib SVG constraint stays.
- New data files: `measured_rtt.csv`, `measured_riblt_variance.csv` (names
  indicative).

## Pivot routes

- **If their implementation stalls**: Tier-2 items 1–2 can still be *modelled*
  from published RIBLT overhead constants (à la charts 01–04's modelled
  baseline) — clearly labeled modelled, useful for an early directional read.
- **If broadcastability proves hard to wire into the star bench**: drop that
  series from chart 11 rather than approximate it; note it as untested.
- **If RTT simulation is flaky on macOS** (dummynet/pf quirks): fall back to an
  injected artificial delay inside the bench transport — less realistic, fully
  deterministic.

## Next step (only when the implementation is ready)

Re-confirm scope with the team, then plan the harness integration as its own
phase — do not start wiring before their items 1–3 above exist.
