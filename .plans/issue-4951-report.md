# Issue #4951 Investigation Report

`unexpected type. Property: plan, Actual: *planner.multiScanNode` on duplicated relationship return field

- Repo: sourcenetwork/defradb
- Issue type: Bug, state: open, author: ribiza (CONTRIBUTOR)
- Created 2026-06-18, no comments, no labels, no assignee.

## Summary
A GraphQL query that (a) groups by a field, (b) lists the **same relationship
(object) field more than once** in the return set, and (c) also uses a nested
`GROUP { ... }` with its own `groupBy`, fails at plan-construction time with
`unexpected type. Property: plan, Actual: *planner.multiScanNode`. Duplicating a
*scalar* field is harmless (it is silently collapsed to a single field), but
duplicating a *relationship* field produces two independent type joins over the
same root scan. The planner wraps that shared scan in a `multiScanNode`, and the
group-plan expansion later tries to swap the underlying `scanNode` for a
`pipeNode` via `walkAndReplacePlan`, which has no case for `*multiScanNode` and
therefore errors out.

## Reported Behavior
- Schema: `Person`, `Company`, `Book`, where `Book.author -> Person` and
  `Book.seller -> Company` (one-to-many from the parent side).
- After seeding data, the failing query is:
  ```graphql
  {
    Book(groupBy: [genre]) {
      author { name }
      author { name }          # duplicated relationship field
      GROUP (groupBy: [author]) {
        author { name }
      }
    }
  }
  ```
- Actual: error `unexpected type. Property: plan, Actual: *planner.multiScanNode`.
- Expected (per reporter): duplicated fields should be returned once without
  error, the same way duplicated scalar fields behave.
- Platform: `defradb dev-develop (0e679d98 2026-06-14)`, Go 1.25.9, linux/amd64.

## Affected Code Area
- `internal/planner/planner.go:738-767` — `walkAndReplacePlan`. The type switch
  at lines 752-764 handles `*selectNode`, `*typeJoinOne`, `*typeJoinMany`,
  `*pipeNode`; everything else falls to the `default` branch which returns
  `client.NewErrUnhandledType("plan", node)` at **line 763**. This is the exact
  source of the error string (`Property: plan`).
- `internal/planner/planner.go:642-717` — `expandGroupNodePlan`. Lines 647-658
  locate the group's source node: it first looks for a `*typeIndexJoin`, then a
  `*scanNode`, then a `*dagScanNode`. Line 706 calls
  `p.walkAndReplacePlan(topNodeSelect.group, sourceNode, pipe)` — the call that
  triggers the failure.
- `internal/planner/multi.go:226-323` — `selectNode.addSubPlan`. The
  `case *typeIndexJoin` block (lines 246-292) builds a `parallelNode` and, when a
  shared root source exists, wraps it in a `multiScanNode` (created at
  **line 269**, readers added at 276-277). The `case *parallelNode` block
  (295-319) adds further readers for additional joins on the same source. This is
  where the duplicate `author` join causes a `multiScanNode` to appear in the
  plan graph.
- `internal/planner/scan.go:365-457` — `multiScanNode` definition.
  `Source()` (lines 435-437) returns its wrapped `planNode` (the shared
  `scanNode`). Because of this, `walkAndReplacePlan` sees the `multiScanNode` as
  "the node whose `Source()` == target" and tries to replace inside it.
- `internal/planner/mapper/mapper.go:833-930` — `getRequestables`. For scalar
  `*request.Field` (lines 844-858) it reuses `mapping.FirstIndexOfName(f.Name)`,
  effectively collapsing duplicate scalars onto one index. For `*request.Select`
  (lines 859-874) it **always** calls `mapping.GetNextIndex()` and builds a fresh
  `toSelect`, so duplicate relationship selects are *not* merged — this is why
  scalars are fine but relationships break.
- `client/errors.go:161-169` — `NewErrUnhandledType` / `ErrUnexpectedType`, the
  error constructor producing the message.

## Root Cause Analysis
Two interacting factors:

1. **Duplicate relationship selects are not deduplicated.** In
   `getRequestables` (mapper.go:859-874) every `*request.Select` gets a brand new
   document-mapping index and its own `Select`, whereas scalar fields reuse the
   first index. So `author { name }` listed twice yields two separate
   `*typeIndexJoin` plan nodes that both read from the same root `Book` scan.

2. **The plan graph then contains a `multiScanNode` that `walkAndReplacePlan`
   cannot handle.** Because two joins read the same root scan, `addSubPlan`
   (multi.go) builds a `parallelNode` whose buffered source is a `multiScanNode`
   wrapping the shared `scanNode`. When `groupBy` expansion runs,
   `expandGroupNodePlan` searches for the group source. The two joins are
   *children* of the `parallelNode`, not on its `Source()` chain, so
   `walkAndFindPlanType[*typeIndexJoin]` does not find them; the search falls
   through to the `*scanNode` (the one wrapped by the `multiScanNode`). It then
   calls `walkAndReplacePlan(group, scanNode, pipe)`. Walking the source chain it
   reaches the `multiScanNode` whose `Source()` equals the target `scanNode`,
   enters the switch in walkAndReplacePlan, finds no matching case, and returns
   `NewErrUnhandledType("plan", node)` — the reported error.

The nested `GROUP { groupBy: [author] }` is what forces the group-expansion path
(and thus the `walkAndReplacePlan` over the scan) to run; the duplicated
relationship field is what plants the unhandled `multiScanNode` in that path.
Either alone would not trigger it.

## Related Work
- `gh pr list --search "4951"` and `gh pr list --state all --search "4951"`
  returned **no results** — no open or closed PR references this issue.
- No linked issues or comments on the issue itself.
- Contextually adjacent recent work (same subsystem, may share files but not the
  same bug): commit `03eab7cc` "fix: Apply parent filter to pipe source in
  groupBy queries (#4955)" touched `expandGroupNodePlan`; commit `4c93da41`
  (#4942) secondary index backfill. These are not fixes for this issue.

## Key Identifiers
- Error string: `unexpected type. Property: plan, Actual: *planner.multiScanNode`
  (base error `ErrUnexpectedType`, KV `Property=plan`).
- Error constructor: `client.NewErrUnhandledType("plan", node)`
  (client/errors.go:163), used at `internal/planner/planner.go:763`.
- Functions: `walkAndReplacePlan` (planner.go), `expandGroupNodePlan`
  (planner.go), `selectNode.addSubPlan` (multi.go), `walkAndFindPlanType`
  (planner.go), `getRequestables` (mapper.go).
- Plan node types: `*planner.multiScanNode`, `*planner.parallelNode`,
  `*planner.typeIndexJoin`, `*planner.scanNode`, `*planner.pipeNode`,
  `*planner.groupNode`, `*planner.selectTopNode`.
- Subsystem/feature area: query planner — `groupBy` / nested `GROUP` aggregation
  combined with one-to-one/one-to-many relationship (type join) sub-selects.
- Trigger conditions: duplicated relationship (object) return field +
  `groupBy` on the parent + nested `GROUP(groupBy: ...)`.
- Contrast fingerprint: duplicated **scalar** fields are deduped via
  `mapping.FirstIndexOfName` and do not reproduce the bug.

## Proposed Approach
Two complementary options; option A is the cleaner, lower-risk fix and matches
the reporter's "expected behavior".

- **A. Deduplicate identical relationship selects in the mapper (preferred).**
  In `getRequestables` (mapper.go:859-874), before allocating a new index for a
  `*request.Select`, check whether an equivalent select (same field name, same
  alias, same arguments/filter/limit/order) already exists and, if so, reuse it
  instead of creating a second join — mirroring how scalar fields collapse onto
  `FirstIndexOfName`. This prevents the second `typeIndexJoin`/`multiScanNode`
  from ever being created and aligns with GraphQL field-merging semantics. Care
  must be taken to only merge truly identical selections (different aliases or
  arguments must remain distinct).

- **B. Make `walkAndReplacePlan` handle `*multiScanNode` (defensive).**
  Add a `case *multiScanNode:` to the switch at planner.go:752-764 that replaces
  the wrapped `planNode` (i.e. `node.planNode = replace`) so the buffered scan
  can be retargeted to the pipe like other source nodes. This removes the hard
  failure even when multiple legitimate joins share a scan, but it interacts with
  the multiScan buffering/reader-counting and the `parallelNode.multiscan`
  bookkeeping, so it needs careful testing.

Recommended: implement A as the primary fix (it makes the query succeed and
return the field once, exactly as expected) and consider B as a hardening
follow-up so the planner never panics on an unhandled node type. Add an
integration test under `tests/integration/query/one_to_many/with_group*` (and/or
a duplicated-field group test) reproducing the exact query from the issue, plus
variants: duplicated relationship without `GROUP`, and duplicated relationship
with differing aliases (which should stay separate).
