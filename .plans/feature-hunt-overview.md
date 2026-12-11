# DefraDB Feature Hunt — Overview & Backlog

- Status: Living index (feature-hunt spike) | Date: 2026-06-25
- Scope: candidate features across three layers — **Data** (validation/planning/execution), **CRDT/IPLD/P2P**, **Storage**.
- Method: parallel code-verified exploration of the current codebase, then four full RFCs for the strongest candidates. Everything else is captured below as a backlog stub so nothing is lost.

This document is the "start here". Each top candidate has a full RFC in this folder; the backlog items are one-liners with an evidence pointer, ready to be promoted to an RFC when picked.

---

## Top candidates (full RFCs written)

| RFC | Layer | What it unlocks | Effort (verified) | Key risk |
|---|---|---|---|---|
| [Pebble storage backend](./rfc-pebble-storage-backend.md) | Storage | Pure-Go (WASM-clean) LSM alternative to Badger; native checkpoints → real backup/PITR; tunable compaction | **M, ~2–3 wks** (+1 wk snapshot backup) | Pebble has no MVCC txn / conflict detection — must implement optimistic read-set validation because `merge.go:63-72` retries on `corekv.ErrTxnConflict` |
| [HNSW vector index](./rfc-hnsw-vector-index.md) | Data | Scales the existing brute-force `_sim` vector search from O(n) to ~O(log n) → local-first RAG / edge AI | **L, ~8–12 wks** | Persisting an in-memory ANN graph in KV + keeping it consistent across txn rollback; WASM memory ceiling |
| [Sequence / text CRDT](./rfc-sequence-text-crdt.md) | CRDT | Conflict-free collaborative lists & text (today strings/arrays are one LWW blob that clobbers) | **L, ~4–6 wks** (v1 list) | Delta-state vs op-based fit: correctness needs the per-field DAG to never deliver an op without its causal ancestors |
| [Negentropy set reconciliation](./rfc-negentropy-set-reconciliation-sync.md) | CRDT/P2P | Anti-entropy sync with bandwidth ∝ diff, not total history (today `sync_dag.go` walks the whole DAG — issue #2722) | **L, ~3–4 wks first slice; ~7–9 wks full** | ACP-aware fingerprints (privacy leak); auxiliary per-block index cost |

**Effort ranking (smallest → largest): Pebble → Sequence CRDT ≈ Negentropy-first-slice → Negentropy-full → HNSW.**
Pebble is by far the cheapest spike and is the user's stated interest.

### Code-verified corrections worth knowing (vs first-pass assumptions)
- **Vector `cosineSimilarity` is actually an *unnormalized dot product*** (`internal/planner/similarity.go:149-161`) — any index must match that metric exactly. Vector fields are stored as `[Float32!]` (`client/field_kind.go:486-496`).
- **Inline arrays/strings are NOT element-wise** — the whole slice is a single CBOR blob in one LWW register; equal-priority ties resolve by raw byte compare (`internal/core/crdt/lww.go:141-152`). This *strengthens* the text-CRDT motivation.
- **Each field has its own Merkle-DAG** and the merge walk already applies ancestors before descendants (`internal/db/merge.go:250,280-294`) — i.e. causal ordered delivery already exists, which both the CRDT and Negentropy designs lean on.
- **"Engines already in go.mod" is misleading**: Pebble/grocksdb/bbolt are `// indirect` transitive deps; corekv's adapters (`corekv/badger|leveldb|memory`) are *separate modules* and there is **no `corekv/pebble`** — a new backend means writing an adapter, not flipping a flag.
- **The full-DAG-walk limitation is documented**: `internal/db/p2p/sync_dag.go:38-40` → `https://github.com/sourcenetwork/defradb/issues/2722`. Heads are already returned sorted by CID bytes (`heads.go:114-118`) — the total order Negentropy needs.

---

## Two "north-star" directions (if picking a story over a single feature)

- **🤝 Local-first collaboration stack** = Sequence/text CRDT + a real browser backend (IndexedDB/OPFS, see backlog) + Negentropy sync. A Yjs/Automerge competitor *with a schema and a query engine*. The three pieces compose.
- **🧠 Edge-AI / RAG stack** = HNSW vector index + on-device persistence + CRDT sync. A local-first, syncing vector database. Pebble's pure-Go/WASM story supports the on-device leg.

---

## Backlog (stubs — promote to an RFC when picked)

Each line: **feature** — one-line description — *effort* — `evidence pointer`.

### Data layer (query / planning / execution)
- **Cost-based optimizer** — replace first-match-by-name index selection with cardinality/cost estimation — *L* — `internal/planner/index_helpers.go` (cites issue #2680 in `findIndexByFilter`/`findIndexByOrdering`).
- **Ordered / range index scans** — index fetcher can't yet exploit ordered indexes for range queries; enabling fix that also benefits HNSW and sort-pushdown — *M* — noted in `docs/.../secondary_indexes.md` ("underlying storage does not support such range queries yet").
- **Full-text search index** — tokenized inverted index + ranking; today only `_like`/`_ilike` scans — *M–L* — no FTS generator in `internal/db/index.go`.
- **Recursive / graph-traversal queries** — variable-depth traversal over self-referential relations (hierarchies/graphs); today fixed-depth type joins only — *L* — no recursive node in `internal/planner/`.
- **Incremental materialized-view maintenance** — auto-refresh views on source change (delta propagation); today cache-on-read + manual refresh — *XL* — `internal/planner/view.go`, `cachedViewFetcher`.
- **DISTINCT operator** — result-set dedup — *S* — no `_distinct` in `internal/connor/` or `client/request/select.go`.
- **Window functions** — ROW_NUMBER/RANK/LEAD/LAG/…OVER(partition) — *L* — no window node/operators.
- **Prepared statements / query parameters** — pre-compiled plans with bind params — *M* — no variable/param AST in `client/request/`.
- **Multiple operations per request** — batch several queries/mutations in one request — *M* — `internal/planner/planner.go` `// TODO ... issue #1395`.
- **Geospatial types & queries** — Point/Polygon kinds + spatial index + ST_* operators — *XL* — no geo `FieldKind`.
- **EXPLAIN cost/cardinality estimates** — estimated row counts without running (today only `EXPLAIN execute` gives actuals) — *M* — `internal/planner/explain.go`.

### CRDT / IPLD / P2P
- **Delta compaction / CRDT GC** — snapshot + prune old deltas; today every update is an unbounded new block — *L* — no `compact`/`snapshot`/`gc` in `internal/core/crdt/`.
- **Partial / selective replication** — sync a subset of docs/fields by filter; pairs with the unused field-level GraphSync vision — *L* — `DAGLink.Name` present-but-unused (`internal/core/block/block.go`); per-peer access already in `p2p.go:341`.
- **Set / Map / Flag CRDTs** — OR-Set, OR-Map/LWW-Map, EW/DW-Flag; today only LWW + counters + composite; `OBJECT` ctype defined-but-unused — *M each* — `internal/core/crdt/`, `client/ctype.go:27`.
- **Custom / user-defined merge semantics** — per-field conflict-resolution strategy hook (e.g. max/min/sum vs LWW) — *M* — merge rules hardcoded in `internal/db/merge.go`.
- **Schema migration during sync (Lens for deltas)** — transform incoming blocks when schema diverged; today Lens is collection-level only — *L* — `internal/lens/`, hook in `sync_dag.go`.
- **Vector clocks / causality queries** — richer causal metadata than the single uint64 priority — *M* — `internal/core/block/store.go:65` (`priority = height+1`).
- **BFT / quorum block verification** — trust model beyond single-signer signature check — *XL* — signatures exist (`internal/core/block/signature.go`) but verification is shallow.

### Storage
- **Backend-agnostic encryption-at-rest** — wrapper that works across engines + key rotation/KMS; today Badger-only, key passed at startup — *M* — `node/store_badger.go` `EncryptionKey`; nothing for leveldb/memory.
- **Native snapshot / backup / PITR** — physical checkpoints vs today's doc-by-doc JSON export — *M* — `internal/db/backup.go` (logical only). *(Partly delivered by the Pebble RFC's M4 milestone.)*
- **IndexedDB / OPFS WASM backend** — browser-native persistence for true offline-first web apps; today WASM hardcodes leveldb — *L* — `js/js.go:40-41`.
- **At-rest compression wrapper** — transparent compression across engines (~30–60% on JSON/text) — *S–M* — none today.
- **Storage metrics / observability** — per-store size, cache hit rate, compaction, write-amp; today only OTel tracing — *M* — `internal/telemetry/otel.go` (spans only).
- **Configurable caching** — expose the currently hardcoded cache sizes — *S* — `node/store_badger.go:41` (`IndexCacheSize` hardcoded under encryption).
- **Manual compaction control** — trigger/schedule/observe compaction — *S* — not exposed.
- **Data TTL / expiry** — per-document TTL + background cleanup — *M* — none today.
- **Tiered storage (hot/cold)** — archive old blocks to cheaper backend — *XL* — none today.

---

## Suggested sequencing (opinion)

1. **Pebble backend (M)** — cheapest, directly requested, and its M4 milestone also knocks out *native backup/PITR* from the storage backlog. Good momentum-builder that touches the storage abstraction end-to-end.
2. Then branch by north-star: **Sequence CRDT** (collaboration) or **HNSW** (edge-AI). Sequence CRDT is the smaller of the two and the more "defining" gap for a CRDT database.
3. **Negentropy** whenever P2P sync cost becomes a felt pain — its first slice is independently shippable and additive (doesn't rip out pushlog).

Pick any; each RFC has a TDD-first test plan and a "smallest shippable slice" milestone so they can start small.
