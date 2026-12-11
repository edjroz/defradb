# Range-Based Set Reconciliation (Negentropy) for DefraDB — A Five-Paragraph Overview

DefraDB synchronizes peers over a Merkle-DAG of content-addressed IPLD blocks. When a node
learns of a new head it walks the *entire* DAG of ancestors until it reaches blocks it has
already merged. For an incremental live update this short-circuits almost immediately, but for
the workloads that matter most — a fresh replica cold-starting against a large history, two
peers reconciling after a network partition produced many divergent heads, or an intermittent
peer that reconnects again and again — the cost is proportional to *total history*, not to the
*difference* between the two peers. The full-DAG walk is even flagged in the code as a known
limitation (`internal/db/p2p/sync_dag.go`, issue #2722). This feature adds an **additive
anti-entropy layer** that makes *discovering what two peers differ on* cost `O(diff · log n)`
instead of `O(n)`, without touching the low-latency pushlog/pubsub path that already handles
live updates well.

The mechanism is **Negentropy**, the range-based set-reconciliation protocol popularized by
Nostr relays. Both peers hold their block-CID set in a common total order; the initiator sends
a single fingerprint covering the whole keyspace; the responder compares it to its own and, for
any sub-range where the fingerprints *disagree*, either lists the handful of IDs in that range
or splits it into smaller ranges and recurses. Ranges whose fingerprints *match* are dismissed
in a single message and never enumerated. Because each disagreeing range shrinks by a configured
branching factor every round, a session converges in `O(log n)` rounds and the total data
exchanged scales with the symmetric difference `|A △ B|` — completely independent of how much
history the two peers already share. Crucially, the fingerprint is an *additive, commutative*
accumulator (`Σ SHA256(cid) mod 2^256`, folded with a count), so the fingerprint of a range can
be combined from its sub-ranges' fingerprints, which is exactly what lets the responder split
ranges cheaply and stay completely stateless across rounds.

A deliberate design principle keeps the feature small and safe: **reconciliation is purely a
discovery optimization.** Set reconciliation is order-agnostic, but Merkle-CRDT merge requires
parents before children. Rather than reinventing causal ordering, the protocol only computes the
set of missing CIDs; the receiver then fetches and merges those blocks through DefraDB's
*existing* `syncDAG` + `db.Merge` machinery, which already enforces parents-before-children
ordering and verifies signatures. Both the old path and the new path end at the same `db.Merge`
and write the same state (blocks, heads, cleared to-merge markers) — they differ *only* in how a
catching-up node learns *which* blocks it is missing. The new stream protocol
(`/defradb/reconcile_*/0.0.1`) is registered exactly like the pushlog and identity protocols,
so it is opt-in: peers that never register it simply fall back to pushlog and head-broadcast.

The feature shipped incrementally behind a **default-off `EnableSetReconciliation` flag**,
benchmark-first. The pure algorithmic core (`internal/db/p2p/negentropy/`) is a self-contained,
network-free package — sort key, additive fingerprint, the range-split state machine, and an
`O(log n)` segment-tree fingerprint index — proven against an oracle before any wire code was
written. On top of it, per-document **heads** reconciliation (M1) wires the engine to the
network and converges divergent peers; per-collection **full-block-set** reconciliation (M2)
delivers the real prize — true `O(diff)` cold-start by reconciling every composite block CID in
a collection in one session, backed by a maintained ordered index (a new `'r'` store namespace)
written in the same transaction as block persistence. An on-connect auto-trigger plus a
debounced scheduler make convergence automatic: when two peers join a shared collection topic,
each independently reconciles against the other and pulls its need-set, so they converge
mutually with no manual call. Measured on real libp2p nodes, control traffic to discover a
fixed 2-item difference grows logarithmically — 188× less than the naive baseline at a
100,000-block set — while the per-collection session collapses the per-document overhead by
roughly 10× in round-trips.

The honest boundaries are documented as carefully as the wins. The byte savings dominate where
the difference is small relative to the shared set; once most of the set differs (truly cold
collections), a flat exchange is no worse, and Negentropy spends a few extra (logarithmic)
round-trips to buy its bandwidth reduction — so it is the right tool when *bandwidth or
contention*, not latency, is the constraint. Reconciliation also moves trust decisions *earlier*
than today's fetch-time access gate: a fingerprint or id-list could leak set membership before
any block is fetched, so the first slices are deliberately scoped to mutually-trusted
replicators and public/unencrypted collections, with ACP-aware per-identity fingerprints,
periodic anti-entropy scheduling, round/range caps, and adversarial hardening called out as
explicit follow-on phases (6 and 7). The result is a layered, reversible rollout: a feature that
attacks DefraDB's worst-case sync cost head-on, reuses the existing causal-merge machinery
wholesale, and is gated, measured, and bounded at every step.
</content>
</invoke>
