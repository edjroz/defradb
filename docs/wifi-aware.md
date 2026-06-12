# Wi-Fi Aware mesh networking

DefraDB nodes can discover and connect to each other on local networks with
zero configuration: `defradb start --enable-wifi-aware`.

## Architecture

Discovery and data are deliberately separate:

- **Discovery** runs over a pluggable backend (`wifiaware.Service` in
  [go-p2p](https://github.com/sourcenetwork/go-p2p)). Backends announce the
  peer's identity and addresses and yield found/lost events.
- **Data** always flows over ordinary libp2p transports (TCP). NAN radios are
  never used as a transport; for true NAN backends the discovery payload (SSI)
  or the platform data path supplies an IP address that libp2p dials.

Found peers are dialed automatically (the lower peer ID initiates, avoiding
simultaneous-open collisions). Lifecycle events surface on the event bus as
`wifi-aware-peer` (FOUND/LOST) and `wifi-aware-status`.

## Backends (`net.wifiawarebackends`, default `[mdns]`)

| Backend  | Platform        | Network requirement                  | Notes |
|----------|-----------------|--------------------------------------|-------|
| `mdns`   | all             | same LAN, multicast permitted        | default; powers the `--enable-wifi-aware` flag out of the box |
| `usd`    | Linux           | none (NAN radio)                     | wpa_supplicant NAN unsynchronized service discovery; discovery only — peers must share IP connectivity to connect |
| `usd:<ifname>` | Linux     | none                                 | same, explicit wpa_supplicant interface |
| `bridge` | Android (app)   | none (NAN radio + NDP data path)     | platform app drives WifiAwareManager via the cbindings C ABI; see `examples/android-wifiaware/` |

Multiple backends run simultaneously with a merged, deduplicated peer stream:

```yaml
net:
  wifiawareenabled: true
  wifiawarebackends: [mdns, usd:wlan1]
```

## Linux NAN-USD setup

Requirements:

- wpa_supplicant **>= 2.11** built with `CONFIG_NAN_USD=y` (distro packages
  usually lack it — build from source).
- A **mac80211** Wi-Fi driver supporting off-channel TX. Raspberry Pi note:
  the onboard Broadcom chip (brcmfmac) **cannot** do USD — use a USB adapter
  such as an MT7612U-based dongle (e.g. ALFA AWUS036ACM). The same applies to
  most FullMAC chips (e.g. the C.H.I.P.'s RTL8723BS).

Validate the protocol assumptions against real hardware with go-p2p's
env-gated test:

```bash
GO_P2P_TEST_NAN_USD=1 GO_P2P_NAN_CTRL=/var/run/wpa_supplicant/wlan1 \
  go test ./wifiaware -run Hardware -v
```

USD carries the peer's IP addresses inside the discovery frames (a compact
~255-byte SSI payload), so two USD peers still need ordinary IP connectivity
(e.g. the same LAN) to connect — USD removes peer *configuration*, not the
network.

## Android

True NAN including the data path. The Go side owns discovery semantics; a
platform app drives the radio through four C-ABI exports
(`WifiAwareLocalInfo`, `WifiAwareOnPeerFound`, `WifiAwareOnPeerLost`,
`WifiAwareDecodeSSI`). See the demo app and device runbook in
`examples/android-wifiaware/`.

## Testing

See [wifi-aware-testing.md](./wifi-aware-testing.md) for the tiered guide
covering every environment: automated suites, single-machine mDNS, Docker
meshes, multi-machine LANs, Raspberry Pi (mDNS + NAN-USD), Android devices,
and hybrid mixed-backend setups.

## Backlog: iOS

iOS 26 introduced a public WiFiAware framework, Swift-only and app-bound — no
headless path. The integration mirrors Android and reuses the same seams:

- A Swift shim implements the `wifiaware.Bridge` contract over the existing
  cbindings C ABI (DefraDB embedded as an XCFramework built from cbindings).
- App requirements: the `com.apple.developer.wifi-aware` entitlement, services
  declared under `WiFiAwareServices` in Info.plist, and the user-facing
  DeviceDiscoveryUI pairing flow (pairing is mandatory in Apple's model).
- macOS remains mDNS-only: AWDL has no public API.

No iOS code ships in this repository yet; the `Bridge` interface and C ABI are
the prepared seam.
