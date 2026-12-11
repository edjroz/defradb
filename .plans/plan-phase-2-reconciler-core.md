# Phase 2 (RFC M0) — Negentropy reconciler core (`internal/db/p2p/negentropy/`)

## Context

Phase 0 (benchmark harness) and Phase 1 (default-off flag + gated no-op `/defradb/reconcile_*`
comm-channel) are merged on `feat/set-reconciliation-flag`. **Phase 2 builds the pure algorithmic
core** of range-based set reconciliation (Negentropy) as a self-contained package with **no network,
libp2p, or DefraDB dependencies** (stdlib + `crypto/sha256` + `encoding/binary` only). It is
unit/property-testable in isolation and proves the `O(diff)` bandwidth claim before any wire code.

**Scope boundary (resolved):** Phase 2 ends at "converge two sorted ID sets and produce the
initiator's **have-set / need-set**", verified over an **in-memory counting transport**. NO CBOR wire
types, NO block fetching, NO heads/DefraDB integration — those are Phase 3. The core treats a CID as
opaque `[]byte` (zero coupling to `go-cid`).

Authoritative spec: `.plans/rfc-negentropy-set-reconciliation-sync.md` (§4.1, §4.4, §4.5, §7).

## Algorithm (follow the RFC formulas exactly)

- **Sort key** — `sortKey = heightBE8 || cidBytes` (8-byte big-endian height, then raw CID). Strict
  lexicographic total order; height groups causal layers, CID breaks ties. Heads-only callers pass
  `height=0` for plain CID order (matches `internal/core/block/heads.go:114-118`).
- **Fingerprint** — `fp = SHA256( (Σ SHA256(cidBytes)) mod 2^256 || uvarint(count) )[:16]`. Inner sum
  is an additive `[32]byte` big-endian accumulator with byte-wise add+carry (**not** `math/big`);
  associative + commutative so `fp(A∪B)` derives from partial sums. Empty identity =
  `SHA256(0^32 || uvarint(0))[:16]`. The count fold-in defeats pairwise cancellation (not plain XOR).
- **Reconciler** — modes **Skip / Fingerprint / IdList**. Value-type wire shape (NOT CBOR yet):
  `Message{ Ranges []Range }`; `Range{ UpperBound []byte (exclusive sortKey; MaxBound sentinel on
  last); Mode; Fingerprint [16]byte; IDs [][]byte (raw cidBytes) }`. **Every message tiles
  `[Min,Max)` completely** (Skip for settled regions). Initiator seeds one full-range Fingerprint;
  **stateless responder** recomputes its fingerprint per incoming range → Skip on match; IdList when
  window ≤ `IDListThreshold`; else split into `B` sub-ranges (Fingerprint each). Converges in
  `O(log n)` rounds, `O(diff·log n)` bytes. **Single initiator-driven session**: the initiator ends
  with both `Need()` (pull) and `Have()` (push); the responder stays stateless and learns nothing
  from the session (transfers happen later, out of Phase-2 scope).

## Package layout (`internal/db/p2p/negentropy/`)

| File | Responsibility |
|---|---|
| `README.md` | **In-depth algorithm + implementation reference** (mirrors the `internal/core/crdt/README.md` precedent) — see Documentation section |
| `doc.go` | Package-level GoDoc: formulas verbatim, scope boundary, storage-swap intent (so `go doc` is self-sufficient) |
| `sortkey.go` | `SortKey(height,cid)`; `MinBound`/`MaxBound`/`IsMaxBound`/`CompareBound` (all comparisons route through these so the Max sentinel is honored everywhere) |
| `accumulator.go` | private `acc256 [32]byte` additive-mod-2^256 with add-carry (own file for carry/overflow unit tests) |
| `fingerprint.go` | `Fingerprint [16]byte`; `Accumulator{sum,count}` with `Add`/`Merge`/`Finalize`; `EmptyFingerprint`; `FingerprintOf` |
| `item.go` | `Item{SortKey,ID}`; compare helpers |
| `storage.go` | `Storage` interface — the **Phase-4 swap seam**: `Size`, `Seek(bound)→index`, `ItemID(i)`, `ItemSortKey(i)`, `Fingerprint(lo,hi)`, `Accumulate(lo,hi)` |
| `vector.go` | `Vector` + `VectorBuilder` — the only Phase-2 `Storage`: sorted, sealed, **literal O(n)-scan** `Fingerprint` (keeps the micro-benchmark meaningful; Phase 4 adds the tree), dedup on build |
| `message.go` | `Mode`, `Range`, `Message`; deterministic `EncodedSize()` (16B fp, ids=len(cid)+framing, bounds, mode tag); `IsAllSkip` |
| `reconciler.go` | `Initiator` (stateful: pending ranges, round counter, have/need) with `Initiate`/`Reconcile`/`Need`/`Have`/`Round`/`Err`; stateless `Respond(local, incoming)`; split/threshold/cap logic |
| `caps.go` | named consts: `BranchingFactor=16`, `MaxRounds=32`, `IDListThreshold=64`, `MaxIDsPerRange=64` (≤ threshold), `MaxRangesPerMessage`, `MaxFrameBytes=16<<20` |
| `errors.go` | sentinel consts + `NewErr*` constructors, mirroring `internal/db/p2p/errors.go` (`defradb/errors` idiom) |

## Resolved design decisions (baked in)

- **Storage interface now** — reconciler depends only on `Storage`; Phase 4 drops in a Fenwick/segment
  tree without touching `reconciler.go`. Phase 2 ships only `Vector` (literal scan).
- **MaxBound** is an explicit recognized sentinel (`IsMaxBound`), **not** magic `0xFF` bytes (avoids
  collision with a real height=2^64-1 key). Wire encoding of the sentinel is a Phase-3 concern.
- **Exclusive upper bounds land on real item SortKeys** so initiator and responder derive identical
  index windows via `Seek` (deterministic partition; stateless responder).
- **Caps:** responder splits an over-cap IdList into multiple contiguous IdList ranges and stops
  emitting once cumulative `EncodedSize()` nears `MaxFrameBytes` (remainder deferred to next round) —
  no single `Message` exceeds the frame cap. Round cap makes a garbage-fingerprint peer terminate
  `done=true` with `Err()=RoundCapExceeded`, returning partial have/need (caller may fall back to
  DAG-walk).
- **Empty-window-but-mismatch** → responder emits `Mode=IDList, IDs=[]` ("I have nothing here") so the
  initiator learns the whole remote range is `need`.

## Documentation (first-class deliverable — paramount for future phases)

Comprehensive docs are an **exit criterion, not an afterthought** — Phases 3–7 build directly on this
core, so the algorithm and implementation must be legible without re-reading the RFC.

- **`README.md`** (package-level, in-depth — mirrors `internal/core/crdt/README.md`): explains
  range-based set reconciliation end-to-end — the sortKey & fingerprint formulas with **worked numeric
  examples**; the Skip/Fingerprint/IdList state machine with a **round-by-round walked example** (two
  small divergent sets converging); the convergence/bandwidth argument (`O(diff·log n)`); the caps and
  their rationale; the **documented invariants** (every message tiles `[Min,Max)`; exclusive-upper
  bounds land on real keys; fingerprint combinability; single-initiator-session topology; stateless
  responder); the **Storage swap seam** and exactly how Phase 4's Fenwick/segment tree plugs in; and
  the Phase-2 scope boundary. Cites the RFC and the hoytech/negentropy reference.
- **`doc.go`** — GoDoc summary of the above so `go doc ./internal/db/p2p/negentropy/` stands alone.
- **Exhaustive GoDoc on every exported symbol** (type/func/const) — intent, units, valid ranges.
- **Inline rationale comments** on the subtle code: `acc256` carry/overflow-wrap, the fingerprint
  count-fold (why not XOR), split-boundary index math, exclusive-upper `Seek` semantics, leaf
  have/need derivation, and the round-cap fallback.
- **Invariants block** — a clearly-labelled list in the README, each one **test-asserted** (e.g.
  `TestEveryMessageTilesKeyspace`, combinability, total-order determinism) so future phases cannot
  silently break them.

## Tests — TDD-first (write red, confirm fail, then implement)

All in-package (`internal/db/p2p/negentropy/*_test.go`); tests build IDs as deterministic `[]byte`
(e.g. `sha256(seed)`), no `go-cid` dependency; testify `require`/`assert`.

- `accumulator_test.go` — carry propagation; all-`0xFF`+1 wraps mod 2^256; commutative.
- `fingerprint_test.go` — order-independence (shuffle→same fp); combinability (`Merge(A,B)` == direct
  `A∪B`); empty identity; count-fold defeats cancellation; 16-byte length.
- `sortkey_test.go` — total-order determinism; height-zero == plain CID order; Min/Max sentinels.
- `vector_test.go` — `Seek` exclusive-boundary; scan fingerprint correctness; build rejects duplicates.
- `reconciler_test.go` — converge empty↔empty, empty↔full, disjoint, single-element; **convergence vs
  symmetric difference** over the counting transport with diff sweep `{0,1,k,n}` asserting bytes grow
  with `|A△B|` and ~independent of `n` (and `bytes(diff=0)=O(1)`); rounds ≤ `MaxRounds`;
  garbage-fingerprint terminates; IdList over-cap splits; MaxBound semantics; every message tiles
  `[Min,Max)`.
- `oracle_test.go` — property/fuzz (seeded): random `(height,cid)` sets `A`,`B`; oracle = naive
  in-memory map set-diff; assert `Need()==B\A` and `Have()==A\B` as sets. **Oracle is naive set-diff,
  NOT syncDAG** (that integration oracle is Phase 3+).
- `transport_test.go` — `countingTransport` test helper driving `Initiate`/`Reconcile`/`Respond`
  in-process, summing `EncodedSize()` both directions.
- `fingerprint_bench_test.go` — `BenchmarkVectorFingerprintScan` over `n∈{1e2,1e3,1e4,1e5}` (`b.Run`
  sub-benches), characterizing the O(n) scan that Phase 4's tree will replace.

## Verification

- `gofmt -l` + `go build ./...` + `go vet ./internal/db/p2p/negentropy/...`.
- `golangci-lint run --new-from-rev=fork/p2p-sync-benchmark-harness ./internal/db/p2p/negentropy/...` → 0 issues.
- `go test ./internal/db/p2p/negentropy/...` green; `go test -run XXX -bench BenchmarkVectorFingerprintScan ./internal/db/p2p/negentropy/` prints scan timing vs n.
- Confirm zero forbidden imports: the package imports only stdlib + `defradb/errors` (no `go-cid`,
  libp2p, or `internal/db/p2p` net code) — `go list -deps` check.
- **Documentation completeness (exit criterion):** `README.md` + `doc.go` present and coherent
  (`go doc ./internal/db/p2p/negentropy/` reads standalone); **every exported symbol has a GoDoc
  comment** (enforced via golangci-lint `revive` exported-comment rule); the README's worked examples
  match actual output; each documented invariant has a corresponding asserting test.

## Out of scope (later phases)

CBOR wire types + `ReconcileMessage` on the comm-channel + `ReconcileDocument` API + session deadline
(Phase 3); heads/`syncDAG` integration + syncDAG-parity oracle (Phase 3); maintained Fenwick/segment
fingerprint index + full-block-set scope (Phase 4); cross-device gate (Phase 5).
