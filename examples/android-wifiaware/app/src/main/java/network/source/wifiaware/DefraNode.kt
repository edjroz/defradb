package network.source.wifiaware

import org.json.JSONObject

/** Local publish/subscribe state polled from the Go side. */
data class LocalInfo(
    val serviceName: String,
    val ssiHex: String,
    val port: Int,
    val generation: Long,
    val running: Boolean,
)

/**
 * An embedded DefraDB node with the Wi-Fi Aware "bridge" backend: Go drives
 * discovery semantics, this app drives the WifiAwareManager radio.
 */
class DefraNode private constructor(private val nodePtr: Long) {
    companion object {
        fun start(): DefraNode {
            val opts = NodeInitOptions.ByValue().apply {
                inMemory = 1
                disableAPI = 1
                enablePubSub = 1
                enableWifiAware = 1
                wifiAwareBackends = "bridge"
                // Listen on all interfaces so the Aware data-path address is dialable.
                listeningAddresses = "/ip4/0.0.0.0/tcp/9171,/ip6/::/tcp/9171"
            }
            val result = DefraNative.INSTANCE.NewNode(opts)
            check(result.status == 0) { "NewNode failed: ${result.errorString()}" }
            return DefraNode(result.nodePtr)
        }
    }

    fun localInfo(): LocalInfo {
        val result = DefraNative.INSTANCE.WifiAwareLocalInfo(nodePtr)
        check(result.status == 0) { "WifiAwareLocalInfo failed: ${result.errorString()}" }
        val json = JSONObject(result.valueString())
        return LocalInfo(
            serviceName = json.getString("serviceName"),
            ssiHex = json.getString("ssiHex"),
            port = json.getInt("port"),
            generation = json.getLong("generation"),
            running = json.getBoolean("running"),
        )
    }

    /** Decodes a remote SSI payload into its libp2p peer ID. */
    fun decodeSSIPeerID(ssi: ByteArray): String? {
        val hex = ssi.joinToString("") { "%02x".format(it) }
        val result = DefraNative.INSTANCE.WifiAwareDecodeSSI(hex)
        if (result.status != 0) return null
        return JSONObject(result.valueString()).getString("peerID")
    }

    fun onPeerFound(peerID: String, ipv6: String, zone: String, port: Int): String? {
        val result = DefraNative.INSTANCE.WifiAwareOnPeerFound(nodePtr, peerID, ipv6, zone, port)
        return if (result.status == 0) null else result.errorString()
    }

    fun onPeerLost(peerID: String) {
        DefraNative.INSTANCE.WifiAwareOnPeerLost(nodePtr, peerID)
    }

    /** Multiaddrs of peers the libp2p host is actually connected to. */
    fun connectedPeers(): String {
        val result = DefraNative.INSTANCE.ListP2PActivePeers(nodePtr, 0)
        return if (result.status == 0) result.valueString() else "error: ${result.errorString()}"
    }

    fun close() {
        DefraNative.INSTANCE.CloseNode(nodePtr)
    }
}
