# RFC: Pebble Storage Backend
- Status: Draft (feature-hunt spike) | Layer: Storage | Date: 2026-06-25
- Effort estimate: **M, ~2-3 weeks** for a shippable in-tree adapter + conformance/integration tests; +1 week for the snapshot-backup follow-on. Confidence: medium (the transaction-conflict-detection slice is the risk that dominates the estimate).

## 1. Summary
Add a third persistent storage backend to DefraDB backed by [Pebble](https://github.com/cockroachdb/pebble) (CockroachDB's pure-Go LSM engine, already in the dependency graph at `go.mod:174` as an indirect dep). DefraDB stores are pluggable behind the `corekv.TxnStore` interface and self-register into a runtime registry (`node/store.go:28-40`). Pebble would land as a new adapter mirroring the existing `corekv/badger` and `corekv/leveldb` adapters, registered under a new `NodeStoreType("pebble")`.

The single hard problem is **transactions**: Pebble has no general MVCC transaction primitive. It offers `Batch` (write-only), `IndexedBatch` (read-your-writes overlay on the *live* DB), and `Snapshot` (consistent read-only view). We must compose these to satisfy corekv's `Txn` contract (`txn.go:25-35`) *and* reproduce Badger's write-write conflict detection, because DefraDB's P2P merge path depends on `corekv.ErrTxnConflict` to retry (`internal/db/merge.go:63-72`). That dependency turns conflict detection from a nice-to-have into a correctness requirement.

## 2. Motivation & use cases
- **Pure-Go / WASM-friendly.** Pebble is CGO-free. The browser/WASM build today hardcodes the goleveldb backend (`js/js.go:40-41`); Pebble is a credible, better-maintained, more tunable replacement once a `vfs.MemFS` is wired for `GOOS=js`. Badger is *not* a clean WASM target.
- **Operational wins Badger/goleveldb lack.** Pebble exposes a native physical `Checkpoint` (`checkpoint.go:135`, fast hard-link snapshot of the LSM) and `Snapshot` (`db.go:1514`). Today DefraDB's only backup is a logical, doc-by-doc JSON export that re-derives docIDs (`internal/db/backup.go:123-357`). A checkpoint-based backup is O(file-count) instead of O(documents) and enables real point-in-time recovery (see §8 follow-on).
- **Tunability.** Pebble surfaces block-cache size, compaction concurrency, `BytesPerSync`, and `Sync`/`NoSync` write durability (`options.go:371,375`) as first-class knobs we can expose in `NodeStoreOptions`.
- **Maturity.** Pebble is the production KV under every CockroachDB cluster; goleveldb (`corekv/leveldb`) is comparatively dormant and the DefraDB `leveldb` backend already carries a no-op purge and is not exposed as a typed constant (`node/store_level.go:22-31`).

## 3. Current state (verified)
### 3.1 corekv interface contract (`corekv@v0.3.2`, interface-only module)
- `kv.go:60-74` `Reader`: `Get(ctx,key) ([]byte,error)` (returns `ErrNotFound` + nil on miss), `Has`, `Iterator(ctx,IterOptions)`.
- `kv.go:76-88` `Writer`: `Set(ctx,key,value)`, `Delete(ctx,key)` (delete-of-missing is *undefined*, corekv#36).
- `kv.go:101-131` `Iterator`: `Next() (bool,error)`, `Key() []byte`, `Value() ([]byte,error)`, `Seek([]byte) (bool,error)`, `Reset()`, `Close() error`. Behaviour at an invalid position is undefined (corekv#37).
- `kv.go:136-142` `Dropable` (optional): `DropAll() error` — used by the purge path.
- `kv.go:145-153` `Store` = `ReaderWriter` + `Close()`.
- `txn.go:6-11` `TxnStore` = `Store` + `NewTxn(readonly bool) Txn`. This is the type the registry constructs (`node/store.go:28-31`).
- `txn.go:25-35` `Txn` = `ReaderWriter` + `Commit() error` + `Discard()`. Contract: changes are isolated from the store, and from this txn's view of the store, until `Commit`.
- `txn.go:37-72` context plumbing: `CtxTxnKey`, `TryGetCtxTxnG[T]`, `SetCtxTxn`. Adapters fetch the *concrete* txn type from the context (see `internal/datastore/txn.go:85-89`).
- `kv.go:15-58` `IterOptions`: `Prefix`, `Start`, `End`, `Reverse`, `KeysOnly`, each with documented edge cases (corekv #32-#35). Notably the doc claims a key exactly equal to `Prefix` is *not* yielded (`kv.go:18-21`) — but neither reference adapter actually honours that (see §4.3).
- `error.go:5-13` sentinels: `ErrNotFound`, `ErrEmptyKey`, `ErrValueNil`, `ErrDiscardedTxn`, `ErrDBClosed`, `ErrTxnConflict`, `ErrReadOnlyTxn`.

### 3.2 Reference adapter — Badger (`corekv/badger@v0.3.1`)
- `badger.go:14-22` `Datastore{db, closed bool, closeLk sync.RWMutex}`; asserts `corekv.TxnStore` and `corekv.Dropable` (`:24-25`).
- Every read/write first checks the context for an ambient txn, else opens an *implicit* txn (`badger.go:45-101`). `Set`/`Delete` open a writable txn and `Commit` immediately.
- `Iterator` (`badger.go:111-132`): if no ctx txn, opens an implicit read txn and attaches a closer via `it.withCloser(...)` so the txn is `Discard`ed when the iterator closes.
- `NewTxn` (`badger.go:138-147`) wraps Badger's native MVCC txn `b.db.NewTransaction(!readonly)`. Conflict detection is the engine's: `badger.ErrConflict` → `corekv.ErrTxnConflict` (`badger.go:216`). **This is the behaviour we must reproduce.**
- `iter.go` implements prefix-vs-range iterators, bounds-checked `valid()` (`:78-92`), `reset/restart` semantics (`:62-76`), seek clamping to `[start,end)` (`:151-182`), `KeysOnly` by returning nil from `Value()` (`:128-134`), and `bytesPrefixEnd` to convert a prefix to an exclusive upper bound (`:196-208`).

### 3.3 Closer analogue — goleveldb (`corekv/leveldb@v0.3.1`)
- `leveldb.go:117-127` `NewTxn` uses `db.OpenTransaction()` — pessimistic, **one transaction at a time**, ignores the `readonly` flag, stashes the open error for later return. Non-txn ops go *straight* to `db.Get/Put/Delete` (`:41-90`). No conflict detection (it serializes writers instead). This is structurally the closest existing model to Pebble, but Pebble's batches are concurrent, so we will diverge.
- `iter.go:28-86` shows the LSM iterator pattern we will reuse for Pebble: reverse via `Last`/`Prev`, `bytes.Clone` of ephemeral key/value slices (`:52,:63`), seek clamping.

### 3.4 DefraDB integration surface
- `node/store.go:28-40` registry maps `storeConstructors` / `storePurgeFuncs` keyed by `NodeStoreType`; `NewStore` (`:54-71`) dispatches; `purgeStore` (`:73-79`).
- `node/store_badger.go:24-63`, `node/store_level.go:22-31`, `node/store_memory.go:22-36` each register via `init()` (build-tag-gated population). Memory only claims the default if unset (`store_memory.go:30-33`); Badger claims both `badger` and default (`store_badger.go:58-62`).
- `client/options/node.go:33-43` defines `NodeStoreType` constants (`NodeDefaultStore ""`, `NodeBadgerStore "badger"`, `NodeMemoryStore "memory"` — note there is no `level` or `pebble` constant; `level` is registered by string literal). `NodeStoreOptions` (`:134-146`) is entirely Badger-shaped (`BadgerFileSize`, `BadgerEncryptionKey`, `BadgerInMemory`).
- `internal/datastore/multi.go:27-57` namespaces sub-stores by single leading bytes (`s d h b p e`) via `namespace.Wrap`; the blockstore optionally chunk-wraps. Pebble sees only opaque, already-prefixed byte keys — no special handling needed.
- `internal/datastore/txn.go:82-121` `BasicTxn` wraps `rootstore.NewTxn(readonly)` and **relies on the exact concrete corekv.Txn type** being recoverable from the context (`:85-89`, `:123-129`). Our Pebble txn type must round-trip through `corekv.SetCtxTxn` / `TryGetCtxTxnG[*pebbleTxn]` exactly as Badger's `*bTxn` does.
- `internal/db/merge.go:63-72` **retries `executeMerge` on `corekv.ErrTxnConflict`** ("conflicts occur when a user updates a document while a merge is in progress"). Bounded by `db.MaxTxnRetries()` (default 5). This is the load-bearing reason conflict detection is mandatory.
- `internal/db/backup.go:123-357` `basicExport`: logical JSON dump, doc-by-doc via `getAllDocIDsChan` + `GetDocument`, rewriting foreign keys. No physical/file-level backup exists.
- `js/js.go:40-41` WASM entrypoint hardcodes `Store = NodeStoreType("level")`, `Path = "/defradb"`.

## 4. Proposed design
### 4.1 Interface-method mapping
| corekv method | Pebble equivalent | Notes / mismatch |
|---|---|---|
| `Store.Get` | `db.Get(key) ([]byte, io.Closer, error)` (`db.go:519`) | **Pebble returns a Closer.** Must copy value into a fresh slice and `closer.Close()` before returning, else leak. Map `pebble.ErrNotFound` (`db.go:49`) → `corekv.ErrNotFound`. |
| `Store.Has` | `db.Get` + close, discard value | Translate `ErrNotFound`→`(false,nil)`. |
| `Writer.Set` | `db.Set(key,value, pebble.Sync)` (`db.go:606`) | Durability via `WriteOptions` (`options.go:371/375`). |
| `Writer.Delete` | `db.Delete(key, pebble.Sync)` (`db.go:621`) | Delete-of-missing is a no-op in Pebble; matches corekv's "undefined" latitude. |
| `Store.Close` | `db.Close()` (`db.go:1557`) | Guard with an atomic `closed` flag (cf. `leveldb.go:84-90`) and return `corekv.ErrDBClosed` from ops after close. |
| `Dropable.DropAll` | `db.DeleteRange(nil, mvccMaxKey, Sync)` (`db.go:676`) or close+`vfs`-remove+reopen | No native `DropAll`; range-delete the whole keyspace, or recreate the dir. Needed for the purge path. |
| `Store.Iterator` | `db.NewIter(*IterOptions)` (`db.go:1496`) | Bounds via `LowerBound`/`UpperBound` (`options.go:113-118`). |
| `TxnStore.NewTxn` | `db.NewSnapshot()` + `db.NewIndexedBatch()` (`db.go:1514`,`1478`) | See §4.1. |
| `Txn.Commit` | `batch.Commit(pebble.Sync)` (`batch.go:1328`) after conflict check | |
| `Txn.Discard` | `batch.Close()` + `snapshot.Close()` (`batch.go:1333`, `snapshot.go:129`) | Must always run to release pinned sstables. |
| `Iterator.Next/Key/Value/Seek` | `iter.First/Last/Next/Prev/SeekGE/SeekLT` (`iterator.go`) | Movement returns `bool`; surface errors via `iter.Error()`. `Key()/Value()` slices are ephemeral → `bytes.Clone`. |

### 4.2 Transaction / batch / snapshot strategy (the hard part)
**Pebble primitives and what they do *not* give us:**
- `NewBatch` is write-only; reads error (`db.go:1462`).
- `NewIndexedBatch` gives read-your-writes, but its reads overlay the **live DB**, not a snapshot: `Batch.Get` calls `getInternal(key, b, nil /* snapshot */)` (`batch.go:573-578`) — the snapshot arg is hardcoded `nil`. So an indexed batch sees concurrently committed writes. That is read-committed, **not** snapshot isolation.
- `Snapshot` gives a consistent point-in-time read view (`snapshot.go:50-71`) but is read-only.
- There is **no** native write-write conflict detection anywhere (unlike Badger's SSI).

**Chosen design — Snapshot (read view) + IndexedBatch (write buffer) + read-set validation:**

A `*pebbleTxn` (read-write) holds:
1. a `*pebble.Snapshot` captured at `NewTxn` → the stable read view;
2. a `*pebble.Batch` from `NewIndexedBatch` → the write buffer and the commit vehicle;
3. a `readSet map[string]uint64` (or key→value-hash) recording keys read during the txn, for optimistic conflict detection.

Reads are served by **manually merging** the batch overlay over the snapshot (we cannot use `IndexedBatch.Get`, since it would read the live DB and break isolation):
- `Get(key)`: consult the batch's pending writes first (tracked in a small in-txn map, or via `batch.NewIter` over `[key,key+0x00)`); on miss, `snapshot.Get(key)`; record the observed version in `readSet`.
- `Iterator`: merge a `batch.NewIter` (`batch.go:1121`) with a `snapshot.NewIter` (`snapshot.go:60`), batch winning on equal keys — a direct re-implementation of the memory store's two-source merge iterator (`corekv/memory@v0.3.1/txn.go:251-374`, `selectIterator` at `:319-357`). This is proven code we can port almost verbatim.

`Commit`:
1. **Conflict check** (mirrors memory store `checkForConflicts`, `memory/txn.go:225-239`): for each key in `readSet`, re-read the *current* DB; if its version/value differs from what the snapshot showed, return `corekv.ErrTxnConflict`. This is what makes `merge.go:63-72` retry correctly.
2. If clean, `batch.Commit(pebble.Sync)` (`batch.go:1328`).
3. Always release: `batch.Close()`, `snapshot.Close()`.

`Discard`: `batch.Close()` + `snapshot.Close()`; idempotent (guard a `discarded` bool, return `ErrDiscardedTxn` from later ops, cf. `memory/txn.go:194-203`).

Read-only txns (`NewTxn(true)`): snapshot only; `Set`/`Delete`/`Commit`-with-writes return `corekv.ErrReadOnlyTxn`.

Non-transactional store ops dispatch on the context exactly like Badger/goleveldb: `if t, ok := corekv.TryGetCtxTxnG[*pebbleTxn](ctx); ok { return t.X(...) }` else operate directly on `db` (`badger.go:45-55`, `leveldb.go:41-51`).

**Honest isolation statement.** This yields **snapshot-isolation reads + optimistic write-conflict detection over the tracked read-set** — behaviourally close to, but not identical to, Badger's engine-level SSI. Two caveats: (a) it only detects conflicts on keys actually *read* (no phantom/range-predicate detection), so a merge that conflicts via a range scan it never point-read could slip through — needs review against the merge path (§6); (b) it is adapter-level bookkeeping, so its correctness is on us, not the engine.

*Simpler alternative considered and rejected for v1:* IndexedBatch-only (no snapshot, no read-set). Less code, RYW works, but reads are read-committed and there is **zero** conflict detection, so `merge.go` would silently last-writer-wins instead of retrying. Rejected as incorrect for DefraDB.

### 4.3 Iterator semantics (Prefix / bounds / reverse / KeysOnly)
- **Prefix → bounds.** Pebble has no `Prefix` option; translate to `LowerBound = prefix`, `UpperBound = bytesPrefixEnd(prefix)` reusing Badger's helper (`iter.go:196-208`). Mirror goleveldb, which uses `util.BytesPrefix` identically (`leveldb.go:101-105`).
- **Start/End → bounds.** `LowerBound = Start` (inclusive), `UpperBound = End` (exclusive) — Pebble's bound semantics (`options.go:113-118`) already match corekv's "≥ Start, < End".
- **Reverse.** Position with `Last()`/`SeekLT` and advance with `Prev()`; forward uses `First()`/`SeekGE`+`Next()`. Clamp `Seek` targets into `[start,end)` exactly as goleveldb (`leveldb/iter.go:66-86`) and Badger (`badger/iter.go:151-182`).
- **`Next()`/`Seek()` error surface.** Pebble movement returns only `bool`; after a `false`, call `iter.Error()` and translate. corekv wants `(bool,error)`.
- **`Reset()`.** Re-seek to the initial bound (`First`/`Last`), reproducing Badger's `reset`→`restart` lazy flag (`badger/iter.go:62-122`).
- **`KeysOnly`.** No native support; return `nil,nil` from `Value()` (matches Badger `iter.go:128-134`, goleveldb `iter.go:55-64`). Minor: Pebble still materialises `LazyValue`; acceptable.
- **Ephemeral slices.** `iter.Key()`/`iter.Value()` are valid only until the next move (`iterator.go:2179,2189`); always `bytes.Clone`.
- **Known edge case to *mirror, not fix*.** corekv docs say a key exactly equal to `Prefix` is not yielded (`kv.go:18-21`), but an inclusive `LowerBound=prefix` *does* yield it — and both Badger and goleveldb already do too. In DefraDB, keys are namespace-byte-prefixed (`multi.go:27-35`) so an exactly-equal key never occurs; we replicate reference behaviour and note the doc/impl discrepancy rather than diverge.

### 4.4 Integration points (exact files/functions to add or touch)
- **New** `node/store_pebble.go` (build-tag-gated, mirroring `store_badger.go:24-63`): an `init()` that registers `constructor`/`purge` into `storeConstructors`/`storePurgeFuncs` (`node/store.go:28-40`) under `options.NodePebbleStore`. Constructor opens the DB at `opts.Path` (or a `vfs.NewMem()` for an in-memory variant). Purge = open + `DropAll()` + `Close()` (cf. `store_badger.go:46-56`).
- **`client/options/node.go:36-43`** — add `NodePebbleStore NodeStoreType = "pebble"`. Optionally add Pebble-shaped fields to `NodeStoreOptions` (`:134-146`): `PebbleInMemory bool`, `PebbleCacheSize int64`, mirroring the Badger fields, plus builder setters (`:404-420`).
- **New** adapter package (`internal/kv/pebble/` in-tree for v1, or upstream `corekv/pebble`): `pebble.go` (Datastore + store ops + `NewTxn`), `txn.go` (`*pebbleTxn` with snapshot+batch+read-set), `iter.go` (merge iterator ported from `memory/txn.go:251-374` + bound translation from `leveldb/iter.go`). Must assert `var _ corekv.TxnStore`, `var _ corekv.Dropable`.
- **`js/js.go:40-41`** — once a `vfs.MemFS` path is validated for `GOOS=js`, allow selecting `pebble` here (follow-on, §8 M3).
- **No change** needed in `internal/datastore/{multi,txn,keyedstore}.go`: they are engine-agnostic and already cast the concrete ctx txn, which our `*pebbleTxn` satisfies.

## 5. Alternatives considered
- **RocksDB via `grocksdb`** (`github.com/linxGnu/grocksdb v1.10.7` is *already* an indirect dep, `go.mod:319`). Most mature/fastest, but **CGO** — breaks the WASM build (the primary motivation), complicates static/cross builds and the release pipeline. Rejected for the WASM-driven use case; Pebble gives ~the same LSM design in pure Go.
- **SQLite** (mattn = CGO; modernc = pure-Go but slower). Not an ordered byte-KV; corekv's prefix/range/reverse iteration (`kv.go:15-58`) maps poorly onto SQL. High impedance, no win. Rejected.
- **BoltDB / bbolt** (`go.etcd.io/bbolt v1.4.0` already indirect, `go.mod:444`). Pure-Go, mmap B+tree, *native* MVCC read txns + single-writer — actually the *cleanest* corekv fit and far less adapter code than Pebble (no conflict-detection gymnastics, since the single-writer model serializes). But B+tree write amplification is poor for DefraDB's write-heavy CRDT/merkle-DAG inserts, there is no compaction tuning, and mmap is awkward under WASM. Worth a paragraph as the "if Pebble's txn complexity bites, here's the simpler fallback" option; not the recommendation given the perf/WASM goals.
- **In-tree adapter vs upstream `corekv/pebble` module.** The other backends are *separate* modules (`go.mod:45-50`). **Recommendation: prototype in-tree, upstream before GA.** In-tree first lets us iterate fast and validate the conflict-detection design against DefraDB's *real* merge path (`merge.go:63-72`) without a multi-repo release dance. Once stable, extract to a `corekv/pebble` module mirroring `corekv/leveldb` so the broader corekv ecosystem benefits and the build-tag/registry pattern stays uniform. Downside of in-tree: the corekv conformance suite lives in the corekv repo, so we'd port a copy of those tests (acceptable, see §7).

## 6. Risks & open questions
1. **Conflict-detection fidelity (highest risk).** Our read-set validation only catches conflicts on keys actually point-read. Does the merge path (`merge.go`/`executeMerge`) ever conflict purely via a range scan or a head-store iteration it never point-reads? If so we need range/predicate conflict tracking, not just per-key. **Must trace the merge txn's access pattern before trusting the read-set approach.**
2. **Snapshot lifetime / resource pinning.** A held `Snapshot`/iterator pins memtables and sstables (`db.go` `NewIter` doc warning). DefraDB holds txns across P2P round-trips; a leaked `Discard` would leak disk. Mitigation: `Discard` is unconditional and idempotent; add a finalizer/leak test.
3. **Value/closer lifecycle.** `db.Get` hands back an `io.Closer` and an ephemeral slice (`db.go:519`); iterator slices die on the next move. Every read path must copy-then-close. Easy to get subtly wrong; covered by tests.
4. **Durability default.** `Sync` vs `NoSync` per write and per commit (`options.go:371,375`). Badger's default fsync behaviour sets user expectations; pick a default (likely `Sync` on commit, configurable) and document it.
5. **WASM viability (gates the headline motivation).** Is `cockroachdb/pebble@v1.1.5` actually `GOOS=js` clean once pointed at `vfs.NewMem()`? Needs a build+smoke spike before promising the WASM win.
6. **corekv version skew.** Adapter targets the `v0.3.2` interface; an upstreamed module pins its own corekv. Keep the in-tree version vendored against `go.mod:44`.
7. **No in-place migration.** Switching engines requires logical export/import via `backup.go`; a `Checkpoint` copy is same-engine only. Must be called out in release notes.

## 7. Test plan (TDD-first)
Author these **red first**, confirm they fail against an empty adapter, then implement to green.
- **corekv conformance (port from `corekv/memory@v0.3.1` `memory_test.go`/`iter_test.go`):** Get/Set/Has/Delete happy paths; `ErrNotFound` on miss; `ErrEmptyKey`; overwrite-in-place; delete-missing no-op; `Close` then op → `ErrDBClosed`.
- **Iterator red tests:** prefix iteration; `[Start,End)` range; reverse; `KeysOnly` returns nil values; `Seek` clamped to bounds; `Reset` re-iterates; bound exclusivity (the corekv #32-#37 edge cases) — assert we match Badger/goleveldb, not the stale doc comment (§4.2).
- **Txn red tests (the contract that matters):** read-your-writes; isolation (a write committed *after* `NewTxn` is invisible to the open txn → proves snapshot, not read-committed); `Discard` rolls back; `Commit` applies; `ErrReadOnlyTxn` on RO writes; `ErrDiscardedTxn` after discard; and crucially a **write-write conflict test asserting `corekv.ErrTxnConflict`** — two txns, both read+write key K, first commits, second must conflict. This test *is* the `merge.go:63-72` contract.
- **Reuse DefraDB suites via the registry.** Register `NodeStoreType("pebble")` and run the existing `internal/datastore` store/txn integration tests plus the full integration matrix against it (swap the store type the way the change-detector harness already parameterises Badger/memory). Exercise the **P2P merge conflict path** end-to-end, not just the unit conflict test.
- **Snapshot/Checkpoint backup tests** land with the follow-on (§8 M4).

## 8. Rollout / milestones
- **M0 — Red.** Conformance + iterator + txn + conflict tests authored and failing.
- **M1 — Smallest shippable slice.** In-tree Pebble adapter: direct store ops + Snapshot/IndexedBatch txn + read-set conflict detection + merge iterator. Add `NodePebbleStore` constant (`client/options/node.go`) and `node/store_pebble.go`. Green on conformance + `internal/datastore` suites. **This is the milestone that delivers a usable persistent Pebble backend.**
- **M2 — Integration hardening.** Full DefraDB integration matrix incl. the P2P merge retry path; resource-leak/snapshot-lifetime tests; perf sanity vs Badger on the write-heavy CRDT workload.
- **M3 — WASM.** Wire `vfs.NewMem()` for `GOOS=js`, validate the build, and allow `pebble` in `js/js.go:40-41`. Delivers the pure-Go WASM win.
- **M4 — Backup follow-on (the marquee feature).** `Checkpoint`/`Snapshot`-based physical backup + PITR alongside `internal/db/backup.go`, replacing O(documents) JSON export with O(files) hard-link checkpoint. Expose block-cache/compaction/`Sync` knobs in `NodeStoreOptions`.
- **M5 — Upstream.** Extract to a `corekv/pebble` module mirroring `corekv/leveldb`; switch DefraDB's dep from in-tree to the module; run the canonical corekv conformance suite.

## 9. Verification log (claims confirmed by reading)
- `corekv@v0.3.2/kv.go:60-153` — Reader/Writer/Iterator/Dropable/Store interfaces and the `IterOptions` edge-case docs (#32-#37).
- `corekv@v0.3.2/txn.go:6-35` — `TxnStore.NewTxn(readonly bool) Txn`; `Txn` = ReaderWriter+Commit+Discard; `:37-72` context plumbing (`TryGetCtxTxnG`, `SetCtxTxn`).
- `corekv@v0.3.2/error.go:5-13` — sentinel errors incl. `ErrTxnConflict`, `ErrReadOnlyTxn`, `ErrDiscardedTxn`, `ErrDBClosed`.
- `corekv/badger@v0.3.1/badger.go:45-147` — ctx-txn dispatch, implicit-txn pattern, `NewTxn`→native MVCC; `:216` `badger.ErrConflict`→`corekv.ErrTxnConflict`; `iter.go:196-208` `bytesPrefixEnd`, `:128-134` KeysOnly, `:151-182` seek clamping.
- `corekv/leveldb@v0.3.1/leveldb.go:41-127` — direct store ops + `OpenTransaction` single-writer model; `iter.go:28-86` reverse/clone/clamp.
- `corekv/memory@v0.3.1/txn.go:225-239` `checkForConflicts` (read-set validation pattern) and `:251-374` two-source merge iterator (`selectIterator` `:319-357`) — the code we port.
- `node/store.go:28-79` — registry maps + `NewStore`/`purgeStore`.
- `node/store_badger.go:24-63`, `node/store_level.go:22-31`, `node/store_memory.go:22-36` — `init()` registration pattern; `level` registered by string literal, memory claims default only if unset.
- `client/options/node.go:36-43` — `NodeStoreType` constants (no `level`/`pebble`); `:134-146` Badger-shaped `NodeStoreOptions`.
- `internal/datastore/multi.go:27-57` — single-byte prefix namespacing; `txn.go:82-129` — `BasicTxn` casts the concrete ctx txn; `keyedstore.go:55-98` — typed IterOptions.
- `internal/db/merge.go:63-72` — **retry loop on `corekv.ErrTxnConflict`** (the conflict-detection requirement).
- `internal/db/backup.go:123-357` — logical doc-by-doc JSON export only; no physical backup.
- `js/js.go:40-41` — WASM hardcodes `Store="level"`.
- `go.mod:44-50` (corekv interface v0.3.2 + backends v0.3.1 as separate modules), `:174` `cockroachdb/pebble v1.1.5 // indirect`, `:319` `grocksdb // indirect`, `:444` `bbolt // indirect`.
- `pebble@v1.1.5/db.go:519` `Get→([]byte,io.Closer,error)`; `:606/621/676` Set/Delete/DeleteRange; `:779` Apply; `:1463/1478/1514` NewBatch/NewIndexedBatch/NewSnapshot; `:1496` NewIter; `:49` ErrNotFound.
- `pebble@v1.1.5/batch.go:573-578` `Batch.Get` → `ErrNotIndexed` if not indexed and reads via `getInternal(key,b,nil /*snapshot*/)` (overlays live DB, not a snapshot); `:1121` NewIter; `:1328` Commit; `:1333` Close.
- `pebble@v1.1.5/snapshot.go:50-71` Snapshot.Get/NewIter (point-in-time seqNum); `:129` Close.
- `pebble@v1.1.5/iterator.go:1212/1506/1391/1598/1630/1662/1921` SeekGE/SeekLT/SeekPrefixGE/First/Last/Next/Prev; `:2179/2189/2228/2239` Key/Value/Valid/Error (movement returns bool; errors via Error()).
- `pebble@v1.1.5/options.go:108-118` IterOptions LowerBound(incl)/UpperBound(excl); `:371/375` Sync/NoSync.
- `pebble@v1.1.5/db.go:1477-1481` (NewIndexedBatch doc: "reads from both the batch and the DB") and `checkpoint.go:135` `Checkpoint`.
