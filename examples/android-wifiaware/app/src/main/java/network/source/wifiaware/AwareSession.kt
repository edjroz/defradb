package network.source.wifiaware

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.net.wifi.aware.AttachCallback
import android.net.wifi.aware.DiscoverySession
import android.net.wifi.aware.DiscoverySessionCallback
import android.net.wifi.aware.PeerHandle
import android.net.wifi.aware.PublishConfig
import android.net.wifi.aware.PublishDiscoverySession
import android.net.wifi.aware.SubscribeConfig
import android.net.wifi.aware.SubscribeDiscoverySession
import android.net.wifi.aware.WifiAwareManager
import android.net.wifi.aware.WifiAwareNetworkInfo
import android.net.wifi.aware.WifiAwareNetworkSpecifier
import android.net.wifi.aware.WifiAwareSession
import android.util.Log

private const val TAG = "DefraAware"

/**
 * Drives the Wi-Fi Aware radio for an embedded DefraDB node:
 *
 *  1. attach, then publish + subscribe with the SSI from [DefraNode.localInfo]
 *  2. subscriber: on discovery, send our SSI to the publisher (so both sides
 *     learn each other's peer ID), then request the data path
 *  3. publisher: on receiving a subscriber's SSI, request the data path back
 *  4. on data path up: report (peerID, IPv6, zone, port) into Go, which dials
 *     over the aware interface using ordinary libp2p TCP
 */
class AwareSession(
    private val context: Context,
    private val node: DefraNode,
    private val onStatus: (String) -> Unit,
) {
    private val connectivity =
        context.getSystemService(Context.CONNECTIVITY_SERVICE) as ConnectivityManager
    private var session: WifiAwareSession? = null
    private var publish: PublishDiscoverySession? = null
    private var subscribe: SubscribeDiscoverySession? = null
    private var generation = 0L
    // peerID by Aware handle, learned from SSI exchanges.
    private val peerIDs = mutableMapOf<PeerHandle, String>()
    private val callbacks = mutableListOf<ConnectivityManager.NetworkCallback>()

    fun start() {
        val manager = context.getSystemService(Context.WIFI_AWARE_SERVICE) as WifiAwareManager
        check(manager.isAvailable) { "Wi-Fi Aware is not available (is Wi-Fi on?)" }
        manager.attach(object : AttachCallback() {
            override fun onAttached(s: WifiAwareSession) {
                session = s
                startSessions(s)
            }

            override fun onAttachFailed() {
                onStatus("Wi-Fi Aware attach failed")
            }
        }, null)
    }

    /** Re-reads local info and (re)starts publish/subscribe sessions. */
    private fun startSessions(s: WifiAwareSession) {
        val info = node.localInfo()
        generation = info.generation
        val ssi = info.ssiHex.hexToBytes()
        onStatus("publishing ${info.serviceName} (gen ${info.generation})")

        s.publish(
            PublishConfig.Builder()
                .setServiceName(info.serviceName)
                .setServiceSpecificInfo(ssi)
                .build(),
            object : DiscoverySessionCallback() {
                override fun onPublishStarted(session: PublishDiscoverySession) {
                    publish = session
                }

                // A subscriber sent us its SSI: learn its peer ID and open
                // the data path from our side too.
                override fun onMessageReceived(peerHandle: PeerHandle, message: ByteArray) {
                    val peerID = node.decodeSSIPeerID(message) ?: return
                    peerIDs[peerHandle] = peerID
                    publish?.let { requestDataPath(it, peerHandle, peerID) }
                }
            },
            null,
        )

        s.subscribe(
            SubscribeConfig.Builder()
                .setServiceName(info.serviceName)
                .build(),
            object : DiscoverySessionCallback() {
                override fun onSubscribeStarted(session: SubscribeDiscoverySession) {
                    subscribe = session
                }

                override fun onServiceDiscovered(
                    peerHandle: PeerHandle,
                    serviceSpecificInfo: ByteArray?,
                    matchFilter: List<ByteArray>?,
                ) {
                    val peerID = serviceSpecificInfo?.let { node.decodeSSIPeerID(it) } ?: return
                    peerIDs[peerHandle] = peerID
                    onStatus("discovered $peerID")
                    // Tell the publisher who we are, then request the path.
                    subscribe?.let {
                        it.sendMessage(peerHandle, 0, node.localInfo().ssiHex.hexToBytes())
                        requestDataPath(it, peerHandle, peerID)
                    }
                }

                override fun onServiceLost(peerHandle: PeerHandle, reason: Int) {
                    peerIDs.remove(peerHandle)?.let {
                        node.onPeerLost(it)
                        onStatus("lost $it")
                    }
                }
            },
            null,
        )
    }

    private fun requestDataPath(
        discovery: DiscoverySession,
        peerHandle: PeerHandle,
        peerID: String,
    ) {
        val port = node.localInfo().port
        val specifier = WifiAwareNetworkSpecifier.Builder(discovery, peerHandle)
            .setPort(port)
            .build()
        val request = NetworkRequest.Builder()
            .addTransportType(NetworkCapabilities.TRANSPORT_WIFI_AWARE)
            .setNetworkSpecifier(specifier)
            .build()

        val callback = object : ConnectivityManager.NetworkCallback() {
            private var iface: String? = null

            override fun onLinkPropertiesChanged(network: Network, props: LinkProperties) {
                iface = props.interfaceName
            }

            override fun onCapabilitiesChanged(network: Network, caps: NetworkCapabilities) {
                val awareInfo = caps.transportInfo as? WifiAwareNetworkInfo ?: return
                val ipv6 = awareInfo.peerIpv6Addr?.hostAddress ?: return
                val peerPort = awareInfo.port
                val zone = iface ?: ipv6.substringAfter('%', "")
                val err = node.onPeerFound(peerID, ipv6.substringBefore('%'), zone, peerPort)
                if (err == null) {
                    onStatus("data path up: $peerID via $zone")
                } else {
                    Log.w(TAG, "onPeerFound: $err")
                }
            }

            override fun onLost(network: Network) {
                node.onPeerLost(peerID)
                onStatus("data path lost: $peerID")
            }
        }
        callbacks += callback
        connectivity.requestNetwork(request, callback)
    }

    /** Called periodically: republish when Go restarted the backend. */
    fun pollGeneration() {
        val s = session ?: return
        val info = node.localInfo()
        if (info.running && info.generation != generation) {
            publish?.close()
            subscribe?.close()
            startSessions(s)
        }
    }

    fun stop() {
        callbacks.forEach { connectivity.unregisterNetworkCallback(it) }
        callbacks.clear()
        publish?.close()
        subscribe?.close()
        session?.close()
    }
}

private fun String.hexToBytes(): ByteArray =
    chunked(2).map { it.toInt(16).toByte() }.toByteArray()
