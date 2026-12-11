# Rateless IBLT (RIBLT) Set Reconciliation for DefraDB — A Five-Paragraph Overview

This mirrors `.plans/doc-feature-essay.md` (the shipped Range-Based Set Reconciliation
overview) for a **hypothetical** RIBLT implementation — nothing below exists in our tree; a
teammate has an independent implementation, and this essay frames what wiring it into DefraDB
would mean and how it contrasts with what we built.

DefraDB synchronizes peers over a Merkle-DAG of content-addressed IPLD blocks, and its
worst-case sync cost — a fresh replica against deep history, peers reconciling after a
partition, an intermittent peer reconnecting over and over — is proportional to *total
history*, not to the *difference* between peers. Our shipped answer is Negentropy range-based
reconciliation: discovery in `O(diff · log n)` bytes over a few interactive rounds. RIBLT
(Rateless Invertible Bloom Lookup Tables, Yang/Gilad/Alizadeh, SIGCOMM 2024) attacks the same
problem with a stronger asymptotic claim and a different shape: discovery in **`O(diff)`
bytes, independent of set size entirely**, in what amounts to **half a round trip** — one
peer streams, the other decodes and says stop. Where our protocol spends its rounds
*locating* the difference inside an ordered keyspace, RIBLT never locates anything: the
shared majority of the two sets cancels itself algebraically before a single byte about it
crosses the wire.

The mechanism inverts almost every structural choice we made. Each item — for us, a uniform
36-byte CID, which conveniently satisfies RIBLT's fixed-width requirement — participates in a
deterministic, infinite pseudo-random subset of "coded symbols", cells holding the XOR of
their members, an XOR checksum, and a signed count, with participation density decaying as
`~1/i` so any prefix of the stream is a well-proportioned sketch for some difference size.
The encoder streams cells obliviously; the decoder subtracts its own identically-computed
cells — shared items vanish, XOR being self-inverse — and "peels" the residual: any cell
with count ±1 and a matching checksum *is* one missing item, whose removal cascades until the
whole symmetric difference is recovered, `need` and `have` distinguished by sign. Expected
cost is ≈1.35×d cells (~50 bytes each for our CIDs) with high probability, and the
"rateless" property deletes classic IBLT's fatal need to estimate d in advance: if peeling
stalls, the decoder just reads a few more cells. There is no total order, no range tiling,
no fingerprint tree — our entire `sortkey`/`segment-tree` axis has no counterpart — but also
no interactivity: the protocol cannot narrow, scope, or adapt mid-session.

The design principle we consider non-negotiable carries over unchanged: **reconciliation is
purely a discovery optimization.** A RIBLT session would stop at "here is the need-set of
CIDs" and hand off to the existing `syncDAG` + `db.Merge` machinery — parent-first causal
ordering, signature verification, and content-addressed fetching all enforced by the same
layer that backs both the legacy path and our shipped reconciler. That shared boundary is
what makes the two engines *composable rather than competing*: both are swappable discovery
front-ends to one merge path, which is also what makes an apples-to-apples benchmark honest
(identical item universe, identical convergence check, only discovery cost differing). What
does **not** carry over is the trust geometry. Our responder is stateless and an abusive
initiator burns only its own capped rounds; RIBLT's encoder is oblivious and its decoder
stateful, so a malicious decoder can demand an unbounded stream and a malicious encoder can
feed garbage cells that never peel — both directions need explicit caps (max cells per
session, batch framing, decode timeouts) where we needed only a round budget.

An implementation would follow the same discipline ours did: default-off flag, benchmark-first,
layered slices. The pure core — coded-symbol algebra, the `~1/i` mapping, subtract-and-peel —
is a self-contained, network-free package provable against an oracle exactly as
`internal/db/p2p/negentropy/` was, and the teammate's existing implementation may already fill
this slot; the DefraDB-specific work is the wire protocol (`/defradb/riblt_*/0.0.1`,
registered like pushlog and reconcile), the caps, and a standing-cost decision that mirrors
our `'r'`-namespace index choice: either encode-on-demand (touching the whole set per session,
`O(n log m)` XOR/hash work, zero write tax) or a maintained m-cell sketch updated in the block
persistence transaction at `O(log m)` XORs per commit — the direct analogue of our measured
~4.6% ordered-index write tax, and one of the exact numbers the comparison benchmark plan
(`.plans/riblt-comparison-charts.md`) is scoped to capture. One RIBLT property deserves its
own slice: coded symbols are **broadcastable** — a single stream serves every behind peer at
once, each subtracting its own sketch — which maps naturally onto our pubsub topics and has no
RBSR equivalent, where each edge pays its own interactive session.

The honest boundaries are just as sharp as ours, and they point in different directions —
which is why this is a comparison, not a replacement. RIBLT wins outright where the
difference is small, the link is slow (half a round trip vs our 2–4), or one stream must
serve many peers; our loopback benchmarks structurally hide the latency win, so RTT-swept
measurements are mandatory before any verdict. RBSR keeps three advantages RIBLT cannot
match: **determinism** (peeling is probabilistic, with a tail — p99 symbols-needed matters on
flaky mobile links), **range-scoped sessions** (our ordered index reconciles "height > h" or
any sub-window natively; sketches are whole-set-only), and an already-shipped, already-gated
implementation. Neither engine survives cold start (`d ≈ n`) better than a flat exchange —
M2's full-set path stays the answer there — and both leak set membership pre-ACP, RIBLT no
less: an empty-set decoder recovers the entire remote set from ~1.35·n cells. The rational
posture is the one already parked in `.plans/riblt-comparison-charts.md`: treat both as
discovery engines behind the same merge hand-off, run the teammate's implementation through
the same counting harness and convergence checks, and let the regime map — not the asymptotic
notation — pick which engine, or which *mix*, DefraDB ships.
