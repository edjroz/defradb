# Investigation Report — GitHub Issue #4952

**Title:** Double `groupBy` query returns `null` values for relationship
**State:** OPEN · Author: ribiza (Stefano) · Comments: 0
**Repo:** sourcenetwork/defradb · Investigated on branch `develop`

---

## Summary

A query that groups at the top level by a scalar field and then has a **nested
`GROUP` that itself groups by a relationship field** (e.g. `GROUP(groupBy: [author])`)
renders the related object (`author { name }`) as `null` for every group member.
The grouping itself works, but the related sub-object is never populated. The bug
only manifests when the relation object is rendered *only inside* the nested
`GROUP`; if the same relation (`author { name }`) is additionally requested at the
top level of the query, the values inside the group are suddenly populated
correctly. This is a rendering / data-flow defect in the `groupBy` planner path,
distinct from (but in the same feature family as) the hard crash reported in
#4951.

---

## Reported Behavior

Setup is the same `Book`/`Person`/`Company` schema and seed data described in
#4951 (Books with `author: Person` and `seller: Company` relations).

Failing query:
```graphql
{
  Book(groupBy: [genre]) {
    genre
    GROUP (groupBy: [author]){
      author { name }
    }
  }
}
```
Returns every `author` inside the `GROUP` as `null`:
```json
{ "data": { "Book": [
  { "GROUP": [ {"author": null}, {"author": null}, ... ], "genre": "Fiction" },
  ...
]}}
```

Workaround that the reporter discovered — adding `author { name }` to the
**top-level** selection set makes the nested values populate:
```graphql
{
  Book(groupBy: [genre]) {
    genre
    author { name }            # <-- adding this fixes the nested render
    GROUP (groupBy: [author]){
      author { name }
    }
  }
}
```
Now the `GROUP[].author.name` values come back correctly (Victor Hugo, etc.).

No error is produced — it is silently wrong data (`null`), not a crash.

---

## Affected Code Area

The issue lives in the planner's `groupBy` expansion + relationship-join +
pipe/multi-scan machinery.

- `internal/planner/planner.go`
  - `expandGroupNodePlan` — `internal/planner/planner.go:642-718`. Builds the
    group's data sources. For each child `GROUP` select it calls
    `SelectFromSource(childSelect, pipe, false, collection)` (lines 689-704) so
    the child reads from a shared `pipeNode`; it then calls
    `walkAndReplacePlan(topNodeSelect.group, sourceNode, pipe)` (line 706) and
    expands each child data source (lines 710-715).
  - `walkAndReplacePlan` — `internal/planner/planner.go:738-767` (switch at
    752-764). Central to #4951 (see Relationship section).

- `internal/planner/group.go`
  - `GroupBy` constructor — `internal/planner/group.go:65-98`. Propagates parent
    group-by fields into nested child groups (lines 81-88), builds `dataSources`.
  - `groupNode.Next` — `internal/planner/group.go:149-202`. Materializes groups
    via `join(n.dataSources, n.groupByFields, n.documentMapping)`.

- `internal/planner/arbitrary_join.go`
  - `dataSource` type + `join`/`orderedMap` — `internal/planner/arbitrary_join.go:23-303`.
    `mergeParent` (233-268) and `appendChild` (270-303) copy field cells between
    parent and child docs by field index. `generateKey` (217-224) builds the
    group key from `doc.Fields[keyField.Index]`. This is where parent-rendered
    relation cells get shared down into child group docs — the mechanism behind
    the "add it at top level and it works" behavior.

- `internal/planner/scan.go`
  - `multiScanNode` — `internal/planner/scan.go:352-454`. Shared/buffered scan
    used when a relation source is read by more than one consumer.

- `internal/planner/multi.go`
  - `selectNode.addSubPlan` — `internal/planner/multi.go:226-323`. Creates the
    `multiScanNode` / `parallelNode` when multiple sub-plans read the same source
    (lines 246-292).

- `internal/planner/mapper/mapper.go`
  - `toSelect` groupBy handling — historically `internal/planner/mapper/mapper.go:213-235`
    (alias/relation remap of group-by fields, mapping of the synthetic `GROUP`
    field). This is the block refactored by open PR #4966 into
    `resolveGroupByDependencies`.

---

## Root Cause Analysis

The grouping logic groups correctly; the defect is that the **related object
field rendered inside the nested `GROUP` is never populated** unless that same
relation is independently rendered higher up the plan.

Mechanism:

1. The top-level `selectTopNode` has a `pipeNode` over the `Book` scan
   (`expandGroupNodePlan`, `planner.go:660-667`). Both the parent source and the
   nested-`GROUP` child source read from this shared pipe.
2. A relation field such as `author` is rendered by a `typeIndexJoin` /
   `typeJoinOne` that sits **in the plan branch that requests it**. When `author`
   is requested only inside the nested `GROUP`, the join that would populate the
   `author` cell of each document is not effective on the documents that flow into
   the group — the relation cell stays `nil`, so `author` renders as `null`.
3. When `author { name }` is *also* requested at the top level, the parent branch
   runs its own `typeJoinOne` and populates the `author` cell of each `Book` doc.
   Those docs pass through the shared pipe, and `join`'s `mergeParent`/`appendChild`
   (`arbitrary_join.go:233-303`) copy non-child field cells (including the now
   populated `author` cell) into the group documents — so the nested render is
   filled in "for free." This is exactly why the workaround works and is strong
   evidence that the nested group is relying on parent-side rendering instead of
   resolving the relation itself.

In short: the planner does not guarantee that a relationship object requested
inside a nested `GROUP` is independently joined/rendered for the grouped
documents; it implicitly depends on the relation being rendered (and shared via
the pipe) by an outer selection. This is the same class of "implicit dependency
on the selection set" defect that PR #4966 addresses for *scalar* group-by keys —
but #4966 does not cover rendering of the *related object itself* inside the
group (see Related Work).

Note: this is a sibling/companion of #4954 ("grouping ignored if grouped-by field
not in return fields") and #4951 ("crash on duplicated relationship return
field"). All three were filed by the same reporter against the same data set and
all stem from the planner's handling of group-by where fields/relations are not
plainly rendered in the selection set.

---

## Related Work

- **No PR references #4952 or #4951 directly.** Targeted searches
  (`gh pr list --search "4952 in:title,body"` and the #4951 equivalent) returned
  empty.
- **PR #4966 (OPEN)** — "fix: Group by field dependency without selection",
  branch `jsimnz/fix/groupby-field-result-ignore`. **Resolves #4954**, not #4952.
  Adds `resolveGroupByDependencies` to `internal/planner/mapper/mapper.go`, which
  ensures every group-by field (including a relation remapped to its `_<rel>ID`
  foreign key) is *fetched* even when absent from the selection set, so grouping
  is correct. Its added tests
  (`tests/integration/query/one_to_many/with_group_unselected_field_test.go`,
  `.../simple/with_group_unselected_field_test.go`) cover grouping by a relation
  and rendering **scalar** members (`GROUP { name }`) and the relation's
  `_authorID`. **None of them render the related object (`author { name }`)
  inside the group**, so PR #4966 most likely does **not** fix #4952. It is the
  closest existing work and the right place to extend.
- **PR #4955 (MERGED)** — "fix: Apply parent filter to pipe source in groupBy
  queries." This is the recently added filter-into-pipe block in
  `expandGroupNodePlan` (`planner.go:669-681`). Same subsystem; shows this area
  is under active repair.
- **Linked issues (same reporter, same setup):** #4951 (crash), #4954 (grouping
  ignored without rendered field — being fixed by #4966), and this #4952.

---

## Relationship to #4951

**My independent assessment: genuinely related (same feature/subsystem and same
query family), but with a *different proximate root cause* — fixing one will not
automatically fix the other.**

#4951 reproduces with:
```graphql
{ Book(groupBy: [genre]) {
    author {name}
    author {name}            # duplicated relationship render field
    GROUP (groupBy: [author]){ author { name } }
} }
```
and throws `unexpected type. Property: plan, Actual: *planner.multiScanNode`.

Concrete findings tying them together:

1. **Same query family / same subsystem.** Both are `Book(groupBy: [genre])` with
   a nested `GROUP(groupBy: [author])` rendering the `author` relation — i.e. the
   planner's group-by + relationship-join + pipe path. #4952's *workaround* (add
   `author{name}` at the top level once) is literally the first half of #4951's
   *repro* (add `author{name}` at the top level twice). They sit on adjacent
   points of the same broken feature:
   - relation rendered 0× at top level → `null` members (**#4952**)
   - relation rendered 1× at top level → works (the #4952 workaround)
   - relation rendered 2× at top level → crash (**#4951**)

2. **Different proximate cause.** I traced #4951's error string to its sole
   producer: `client.NewErrUnhandledType("plan", node)` at
   `internal/planner/planner.go:763`, inside `walkAndReplacePlan`'s type switch
   (`planner.go:752-764`), which handles only `*selectNode`, `*typeJoinOne`,
   `*typeJoinMany`, `*pipeNode` and falls through to the error for anything else.
   Duplicating the `author` render makes `selectNode.addSubPlan`
   (`internal/planner/multi.go:246-292`) wrap the shared relation source in a
   `*multiScanNode`. During `expandGroupNodePlan` the subsequent
   `walkAndReplacePlan(group, sourceNode, pipe)` (`planner.go:706`) walks into
   that `*multiScanNode`, which is missing from the switch → crash. #4951 is thus
   a **plan-graph rewrite gap** (a missing switch case), and is a hard error.
   #4952 is a **rendering/data-flow gap** (relation not populated for grouped
   docs) and is silent wrong data. They share a neighborhood, not a single line.

3. **Conclusion.** Treat them as a cluster (with #4954) rather than duplicates.
   Cross-referencing is justified, but each needs its own fix and its own
   regression test. Do not assume a fix for one closes the other; verify both
   repros explicitly.

---

## Key Identifiers (fingerprints for cross-issue comparison)

- **Error message (#4951, NOT #4952):** `unexpected type. Property: plan, Actual: *planner.multiScanNode`
  - Constant: `errUnexpectedType` = "unexpected type" (`client/errors.go:24`)
  - Constructor: `client.NewErrUnhandledType(property, actual)` (`client/errors.go:161-169`)
  - Sole call site with property `"plan"`: `internal/planner/planner.go:763`
- **#4952 has no error** — symptom is `"author": null` inside `GROUP` members
  (silent wrong data).
- **Subsystems / functions:** `groupNode` (`internal/planner/group.go`),
  `expandGroupNodePlan` + `walkAndReplacePlan` (`internal/planner/planner.go`),
  `selectNode.addSubPlan` (`internal/planner/multi.go`), `multiScanNode`
  (`internal/planner/scan.go`), `dataSource`/`join`/`orderedMap.mergeParent`/
  `appendChild` (`internal/planner/arbitrary_join.go`), `resolveGroupByDependencies`
  / group-by remap in `internal/planner/mapper/mapper.go`.
- **Data structures / plan nodes:** `selectTopNode`, `groupNode`, `pipeNode`,
  `parallelNode`, `multiScanNode`, `typeIndexJoin`/`typeJoinOne`/`typeJoinMany`,
  `dataSource{parentSource, childSource, pipeNode, childIndex}`, `core.Doc.Fields`.
- **Feature area:** GraphQL `groupBy` with nested `GROUP`, grouping by a
  **relationship** field, rendering a related object inside a group; relation
  field internally remapped to `_<rel>ID` foreign key (`request.ToFieldID`).
- **Query shape fingerprint:** top-level `groupBy: [<scalar>]` + nested
  `GROUP(groupBy: [<relation>])` + `<relation> { <field> }` selection; behavior
  toggles with presence/duplication of the relation in the top-level selection.
- **Reporter/cluster:** ribiza; same `Book`/`Person`/`Company` setup as #4951,
  #4954. Platform: `defradb dev-develop … Go 1.25.9 linux/amd64`.

---

## Proposed Approach

1. **Reproduce as failing integration tests first (TDD).** Add cases under
   `tests/integration/query/one_to_many/` mirroring PR #4966's new file but
   rendering the **related object inside the nested GROUP**, e.g.
   `Book(groupBy: [genre]) { genre GROUP(groupBy: [author]) { author { name } } }`,
   asserting populated `author.name`. Add the variant with the top-level
   `author { name }` present to lock in that it keeps working. Confirm red.

2. **Coordinate with PR #4966.** It already restructures the group-by mapper into
   `resolveGroupByDependencies` and is the natural home for ensuring group-by
   *relation* dependencies are resolved. Build on that branch rather than
   conflicting with it. Confirm whether #4966 alone changes #4952's behavior
   (expected: it fixes the scalar key fetch / #4954 but leaves the related-object
   render still `null`).

3. **Fix the rendering gap (#4952).** Ensure a relationship object requested
   inside a nested `GROUP` is independently joined/rendered for the grouped
   documents instead of relying on an outer selection to populate the shared
   cell. Likely in `expandGroupNodePlan`/`SelectFromSource`
   (`internal/planner/planner.go:689-715`) and the child group's `SelectFromSource`
   path so the child select's relation field gets its own `typeJoin` over the
   pipe source, and in the `join` merge (`arbitrary_join.go:233-303`) so the
   rendered relation cell survives into group members. Verify the workaround
   query still works (no regression / no double-join).

4. **Separately, fix #4951 (recommend a distinct PR).** Add a `*multiScanNode`
   case to `walkAndReplacePlan`'s switch (`internal/planner/planner.go:752-764`)
   so a shared scan node is replaced correctly (replace its wrapped source /
   recurse into `Source()`), turning the crash into correct behavior. Guard with
   a dedicated test for the duplicated-relation repro.

5. **Lint + build before commit** (`gofmt -l`, `go build ./...`, targeted
   `go test` on the new integration tests). Do not push without explicit
   go/no-go.
