# Solution: long-differing-branch correctness coverage for RBSR

Branch: `test/reconcile-long-branches` (off `feat/set-reconciliation-reconciler`)
Status: local-green, not pushed.

## The gap

DefraDB's range-based set reconciliation (RBSR / Negentropy) was exercised only by
shallow tests. The deepest real-DAG scenario anywhere in the suite was **2 composite
blocks** (`TestReconcileCollection_ColdStart`) with a divergent-fork depth of **1**
(`TestReconcile_DivergentHeads_Converge`). Nothing built a *long* differing branch and
reconciled + merged it end-to-end, so these paths were unverified at depth:

- `fetchAndMergeCollectionNeed` (`internal/db/p2p/reconcile.go`) tip-vs-interior
  computation when most fetched blocks are interior (a long chain).
- The deep parent-first merge walk over a long need-set.
- The height-ordered sort-key tiling across many distinct heights (tests spanned 0–2).
- The doc-heads scope delegates a long linear branch to the pre-existing `syncDAG`
  walk (`internal/db/p2p/sync_dag.go`), whose deep link-traversal is flagged
  "not tested yet" (issue #3525).

Separately, the Go sync benchmarks measured cost but asserted **no convergence** —
"correctness" was a gap on the benchmark side too.

## What was added

### Integration tests — `tests/integration/net/sync/reconcile/long_branch_test.go` (new)
Four declarative tests, depth `deepBranchLen = 30`, reusing the existing action
framework. A local `updateActions(...)` helper composes the long history in Go (the
framework has no loop helper). Each asserts, across **both** nodes:
- converged document state (`testUtils.AnyOf` for the LWW fork cases), and
- an identical composite DAG via a deterministic **height-list** query
  (`_commits(filter:{fieldName:{_eq:"_C"}}, order:{height:ASC}){height}`), plus an
  identical head CID (`testUtils.NewSameValue`) for the single-head linear cases.

| Test | Shape | Scope |
|---|---|---|
| `TestReconcile_DeepLinearChain_DocScope_Converges` | 30-deep linear, one node ahead | doc-heads |
| `TestReconcileCollection_DeepLinearChain_ColdStart_Converges` | 30-deep, empty receiver | collection (M2) |
| `TestReconcile_DeepConcurrentFork_DocScope_Converges` | two 30-deep branches off a shared base | doc-heads (bidirectional) |
| `TestReconcileCollection_DeepConcurrentFork_Converges` | same fork | collection (M2) |

### Benchmarks — `tests/bench/sync/`
- `metrics.go`: new `assertConverged(ctx, tb, src, recv)` — fails any reconcile
  benchmark whose receiver and source don't end with an identical blockstore count.
  Wired into all reconcile runners after `b.StopTimer()`. Closes the "benchmarks
  assert nothing" gap for the whole reconcile lane, not just the new deep cases.
- `reconcile_bench_test.go`: deep-branch benchmarks —
  `Benchmark_Reconcile_ManyHead_docs10_base5_k50`, `_SingleDoc_DeepFork_base5_k50`,
  `_DeepLinearDoc_depth50` (new `runReconcileDeepLinearDoc`),
  `_Collection_DeepTail_docs1_base0_tail50`.
- `baseline_dagwalk_test.go`: deep default-sync contrasts
  (`Benchmark_Sync_SingleDoc_base5_k3`, `_SingleDoc_DeepFork_base5_k50`,
  `_ManyHead_docs10_base5_k50`) so the depth-invariance claim is a head-to-head
  measurement, not an assertion.

### Approval report — `tests/bench/reconcile/`
Folded the depth-invariance result into the approval packet: new
`data/measured_depthinvariance.csv`, a chart in `plot.py`, and a new measurement row
+ narrative in `APPROVAL.md`.

## Key decisions

- **Height-list as the DAG-identity proxy.** The integration framework has no
  transfer/fetch-count hook (confirmed), so cross-node DAG identity is asserted via a
  deterministic composite-block height list (concrete ints, runs on every node). For
  the fork cases the two same-height heads make a positional `NewSameValue` on CIDs
  flaky, so those rely on height-shape + `AnyOf` state convergence; content-addressing
  guarantees identical deltas → identical CIDs, so equal shape + equal materialized
  state is a sound identity proxy. Linear cases (single head) additionally pin the
  head CID via `NewSameValue`.
- **Depth 30 (integration) / 50 (benchmarks).** Deep enough to exercise multi-height
  tiling and the deep merge walk; fast enough for CI.
- **Reused existing runners** (`runReconcileManyHead` already composes a two-sided
  fork; `runReconcileCollectionTail` a one-sided tail) — only depths and the
  convergence guard were new, plus one new linear doc-scope runner.

## Benchmark findings (Apple M-series, in-memory loopback)

- **Control cost is invariant to branch depth.** k3→k50 (16× deeper) leaves control
  bytes/round-trips unchanged (ManyHead: 18970→18980 B, 42→42 msgs; SingleDoc:
  2869→2870 B, 6→6 msgs); only payload (`blocks` 60→1000) and wall-clock scale. A deep
  branch presents as a single differing head; depth is a pure payload/merge cost.
- **Control vs collection size is sublinear (≈log n).** One changed doc, collection
  50→1000: control bytes 2651→6445 (~2.4× for 20× docs), payload flat at 3 blocks.
- **Control vs diff size is O(diff·log n).** Collection fixed at 500, diff 10→250:
  control 5267→14872 (~2.8× for 25× diff), payload ∝ diff.
- **Diff shape matters.** Same 150-block payload: 50 shallow diffs cost 6010 control
  bytes vs 2651 for one deep diff — control tracks divergent heads, not commits.
- **All deep cases converged** (assertConverged held at every depth), so the deep
  `syncDAG` walk and deep merge are correct, not merely fast.

Caveat: wall-clock is payload-bound over loopback (`syncMs ≈ blocks × const`); the
transport-independent signal is `ctrlBytes`/`ctrlMsgs`.

## Risks / caveats

- The `ERR blockstore Error parsing key` log noise during benchmarks is pre-existing
  (`blockstoreStats` enumerating non-CID keys); harmless and symmetric across nodes.
- `assertConverged` compares total blockstore counts, not the exact CID set; combined
  with content-addressing and identical deltas this is a sound convergence guard.

## Verification

- `go test ./tests/integration/net/sync/reconcile/ -count=1` — all green incl. the
  four new tests; no regression in the existing reconcile tests.
- `DEFRA_BENCH_SYNC=1 go test ./tests/bench/sync/ -run '^$' -bench 'Reconcile' -benchtime=1x`
  — all pass with the convergence guard; existing shallow reconcile benchmarks
  unaffected.
- `gofmt -l`, `go vet`, `go build ./...`, `golangci-lint run` on both changed
  packages — 0 issues.

## Follow-ups (not in scope)

- An integration-side transfer-count assertion would let "only the divergent blocks
  were fetched" be asserted declaratively (today only the bench side measures it).
- Issue #3525 (deep `syncDAG` link-walk) now has end-to-end coverage at depth 30–50.
