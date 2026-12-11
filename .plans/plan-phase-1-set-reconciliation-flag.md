# Phase 1 — Default-off `EnableSetReconciliation` flag + gated reconcile-protocol scaffold

> Companion detail plan for **Phase 1** of `.plans/plan-negentropy-set-reconciliation-sync.md`
> (RFC: `.plans/rfc-negentropy-set-reconciliation-sync.md`). All integration points verified against
> the Phase-0 branch `p2p-sync-benchmark-harness` (`894c4a29`).

## Context

DefraDB peer sync walks the **entire** Merkle-DAG on catch-up (`internal/db/p2p/sync_dag.go`
`syncDAG`→`loadBlockLinks`, stopping only at `IsMerged`), so cost is proportional to total history,
not to the diff between peers. The Negentropy RFC proposes an **additive, default-off** anti-entropy
layer. Phase 0 (the benchmark harness establishing DAG-walk baselines) is done on `894c4a29`.

**Phase 1 lands only the switch and the empty socket:** a default-OFF boolean flag and a gated, no-op
libp2p comm-channel registration (`/defradb/reconcile_req|resp/0.0.1`), so every later phase sits behind
one flag from day one. **No reconciliation logic** (that's Phase 2/3). Hard invariant: **flag OFF ⇒
behavior byte-for-byte identical to today** (handlers never registered ⇒ disabled/old peers
libp2p-reject "protocol not supported" ⇒ fall back to pushlog/head-broadcast).

## Key design decision (refines the phased-plan doc)

The phased-plan doc says "config chain mirrors `EnablePubSub`." That path does **not work**:
`EnablePubSub` is a `NodeP2POptions` consumed only in `node/node_p2p.go startP2P` to build go-p2p
**host** options; it never reaches `internal/db/p2p.New`, which is where the reconcile protocol registers
and which reads config **only via the `DB` interface**. There is no precedent for threading a
`NodeP2POptions` value into DB options (`node/node.go:177-183` passes only `n.opts.DB` + the host).

➡️ **The flag is a `NodeDBOptions`, mirroring `P2PBlockSyncTimeout` end-to-end** — the one verified
template for "P2P-sync config that `p2p.New` must read." User-facing CLI/viper surface still lives under
`net.*` for UX parity with the `pubsub` flag. ✅ Confirmed.

## Implementation A — the flag, threaded like `P2PBlockSyncTimeout`

Each hop has a verified sibling line to copy from:

| Hop | File | Mirror (verified) | Add |
|---|---|---|---|
| Field | `client/options/node.go` `NodeDBOptions` | `P2PBlockSyncTimeout` `:200-201` | `EnableSetReconciliation bool` |
| Builder | `client/options/node.go` `NodeDBOptionsBuilder` | `SetP2PBlockSyncTimeout` `:489-491` | `SetEnableSetReconciliation(bool)` |
| Default | `internal/db/config.go` `defaultDBConfig()` | `:42` | `EnableSetReconciliation: false` (explicit; zero-value) |
| DB field+assign | `internal/db/db.go` | `p2pBlockSyncTimeout: cfg.…` `:174` | `setReconciliationEnabled bool` |
| DB method | `internal/db/db.go` | `P2PBlockSyncTimeout()` `:388-391` | `P2PSetReconciliationEnabled() bool` |
| Interface decl | `internal/db/p2p/p2p.go` `DB` interface | `:97-98` | `P2PSetReconciliationEnabled() bool` |
| Node default | `node/node.go` | `:118` | `EnableSetReconciliation: false` (optional) |
| CLI flag reg | `cli/start.go` | `pubsub` `:307-310` | `Bool("set-reconciliation", …, "experimental, default off")` |
| CLI→opts | `cli/start.go` | `opts.DB().SetEnableSigning(…)` `:194` | `opts.DB().SetEnableSetReconciliation(cfg.GetBool("net.setReconciliationEnabled"))` |
| Viper flag map | `cli/config/config.go` `ConfigFlags` | `pubsub` `:75` | `"set-reconciliation": "net.setreconciliationenabled"` |
| Viper default | `cli/config/config.go` `ConfigDefaults` | `net.pubSubEnabled` `:105` | `"net.setReconciliationEnabled": false` |

cbindings parity (`P2PBlockSyncTimeout` also has `cbindings/{utils.go,cutils.go,node_new.go,test_node_options.go}`)
— **deferred to a small follow-up; not in Phase 1.**

## Implementation B — the gated, no-op scaffold

- **New `internal/db/p2p/protocol/reconcile.go`** — minimal placeholder wire types (Phase 3 fleshes
  them out), mirroring `protocol/pushlog.go`:
  ```go
  type ReconcileRequest struct { message.MetaData }
  type ReconcileReply   struct { message.MetaData }
  ```
  `*T` satisfies the `messagePointer[T]` constraint via embedded `message.MetaData`
  (`var _ Message = (*MetaData)(nil)`; `Message` is the 12 get/set methods in
  `internal/db/p2p/message/message.go:36-68`).
- **`internal/db/p2p/p2p.go`:**
  - `P2P` struct (`:105-107`): add `reconcileProtocol protocol.CommChannel[protocol.ReconcileRequest, protocol.ReconcileReply]` next to `replicatorProtocol`.
  - Add `reconcileCommProcessor` + no-op `ProcessRequest` returning an empty `ReconcileReply` — mirror
    `pushLogCommProcessor` (`:145-157`).
  - In `New()`, **after** the replicator registration (`:195`), gate on the flag:
    ```go
    if db.P2PSetReconciliationEnabled() {
        p.reconcileProtocol = protocol.NewCommChannel(host, "reconcile", &reconcileCommProcessor{p2p: &p})
    }
    ```
    `NewCommChannel` (`protocol/comm_channel.go:61-77`) registers `/defradb/reconcile_req|resp/0.0.1`
    via `host.SetStreamHandler`. Flag off ⇒ never called ⇒ off-path byte-identical.

## Tests — TDD-first (red → confirm fail → green)

1. **Option threading (red first).** Assert `NodeDBOptionsBuilder.SetEnableSetReconciliation` sets the
   field and `db.P2PSetReconciliationEnabled()` returns it; default false. Mirror existing
   `P2PBlockSyncTimeout` / `EnableSigning` option tests.
2. **Gating (red first).** `client.Host` exposes only `SetStreamHandler` (no `Protocols()` listing) and
   `New()` is heavy (pubsub topics, etc.; existing `p2p_test.go` deliberately bypasses `New` with a
   `SimpleMockHost` + direct `&P2P{}`). So: extract the gated registration into a small testable helper
   (e.g. `p.registerReconcileProtocol(host)`), and unit-test it with a **spy host** that records
   `SetStreamHandler` protocol IDs — assert the two reconcile IDs are absent when off, present when on.
3. **Old-peer fallback (included now).** Real-host integration (`tests/integration/net`): a flag-OFF
   responder rejects `host.Send(ctx, data, peerID, "/defradb/reconcile_req/0.0.1")` with the libp2p
   "protocol not supported" error; a flag-ON node accepts. Uses a direct `host.Send` probe since the
   reconcile *initiator* arrives in Phase 3; the full two-node initiator-driven flow lands there.
4. **Off-path regression guard.** The "no reconcile handler when off" assertion becomes the invariant
   guarded across all later phases.

## Branch setup (operational)

- Stack on Phase 0: `git switch -c feat/set-reconciliation-flag fork/p2p-sync-benchmark-harness`
  (descriptive slug, no issue number). Phase 0 isn't in `develop` and modified
  `client/options/node.go` + `node_p2p.go` that Phase 1 also touches, so stacking avoids conflicts.
- **Collision to clear first:** the untracked `.plans/rfc-negentropy-set-reconciliation-sync.md`
  (earlier 391-line draft) collides with the branch's tracked 629-line version — move the untracked
  `.plans/*.md` drafts aside before `switch` or checkout refuses. Other untracked `.plans` files carry
  over fine.

## Verification (end-to-end)

- `gofmt -l` changed files + `go build ./...` (run-lint-before-commit).
- `go test ./client/options/... ./internal/db/... ./internal/db/p2p/...`.
- Manual: start node default → no `/defradb/reconcile_*` (Send rejected); `--set-reconciliation` →
  handlers present.
- `go test ./tests/integration/net/...`; full `make test` green.
- Flag-OFF Phase-0 sync benches still match committed `tests/bench/sync/baselines/` (proves off-path
  unchanged).

## Out of scope (later phases)

Reconciler engine (P2), heads reconciliation + `ReconcileDocument` API + real wire types + session-deadline
fix (P3), full-set + maintained Fenwick index (P4), cross-device gate (P5), scheduling/hardening (P6),
ACP-aware reconciliation (P7).
