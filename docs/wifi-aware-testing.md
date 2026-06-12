# Wi-Fi Aware testing guide

How to validate the Wi-Fi Aware mesh in every supported environment, from
pure-software unit tests up to real radios. Each tier validates something the
previous tier cannot; run them in order when qualifying a change.

Repos are assumed checked out as siblings (`defradb/` uses a `replace`
directive pointing at `../go-p2p`).

## Coverage matrix

| # | Environment | Validates | Hardware needed |
|---|-------------|-----------|-----------------|
| 1 | Any machine / CI | All discovery logic (simulated, Multi, SSI, USD vs fake, Bridge vs fake) | none |
| 2 | One dev machine | Real mDNS multicast, full-node lifecycle | none |
| 3 | Docker on one machine | Multi-node mesh over a real (bridged) network, easy teardown | Docker |
| 4 | Two Macs / LAN boxes | mDNS across a real access point, firewall path | 2 machines, same Wi-Fi |
| 5 | Raspberry Pi (Linux) | Linux build, mDNS on Linux; later: true NAN-USD | Pi (+ USB Wi-Fi adapter for USD) |
| 6 | Two Android devices | True NAN incl. data path, bridge C ABI, JNI threading | 2 Android 8+ devices |
| 7 | Hybrid (mixed backends) | Multi combinator + cross-platform mesh | any mix of the above |

## 1. Automated suites (any machine, CI-safe)

Everything radio-shaped is faked (in-memory medium, fake wpa_supplicant
control server, fake platform bridge), so these are deterministic anywhere:

```bash
cd go-p2p
go build ./... && go vet ./...
go test ./wifiaware/... -race -count=1     # simulated, multi, ssi, usd, bridge, wpactrl
go test . -run WifiAware -race -count=1    # peer lifecycle, auto-connect, restart

cd ../defradb
go test ./node/ ./cli/ ./client/... ./cbindings/ ./event/ -race -count=1
GOOS=js GOARCH=wasm go build ./client/... ./node/... ./event/...   # js stays buildable
```

Known local quirk: `go test ./...` in go-p2p fails 6 root-package tests if
something occupies port 9171 (Docker does on some machines) — pre-existing,
unrelated to Wi-Fi Aware.

## 2. Real mDNS on one machine

Multicast loopback tests (skipped in restricted sandboxes, hence env-gated):

```bash
cd go-p2p && GO_P2P_TEST_MDNS=1 go test ./wifiaware -run Mdns -v
cd ../defradb && DEFRA_TEST_WIFI_AWARE=1 go test ./node/ -run TwoNodes_DiscoverAndConnect -v -timeout 120s
```

Manual two-process smoke test (use ports ≥9271 if Docker holds 9171):

```bash
go build -o /tmp/defradb-mesh ./cmd/defradb
/tmp/defradb-mesh start --rootdir /tmp/defra1 --no-keyring \
  --p2paddr /ip4/0.0.0.0/tcp/9271 --url 127.0.0.1:9181 --enable-wifi-aware &
/tmp/defradb-mesh start --rootdir /tmp/defra2 --no-keyring \
  --p2paddr /ip4/0.0.0.0/tcp/9272 --url 127.0.0.1:9182 --enable-wifi-aware &
sleep 8
/tmp/defradb-mesh client p2p active-peers --url 127.0.0.1:9181   # shows the other node
# cleanup: kill %1 %2; rm -rf /tmp/defra1 /tmp/defra2 /tmp/defradb-mesh
```

Pass criteria: each log shows `Discovered wifi-aware peer`, `active-peers`
lists the other node — with **no `--peers` flag anywhere**.

## 3. Docker mesh (one machine, one-command cleanup)

Containers on a Docker bridge pass multicast to each other. Note: this never
reaches other physical machines — Docker Desktop's VM boundary drops
multicast — so it complements, not replaces, tier 4.

```bash
# build a linux binary inside a container (CGO needed for wasmtime; native arm64 on Apple Silicon)
docker run --rm \
  -v "$PWD/../defradb:/src/defradb" -v "$PWD/../go-p2p:/src/go-p2p" \
  -v defra-mesh-gocache:/go -w /src/defradb \
  golang:1.25-bookworm go build -o build/defradb-linux ./cmd/defradb
```

`compose.yaml`:

```yaml
services:
  defra1: &node
    image: debian:bookworm-slim
    volumes:
      - ./build/defradb-linux:/defradb:ro
    command: >
      /defradb start --rootdir /data --no-keyring
      --p2paddr /ip4/0.0.0.0/tcp/9171 --url 0.0.0.0:9181 --enable-wifi-aware
  defra2: *node
  defra3: *node
```

```bash
docker compose up -d && sleep 8
docker compose logs | grep "Discovered wifi-aware peer"
docker compose exec defra1 /defradb client p2p active-peers --url localhost:9181
docker compose down && docker volume rm defra-mesh-gocache   # cleanup
```

## 4. Two MacBooks (or any two LAN machines)

The only tier exercising a real access point's multicast handling.

1. Build once, copy the binary (AirDrop/scp; match `GOARCH` to the target).
2. Run the tier-2 start command on each machine, same Wi-Fi network.
3. **Click "Allow"** on the macOS firewall prompt — the #1 silent failure.
4. Verify with `client p2p active-peers` on either side; optionally prove
   data sync:

```bash
# both machines
defradb-mesh client collection add 'type User { name: String }' --url 127.0.0.1:9181
defradb-mesh client p2p collection add User --url 127.0.0.1:9181
# machine A
defradb-mesh client document add --collection-name User '{ "name": "Bob" }' --url 127.0.0.1:9181
# machine B (a few seconds later)
defradb-mesh client query 'query { User { name } }' --url 127.0.0.1:9181   # → Bob
```

If discovery fails: guest/enterprise networks often block client-to-client
multicast ("AP isolation") — test on a home network or a hotspot from one
machine.

## 5. Raspberry Pi (Linux)

**Build on the Pi** (64-bit Raspberry Pi OS required; wasmtime needs CGO, so
cross-compiling from macOS needs a cross C toolchain — building natively is
simplest):

```bash
# on the Pi, with Go 1.25+ and both repos cloned as siblings
cd defradb && go build -o ~/defradb-mesh ./cmd/defradb
```

(Alternative from a Mac: `CC="zig cc -target aarch64-linux-gnu" CGO_ENABLED=1
GOOS=linux GOARCH=arm64 go build ...`, or the tier-3 Docker build with
`--platform linux/arm64`.)

**5a. mDNS tier** — run the tier-2/tier-4 runbook; the Pi participates in the
LAN mesh (Ethernet works too if the router bridges multicast to Wi-Fi). No
firewall by default on Raspberry Pi OS.

**5b. NAN-USD tier** (true NAN discovery; hardware-gated):

- The onboard Broadcom chip **cannot** do USD. Plug in a mac80211 USB adapter
  (MT7612U-class, e.g. ALFA AWUS036ACM).
- Build wpa_supplicant ≥ 2.11 from source with `CONFIG_NAN_USD=y`; run it on
  the adapter (`wpa_supplicant -i wlan1 -C /var/run/wpa_supplicant ...`).
- Validate the protocol assumptions our fake server encodes:

```bash
cd go-p2p
GO_P2P_TEST_NAN_USD=1 GO_P2P_NAN_CTRL=/var/run/wpa_supplicant/wlan1 \
  go test ./wifiaware -run Hardware -v
```

Single box passes = command/reply syntax is right. Run on two boxes
simultaneously to observe a FOUND event. Then full-node:

```bash
~/defradb-mesh start --rootdir /tmp/defra --no-keyring \
  --p2paddr /ip4/0.0.0.0/tcp/9171 --enable-wifi-aware \
  --wifi-aware-backends mdns,usd:wlan1
```

If the hardware run reveals reply/field-name mismatches, the fix is isolated
to `go-p2p/wifiaware/wpactrl/fake.go` + the parsing in `usd.go`.

## 6. Android (true NAN incl. data path)

Follow `examples/android-wifiaware/README.md` end to end: check
`pm list features | grep wifi.aware` on both devices, build `libdefradb.so`
with the NDK script, `./gradlew installDebug`, grant permissions, expect
mutual discovery and `connected peers` listing the other node within ~20s —
with Wi-Fi on but **no network association**. Include the negative checks
(Wi-Fi off → LOST, relaunch → re-FOUND).

## 7. Hybrid mesh (the full matrix)

Goal: every device runs every backend its hardware supports; pairs connect
through whichever channel they share.

Example three-device setup:

```bash
# Mac (mdns only — its radio supports nothing else)
defradb start ... --enable-wifi-aware

# Pi/Linux (bridges both worlds)
defradb start ... --enable-wifi-aware --wifi-aware-backends mdns,usd:wlan1

# Android demo app: set wifiAwareBackends = "bridge,mdns" in DefraNode.kt
```

Verify:

1. Mac ↔ Linux discover via mDNS (`active-peers` on both).
2. Linux ↔ second Linux/USD box discover via NAN (check `Discovered
   wifi-aware peer` with USD running; remember USD pairs still need IP
   reachability to connect).
3. Android ↔ Android connect with no network at all (tier 6).
4. Transitive stitch: after the multi-backend node connects to two peers that
   share no discovery channel, they learn of each other via pubsub peer
   exchange and connect directly when IP-reachable.

Pass criterion for the whole tier: one DefraDB collection update propagates to
every device (tier-4 sync check), regardless of which channel discovered each
pair.
