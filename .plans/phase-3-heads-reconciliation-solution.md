# Phase 3 (M1) — Per-document heads reconciliation: implementation writeup

**Date:** 2026-06-25 · **Branch:** `feat/set-reconciliation-reconciler` (Phase 2 base)
**Status:** implemented, local-green, lint-clean. **Not committed/pushed** — awaiting go/no-go.
Plan: `~/.claude/plans/alright-now-we-should-cryptic-russell.md`. RFC milestone M1.

## What & why

Wires the Phase-2 Negentropy engine to the network so two peers reconcile a single
document's **heads** by range-based set difference, then converge through the existing
fetch/merge machinery. Reconciliation only *discovers* divergent CIDs; `syncDAG`/`Merge`
still do causal validation. Default-off behind the Phase-1 `EnableSetReconciliation` flag.

## Changes (TDD-first; each landed red → green)

- **Wire codec** — `internal/db/p2p/protocol/reconcile.go` (replaced Phase-1 placeholders):
  `ReconcileMessage{MetaData, Scope, Ranges}` + `ToWire`/`FromWire`. The engine stays
  net-free; the DTO carries an explicit `IsMax` flag because CBOR can't distinguish the
  MaxBound nil sentinel from an empty MinBound. `+ errors.go` (`NewErrBadFingerprintLen`).
  Tests: `reconcile_test.go` (round-trip all 3 modes + MaxBound + bad-fingerprint reject).
- **message.go:175 fix** — `internal/db/p2p/message/message.go`: it checked the *request's*
  `GetErrMessage()` not the *response's*, so a responder error became a silent empty (==
  converged) reply. Fixed `m`→`respMessage` (benefits pushlog too) + a defensive
  `reply.ErrMessage` guard in the reconcile loop. Test `TestSend_PropagatesResponderError`
  (verified fail-without-fix).
- **Driver / adapter / responder** — `internal/db/p2p/reconcile.go`: `localVectorForDoc`
  (heads→Vector at height 0), stateless `reconcileCommProcessor.ProcessRequest` →
  `negentropy.Respond`, `ReconcileDocument` round-loop with a real session deadline,
  `pullReconcileNeed` (syncDocumentDAG/Merge) + `pushReconcileHave` (pushlog). `p2p.go`
  comm-channel retyped to `ReconcileMessage`; `errors.go` new errors. DB-free unit tests
  drive a full session over the wire layer to exact convergence.
- **Full `client.P2P` surface** — interface + `ReconcileDocumentOptions` + DB/Txn delegates
  (NAC `NodeSyncP2PDocumentsPerm` + identity) + HTTP handler/route/OpenAPI + HTTP client +
  CLI command + http/cli/js test wrappers + cbindings **stub** + hand-edited `client/mocks`.
- **Integration** — `tests/integration/net/sync/reconcile/`: pull-missing-doc, divergent-heads
  converge, disabled-flag-errors. `TestCase.EnableSetReconciliation` + `db_setup` wiring +
  `ReconcileDocument` action + dispatch.
- **Benchmark** — `tests/bench/sync/reconcile_bench_test.go` + harness hooks; measured
  numbers + plots/README in `tests/bench/reconcile/`.

## Key decisions (and why)

1. **Full `client.P2P` surface** (user pick) — first-class, transport-reachable.
2. **Multi-round over the one-shot comm-channel** — each `SendRequest` mints a fresh
   `MessageID`; a session is just a loop of stateless rounds. No new stream protocol.
3. **Height = 0 for heads** — both peers compute identical sort keys for shared CIDs; avoids
   loading head blocks (RFC §4.4).
4. **Bidirectional from one initiator session** — pull need (syncDAG/Merge) + push have
   (pushlog). The stateless responder learns nothing, matching the engine's topology.
5. **No `WaitForSync` in tests/benchmark** — `db.Merge` is synchronous and the pushlog
   responder merges before replying, so both nodes converge by the time `ReconcileDocument`
   returns.

## Measured benchmark — the honest M1 result

Real nodes, `docs10_base5_k3` post-partition divergence, Apple M4 Pro:

| approach | ctrlBytes | ctrlMsgs | blocks | blockBytes |
|---|--:|--:|--:|--:|
| default doc-sync (1 broadcast) | 429 | 1 | 60 | 14,910 |
| reconcile (10 per-doc sessions) | 18,970 | 42 | 60 | 14,910 |

**Payload is identical**; at per-document scale reconciliation costs ~44× the control
bytes (one session per doc). This is expected and documented: the asymptotic O(diff) win is
an **M2** (per-collection, batched, large-set/small-diff) deliverable. The benchmark's M1
value is validating the real path and quantifying the overhead M2 must amortise. Artifacts
+ framing in `tests/bench/reconcile/` (charts 05–06 measured; 01–04 modelled sweep).

## Risks / deferred

- **Old-peer-fallback two-node live test deferred** — the integration framework applies DB
  options uniformly per test-case, so a mixed flag-on/flag-off topology isn't expressible
  (same limitation noted in Phase 1). The disabled-flag test covers the precondition; the
  fallback itself is exercised by libp2p protocol rejection in real deployments.
- **cbindings `ReconcileDocument` is a stub** (returns not-implemented) — C-entrypoint parity
  deferred, consistent with Phase 1's cbindings deferral.
- **Responder uses an internal `WithTimeout`** for the inbound `context.Background()` gap;
  full stream-handler context plumbing deferred.
- **Mocks hand-edited** — `mockery` v3.5.2 can't parse the go1.25 repo; `client/mocks/txn.go`
  was hand-extended to mirror the generated `SyncDocuments` shape. Regenerate when the
  toolchain catches up.
- **Pull vs live pushlog Merge** on the same docID — `db.Merge` is idempotent/serialised via
  `docMergeQueue`, so the reconcile-pull path is safe.

## Verification

- `gofmt -l`: clean. `go build ./...`: ok. `go vet` (all changed pkgs): clean.
- `golangci-lint`: **0 new issues** (the 12 reported are all in pre-existing untouched files).
- Unit: protocol (codec), message (propagation), p2p (adapter + full wire-session convergence,
  empty/identical/disjoint) — green.
- Integration: `tests/integration/net/sync/reconcile/` 3/3 green (real libp2p nodes).
- Benchmark: `DEFRA_BENCH_SYNC=1 ... -bench 'Benchmark_(Sync_ManyHead|Reconcile)'` — runs,
  numbers captured above.
- Flag-OFF off-path unchanged (reconcile handler gated; sync benches untouched).
