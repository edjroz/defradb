# DefraDB Wi-Fi Aware (NAN) Android Demo

Two Android devices discover each other over **true Wi-Fi Aware** — no access
point, no configured peers — and connect their embedded DefraDB nodes over the
NAN data path.

How it works: the Go side (libdefradb.so, `wifiAwareBackends="bridge"`) owns
discovery semantics; this app drives `WifiAwareManager`. The app publishes the
node's identity (SSI from `WifiAwareLocalInfo`), exchanges SSIs on discovery,
opens the Aware data path, and reports the peer's link-local IPv6 + port back
into Go (`WifiAwareOnPeerFound`), which dials over the `aware_data0` interface
with ordinary libp2p TCP.

## Requirements

- 2 devices with Android 8.0+ and Wi-Fi Aware hardware. Verify on each:
  ```bash
  adb shell pm list features | grep android.hardware.wifi.aware
  ```
- Android Studio (or the SDK + NDK), JDK 17.

## Build

1. Build the shared library from the repo root (NDK r25+):
   ```bash
   ./tools/scripts/build-c-shared-android.sh "$ANDROID_NDK_HOME"
   mkdir -p examples/android-wifiaware/app/src/main/jniLibs/{arm64-v8a,x86_64}
   cp build/arm64-v8a/libdefradb.so examples/android-wifiaware/app/src/main/jniLibs/arm64-v8a/
   cp build/x86_64/libdefradb.so   examples/android-wifiaware/app/src/main/jniLibs/x86_64/
   ```
2. Install on both devices:
   ```bash
   cd examples/android-wifiaware
   ./gradlew installDebug
   ```

## Run (acceptance gate)

1. On both devices: Wi-Fi **on** (no network association required). On
   pre-Android-13 devices also enable Location Services.
2. Launch the app on both; grant the permission prompt
   (`NEARBY_WIFI_DEVICES` on 13+, fine location below).
3. Expect within ~10–20 seconds, on each device:
   - `discovered 12D3Koo...` — NAN discovery + SSI decode worked
   - `data path up: 12D3Koo... via aware_data0` — NDP established
   - `connected peers: [...]` listing the other node — **libp2p connected
     over the Aware data path**
4. Negative checks:
   - Toggle Wi-Fi off on one device → other logs `data path lost` /` lost`
   - Relaunch → re-discovery and reconnection
   - Walk out of range → loss after the Aware session timeout

## Troubleshooting

- `adb logcat -s DefraAware WifiAware ConnectivityService`
- `WifiAwareManager.isAvailable` is false when Wi-Fi is off, airplane mode is
  on, or the device lacks NAN firmware.
- The demo uses an **open (unencrypted) data path** for simplicity; production
  should use `WifiAwareNetworkSpecifier.Builder.setPskPassphrase`.
- If discovery works but no connection forms, check both nodes listen on
  `/ip6/::/tcp/9171` (the data path is IPv6 link-local).
