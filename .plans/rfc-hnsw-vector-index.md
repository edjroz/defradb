# RFC: HNSW Vector Index

- Status: Draft (feature-hunt spike) | Layer: Data | Date: 2026-06-25
- Effort estimate: **L, ~8-12 weeks (~2-3 dev-months), confidence: low-medium.** The in-memory slice is M; persistence + transactional correctness + delete/rebuild is where the L and the risk live.

## 1. Summary

DefraDB can already declare vector/embedding fields and run similarity search, but every
`SIMILARITY` query is a full-collection brute-force scan (`internal/planner/similarity.go:96`).
This RFC proposes an **HNSW (Hierarchical Navigable Small World) approximate-nearest-neighbour
index** that turns top-k similarity retrieval from O(n) per query into ~O(log n), modelled on the
existing secondary-index framework (lifecycle, backfill, write-path hooks, query routing).

The index is a **local, non-replicated materialized structure** — exactly like today's secondary
indexes — built from synced documents, persisted in the corekv datastore, and cached in memory for
query/insert. A new `annSearchNode` replaces `similarityNode` when the planner detects an
ANN-eligible query (similarity + order DESC + limit), with an automatic fallback to brute force.

## 2. Motivation & use cases

- **Local-first RAG / edge AI.** DefraDB already generates embeddings inline on mutation
  (`internal/db/embedding.go:61`) via Ollama/OpenAI. The missing half is fast retrieval. An ANN
  index makes DefraDB a self-contained on-device vector store for retrieval-augmented generation
  without a separate vector DB (pgvector, Qdrant, Pinecone).
- **Asymptotics.** Brute force is O(n·d) per query (`similarity.go:96-145`). At 10k-1M docs this
  dominates query latency. HNSW gives ~O(log n) candidate visits at the cost of an in-memory graph.
- **Differentiation.** A P2P, CRDT-synced, offline-capable database with built-in ANN is a
  distinctive position; competitors are server-side and online-only.
- **Honest scope.** ANN only helps **top-k** retrieval (`order by similarity DESC limit k`). A bare
  `SIMILARITY` projection that returns a score for *every* doc still needs every doc and stays on the
  brute-force path. The win is real but bounded to the retrieval shape.

## 3. Current state (verified)

**Embedding / vector fields exist.**
- `client/collection_description.go:141` — `VectorEmbeddings []VectorEmbeddingDescription` hangs off
  `CollectionVersion`; the struct (fieldName, source fields, model, provider, template, url) is at
  `client/collection_description.go:237-271`.
- Vector storage kind: `client/field_kind.go:486-496` — `IsVectorEmbeddingCompatible` returns true
  **only** for `FieldKind_FLOAT32_ARRAY` (`[Float32!]`). So embedding vectors are persisted as
  float32 inline arrays. (Brute force additionally accepts `[]int64`/`[]float64` — see below.)
- Declared via the `@embedding` GraphQL directive: label at
  `internal/request/graphql/schema/types/types.go:36`, parsed into the description at
  `internal/request/graphql/schema/collection.go:159-164` and `:618-644`.
- Embeddings are generated at write time and the docID depends on them
  (`internal/db/embedding.go:131-148`, `GenerateAndSetDocID`).

**Similarity search is brute force.**
- `internal/planner/similarity.go:96-145` — `similarityNode.Next()` calls `n.plan.Next()` for **every**
  document, computing a score per doc. Type switch handles `[]int64`, `[]float32`, `[]float64`
  (`similarity.go:110-132`).
- **Metric caveat:** `cosineSimilarity` at `similarity.go:149-161` is actually a raw **dot product**
  (`value += vector[i]*source[i]`, no magnitude normalization). It equals cosine only when both
  vectors are unit-normalized — which OpenAI embeddings are (`embedding.go:44` sets `normalized=true`),
  but Ollama / hand-set vectors may not be. The ANN index must commit to an explicit metric and match
  this behaviour (see §4).
- Request shape: `client/request/similarity.go:15-26` (`Similarity{Vector, Target}`); mapper form at
  `internal/planner/mapper/similarity.go:16-26`.
- Planner wiring: built in `internal/planner/select.go:430-433`; stacked above the scan by
  `expandSimilarityPlans` (`internal/planner/planner.go:290-295`), which runs **before** group/order/
  aggregate/limit (`planner.go:237-239`) — so `order: {…} limit: k` on top of the similarity field
  already composes today.
- GraphQL surface: `internal/request/graphql/schema/generate.go:894-926`. The similarity selector
  input object exposes a single `vector` arg (`schemaTypes.SimilarityArgVector`, `generate.go:912`);
  there is **no** `k` / `efSearch` arg yet.

**No ANN code exists.** `go.mod:41` pulls `philippgille/chromem-go v0.7.0`, but it is used only for
embedding functions (`embedding.go:36-57`). Its own search is parallel **brute force** with a
top-n max-heap (`chromem-go@v0.7.0/query.go:165 getMostSimilarDocs`, `container/heap`) — **not** HNSW.
No HNSW/FAISS/IVF anywhere.

**Secondary-index framework (the model to mirror).**
- Construction: `internal/db/index.go:82-115` `NewCollectionIndex`; field generators
  `SimpleFieldGenerator` / `ArrayFieldGenerator` / `JSONFieldGenerator` (`index.go:123-186`).
  Note `FieldKind_FLOAT32_ARRAY` is *already* in `isSupportedKind` (`index.go:46`) — but the array
  generator (`index.go:131-145`) indexes each scalar element separately, which is meaningless for a
  vector. ANN needs a distinct index *type*, not a new field generator.
- Interface: `client/index.go:50-63` (`Save`/`Update`/`Delete`/`Name`/`Description`); the db side
  adds `RemoveAll` (`internal/db/index.go:29-33`).
- Lifecycle: `internal/db/collection_index.go:178-228` (`NewIndex`), `:275-324` (`newIndex` stages the
  def + returns a backfill closure run after commit), `:525-539` (`indexExistingDocs`).
- **Backfill (recently added):** `internal/db/index_backfill.go:90-189` `backfillIndex` iterates
  existing docs in batched transactions (`indexBackfillBatchSize=100`, `index_backfill.go:32`), with a
  resumable docID watermark and conflict-retry via `withTxnRetries` (`index_backfill.go:39-76`). The
  doc iteration helper `iterateDocsBatch` (`collection_index.go:421-512`) collects docIDs with a
  keys-only scan then point-fetches — directly reusable for vector backfill.
- Write-path hooks: create → `addDocToIndex` (`internal/db/document.go:284`); update →
  `updateIndexedDoc` (`document.go:485`); delete → `deleteIndexedDocWithID` (`document.go:683`). Each
  dispatches over `c.indexes` (`collection_index.go:78-127`).
- Startup load: `internal/db/collection.go:79-93` constructs a `CollectionIndex` per
  `CollectionVersion.Indexes` into `col.indexes` (field declared `collection.go:35`), skipping
  failed/dropping ones; state machine = ready (no record) / building / failed / dropping
  (`collection.go:99-109`, `client/index.go:65-79`).
- Index ID allocation: sequence key `internal/keys/systemstore_seq_index_id.go:26`; consumed at
  `collection_index.go:250-260`.

**CRDT / local-only confirmed.** On P2P merge, `mergeProcessor` calls `syncIndexedDoc`
(`internal/db/merge.go:120`, body `:519-542`), which maintains indexes locally via
`addDocToIndex` / `updateDocIndex` / `deleteIndexedDoc`. Indexes are **never** shipped over the wire;
they are rebuilt from synced documents. An ANN index inherits this property for free.

**KV layout.**
- Secondary index keys: `internal/keys/datastore_index.go:29-56` `IndexDataStoreKey`
  `{CollectionShortID, IndexID, Fields[], Offset}`, encoded `/<colShortID>/<indexID>/<fieldVal>…`
  (`datastore_index.go:73`, encoder `:183-205`).
- Document value keys: `internal/keys/datastore_doc.go:36-42` `DataStoreKey`
  `{CollectionShortID, InstanceType(v/p/d), DocID, FieldID}` → `/<colShortID>/v/<docID>/<fieldID>`.

**Planner index selection.** `internal/planner/index_helpers.go:75-110` (`findIndexByFilter`),
`:136-153` (`findIndexForOrdering`), `:189-230` (`selectIndex`, priority Filter > RelationID >
Ordering). None of these understand similarity ordering yet.

**WASM / CGO.** The build targets `GOOS=js GOARCH=wasm` (`Makefile:370,379`), so **CGO is a
dealbreaker** for the default build. DefraDB already splits CGO vs pure-Go by build tag — e.g.
`internal/db/lens_wasmtime.go:11` (`//go:build !js && !android && !windows`, CGO wasmtime) vs
`internal/db/lens_wazero.go:11` (pure-Go wazero). Go toolchain is `go 1.25.9` (`go.mod`).

## 4. Proposed design

### Algorithm & library

**Algorithm: HNSW.** It is the best fit for incremental insert + good recall without a training
phase (unlike IVF), and it is pure-Go-implementable.

**Library: adapt `github.com/coder/hnsw` (pure Go, MIT) for the in-memory graph, but own the
persistence.** Justification:
- Pure Go, no CGO → compiles to `js/wasm` unchanged; no build-tag split needed (the wasmtime/wazero
  precedent shows splits are viable but costly — we avoid one entirely).
- It is small and permissively licensed, so if upstream proves limiting we can vendor/fork the graph
  logic in-tree with low effort. `Bithack/go-hnsw` is older and less maintained; a from-scratch
  in-tree HNSW is the fallback if the library's memory model fights our persistence layer.
- **Critical constraint:** every mature Go HNSW library *owns* the graph in memory with its own
  serialization. None integrate with a txn-scoped corekv KV store. So the library gives us the graph
  algorithm; **DefraDB owns persistence and the in-memory↔KV sync** (the crux, §Persistence).

**Vectors & metric.** Target `[Float32!]` fields (the only embedding-compatible kind,
`field_kind.go:486-496`); the library is float32-native. Support **cosine** and **dot/L2** as an
index config option, defaulting to dot-product to bit-match the current behaviour
(`similarity.go:149-161`). `[]int64` / `[]float64` vector fields (still accepted by brute force,
`similarity.go:110-132`) are **out of scope** for ANN and fall back to `similarityNode`.

### KV persistence layout (the crux)

HNSW is normally a pure in-memory graph. We persist it under a new key namespace so it survives
restart and lives inside the same transaction as the doc write. Proposed keys (mirroring
`IndexDataStoreKey`'s `/<colShortID>/<indexID>/…` shape, `datastore_index.go:183-205`):

```
Vector record:   /<colShortID>/<indexID>/n/<nodeID>          -> { docID, vector []float32, maxLayer }
Adjacency record:/<colShortID>/<indexID>/e/<layer>/<nodeID>  -> [ neighbourNodeID … ]   (per layer)
Meta record:     /<colShortID>/<indexID>/m                   -> { entrypointNodeID, params(M, efC), tombstoneCount, nodeSeq }
DocID -> nodeID: /<colShortID>/<indexID>/x/<docID>           -> nodeID    (for update/delete lookup)
```

- `nodeID` is a dense uint allocated from a per-index sequence (reuse the index-ID sequence pattern,
  `systemstore_seq_index_id.go:26`); decoupled from docID so re-inserts after delete don't churn keys.
- Adjacency is stored **per layer per node** so an insert rewrites only the O(M) touched nodes'
  edge records, not the whole graph — incremental, transaction-sized writes.
- All records are written through `datastore.CtxMustGetTxn(ctx).Datastore().Set` (same pattern as
  `index.go:398`), so they commit/rollback atomically with the document mutation.

**In-memory cache + rebuild strategy.**
- A `hnswIndex` holds the live `coder/hnsw` graph in memory; queries and inserts hit memory.
- **On startup**, load is layered:
  - *Slice 1 (no persistence):* rebuild from scratch by re-inserting every vector via the backfill
    machinery (`iterateDocsBatch`, `collection_index.go:421`). Simple, correct, but O(n log n) startup
    cost — acceptable up to ~10⁵ vectors.
  - *Slice 2 (persisted):* hydrate the graph directly from the `n`/`e`/`m` records, restoring edges
    without recomputation — O(n) load, no recompute. This is the target for large indexes.
- The persisted KV records are **authoritative**; the in-memory graph is a derived cache. This makes
  rollback safe (see §5, txn model) and lets a corrupt cache be dropped and rebuilt.

### Index maintenance

- **Insert (doc create):** `addDocToIndex` (`document.go:284`) → `hnswIndex.Save` allocates a nodeID,
  writes the `n`/`x` records + O(M) `e` records in-txn, and stages the in-memory graph mutation to
  apply on commit.
- **Update:** mirror `collectionSimpleIndex.Update` (`index.go:406-419`) = delete-then-insert. The new
  vector becomes a new node; the old node is tombstoned (HNSW cannot cheaply move a node).
- **Delete (notoriously hard):** **soft delete via tombstones.** Mark the nodeID deleted (a tombstone
  set persisted in `m`/a `t` record), keep it in the graph for connectivity, and **filter tombstoned
  nodes out of results** at query time. When `tombstoneCount / liveCount` exceeds a threshold
  (e.g. 20%), trigger a **background full rebuild** (reuse backfill + the index-state lifecycle:
  building → ready, `collection.go:79-93`) and atomically swap. This is the standard HNSW deletion
  strategy and is honest about its cost.
- **Backfill of existing docs:** reuse `backfillIndex` (`index_backfill.go:90-189`) verbatim — batched
  txns, resumable watermark, conflict-retry — calling `hnswIndex.Save` per doc. Vector inserts are
  heavier than scalar index writes, so `indexBackfillBatchSize` (`index_backfill.go:32`) likely needs
  lowering for ANN; it is already a tunable `var`.

### Query routing (planner)

Add ANN detection alongside `selectIndex` (`index_helpers.go:189`). The eligible shape is:
a `SIMILARITY` virtual field on a `[Float32!]` field F with query vector Q, **plus** `order` DESC on
that virtual field, **plus** a `limit k`. Only then:
1. Build an **`annSearchNode`** (new, sibling of `similarityNode`) instead of `similarityNode`.
2. `annSearchNode.Next()` queries the in-memory HNSW for the top `efSearch ≥ k` candidate docIDs,
   then point-fetches those docs by docID prefix — exactly how `iterateDocsBatch`
   (`collection_index.go:435-453`) turns docIDs into fetcher prefixes — recomputes the **exact**
   score for ordering/projection, and applies any residual filter (as `similarityNode` does via
   `RunFilter`, `similarity.go:136`).
3. Because expansion already runs similarity before order/limit (`planner.go:237-239`), the existing
   `order`+`limit` nodes compose on top; or `annSearchNode` absorbs `limit`/`order` directly.

**Surfacing k / efSearch.** `k` = the query's existing `limit`. `efSearch` defaults from index config,
with an optional per-query override added to the similarity selector input object
(`generate.go:911-916`, next to `SimilarityArgVector`).

**Exact-vs-approximate & fallback to brute force.** Fall back to `similarityNode` when: no ANN index
on F; the index is building/failed/dropping (reuse `QueryableIndexes`, `collection.go:99-109`); the
metric/type doesn't match (non-float32 vector); the query lacks order+limit (full projection); or an
explicit `exact: true` arg is set. Fallback must be transparent and always correct.

### 4.1 Integration points (files/functions to add or touch, current line refs)

- **New `internal/db/index_hnsw.go`** — `hnswCollectionIndex` implementing `CollectionIndex`
  (`client/index.go:50-63`) + `RemoveAll` (`index.go:29-33`); wraps `coder/hnsw` + the KV layer.
- **`internal/db/index.go:82-115`** `NewCollectionIndex` — branch to the HNSW type when the index
  descriptor is marked vector/ANN (needs a new descriptor field, below).
- **`client/index.go:26-47`** — add `Type`/`Vector` config to `IndexDescription` /
  `NewIndexRequest` (metric, M, efConstruction, efSearch), analogous to the existing `Unique` flag.
- **`internal/keys/datastore_index.go`** — add HNSW node/edge/meta/xref key encoders (new file
  `datastore_hnsw.go` keyed off `CollectionShortID`/`IndexID`).
- **New `internal/planner/ann_search.go`** — `annSearchNode` (sibling of
  `internal/planner/similarity.go`); register in `operations.go:40` and `explain.go:63` like
  `similarityNode`.
- **`internal/planner/select.go:430-433`** & **`planner.go:290-295`** — choose `annSearchNode` over
  `similarityNode` when eligible.
- **`internal/planner/index_helpers.go:189`** — extend selection to recognize similarity-order-limit.
- **`internal/request/graphql/schema/generate.go:911-916`** — optional `efSearch`/`exact` args.
- **Maintenance hooks already exist** and need no new call sites: `document.go:284/485/683` and
  `merge.go:519-542` dispatch over `c.indexes` and will drive the HNSW index automatically once it is
  in `col.indexes` (`collection.go:79-93`).
- **`internal/db/index_backfill.go:90`** — reuse as-is for ANN backfill.

## 5. Alternatives considered

- **IVF (inverted file / coarse quantization).** Needs a training/clustering phase over a
  representative sample — awkward for an incrementally-synced CRDT dataset where data arrives piecemeal
  over P2P. Rejected as the primary; HNSW is training-free.
- **LSH (locality-sensitive hashing).** Could be expressed as multiple hash *secondary* indexes
  reusing `index.go` almost unchanged, and degrades gracefully. But recall/latency are worse than HNSW
  at the same memory. Worth keeping as a low-effort fallback if HNSW persistence proves intractable.
- **In-memory-only HNSW (no persistence).** This is literally Slice 1. Rejected as the *end state*
  because startup re-insert is O(n log n) and large indexes make restarts pathological; persistence is
  the differentiator.
- **External vector DB (Qdrant/pgvector/Pinecone).** Breaks DefraDB's local-first, offline,
  single-binary, WASM-capable model. Non-starter for the edge/RAG use case.
- **CGO libs (FAISS, hnswlib, usearch).** Best raw performance, but `GOOS=js` (`Makefile:370`) makes
  CGO a hard dealbreaker for the default build, and even the native build would need the
  wasmtime-style build-tag split (`lens_wasmtime.go:11`). Rejected.
- **Reuse chromem-go.** Already vendored (`go.mod:41`) but its query path is brute force
  (`chromem-go/query.go:165`); adopting it changes nothing asymptotically.

## 6. Risks & open questions

- **Persistence is the crux and the main risk.** Per-node KV records keep writes transaction-sized but
  multiply key count (~M+2 keys per vector) and add graph-consistency complexity. A single-blob
  snapshot is simpler but O(index) rewrite per insert — unusable at scale. The per-node design is
  proposed but unproven in this codebase.
- **Transactional correctness vs. in-memory mutation.** Secondary indexes are safe because they write
  only to the txn datastore and roll back atomically (`index.go:398`). An in-memory HNSW graph is
  **not** transactional: if a doc-write txn rolls back after we mutated the graph, the cache is
  corrupt. Mitigation: treat KV records as authoritative, and apply in-memory graph mutations only on
  `txn.OnSuccess` (the deferred-backfill pattern, `collection_index.go:209`). Concurrent writers
  mutating one shared in-memory graph under optimistic txns is a genuinely hard open problem — needs a
  prototype before committing. **This is the single biggest unknown.**
- **Delete handling.** Tombstones bound recall degradation but require background rebuild + atomic
  swap; defining the threshold and scheduling the rebuild without stalling writes is non-trivial.
- **Recall tuning.** Approximate by definition; M / efConstruction / efSearch trade recall for
  latency/memory and are workload-dependent. We need defaults plus a measured recall@k vs. brute-force
  oracle (§7).
- **WASM memory.** The graph is fully resident in memory; in a browser/`js,wasm` sandbox a large index
  (1M × 768 × 4 B ≈ 3 GB just for vectors) can OOM. Need a documented size ceiling, and possibly a
  "brute-force-only on wasm above N" guard.
- **Metric ambiguity.** Current "cosine" is an unnormalized dot product (`similarity.go:149-161`); the
  index must match whatever the brute-force oracle does or recall tests will fail spuriously.
- **Open question:** should ANN config live on `IndexDescription` (new index type) or be auto-derived
  from the `@embedding` directive? Auto-deriving is more ergonomic but couples two features.

## 7. Test plan (TDD-first)

Write the **red** tests first; the brute-force path is the correctness oracle.
1. **Recall@k oracle (red first).** For a fixed corpus + query set, compute exact top-k with the
   existing `similarityNode` (`similarity.go:96`), then assert the ANN index returns top-k with
   recall ≥ a threshold (e.g. ≥ 0.95). New test dir `tests/integration/index/vector/` mirroring
   `tests/integration/query/simple/with_similarity_test.go` and `tests/integration/index/`.
2. **Backfill correctness.** Create N docs, *then* create the ANN index, assert query results match
   brute force — exercising `backfillIndex` (`index_backfill.go:90`) and multi-batch via the
   lowerable `indexBackfillBatchSize` (`index_backfill.go:32`), patterned on
   `tests/integration/index/backfill_large_test.go`.
3. **Update / delete.** Update a vector → old vector no longer retrievable, new one is. Delete →
   tombstoned doc absent from results; after enough deletes assert the rebuild restores recall. Mirror
   `tests/integration/index/delete_test.go`.
4. **CRDT merge.** Two nodes, P2P-sync docs, assert the receiver's ANN index returns synced docs
   (exercises `syncIndexedDoc`, `merge.go:519`), patterned on `tests/integration/index/crdt_test.go`.
5. **Fallback & routing.** Bare `SIMILARITY` projection (no limit) and non-float32 vectors still use
   `similarityNode`; assert via execute-explain that the right node runs
   (`tests/integration/explain/execute/with_similarity_test.go`).
6. **Transaction rollback.** Insert in a txn, discard it, assert the in-memory graph and KV are
   unchanged (guards the §6 concurrency risk).
7. **Unit:** `internal/db/index_hnsw_test.go` for KV encode/decode round-trip and insert/search;
   `internal/planner/ann_search_test.go` for node mechanics.

## 8. Rollout / milestones

- **Slice 1 — in-memory ANN behind a flag, brute-force fallback (M, ~2-3 wk).** `hnswCollectionIndex`
  wrapping `coder/hnsw`, **no persistence**, rebuilt on startup via backfill. `annSearchNode` +
  planner routing with transparent fallback. Ship behind an off-by-default feature flag. Validates
  recall + query integration end-to-end with minimal risk. Tests #1, #2, #5.
- **Slice 2 — persistence (L, ~3-4 wk, highest risk).** The `n`/`e`/`m`/`x` KV layout, in-txn
  incremental writes, O(n) startup hydration, and the `txn.OnSuccess` apply model. Resolve the
  transactional-mutation question here. Tests #6 + restart tests.
- **Slice 3 — delete / rebuild / maintenance (M, ~2 wk).** Tombstones, threshold-triggered background
  rebuild + atomic swap, update path. Tests #3, #4.
- **Slice 4 — polish.** efSearch/exact GraphQL args, recall tuning, WASM size guard, explain output,
  docs. Promote the flag to GA once recall and stability targets hold.

## 9. Verification log (claims confirmed by reading)

- `client/collection_description.go:141`, `:237-271` — `VectorEmbeddings` on `CollectionVersion` + the
  `VectorEmbeddingDescription` struct.
- `client/field_kind.go:486-496` — only `FieldKind_FLOAT32_ARRAY` is embedding-compatible.
- `internal/db/embedding.go:36-57`, `:61`, `:131-148` — embeddings generated inline via chromem-go
  funcs; docID regenerated after embedding.
- `internal/planner/similarity.go:96-145` — per-doc brute-force loop; `:110-132` int64/float32/float64
  switch; `:149-161` "cosine" is an unnormalized dot product.
- `client/request/similarity.go:15-26`, `internal/planner/mapper/similarity.go:16-26` — request shape.
- `internal/planner/select.go:430-433`, `planner.go:237-239`, `:290-295` — similarity node wiring;
  runs before order/limit.
- `internal/request/graphql/schema/generate.go:894-926` — similarity field config, single `vector`
  arg, no k/ef.
- `go.mod:41` + `chromem-go@v0.7.0/query.go:165` (`getMostSimilarDocs`, `container/heap`) — existing
  dep is brute force, not HNSW.
- `internal/db/index.go:29-33`, `:35-75` (FLOAT32_ARRAY in `isSupportedKind:46`), `:82-115`,
  `:123-186`, `:398`, `:406-419` — index framework, generators, supported kinds, save/update.
- `client/index.go:50-63`, `:65-79` — `CollectionIndex` interface + `ListIndexesResult` states.
- `internal/db/collection_index.go:78-127`, `:178-228`, `:250-260`, `:275-324`, `:421-512`, `:525-539`
  — write dispatch, NewIndex/newIndex, index-ID sequence, doc-batch iteration, indexExistingDocs.
- `internal/db/index_backfill.go:32`, `:39-76`, `:90-189` — batched resumable conflict-retry backfill.
- `internal/db/document.go:284`, `:485`, `:683` — create/update/delete index hooks.
- `internal/db/collection.go:35`, `:79-93`, `:99-109` — `indexes` field, startup load, QueryableIndexes
  state filtering.
- `internal/db/merge.go:120`, `:519-542` — P2P-merge index maintenance (local, not replicated).
- `internal/keys/datastore_index.go:29-56`, `:73`, `:183-205`; `datastore_doc.go:36-42`;
  `systemstore_seq_index_id.go:26` — KV key layouts + index-ID sequence.
- `internal/planner/index_helpers.go:75-110`, `:136-153`, `:189-230` — index selection (no similarity
  awareness).
- `Makefile:370,379` (`GOOS=js GOARCH=wasm`), `internal/db/lens_wasmtime.go:11` vs
  `lens_wazero.go:11`, `go.mod` `go 1.25.9` — WASM target, CGO dealbreaker, build-tag-split precedent.
