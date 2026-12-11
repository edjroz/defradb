# Phase 5 — cross-device benchmark gate (internal, local-only)

**Status:** measurement + tooling complete on Apple M4 Pro; **paused** for a second
ARM device run + team review. This file is the internal gate; the shareable case is
`tests/bench/reconcile/APPROVAL.md` (committed).

## Sign-off criteria (pass / fail)

| # | Criterion | Bar | M4 Pro |
|---|---|---|---|
| 1 | Integration suite green per tier | `go test ./tests/integration/net/sync/reconcile/` passes | ✅ |
| 2 | Tiny-diff bandwidth win materialises | reconcile control bytes < default broadcast at large base | ✅ crosses below by 200 docs (4.5KB vs 8.4KB) |
| 3 | Compute is network-bound | O(log n) fingerprint + O(n) per-session build negligible vs sync wall-clock on weak HW | ✅ on M4 Pro (fp ~280ns, build ~31ms@100k); **re-check on weaker ARM** |
| 4 | Index-write overhead within budget | ≤ ~15% added local write latency | ✅ ~4.6% (76.4→79.96ms), heap +2.8% |
| 5 | Flag-off path unchanged | default-sync benchmarks unaffected by the feature | ✅ feature is build/start-gated |
| 6 | Cross-device convergence correct | every node reaches the global union across topologies | ✅ `local:N` pair/line, cold-start/tiny-diff/multi-writer |

Criteria 1, 4, 5, 6 are met on M4 Pro. Criterion 3 needs confirmation on a weaker
ARM device (the per-session O(n) tree build is the thing to watch — if it dominates
wall-clock on weak HW, pivot to a maintained-across-writes tree, see plan decision 3).

## Device matrix (ARM-only)

| Device | Arch | Status | Command |
|---|---|---|---|
| Apple M4 Pro | arm64 | ✅ filled | `make test:bench-sync-save DEVICE=apple-m4-pro` |
| Weaker Apple-Silicon / older ARM laptop | arm64 | ⬜ TODO (user) | `make test:bench-sync-save DEVICE=<label>` then `benchstat baselines/apple-m4-pro.txt baselines/<label>.txt` |
| Real 2-device (Mac mini ↔ MacBook, LAN) | arm64 | ✅ done (2026-06-26) | `node:` mode, pair/tiny-diff/docs50: **ranges 8588 vs default 17984 control bytes (2.09× fewer)**, both converged. `tests/bench/crossdevice/results/realdevice-pair-tiny-diff-docs50.csv`. Matches in-process numbers exactly. |
| Larger real multi-device (≥3 ARM hosts, topologies) | arm64 | ⬜ optional (user) | `run.py --devices ssh:userA@a,userB@b,... --topology line --scenario tiny-diff --docs 200` (or `node:` mode) |
| x86_64 | amd64 | ⛔ out of scope | deferred to team (no x86 hardware available) |

## What was built (Phase 5)

- **Benchmarks** (`tests/bench/sync/`): `*_OneDocChanged_*` tiny-diff contrast (the
  win), `LocalWrite_Reconcile{Off,On}` index cost, `BenchmarkSegmentTreeBuild`.
- **Capture** (`Makefile`): `test:bench-sync` / `test:bench-sync-save` compile the
  test binary and run it directly (so corelog stays off the result stream),
  saving per-device baselines + a sidecar `.stderr.log`.
- **Data + plots** (`tests/bench/reconcile/`): `measured_m5.csv` (tiny-diff) +
  `measured_indexwrite.csv`; `plot.py` charts 9 (crossover) + 10 (index cost);
  regenerated `index.html`; committed `APPROVAL.md`.
- **Cross-device** (`tests/bench/crossdevice/`): instrumented `benchnode` + the
  topology-driven `run.py`; committed `local:N` smoke CSVs.

## Pause point

The remaining work is the user's: run the weaker-ARM + real-multi-device rows above,
fold the numbers into `APPROVAL.md`, and take it to the team for sign-off. Do **not**
start Phase 6/7 before that approval (plan decision 8).
