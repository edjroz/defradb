# Negentropy set-reconciliation — phase status

**Updated:** 2026-06-25 · **Branch:** `feat/set-reconciliation-reconciler` (pushed to `fork`)
Master plan: `plan-negentropy-set-reconciliation-sync.md` · RFC: `rfc-negentropy-set-reconciliation-sync.md`

Configurable, **default-off**, benchmark-first rollout. Heads-first MVP shipped; the
asymptotic O(diff) win is the next milestone (per-collection). Legend: ✅ done ·
🔜 next · ⏸ deferred/future.

| Phase | RFC | Status | Where / evidence |
|---|---|---|---|
| **0 — Benchmark & measurement harness** | — | ✅ | merged on `p2p-sync-benchmark-harness`; `tests/bench/sync/` (CountingHost, DAG-shape seeds, baselines) |
| **1 — Default-off flag + gated protocol scaffold** | — | ✅ | in tree; `EnableSetReconciliation` threaded NodeDBOptions→config→DB→p2p; gated `/defradb/reconcile_*` no-op |
| **2 — Reconciler core (no network)** | M0 | ✅ | committed; `internal/db/p2p/negentropy/` (sort-key, additive fingerprint, range-split state machine, property tests, fingerprint micro-bench) |
| **2.5 — Contrast benchmark (modelled)** | — | ✅ | `tests/bench/reconcile/` + `phase-2-3-reconciliation-benchmark-case.md` (engine measured vs modelled full-set baseline; 188× at n=100k, d=2) |
| **3 — Per-document heads reconciliation (MVP)** | M1 | ✅ | shipped + pushed; see `phase-3-heads-reconciliation-solution.md` |
| **4a — Per-collection full-block-set + ordered index** | M2 | ✅ | **done + committed** (7 commits, not pushed) — `phase-4a-collection-reconciliation-solution.md`. O(diff) cold-start (3 integration tests + benchmark); backfill for enable-on-existing-DB done + tested. |
| **4b — O(log n) segment tree + auto-trigger + bidirectional push** | M2 | ✅ | **done + committed** (8 commits, not pushed) — `phase-4b-tree-and-autotrigger-solution.md`. Segment tree (O(log n) fp, ~21000× at n=100k); auto-reconcile on connect; **4b-C bidirectional push**; **WaitForState e2e poll helper** + auto-trigger e2e test (gap closed). |
| **5 — Cross-device benchmark gate** | — | ✅ (M4 Pro) / ⏸ (2nd ARM device) | tiny-diff + index-cost benches, clean per-device capture, committed approval packet (`tests/bench/reconcile/APPROVAL.md`), N-node topology cross-device tool (`tests/bench/crossdevice/`). Gate: `.plans/phase-5-cross-device-gate.md`. **Paused** for a weaker-ARM run + team sign-off (x86 out of scope). |
| **6 — Scheduling & hardening** | M3 | ⏸ | periodic anti-entropy, peer scoring, caps, metrics |
| **7 — ACP-aware reconciliation** | — | ⏸ | documented, not built; lifts public/replicator-only restriction |

## Phase 3 — what shipped (4 commits on `fork`)

`fix:` message.Send response-error propagation · `feat:` per-doc heads reconciliation
(CBOR codec + stateless responder + `ReconcileDocument` driver + full `client.P2P` surface)
· `test:` net/sync integration (pull, divergent-head convergence, disabled-flag) · `bench:`
reconcile vs default-sync + plots.

**Measured M1 result (honest):** identical payload either way; at per-document scale
reconciliation costs ~44× the control bytes (one session per doc). This is expected — the
win needs Phase 4's per-collection batching. Artifacts: `tests/bench/reconcile/`.

## Carry-forward from Phase 3 (address in Phase 4+)

- **Old-peer-fallback live two-node test deferred** — integration framework applies DB
  options uniformly per test-case (can't express mixed flag-on/flag-off topology). Disabled-
  flag test covers the precondition.
- **cbindings `ReconcileDocument` is a stub** (not-implemented) — C-entrypoint parity deferred.
- **`client/mocks/txn.go` hand-edited** — mockery v3.5.2 can't parse the go1.25 repo;
  regenerate when the toolchain catches up.
- **Responder inbound timeout is an internal `WithTimeout`** — full stream-handler context
  plumbing deferred.
- **Sort-key height = 0** (plain CID order) for heads — Phase 4 switches to real
  `heightBE8 || cid` for height-ordered fetch of the full block set.

## Phase 4 (M2) — next, scope

Goal: true O(diff) cold-start by reconciling the full per-scope **block-CID set** in one
session, fetching missing blocks directly, topo-merging by height.
- New ordered-index store namespace (alongside head/block stores, `multi.go`).
- **Maintained Fenwick/segment-tree** (firm requirement — keeps fingerprint compute O(log n),
  not O(n) per session); written in the merge txn.
- Direct missing-block fetch (reuse `linkSys.Load`), topo-sort by height before `db.Merge`;
  preserve signature verification.
- Trigger on `peerEventHandler` connect (`p2p.go`); scoped public/replicator-only (ACP in P7).
- Exit: cold-start converges; index overhead within budget; crash/rebuild test; the
  `tests/bench/reconcile/` harness now shows the asymptotic win on real nodes (the curve
  Phase 2.5 modelled).

## Decision/pivot notes still live

Full table in `~/.claude/plans/alright-now-we-should-cryptic-russell.md`. Most relevant for
Phase 4: per-collection set is where the win lands (not per-doc); maintained tree is required
(O(n)-per-session scan is only acceptable for the small heads set); keep the engine net-free
(wire DTO stays in `protocol`).
