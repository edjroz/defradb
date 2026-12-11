# Prune transaction-conflict: design options

Status: design-options analysis only, no code changed. Grounded in
`internal/db/document_prune.go`, `document_delete.go`, `collection_truncate.go`,
`txn.go`, `collection_index.go`, `index.go`, `id/document.go`, `id/collection.go`,
`lock/lock_set.go`, and the Task-5 draft in
`docs/superpowers/plans/2026-07-17-doc-pruning.md` (lines ~363-599).

## 1. The bug, precisely

`(*collection).prune` (document_prune.go:40-88):

1. `deleteIndexedDocWithID(ctx, docID)` → `c.get(...)` reads the doc's indexed field
   values **through the driving ctx txn**, then `index.Delete`/`deleteIndexKey`
   (collection_index.go:262-284, 379-386) does `ds.Has` + `ds.Delete` on the index
   key, also **through that same txn** (`datastore.CtxMustGetTxn(ctx).Datastore()`).
2-3. `hardCtx := corekv.SetCtxTxn(ctx, nil)` then hard-deletes DAG blocks, headstore
   keys, and docID short-ID mappings directly against `c.db.rootstore` via
   `datastore.NewMultistore(...).Unsafe()`-style writes — **no txn**.
4. Same out-of-band path hard-deletes the datastore field keys (value/priority/deleted)
   for the doc, including the **value key that step 1 read transactionally**.
5. Same out-of-band path hard-deletes the primary key.

When the caller later calls `txn.Commit()` on the driving txn, Badger's SSI
validation sees that a key the txn *read* (the value key, read in step 1 via
`c.get`) was *written* (deleted, in step 4) by another "transaction" (the raw,
non-transactional write registers as a later commit in Badger's oracle) after the
driving txn's read snapshot was taken → `ErrTxnConflict`. The commit fails, but
steps 2-5 already happened and are **not rolled back** (they were never part of
the txn), so the doc's physical data and DAG are gone while the **index entry
survives** (step 1's delete was buffered in the txn that just failed to commit) →
orphaned index entry.

The same shape of bug threatens the not-yet-written `PruneDocumentsWithFilter`
(Task 5 draft, `document_prune.go` additions) independent of indexes: its
`pruneWithFilter` runs a **selection plan** through the driving ctx txn (reading
primary/value keys for every candidate) and then calls `c.prune()` per match,
whose steps 2-5 hard-delete those same keys out-of-band before the outer
`txn.Commit()` runs.

## 2. Cross-cutting facts that shape every option

- **`ds.Has`/`ds.Delete` in `deleteIndexKey` require `datastore.CtxMustGetTxn(ctx)`**
  (collection_index.go:266-268) — this is Defra's own `*Txn`/`datastore.Txn`
  wrapper, a *different* context slot from the corekv-level `corekv.SetCtxTxn`
  that `prune`'s hard-delete steps null out. `index.Delete` cannot run at all
  without a real Defra txn on ctx (it panics via `CtxMustGetTxn` otherwise).
- **Key *computation* does not strictly need a txn.** `getDocumentsIndexKey`
  (index.go:223-258) only needs `id.GetCollectionShortID` /
  `id.GetDocShortID`, and both have txn-free store-scoped siblings
  (`id.GetUncachedCollectionShortID`, `id.GetDocShortIDFromStore`) that Truncate
  already uses for exactly this reason (collection_truncate.go:66-69, 107-110,
  334). So computing an index key out-of-band is mechanically possible; only
  the *existence check + delete* in `deleteIndexKey` is hard-wired to a txn.
- **Truncate explicitly rejected inner/nested transactions for per-document
  protection**: "It is not possible to use inner transactions to protect the
  deletion of individual documents as some stores such as leveldb do not
  support the opening of multiple transactions at the same time"
  (collection_truncate.go:120-122). Any option that opens a *second* writable
  txn while the driving txn is still open inherits this same portability risk
  and needs to be checked per backend (Badger/Pebble/memory/leveldb-family),
  not just assumed safe because it currently "happens to work" on Badger.
- **`RLock` no-ops under a held write lock, same txn** (lock_set.go:206-240):
  a selection plan (which RLocks) can safely run inside a function that already
  holds the collection write lock for the same txn — no deadlock. This is
  relevant to any option that wants to run the selection plan and the teardown
  under one write-locked txn.
- **Explicit user-supplied txns are a latent risk for every option that reads
  through the driving txn.** If a caller wraps `PruneDocumentsWithFilter` in
  their own explicit `client.Txn` (`db.NewTxn` → `col.PruneDocumentsWithFilter`
  → `txn.Commit()`), any out-of-band write that touches a key their explicit
  txn read will make *their* commit conflict too, regardless of what prune does
  internally — because Badger's oracle treats the raw write as a later commit
  no matter which "session" performed it. Only fully isolating the read (via a
  freshly-opened, throwaway read txn that never shares data with the caller's
  txn) sidesteps this. `ensureContextTxn`/`ensureContextTxnShim` both *reuse*
  a caller-supplied txn when present (txn.go:38-44, 71-76) — so simply calling
  one of them is not sufficient by itself; whichever option is chosen must make
  sure the *selection-plan read* specifically never rides on a txn whose
  `Commit()` the prune code doesn't control.
- **Resumability / idempotency of `deleteIndexKey` is order-sensitive.** If
  index-entry deletion is durably committed *before* the value keys are
  hard-deleted, and the process crashes in between, a retry re-derives the same
  index key (doc/value keys still present) and calls `deleteIndexKey` again —
  which now finds the entry missing and returns `NewErrCorruptedIndex`
  (index.go:272-277) unless `index.building` is true. This is a *pre-existing*
  risk shared by the current code too (a crash between out-of-band hard-delete
  completion and the driving txn's commit already leaves this exact mismatch),
  but every option below should be judged on whether it makes this window
  larger, smaller, or unchanged, and whether `deleteIndexKey`/its out-of-band
  equivalent needs to become tolerant of "already gone" outside of `building`
  mode.

## 3. Options

### Option 1 — Own-the-txn-lifecycle (Truncate model)

**Mechanism.** `prune` (and the whole `PruneDocumentsWithFilter`/`PruneDocument`
call path) adopts Truncate's shape wholesale: top-level entry uses
`ensureContextTxnShim` (txn.go:69-105) instead of `ensureContextTxn`, acquires
the collection write lock, runs the selection plan against a **freshly opened,
read-only txn that is discarded, never committed**, then for each match runs
index deletion in a **dedicated inner writable txn that is committed
immediately** (value keys still present at that point — clean commit, no SSI
conflict since nothing else touched the index key), and finally does the
existing out-of-band hard-deletes (steps 2-5) exactly as today. The outer
"driving" txn shrinks to almost nothing (maybe just the final `action`-style
status write, mirroring Truncate's `action.Register`/`Complete`).

**Fixes both conflicts?** Yes, if applied consistently: the index-step conflict
is fixed because the inner index-delete txn commits *before* the value key is
hard-deleted, so its read set is never invalidated. The Task-5 selection-plan
conflict is fixed only if the selection plan's read also moves off the
committed/real driving txn onto a discarded read-only txn — i.e. this option
only fully works if extended to the top-level `PruneDocumentsWithFilter` entry
point exactly the way Truncate's entry point differs from a normal
`ensureContextTxn` call. Doing "own-the-txn-lifecycle" only inside `prune()`
without touching how `pruneWithFilter` runs its selection plan leaves the
Task-5 bug in place.

**Effort/invasiveness.** Largest of the options. Touches `document_prune.go`
top-to-bottom (both `PruneDocument` and `PruneDocumentsWithFilter`, not just
`prune`), likely needs a new small helper analogous to
`hardDeleteDocKeysAndHeadstore`'s "commit an inner txn per doc" pattern, and
changes the collection-lock acquisition sequencing (Truncate locks after
resolving `collectionShortID` via the shim's multistore, not via `ensureContextTxn`).
Reuses Truncate's plumbing almost directly, which cuts new-code risk somewhat.

**Risk.** New failure mode: opening a second writable txn per matched document
while a read-only selection-scan txn and/or a write-locked outer flow is active
— exactly the multi-txn portability question Truncate's own comment warns
about. Needs backend-by-backend verification. Also: under an explicit
caller-supplied txn, the selection-plan read must be forced onto an
independent read-only txn (see §2) rather than reusing the shim's honor-the-caller-txn
behavior, which is an extra deviation from `ensureContextTxnShim`'s normal
contract and needs explicit handling/testing.

**Consistency with Truncate.** Highest of all options — this *is* the Truncate
model, applied per-filtered-document instead of collection-wide. Matches the
"prune ≈ filtered truncate" premise as literally as possible.

**Atomicity / partial-teardown.** Per-document: index deletion is durable
(committed) before the physical hard-deletes start, so a crash after that point
leaves the same "index entry gone, value key not yet gone" state race
described in §2 — a genuine (if narrow) partial-teardown/resumability gap that
this option does not close by itself; `deleteIndexKey`/retry logic would need
to tolerate a missing entry outside `building` mode to make prune resumable
across process restarts. Cross-document: strictly best-effort/sequential, same
as today and same as Truncate (a crash mid-loop leaves earlier docs pruned and
later ones untouched — acceptable, matches Truncate's resumability posture).

**Impact on Task-5 contract.** `PruneDocumentsWithFilter`'s driving txn is no
longer "the" txn that decides success — most of the state change model shifts
under the covers to Truncate's "own it, commit incrementally, caller's
`txn.Commit()` only closes out bookkeeping" shape. This is a bigger contract
change than the draft in the plan doc currently describes (which uses a plain
`ensureContextTxn(ctx, c.db, false)` driving txn, matching `deleteWithFilter`'s
shape) — Task 5 as drafted would need to be rewritten, not patched.

---

### Option 2 — Minimal patch: inner txn for index-delete + read-only/discarded selection txn

**Mechanism.** Keep `prune`'s current shape. Two surgical changes:
(a) `deleteIndexedDocWithID`'s underlying index-delete work runs inside a
dedicated inner writable txn (opened via `c.db.NewTxn(false)`, or equivalent)
that is `Commit()`ed immediately, *before* `prune` proceeds to
`corekv.SetCtxTxn(ctx, nil)` and the hard-deletes. (b) `PruneDocumentsWithFilter`
runs its selection plan against a **read-only** driving txn
(`ensureContextTxn(ctx, c.db, true)`) that it **discards** rather than commits —
matching how `DeleteDocumentsWithFilter` commits its (writable) driving txn,
except prune's driving txn does no writes of its own once (a) is applied, so
there is nothing left for it to durably commit.

**Fixes both conflicts?** Yes — same mechanism as Option 1's fix for each half,
but scoped as a local patch instead of a wholesale model swap. (a) closes the
index-step conflict identically to Option 1. (b) closes the Task-5 conflict by
construction: a read-only txn that is only ever discarded never runs SSI
validation, so nothing it read can conflict.

**Effort/invasiveness.** Smallest viable fix. (a) is a small, local change to
`document_prune.go`/`collection_index.go` call sites — likely just wrapping the
`deleteIndexedDocWithID` call in `prune` with an inner-txn open/commit, or
adding a `deleteIndexedDocWithIDTxn` variant. (b) is a one-line change to which
`ensureContextTxn` boolean `PruneDocumentsWithFilter` passes, plus dropping the
final `txn.Commit()` in favor of `txn.Discard()` (already deferred) — provided
prune's per-document work no longer needs the driving txn for anything else.
No new file, no restructuring of the out-of-band model.

**Risk.** Same inner-writable-txn-while-another-txn-is-live question as Option
1, but with a narrower blast radius (only around index deletion, not the whole
flow) — easier to reason about and to unit-test in isolation. If the read-only
driving txn concept doesn't hold currently-needed writes (e.g. any
bookkeeping `PruneDocumentsWithFilter` wants to record, like an action-status
entry the way Truncate does), those would need to move to their own tiny
writable txn too, which is a second small inner-txn use — same backend
question again, but for a single top-level write instead of per-document.

**Consistency with Truncate.** Retains prune's current mixed shape (part-txn,
part-out-of-band) rather than adopting Truncate's shim/own-lifecycle model
outright — less "pure" than Option 1, but the *intent* (never let a to-be-committed
txn hold a stale read against something we're about to hard-delete) is
identical, and it stays closer to what Task 5 already drafted.

**Atomicity / partial-teardown.** Same per-document resumability gap as Option
1 (index-delete commits before the hard-deletes; a crash in between leaves the
same `ErrCorruptedIndex`-on-retry risk) — this is inherent to the ordering
constraint (index key needs the value present to be *computed*, but must be
gone before the value key is hard-deleted, in a plain "commit A, hard-delete B"
world) and is **not** specific to Option 2 vs Option 1. Cross-document:
unchanged best-effort behavior.

**Impact on Task-5 contract.** Small and localized: `PruneDocumentsWithFilter`'s
driving txn becomes read-only and is discarded instead of committed. Callers
who currently expect "the returned error implies nothing was written" already
get that; callers who assumed a writable driving txn (e.g. for future
bookkeeping writes) would need that bookkeeping moved to its own txn. This is
close to a drop-in replacement for the Task-5 draft's existing shape (same
function signatures, same call graph) — the smallest contract delta of any
fixing option.

---

### Option 3 — Fully out-of-band index-key deletion (no txn anywhere in prune)

**Mechanism.** Reimplement index-key *removal* against the rootstore directly
via the same `Unsafe()` path `hardDeleteDatastorePrefix` uses
(collection_truncate.go:296-322), instead of calling `index.Delete`/
`deleteIndexKey`. Because key *computation* doesn't need a txn (§2), this means:
snapshot the doc's indexed field values via `c.get` (still needs *a* txn to
read, but that txn can be read-only+discarded — see Option 4, which this option
converges with), derive the index key(s) via the same field-generator/key-shape
logic in `index.go` (`getDocumentsIndexKey`, `generateKeysForFieldAndProcess`,
and for unique indexes `makeUniqueKeyValueRecord`), then call `Unsafe().Delete`
on each. No txn is used for the write itself.

**Fixes both conflicts?** Yes for the index-step conflict (no txn write for
the index key at all → nothing to invalidate). Whether it fixes the Task-5
selection-plan conflict depends entirely on how the field-value snapshot read
is done — this option doesn't specify that, so it inherits whatever the
selection-plan/snapshot mechanism is (naturally pairs with Option 4).

**Effort/invasiveness.** Largest code-duplication cost of any option. It
requires re-deriving, outside the `CollectionIndex` abstraction: simple-index
key generation, unique-index key/value encoding (`makeUniqueKeyValueRecord`,
which differs by whether any field is nil), and array/JSON field-generator
expansion (`ArrayFieldGenerator`, `JSONFieldGenerator` — index.go:127-173).
Every future change to how index keys are shaped (new field kind, composite
index changes, unique-index encoding tweaks) would need to be kept in sync in
two places. This is a direct, explicit DRY violation the user flagged, and it's
real — the encode/decode logic here is intricate enough (nil-field handling,
epoch-scoped keys, docShortID embedding) that duplicating it is a standing
maintenance liability, not a one-time cost.

**Risk.** Correctness risk from divergence between the real `index.Delete` path
and the duplicated out-of-band path (e.g. if `saveUniqueKey`/`deleteIndexKey`'s
nil-field or building-tolerance semantics evolve and the duplicate isn't
updated in lockstep, prune would silently stop matching what `Update`/`Delete`
use for the same index — orphaned or wrongly-retained entries that are hard to
detect because they only show up when prune runs on a stale duplicate). No new
multi-txn portability risk, since it uses *no* txn for the write — this is a
genuine advantage over Options 1/2.

**Consistency with Truncate.** Very high for the *write* model (identical
`Unsafe()` pattern truncate already uses for `IndexDataStoreKey` prefixes at
collection_truncate.go:136-138 — though truncate deletes the *entire* index
prefix for the collection, it never needs to compute a specific doc's key).
Note this is a meaningfully different problem: truncate's index wipe is a
*prefix* delete requiring no per-doc key computation at all, whereas prune
needs the *exact* key for one document among many, which is exactly the part
that requires duplicating `index.go`'s generation logic.

**Atomicity / partial-teardown.** Better than Options 1/2 for the
resumability gap in §2 potentially, if paired with Option 4's snapshot: since
key computation no longer depends on re-reading current store state, a retry
can safely re-attempt `Unsafe().Delete` on an already-deleted key (a no-op
delete, not an error) rather than hitting `ErrCorruptedIndex` — *provided* the
reimplemented delete path is written to tolerate "already gone" rather than
reusing `deleteIndexKey`'s strict-unless-building existence check.

**Impact on Task-5 contract.** Neutral by itself — this option only changes
prune's internals, not the public shape of `PruneDocumentsWithFilter`. It still
needs an answer for how the selection plan avoids the read-conflict, so it's
really "Option 4's snapshot mechanism, plus a specific choice for how the index
write happens" rather than a fully independent option.

---

### Option 4 — Two-phase collect-then-teardown

**Mechanism.** Phase A: open a **read-only txn**, run the selection plan
through it, and for each match also fetch the doc's indexed field values
(`c.get(..., c.Version().CollectIndexedFields(), false)`, mirroring what
`deleteIndexedDocWithID` does today) — collecting `(docID, primaryKey,
indexedFieldValues)` tuples in memory. Discard the read-only txn (never
commit). Phase B: with no driving txn at all (or only a throwaway one for
final bookkeeping), for each collected tuple, derive index keys from the
*snapshotted* field values (no re-read needed) and delete them out-of-band —
either via a small dedicated writable txn per doc (converges with Option 1/2)
or via `Unsafe()` writes (converges with Option 3) — then run the existing
steps 2-5 hard-deletes.

**Fixes both conflicts?** Yes, cleanly, for both: Phase A never commits (no SSI
validation possible), and Phase B never reads anything through a txn that it
also needs to keep valid across a later commit — it works purely from the
in-memory snapshot plus out-of-band/inner-txn writes.

**Effort/invasiveness.** Moderate-to-large: `pruneWithFilter` needs restructuring
into an explicit two-pass loop (collect all matches first, *then* tear down —
today's `deleteWithFilter`/draft `pruneWithFilter` interleave "look at next
match" with "delete it" in a single streaming loop over the selection plan).
This also means **holding N documents' indexed field values in memory**
simultaneously for a filter that matches many documents — a new resource-usage
consideration Truncate doesn't have (Truncate's per-doc `hardDeleteDocKeysAndHeadstore`
already chunks at `hardDeleteChunkSize = 10000` for exactly this reason,
collection_truncate.go:35, 197). Option 4 would need the same chunking
discipline (batch phase A/phase B in bounded groups) to avoid unbounded memory
growth on a filter that matches a huge number of documents — extra design
surface area beyond what's shown in the four candidate sketches.

**Risk.** Time-of-check/time-of-use gap: Phase A's snapshot of field values can
go stale relative to Phase B's teardown if something else mutates or deletes
the same document between the two phases (no lock is held across the gap
unless the collection write lock is acquired for the whole two-phase span, in
which case Phase A's read-only txn no longer needs isolation from *concurrent
external writers*, only from the eventual out-of-band writes prune itself
issues) — needs the collection write lock to span both phases, which is a
larger lock-hold window than any other option (Options 1/2/3 can, in
principle, lock+process one document at a time).

**Consistency with Truncate.** Conceptually the closest to what Truncate
*already does at the collection level* — Truncate's own iteration
(`hardDeleteDocKeysAndHeadstore`) is itself a form of "scan first via a
keys-only iterator, then hard-delete," except Truncate's scan is over the raw
prefix (no selection-plan filter, no per-doc field snapshot) so it sidesteps
the whole txn-read problem that motivates Option 4 in the first place. Framing
Option 4 as "the filtered/indexed analogue of Truncate's own resumable scan"
is reasonable, but it is doing meaningfully more work (running a full query
selection plan with filter evaluation, not a raw keys-only prefix scan).

**Atomicity / partial-teardown.** Best of the options for the specific
resumability gap in §2, *if* Phase B's teardown order is also made
idempotent/tolerant of partial completion (since Phase B no longer depends on
re-reading current state, a crash mid-Phase-B and a full re-run of Phase A+B
is safe as long as re-deriving keys from a *fresh* Phase-A snapshot of
already-partially-pruned documents doesn't error — e.g. `c.get` on a doc
already mid-teardown must be handled, similar to `deleteIndexedDocWithID`'s
existing `doc == nil` skip at collection_index.go:150-155). Cross-document:
same best-effort model as the others, but the two-phase split makes a
process-crash-mid-batch's *visible* state harder to reason about (some docs
fully torn down, others still mid-Phase-B, and Phase A's original selection
snapshot is gone) compared to Options 1/2/3's single streaming pass where
"how far did we get" maps directly to "which doc in filter order."

**Impact on Task-5 contract.** Largest restructuring of `pruneWithFilter`
among the options — the streaming `for { next := plan.Next(); ...; c.prune(...) }`
shape in the Task-5 draft (document_prune.md:479-503) would need to become an
explicit collect-then-process two-pass function, changing the internal control
flow (though not necessarily the public `PruneResult`/method signatures).

---

### Option 5 — Rejected/inapplicable variants (documented for completeness)

- **Retry-on-conflict.** Catch `ErrTxnConflict` on the outer `txn.Commit()` and
  retry with a fresh txn. **Does not fix the bug** — by the time the commit
  fails, steps 2-5 have already physically removed the value/primary keys
  out-of-band and are *not* rolled back. A retry re-enters `deleteIndexedDocWithID`,
  which calls `c.get` on a primary key whose data is already gone → `doc == nil`
  → the existing `doc == nil` skip (collection_index.go:150-155) makes
  `deleteIndexedDocWithID` silently return `nil` without ever deleting the
  index entry. Retrying reproduces the exact orphaned-index-entry bug, just
  with an extra failed round-trip first. Not a viable fix by itself.
- **Delete index key before reading field values / reorder within current
  shape.** Not possible: the index key is *derived from* the field values
  (`getDocumentsIndexKey`), so it cannot be computed before they're read. This
  ordering constraint is exactly why Options 3/4's "snapshot first, delete
  from the snapshot" shape is needed instead of a simple reorder.
- **Fully transactional single-document teardown (no out-of-band hard-deletes
  at all).** Move DAG-block, headstore, ID-mapping, and datastore-key deletion
  (today's steps 2-5) *into* the driving txn instead of out-of-band, so the
  whole document's teardown is one atomic commit. This would trivially fix
  both conflicts (nothing read-then-externally-mutated) and would be the
  simplest mental model. Rejected as a primary recommendation because it
  contradicts the documented reason steps 2-5 are out-of-band in the first
  place — "store-level transaction size limits" (document_prune.go:52-54,
  collection_truncate.go:115-118) — and because a single document can carry an
  arbitrarily large DAG history (this is precisely what the repo's own
  `test/reconcile-long-branches` work is currently stress-testing): a document
  with a long branch/update history could accumulate enough blocks that even a
  *per-document* (not collection-wide) txn blows past the same size limit
  Truncate was written to avoid. Worth reconsidering only if it's confirmed
  that realistic documents' full DAG history reliably fits comfortably inside
  one txn — which is not safe to assume given the adjacent long-branch work.

## 4. Summary table

| # | Option | Fixes index conflict | Fixes Task-5 conflict | Effort | New failure modes | Truncate-consistency |
|---|---|---|---|---|---|---|
| 1 | Own-the-txn-lifecycle (full Truncate model) | Yes | Yes, if extended to top-level entry | High | multi-txn backend portability; explicit-txn read isolation | Highest |
| 2 | Minimal patch (inner index-txn + read-only discarded selection) | Yes | Yes | Low | multi-txn backend portability (narrower scope) | Medium |
| 3 | Fully out-of-band index delete (Unsafe path, duplicate key-gen) | Yes | Depends on pairing (needs 4) | High (duplication) | logic drift vs `index.go`; maintenance burden | High (write model), but duplicative |
| 4 | Two-phase collect-then-teardown | Yes | Yes | Medium-High | unbounded memory without chunking; wider lock-hold window; TOCTOU vs concurrent writers | Medium-High |
| 5a | Retry-on-conflict | No (does not fix) | No | — | reproduces the bug | — |
| 5b | Delete-before-read reorder | Not possible | — | — | — | — |
| 5c | Fully in-txn single-doc teardown | Yes | Yes | Medium | txn size limits on long-DAG-history docs | Contradicts truncate's stated size-limit rationale |

## 5. Recommendation

**Option 2 (minimal patch)**, with the field-value-read half handled the same
way Option 4 would (i.e., don't over-build Option 4's full two-phase
restructuring, but do snapshot indexed field values once and pass them down
rather than re-deriving inside a second read) — is the recommended path.
Rationale: it fixes both conflicts with the smallest, most locally-reasoned
change (an inner writable txn scoped tightly around index-key deletion, and
flipping the driving txn in `PruneDocumentsWithFilter` from
writable+committed to read-only+discarded); it requires no duplication of
`index.go`'s key-generation/encoding logic (Option 3's stated cost), no new
memory-scaling concern or wider lock-hold window (Option 4's cost), and no
wholesale rewrite of the prune call path or its resumability model (Option 1's
cost). It stays closest to what Task 5 already drafted, meaning less rework of
work already planned. Its main open risk — whether a second writable txn can
safely be opened per document while the (now read-only) driving txn/selection
scan is still active, across every supported backend — is real but bounded and
directly testable, unlike Option 1's version of the same risk which is spread
across the entire call path. If that risk turns out to be a hard blocker on
some backend, Option 4 is the natural fallback (it avoids ever having two live
writable txns, at the cost of the memory/locking trade-offs above); Option 3
should only be reached for if both 2 and 4 turn out to be infeasible, given its
standing duplication cost.

## 6. Key uncertainties to verify before coding

1. **Can this codebase safely open a second writable txn (for index deletion)
   while another txn from the same request is open, on every backend Defra
   supports (Badger, Pebble, in-memory, and whatever "leveldb-family" store the
   truncate.go comment is warning about)?** This gates Options 1 and 2 as
   written. If not universally safe, confirm which backends are actually
   shipped/supported today vs. legacy, and whether the constraint can be
   scoped down to "only real store the driving txn honors."
2. **Does `deleteIndexKey`'s `NewErrCorruptedIndex` (index.go:272-277) need to
   become tolerant of "entry already missing" outside `building` mode for
   prune specifically**, to make the index-delete-commits-then-crash window in
   §2 actually resumable? If prune retries are expected to be safe/idempotent
   (matching Truncate's resumability guarantee, per document_prune.go's own
   doc-comment about mirroring "truncate's resumability guarantee"), this is
   not optional polish — it's required for the atomicity claim to hold.
3. **What should happen when `PruneDocumentsWithFilter`/`PruneDocument` is
   called under a caller-supplied *explicit* `client.Txn`?** Confirm whether
   the selection-plan read must always fork onto an independent, freshly
   opened read-only txn (never reusing the caller's explicit txn) to fully
   close the conflict, or whether documenting "don't combine explicit txns
   with prune" (mirroring Truncate's existing non-transactional-hard-delete
   caveat) is an acceptable, simpler contract.
4. **How big can a single document's out-of-band teardown legitimately get**
   (DAG blocks, headstore keys, field-key count) — this determines whether
   Option 5c (fully in-txn per-doc teardown) is actually viable for some/most
   documents even if not universally, and sanity-checks that Options 1/2/4
   really do need the out-of-band split for correctness rather than habit.
5. **Does `PruneDocumentsWithFilter` need any writes through the driving txn
   at all** (e.g., an action-status record analogous to Truncate's
   `action.Register`/`Set`/`Complete`, collection_truncate.go:76-98) — if yes,
   Option 2's "driving txn becomes read-only" needs that write moved to its
   own tiny txn too, which should be scoped now rather than discovered during
   implementation.
