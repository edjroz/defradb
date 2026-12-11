# Phase 2 — Implementation writeup: Negentropy reconciler core

> Companion to `.plans/plan-phase-2-reconciler-core.md`. Implemented on
> `feat/set-reconciliation-flag` (working tree). Status: implemented, green under
> `-race`, lint-clean, fully documented. **Not committed/pushed** — awaiting go/no-go.

## What & why

The pure algorithmic core of range-based set reconciliation (Negentropy) in a new
self-contained package `internal/db/p2p/negentropy/` — no network/libp2p/DefraDB
deps (imports only `bytes`, `crypto/sha256`, `encoding/binary`, `sort`,
`defradb/errors`). It converges two sorted ID sets and yields the initiator's
have/need sets, proving the `O(diff)` bandwidth claim before any wire code.

## Package (18 files, ~1060 LoC prod + ~490 test + 213 README)

- `accumulator.go` — `acc256` additive-mod-2^256 (`[32]byte` add-with-carry).
- `fingerprint.go` — `Accumulator`/`Fingerprint`; `fp = SHA256(Σ SHA256(cid) mod 2^256 || uvarint(count))[:16]`; `Merge` combinability; `EmptyFingerprint`.
- `sortkey.go` — `SortKey = heightBE8 || cid`; `Min/MaxBound`/`IsMaxBound`/`CompareBound` (nil = max sentinel, empty = min).
- `item.go` — `Item{SortKey,ID}`.
- `storage.go` — `Storage` interface (the Phase-4 tree swap seam).
- `vector.go` — `Vector`/`VectorBuilder`: sorted, sealed, literal O(n)-scan fingerprint, dedup on build.
- `message.go` — `Mode`/`Range`/`Message`; deterministic `EncodedSize`; `IsAllSkip`.
- `reconciler.go` — `Initiator` (Initiate/Reconcile/Need/Have/Round/Err) + stateless `Respond`; split/threshold/cap logic.
- `caps.go` — `BranchingFactor=16`, `MaxRounds=32`, `IDListThreshold=64`, `MaxIDsPerRange=64`, `MaxRangesPerMessage=16384`, `MaxFrameBytes=16MiB`.
- `errors.go` — duplicate-item / round-cap / malformed-bound errors (defradb/errors idiom).
- `doc.go` + `README.md` — comprehensive docs.

## Key decisions (as planned)

- **Single initiator-driven session**: the initiator learns both have & need; the
  responder is stateless and never receives an IdList (the initiator only sends
  Skip/Fingerprint, then Skip after consuming the responder's IdList). This is
  what makes the responder trivially stateless.
- **Only the responder splits/lists; the initiator preserves the tiling** (maps
  each incoming range to one outgoing range) — so "every message tiles [Min,Max)"
  holds by construction.
- **Literal O(n)-scan `Vector`** (not prefix sums) so the micro-benchmark is
  meaningful and Phase 4's tree has a baseline; combinability lives in
  `Accumulator` for the tree to use.
- **MaxBound = nil, MinBound = empty** sentinels; all comparisons via
  `CompareBound`. Wire encoding of the sentinel deferred to Phase 3.

## Tests (TDD-first; 31 tests, green under -race)

Layered red→green per file: accumulator/fingerprint algebra → sortkey/item →
vector → message → reconciler. Highlights: fingerprint order-independence +
combinability + count-fold; sortkey total order; vector seek/scan/dedup;
**convergence to exact set-diff over 25 random seeds** (`oracle_test.go`); **bytes
∝ |A△B|** with constant-bytes-for-identical-sets; **garbage-fingerprint terminates
at MaxRounds**; **every message tiles [Min,Max)** (checked on every message in
every session). Plus `BenchmarkVectorFingerprintScan` (linear: 6µs/60µs/594µs/5.9ms
at n=100/1k/10k/100k).

## Verification

- gofmt clean; `go build ./...` + `go vet` OK.
- `golangci-lint --new-from-rev=fork/p2p-sync-benchmark-harness`: **0 issues**.
- `go test -race`: 31/31 pass.
- Dependency closure excludes go-cid/libp2p/net (pure core).
- `go doc` reads standalone; `--enable=revive` confirms every exported symbol is documented.

## Out of scope (Phase 3+)

CBOR wire types + comm-channel + `ReconcileDocument` + session deadline; heads/syncDAG
integration + syncDAG-parity oracle; maintained Fenwick/segment fingerprint tree
(Phase 4); cross-device gate (Phase 5).
