# Phase 1 — Implementation writeup: `EnableSetReconciliation` flag + gated reconcile scaffold

> Companion to `.plans/plan-phase-1-set-reconciliation-flag.md`. Branch:
> `feat/set-reconciliation-flag` (stacked on `p2p-sync-benchmark-harness` / Phase 0).
> Status: implemented, local-green, lint-clean. **Not committed/pushed** — awaiting go/no-go.

## What & why

Lands the default-OFF feature switch and an empty, gated protocol socket for range-based
set reconciliation (Negentropy), so all later phases sit behind one flag. No reconciliation
logic yet. Flag OFF ⇒ behavior byte-for-byte identical to today (reconcile stream handlers
never registered ⇒ disabled/old peers libp2p-reject the protocol and fall back to
pushlog/head sync).

## Changes (10 files, +148)

**Flag, threaded as a `NodeDBOptions` (mirrors `P2PBlockSyncTimeout` end-to-end):**
- `client/options/node.go` — `NodeDBOptions.EnableSetReconciliation` field + `SetEnableSetReconciliation` builder.
- `internal/db/config.go` — `defaultDBConfig()` default `false`.
- `internal/db/db.go` — `DB.setReconciliationEnabled` field, wired from `cfg.EnableSetReconciliation` in `newDB`, exposed via `DB.P2PSetReconciliationEnabled() bool`.
- `internal/db/p2p/p2p.go` — `P2PSetReconciliationEnabled() bool` added to the `DB` interface.
- `cli/config/config.go` — `ConfigFlags["set-reconciliation"] = "net.setreconciliationenabled"`; `ConfigDefaults["net.setReconciliationEnabled"] = false`.
- `cli/start.go` — `--set-reconciliation` persistent flag + `opts.DB().SetEnableSetReconciliation(cfg.GetBool("net.setReconciliationEnabled"))`.

**Gated no-op scaffold:**
- `internal/db/p2p/protocol/reconcile.go` (new) — placeholder `ReconcileRequest`/`ReconcileReply` (embed `message.MetaData`; fields land in the reconciler phases).
- `internal/db/p2p/p2p.go` — `P2P.reconcileProtocol` field; no-op `reconcileCommProcessor`; `registerReconcileProtocol(host, enabled)` helper (registers `/defradb/reconcile_req|resp/0.0.1` only when enabled); called from `New()` right after the replicator registration via `db.P2PSetReconciliationEnabled()`.

## Key decisions

- **`NodeDBOptions`, not `NodeP2POptions`** — `p2p.New` reads config only through the `DB`
  interface; `NodeP2POptions` feed go-p2p host options exclusively and have no path into
  `p2p.New`. `P2PBlockSyncTimeout` is the exact working template. (Confirmed with user.)
- **cbindings parity deferred** to a follow-up (not in Phase 1).
- **Gating extracted into `registerReconcileProtocol(host, enabled)`** so it is unit-testable
  with a spy host without constructing a full DB/`New()`.
- No-op processor is a stateless `struct{}` (no `p2p` field yet) to stay lint-clean; Phase 3
  adds state when it is actually used.

## Tests (TDD-first; written red, then green)

- `internal/db/config_test.go` — default is `false`.
- `internal/db/db_test.go::TestNewDB_SetReconciliationEnabled` — option threads through to
  `db.P2PSetReconciliationEnabled()` (default false; true when set via `intOpts.DB().SetNodeDBOptions`).
- `internal/db/p2p/p2p_test.go::TestRegisterReconcileProtocol_Gating` — spy `recordingHost`
  records `SetStreamHandler` IDs: disabled ⇒ no handlers + nil `reconcileProtocol`; enabled ⇒
  both `/defradb/reconcile_req|resp/0.0.1` + non-nil.

## Verification

- `gofmt -l`: clean. `go build ./...`: OK. `go vet` (changed pkgs): OK.
- `golangci-lint run --new-from-rev=fork/p2p-sync-benchmark-harness`: **0 issues**.
- `go test ./internal/db/ ./internal/db/p2p/ ./client/options/ ./cli/...`: green, incl.
  `cli/test/integration/{node_options,p2p,start}`.
- Unrelated/environmental: `cli/wizard` **SystemKeyring** tests fail (need real OS keychain;
  file-keyring variants pass; diff touches nothing keyring-related).

## Risks / notes

- Off-path is byte-identical (handlers gated; `New()` change is a single guarded call).
- Placeholder wire types are intentionally empty for v1; CBOR shape will change in Phase 3
  (acceptable — protocol is default-off and unreleased).

## Deferred to Phase 3 (flagged)

The **two-node "old-peer fallback"** test (flag-on node ↔ flag-off node, real libp2p
"protocol not supported" on Send) is **not** included now. Reason: the net integration harness
configures DB options globally per test-case, not per-node (`ConfigureNode` returns only
`NodeP2POptions`), so a mixed flag-on/flag-off topology isn't expressible; and the reconcile
*initiator* (the Send call site) does not exist until Phase 3. The gating test's disabled-case
already proves "a disabled/old peer registers no reconcile handler" — the fallback precondition.
The live cross-node Send-rejection lands in Phase 3 with the initiator, where it is no longer synthetic.
