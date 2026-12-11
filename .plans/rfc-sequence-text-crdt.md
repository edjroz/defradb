# RFC: Sequence / Collaborative-Text CRDT
- Status: Draft (feature-hunt spike) | Layer: CRDT | Date: 2026-06-25
- Effort estimate: **L, ~4–6 weeks for a mergeable v1 (scalar list, insert+delete, no GC), confidence: medium.** Text materialization, move ops, rich-text, and tombstone GC each add scope and push this higher.

## 1. Summary

DefraDB stores every scalar field — including inline arrays and strings — in a Last-Write-Wins (LWW) register. Concurrent edits to ordered data therefore *clobber*: the whole array/string is one CBOR blob, and the loser of an equal-priority tie is discarded by a lexicographic byte comparison. This RFC proposes a new **sequence CRDT** (an RGA — Replicated Growable Array) exposed via a new `SEQUENCE` CType, so that concurrent inserts/deletes into ordered collections (and, as a fast-follow, collaborative text) merge conflict-free.

The core insight that makes this fit DefraDB's *delta-state* Merkle-CRDT model (rather than the op-based-with-causal-broadcast model RGA is normally described against) is that **each field already maintains its own Merkle-DAG**, and the merge walk applies ancestor blocks before descendants. The DAG *is* our causal-broadcast layer: it delivers each insert/delete op exactly once (content-addressed → idempotent) and in causal order, which is precisely the delivery guarantee RGA requires. Element identity is derived from the **creating block's CID** (the natural stand-in for RGA's `replicaID`) plus the existing Merkle-clock **priority** (the Lamport timestamp).

## 2. Motivation & use cases

**Why LWW clobbers today.** An inline array such as `[String]` is *not* stored element-wise. `FieldValue.Bytes` marshals the entire slice into a single CBOR value (`client/value.go:61-85`), `defaultCRDTForFieldKind` maps every array kind to `LWW_REGISTER` (`internal/request/graphql/schema/descriptions.go:53-83`), and the write path emits exactly one delta per dirty field (`internal/db/document.go:526-575`). So the whole array lives under one value key. When two replicas edit different indices concurrently, the merge keeps *one entire array and throws the other away*. At equal Merkle priority the winner is chosen by a raw byte compare of the serialized values (`internal/core/crdt/lww.go:141-152`, esp. line 149 `bytes.Compare(curValue, val) >= 0`) — non-deterministic from the user's perspective and data-lossy.

**Use cases.**
- Local-first collaborative editing: shared to-do lists, ordered tag lists, kanban column ordering, plain-text notes that two offline peers edit and later sync.
- Any `[T]` field where insert/delete order must survive a merge instead of one writer silently winning.
- Foundation for richer collaborative text (formatting, cursors) later.

This is squarely DefraDB's "local-first" story: peers edit while partitioned and converge on reconnect without a coordinator.

## 3. Current state (verified)

**CRDT contracts.**
- `Delta` is minimal: `GetPriority() uint64` / `SetPriority(uint64)` (`internal/core/crdt/delta.go:15-18`).
- `ReplicatedData` is `Merge(ctx, Delta) error` + `HeadstorePrefix() keys.HeadstoreKey` (`internal/core/crdt/replicated.go:21-26`).
- `FieldLevelCRDT` = `ReplicatedData` + `Delta(ctx, *DocField) (Delta, error)` (`internal/core/crdt/merklecrdt.go:24-27`). The write-time factory `FieldLevelCRDTWithStore` switches on `client.CType` and today handles only `LWW_REGISTER`, `PN_COUNTER`, `P_COUNTER` (`internal/core/crdt/merklecrdt.go:29-56`).

**LWW (the model to contrast).** `LWWDelta{DocID, FieldName, Priority, CollectionVersionID, Data}` with a matching IPLD schema (`internal/core/crdt/lww.go:28-53`). State KV: value at `key.WithValueFlag()`, priority varint at `key.WithPriorityFlag()` (`lww.go:124-171`, `internal/core/crdt/base.go:24-60`). Merge discards lower priority and lexicographically-smaller-or-equal values (`lww.go:141-152`).

**Counter (the uniqueness precedent).** `CounterDelta` carries a random `Nonce int64` so each increment block is unique; the nonce is generated once at delta time and baked into the block (`internal/core/crdt/counter.go:41-49,134-149`). This is the existing precedent for "a per-block unique token used as identity."

**IPLD union + factory plumbing.** `crdt.CRDT` is a keyed IPLD union of delta pointers (`internal/core/crdt/ipld_union.go:14-22`), with parallel switches: `NewCRDT` (25-43), `IPLDSchemaBytes` keyed union (48-59), `GetDelta` (62-80), `GetPriority` (83-101), `GetFieldName` (104-112), `GetDocID` (115-127), `GetCollectionVersionID` (130-142), `Clone` (145-179), `GetData`/`SetData` used by block encryption (192-208), `IsComposite`/`IsCollection`/`IsField` (211-223). Every delta type is also registered in the block schema `init()` (`internal/core/block/block.go:45-58`).

**Block + Merkle clock.** A `Block` holds one `crdt.CRDT` delta, `Heads` (parents), and `Links` (`internal/core/block/block.go:130-156`); heads and links are sorted lexicographically by CID for determinism (`block.go:206-250`). `AddDelta` sets `priority = currentHeadHeight + 1` then runs `ProcessBlock` (`internal/core/block/store.go:51-67`). **Crucially, each field has its own head chain**: `HeadstorePrefix()` is per `(docID, fieldID)` (`lww.go:92-94`), so a field's updates form their own sub-DAG. `ProcessBlock(ctx, crdtData, block, blockLink)` receives the block CID but currently drops it before calling `crdtData.Merge(...)` (`store.go:197-209`, line 203).

**Merge path.** `DB.Merge` → `executeMerge` → `mergeProcessor` (`internal/db/merge.go:41-136`). `loadComposites` walks the DAG and `PushFront`s blocks so that **ancestors are merged before descendants** (`merge.go:226-278`, `PushFront` at 250; `mergeComposites` iterates front→back at 280-294). `processBlock` recurses into child links (`merge.go:297-342`) and `initCRDTForType` dispatches: the field (default) case calls `GetFieldName`, looks the field up in the collection version, and builds the field CRDT via `FieldLevelCRDTWithStore` (`merge.go:344-411`, default case 377-409).

**CType + schema surface.** `CType` constants: `NONE_CRDT=0, LWW_REGISTER=1, OBJECT=2, COMPOSITE=3, PN_COUNTER=4, P_COUNTER=5` (`client/ctype.go:24-31`). **`OBJECT` is defined but unused** as a field CType — it is absent from `IsSupportedFieldCType` (`ctype.go:44-51`) and only appears in `String`/`CTypeFromString` (67-107). The `@crdt(type:)` directive is parsed in `setCRDTType` (`internal/request/graphql/schema/collection.go:669-695`) against the GraphQL `CRDTEnum`, which today lists only lww/pncounter/pcounter (`internal/request/graphql/schema/types/types.go:308-335`).

**Tiebreak today = lexicographic, single uint64 priority.** Confirmed: priority is one `uint64` height (`store.go:65`), and equal-priority conflicts fall to a byte compare (`lww.go:149`). This is exactly the non-deterministic UX a sequence CRDT replaces.

**Infra we can reuse.** `DataStoreKey{CollectionShortID, InstanceType, DocID, FieldID}` (`internal/keys/datastore_doc.go:37-42`) with `WithValueFlag`/`WithFieldID` (72-114); prefix iteration via `Keyedstore.Iterator` + `IterOptions{Prefix}` (`internal/datastore/keyedstore.go:38-65`), already used by `DocComposite.deleteWithPrefix` (`internal/core/crdt/composite.go:165-222`); order-preserving encoders `EncodeUvarintAscending` (`internal/encoding/int.go:178`) and `EncodeBytesAscending` (`internal/encoding/bytes.go:50`).

## 4. Proposed design

### 4.0 Algorithm choice — RGA

Recommend **RGA** (Replicated Growable Array, a.k.a. Causal-Tree / Timestamped-Insertion list). Justification, weighed against DefraDB's constraints:

- **Delta-state fit.** RGA's state is the union of (a) an append-only set of element records keyed by globally-unique immutable IDs and (b) a monotone (grow-only) tombstone set. Both are G-Sets → join-semilattices → trivially convergent under the idempotent/commutative/associative `Merge` that delta-state CRDTs demand. RGA needs *causal delivery of an element's left-origin before the element itself*; DefraDB's per-field Merkle-DAG + ancestors-before-descendants merge walk (`merge.go:250,280-294`) provides exactly that, and content-addressing makes re-delivery idempotent. RGA therefore needs **no separate causal-broadcast layer** — the DAG is it.
- **Identity maps cleanly.** RGA element ID = `(timestamp, replicaID)`. DefraDB already manufactures both: `priority` (Lamport timestamp) and the creating block's **CID** (a stable, globally-unique, deterministically-orderable replica/event identity). See §4.2.
- **Interleaving.** RGA avoids the catastrophic character-interleaving of Logoot/LSEQ and matches the behavior shipped by Automerge for years. It still has a *narrow* same-position concurrent-run anomaly (the one Fugue/YATA improve on) — accepted for v1 (§6) and upgradeable in place because the id scheme is independent of the order-resolution rule.
- **Metadata.** Per element: id + left-origin id + value + 1 tombstone bit. Heavier than Logoot positions but bounded per element and simple. Tombstones grow unboundedly (§6 item 3).

Alternatives (YATA/Yjs, Fugue, Logoot/LSEQ) are compared in §5.

### 4.1 Integration points (exact files/functions to add or touch)

| Area | File:line (current) | Change |
|---|---|---|
| New delta + CRDT impl | new `internal/core/crdt/sequence.go` | `SequenceDelta`, `Sequence` (implements `FieldLevelCRDT`) |
| IPLD union | `internal/core/crdt/ipld_union.go:14-22,25-43,48-59,62-142,145-179,192-208` | add `SequenceDelta` field + every switch arm (NewCRDT, schema, GetDelta/Priority/FieldName/DocID/CollectionVersionID, Clone; GetData/SetData — see §6 encryption) |
| Block schema reg. | `internal/core/block/block.go:45-58` | add `&crdt.SequenceDelta{}` to `mustSetSchema` |
| Merge → CID into Merge | `internal/core/block/store.go:197-209` | thread `blockLink.Cid` to the sequence merge (see §4.2 option A) |
| Write factory | `internal/core/crdt/merklecrdt.go:37-55` | add `case client.SEQUENCE: return NewSequence(...)` |
| Merge factory | `internal/db/merge.go:399-409` | factory already routes by `fd.Typ`; no structural change beyond the new `case` above |
| Write path (diff→ops) | `internal/db/document.go:526-575` | for `SEQUENCE` fields, build a `SequenceDelta` by diffing old vs new field value into element ops |
| CType | `client/ctype.go:24-31,44-51,54-64,67-107` | add `SEQUENCE`; include in `IsSupportedFieldCType`; `IsCompatibleWith` String + scalar-array kinds; `String`/`CTypeFromString` `"sequence"` |
| GraphQL | `types/types.go:308-335`, `collection.go:669-695` | add `SEQUENCE` to `CRDTEnum`; `setCRDTType` already honours the directive |
| Read materialization | `internal/db/fetcher/*` (field decode) | new branch: prefix-scan element records, run RGA traversal, build `NormalValue` |

### 4.2 Element identity & ordering (the replica-ID problem)

DefraDB has **no persistent per-replica counter**. Two viable identity schemes:

- **Option A (recommended): block-CID identity.** Element ID = `(priority uint64, creatingBlockCID, offset uint32)`.
  - `priority` is the field block's Merkle height (`store.go:65`), a valid Lamport timestamp along the field's causal chain.
  - `creatingBlockCID` is the content hash of the block that introduced the element — globally unique, deterministic, zero collision risk; it plays RGA's `replicaID` role.
  - `offset` disambiguates multiple elements inserted by one block (batched run).
  - The delta does **not** embed its own block CID (chicken-and-egg avoided): a delta only references *left-origin* IDs, which were created by strictly-earlier blocks whose CIDs are already known. The merge code assigns each new element its `(thisBlockCID, offset)` at apply time. `ProcessBlock` already has `blockLink` (`store.go:201`); the only change is to pass `blockLink.Cid` into the sequence's merge (a small, localized extension — e.g. an optional `BlockAwareReplicatedData` interface the `Sequence` implements, or widening the merge call for the sequence case). Idempotent because re-applying the same block yields the same CID → same IDs → set-insert no-op.
- **Option B (lower-touch fallback): nonce identity.** Element ID = `(priority, nonce int64, offset)`, where `nonce` is a per-block random baked into the delta exactly as `CounterDelta.Nonce` (`counter.go:134-149`). Avoids touching `Merge`'s signature entirely, at the cost of a (negligible, counter-equivalent) collision probability and a less principled identity.

**Concurrent-insert ordering.** When two elements share the same left-origin, RGA orders them by **`priority` descending, then `creatingBlockCID` (or `nonce`) descending** — a total, deterministic order computable on every replica. This ties directly into the existing Merkle-clock priority and reuses the same lexicographic-by-CID determinism the block layer already relies on (`block.go:206-210`).

### 4.3 Delta & IPLD encoding

New delta carrying a **batch** of element ops (one block per commit, not per keystroke):

```go
type SequenceDelta struct {
    DocID               []byte
    FieldName           string
    Priority            uint64
    CollectionVersionID string
    Ops                 []SequenceOp
}
type SequenceOp struct {
    Kind   int    // 0 = insert, 1 = delete
    Offset uint32 // insert: sub-index within this block → element id (blockCID, Offset)
    Origin []byte // insert: encoded left-origin element id; empty = list head sentinel
    Target []byte // delete: encoded element id to tombstone
    Value  []byte // insert: CBOR-encoded scalar value
}
```

`IPLDSchemaBytes` mirrors this; nested struct lists are already proven by `Block.Links []DAGLink` (`block.go:147,194-201`), so `[SequenceOp]` is fine. Wire-up: add the union arm + all switch cases in `ipld_union.go`, and register in `block.go:45-58`. New CType `SEQUENCE` after `P_COUNTER` in `client/ctype.go:31` (string `"sequence"`).

### 4.4 KV state layout

Per-element records under the field prefix (contrast LWW's single `:v` key):

```
/<col>/v/<docID>/<fieldID>/e/<elementID> => CBOR{ origin: <elementID>, value: <bytes>, deleted: bool }
/<col>/v/<docID>/<fieldID>:p             => priority (max observed; informational)
```

- `elementID` is the encoded `(priority, blockCID|nonce, offset)`, written under the value-flagged field key + an `e/` sub-namespace via `WithFieldID`/prefix composition (`datastore_doc.go:110-114`).
- Reads use `Keyedstore.Iterator` with `IterOptions{Prefix}` (`keyedstore.go:38-65`, pattern from `composite.go:165-222`) to load all element records, then run the RGA traversal in memory.
- Unlike LWW, the sequence **never discards** a delta by priority — every insert/delete is retained; `:p` is kept only for compatibility/observability.

### 4.5 Merge semantics & convergence

`Sequence.Merge(ctx, delta, blockCID)` for each op:
- **insert**: compute `elementID = (delta.Priority, blockCID, op.Offset)`; if no record exists at that key, write `{origin: op.Origin, value: op.Value, deleted: false}`. If it exists, no-op (idempotent; identical element can only recur via the same block).
- **delete**: load the record at `op.Target`, set `deleted = true` (monotone — delete wins, never resurrects). If the target is not yet present, record the tombstone anyway (a tombstone keyed by `op.Target`) so a late-arriving insert is born dead. (With the DAG's causal guarantee the target normally already exists; this is belt-and-suspenders for §6's missing-origin risk.)

**Read / materialization.** Build the RGA forest: group elements by `origin`, sort each sibling group by `(priority desc, id desc)`, depth-first from the head sentinel, emitting non-deleted values. Produce a `NormalValue` — a `[]T` for array kinds, or (text follow-on) a concatenated string.

**Convergence argument.** State = `(E, T)` where `E` is a set of immutable element records keyed by globally-unique ids and `T` a grow-only tombstone set; both are G-Sets, so `Merge` is idempotent, commutative, associative, and the state space is a join-semilattice. Materialization `f(E,T)` is a *pure deterministic* traversal (total sibling order via `(priority, id)`). Therefore any two replicas that have observed the same set of blocks materialize identically, regardless of delivery order — and the Merkle-DAG guarantees they eventually observe the same set, with each op's origin delivered first.

### 4.6 Worked example (two replicas, convergence + concurrency)

Field starts as `["a"]`, where `a` is element `A` with `origin = ⊥` (head sentinel), created at priority 1. Both replicas have observed `A`.

```
            R1 (offline)                         R2 (offline)
start:      [A:"a"]                              [A:"a"]
edit:       insert "b" after A                   insert "x" after A
            new block, height 2 → prio 2         new block, height 2 → prio 2
            elem B = (prio 2, cidB, 0)           elem X = (prio 2, cidX, 0)
            origin(B) = A                        origin(X) = A
local view: ["a","b"]                            ["a","x"]
```

Both `B` and `X` share `origin = A` and `priority = 2` (concurrent — neither block is an ancestor of the other). On sync each replica receives the other's block. Sibling group under `A` is `{B, X}`, ordered by `(priority desc, id desc)`; assume `cidX > cidB`, so the order is `X, B`. **Both replicas** materialize `["a","x","b"]` — deterministic, no clobber. Had R2 instead deleted `A`, the tombstone on `A` is monotone, both inserts keep `origin = A` (a now-tombstoned anchor that is skipped on emit), and both converge to `["x","b"]`. Contrast LWW today: one of `["a","b"]` / `["a","x"]` wins wholesale and the other edit is lost (`lww.go:149`).

Idempotency falls out for free: re-delivering R1's block recomputes `B = (2, cidB, 0)` and re-inserts the identical record — a no-op.

### 4.7 Write path: diffing a value into ops

On update, the field arrives as a full new value (the existing `DocField`/`NormalValue`, `internal/core/crdt/doc.go`/`field.go:21-37`), not as ops. The `Sequence.Delta` method must reconstruct ops by diffing the *current materialized* element list against the *new* value:
- Run an LCS/Myers diff between the current ordered live elements and the new slice.
- Each retained item maps to its existing element id (the left-origin anchor for following inserts).
- Each new item becomes an `insert` op with `origin` = the id of the preceding retained/just-inserted element (or `⊥`), batched under sequential `Offset`s.
- Each removed item becomes a `delete` op targeting its element id.
- Emit one `SequenceDelta{Ops: [...]}` → one block per commit (batching, §6 item 5).

For v1 (scalar list) the diff is over comparable scalars. For the text follow-on (v1.1) the same machinery runs over runes/graphemes; that rune differ is the *only* additional component text needs.

## 5. Alternatives considered

- **YATA (Yjs).** Tracks `origin-left` *and* `origin-right`; resolves concurrent inserts by scanning between origins using client-id/clock. Avoids interleaving for the common forward-typing case and Yjs's run-length encoding is very compact. But its compaction leans on a stable `(clientID, clock)` per replica — which DefraDB lacks (our identity is per-*block*, not per-*replica*), so we'd lose Yjs's main efficiency win while inheriting its complexity. Good future upgrade target; not the minimal v1.
- **Fugue (2023).** Provably *maximally* non-interleaving; a tree CRDT with left+right origins. It is the correctness ceiling and is reachable from our design by changing only the sibling-ordering rule while keeping the §4.2 id scheme. Deferred: less battle-tested, and the v1 goal is "beat LWW clobber," which RGA already achieves.
- **Logoot / LSEQ.** Dense fractional position identifiers; an insert is fully self-describing (carries its position, references no other element) — superficially the *best* fit for delta-state since deltas need no causal origin. **Rejected** because: (a) severe text interleaving anomalies (concurrent runs shred into each other), poor UX; (b) position identifiers grow unboundedly (LSEQ only mitigates); (c) the self-describing advantage is moot here since our DAG already delivers origins causally.
- **Op-based vs delta-state framing.** RGA is classically *op-based* (broadcast each op exactly once, causally). We are *delta-state*. We bridge the two by observing that a content-addressed Merkle-DAG **is** an exactly-once causal broadcast: idempotent (CID dedup), ordered (ancestors-first walk, `merge.go:250`), per-field (own head chain, `lww.go:92`). This is the load-bearing argument of the whole RFC and the top risk if any code path applies a block without its ancestors (§6).

## 6. Risks & open questions

1. **Delta-state vs op-based impedance (highest).** Our RGA is op-shaped ops embedded as deltas; correctness *depends* on the DAG never applying an insert/delete without its causal ancestors. Most paths honour this (`loadComposites` walks parents first), but partial/filtered sync — e.g. the planned per-field GraphSync filtering hinted at in `block.go:104-106`, view/versioned fetchers, or encrypted blocks that `canRead == false` (`merge.go:302-323`) — could deliver an op whose origin is absent. Mitigation: tolerate missing origins (attach to head sentinel; tombstone-before-insert as in §4.5) and add an explicit invariant test. **Open: do we need a per-field buffering/retry for orphan ops?**
2. **Interleaving correctness.** RGA's narrow same-position concurrent-run anomaly remains. Accept for v1, document expected behavior in tests, and leave Fugue as an in-place upgrade. **Open: is RGA's anomaly acceptable to product, or is Fugue a v1 requirement for text?**
3. **Tombstone / metadata growth — known follow-on, no GC in v1.** Tombstones *and* the immutable element records of deleted items accumulate forever; a long-lived heavily-edited field grows without bound. Safe compaction requires a **causal-stability watermark**: proof that *every* replica has observed a delete before its tombstone is dropped, else a partitioned peer resurrects deleted content. DefraDB's P2P layer has no "fully-replicated" primitive today, so GC is deferred to a separate RFC. Possible future directions: epoch / version-vector watermarks at the collection level, or operator-triggered compaction over a known peer set. v1 ships with unbounded growth explicitly called out.
4. **Replica-ID semantics.** Using block-CID (or nonce) as identity means one logical user = many identities, so Yjs-style per-replica run coalescing is unavailable. Fine for correctness; a performance ceiling.
5. **Per-edit block overhead.** Each commit is a full CBOR block (CID, heads, optional signature/encryption). Batching ops per commit helps, but high-frequency co-editing still produces many blocks. **Open: target batching granularity / debounce on the write path.**
6. **Encryption & signing.** `encryptBlock` encrypts a single `GetData()` blob (`internal/core/block/store.go:177-194`, `ipld_union.go:192-208`); a batched op delta has many `Value`s. v1 options: (a) disallow `@crdt(type: sequence)` + field encryption together, or (b) encrypt each `op.Value` and define `GetData/SetData` over the op list. Recommend (a) for v1, documented.
7. **Priority as Lamport clock.** Valid along a field's causal chain, but equal heights across branches need the deterministic CID/nonce tiebreak (designed in §4.2). No correctness gap, but worth a property test.

## 7. Test plan (TDD-first)

Write failing tests first; confirm red before green.

**Unit (`internal/core/crdt/sequence_test.go`, mirroring `base_test.go`):**
1. *(red)* Convergence: apply the same set of insert ops in several permutations → identical materialization.
2. *(red)* Idempotency: apply the same block/delta twice → state unchanged.
3. *(red)* Concurrent inserts at the same origin (equal priority, different CIDs) → both survive in the deterministic `(priority, id)` order.
4. *(red)* Delete idempotency + monotonicity: re-applying a delete is a no-op; a delete never un-deletes.
5. *(red)* Delete commutes with a concurrent insert *after* the deleted element (the survivor keeps its position).
6. *(red, documented behavior)* Same-position concurrent runs: assert RGA's *current* interleaving outcome so any future Fugue swap is a conscious, test-visible change.
7. *(red)* Missing-origin tolerance: an insert whose origin is absent attaches deterministically (head sentinel) rather than erroring.

**Integration (`tests/integration/...`, state + 2-node P2P, harness per `tests/integration/p2p.go` and `mutation/update`):**
8. *(red)* Two nodes concurrently insert into a `[String] @crdt(type: sequence)` field, sync, assert identical converged order on both.
9. *(red)* Insert on node A, concurrent delete of a different element on node B, sync, converge.
10. *(red)* Classic interleaving scenario ("AB" vs "CD" at the same spot) across two nodes — assert the agreed v1 (RGA) outcome.
11. *(red)* Round-trip schema: declaring `@crdt(type: sequence)` persists CType `SEQUENCE` and reads back through describe/patch.

## 8. Rollout / milestones

- **v1 (this RFC): ordered list of scalars, insert + delete, no move, no GC.** Surface: `someField: [String] @crdt(type: sequence)` (and other scalar-array kinds). Full RGA engine, block-CID identity (§4.2 Option A), read materialization to a `[]T`. This exercises the entire engine while avoiding Unicode/rune diffing and rich-text.
- **v1.1: collaborative text.** Reuse the identical engine; add (a) `String @crdt(type: sequence)` materializing to a concatenated string and (b) a rune/grapheme-level differ on the write path to turn an edited string into element ops. No CRDT-core change.
- **v2: move operations.** Add a `move` op (delete+reinsert-with-stable-identity or a dedicated move CRDT) so reordering doesn't duplicate.
- **v2+: rich-text formatting** (Peritext-style marks), **Fugue upgrade** (swap sibling-ordering rule for maximal non-interleaving), and **tombstone GC** (separate RFC, §6 item 3).

## 9. Verification log

Claims below were confirmed by reading the cited files at the stated lines:

- `Delta` interface is only priority get/set — `internal/core/crdt/delta.go:15-18`.
- `ReplicatedData` = `Merge` + `HeadstorePrefix` — `internal/core/crdt/replicated.go:21-26`.
- Field factory handles only LWW/PN/P counters; switch on `client.CType` — `internal/core/crdt/merklecrdt.go:24-27,37-55`.
- LWW delta shape + IPLD schema — `internal/core/crdt/lww.go:28-53`.
- LWW equal-priority tiebreak is a lexicographic byte compare on the value — `internal/core/crdt/lww.go:141-152` (line 149).
- LWW state KV uses value/priority flags; priority is varint — `internal/core/crdt/lww.go:124-171`, `internal/core/crdt/base.go:24-60`.
- Counter uses a random per-block `Nonce` for uniqueness (identity precedent) — `internal/core/crdt/counter.go:41-49,134-149`.
- `crdt.CRDT` keyed union + all parallel switches (NewCRDT, schema, GetDelta/Priority/FieldName/DocID/CollectionVersionID, Clone, GetData/SetData, IsField/IsComposite/IsCollection) — `internal/core/crdt/ipld_union.go:14-223`.
- Every delta type registered in block schema `init()` — `internal/core/block/block.go:45-58`.
- `Block` holds one `crdt.CRDT`; heads/links sorted lexicographically by CID — `internal/core/block/block.go:130-156,206-250`; `DAGLink.Name` = field name — `block.go:98-110`.
- `priority = currentHeadHeight + 1`; `ProcessBlock` has `blockLink` but drops it before `Merge` — `internal/core/block/store.go:51-67,197-209` (line 203).
- Each field has its own head chain (`HeadstorePrefix` per docID/fieldID) — `internal/core/crdt/lww.go:92-94`.
- Merge applies ancestors before descendants (`PushFront`, front→back) — `internal/db/merge.go:226-294` (line 250); field dispatch via `GetFieldName` → `FieldLevelCRDTWithStore` — `merge.go:344-411` (377-409).
- Write path: one delta per dirty field; `AddDelta`; composite links field blocks by name — `internal/db/document.go:526-587`.
- CType constants incl. **unused `OBJECT`** (absent from `IsSupportedFieldCType`) — `client/ctype.go:24-31,44-51,54-107`.
- Inline arrays are a **single whole-array CBOR blob in one LWW register** (not element-wise): `client/value.go:61-85` + `internal/request/graphql/schema/descriptions.go:53-83` + `internal/db/document.go:526-575`.
- `@crdt` directive parsing + GraphQL `CRDTEnum` (lww/pncounter/pcounter only) — `internal/request/graphql/schema/collection.go:669-695`, `internal/request/graphql/schema/types/types.go:308-335`.
- `DataStoreKey` shape + `WithValueFlag`/`WithFieldID`; prefix iteration via `Keyedstore.Iterator`/`IterOptions{Prefix}` (used by `composite.go:165-222`); order-preserving encoders — `internal/keys/datastore_doc.go:37-114`, `internal/datastore/keyedstore.go:38-65`, `internal/encoding/int.go:178`, `internal/encoding/bytes.go:50`.
- Composite namespace constant `"C"` — `internal/core/type.go:14`.
