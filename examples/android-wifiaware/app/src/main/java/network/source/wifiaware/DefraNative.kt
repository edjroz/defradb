package network.source.wifiaware

import com.sun.jna.Library
import com.sun.jna.Native
import com.sun.jna.Pointer
import com.sun.jna.Structure

/**
 * JNA binding for libdefradb.so (built by tools/scripts/build-c-shared-android.sh).
 * Structures mirror cbindings/defra_structs.h exactly — field ORDER matters.
 */
interface DefraNative : Library {
    companion object {
        val INSTANCE: DefraNative = Native.load("defradb", DefraNative::class.java)
    }

    fun NewNode(options: NodeInitOptions.ByValue): NewNodeResult.ByValue
    fun CloseNode(nodePtr: Long): CResult.ByValue

    fun WifiAwareLocalInfo(nodePtr: Long): CResult.ByValue
    fun WifiAwareOnPeerFound(nodePtr: Long, peerID: String, ipv6: String, zone: String, port: Int): CResult.ByValue
    fun WifiAwareOnPeerLost(nodePtr: Long, peerID: String): CResult.ByValue
    fun WifiAwareDecodeSSI(ssiHex: String): CResult.ByValue

    fun GetP2PInfo(nodePtr: Long, identityPtr: Long): CResult.ByValue
    fun ListP2PActivePeers(nodePtr: Long, identityPtr: Long): CResult.ByValue
}

@Structure.FieldOrder("status", "error", "value")
open class CResult : Structure() {
    @JvmField var status: Int = 0
    @JvmField var error: Pointer? = null
    @JvmField var value: Pointer? = null

    class ByValue : CResult(), Structure.ByValue

    fun errorString(): String = error?.getString(0) ?: ""
    fun valueString(): String = value?.getString(0) ?: ""
}

@Structure.FieldOrder("status", "error", "nodePtr")
open class NewNodeResult : Structure() {
    @JvmField var status: Int = 0
    @JvmField var error: Pointer? = null
    @JvmField var nodePtr: Long = 0

    class ByValue : NewNodeResult(), Structure.ByValue

    fun errorString(): String = error?.getString(0) ?: ""
}

@Structure.FieldOrder(
    "dbPath", "listeningAddresses", "replicatorRetryIntervals", "peers",
    "identityPtr", "inMemory", "disableP2P", "disableAPI", "enableNodeACP",
    "maxTransactionRetries",
    "storeType", "badgerFileSize", "badgerEncryptionKey", "badgerEncryptionKeyLen",
    "enableSigning", "searchableEncryptionKey", "searchableEncryptionKeyLen",
    "p2pBlockSyncTimeoutMs", "lensPoolSize", "chunkSize",
    "enablePubSub", "enableRelay", "enableClearBackoffOnRetry",
    "enableWifiAware", "wifiAwareBackends",
    "p2pPrivateKey", "p2pPrivateKeyLen",
    "httpAddress", "httpAllowedOrigins", "tlsCertPath", "tlsKeyPath",
    "httpReadTimeoutMs", "httpWriteTimeoutMs", "httpIdleTimeoutMs",
    "documentACPType", "documentACPPath", "sourceHubChainID",
    "sourceHubGRPCAddress", "sourceHubCometRPCAddress",
    "nodeACPPath",
)
open class NodeInitOptions : Structure() {
    @JvmField var dbPath: String? = null
    @JvmField var listeningAddresses: String? = null
    @JvmField var replicatorRetryIntervals: String? = null
    @JvmField var peers: String? = null
    @JvmField var identityPtr: Long = 0
    @JvmField var inMemory: Int = 0
    @JvmField var disableP2P: Int = 0
    @JvmField var disableAPI: Int = 0
    @JvmField var enableNodeACP: Int = 0
    @JvmField var maxTransactionRetries: Int = 0

    @JvmField var storeType: String? = null
    @JvmField var badgerFileSize: Long = 0
    @JvmField var badgerEncryptionKey: Pointer? = null
    @JvmField var badgerEncryptionKeyLen: Int = 0

    @JvmField var enableSigning: Int = 0
    @JvmField var searchableEncryptionKey: Pointer? = null
    @JvmField var searchableEncryptionKeyLen: Int = 0
    @JvmField var p2pBlockSyncTimeoutMs: Long = 0
    @JvmField var lensPoolSize: Int = 0
    @JvmField var chunkSize: Int = 0

    @JvmField var enablePubSub: Int = 0
    @JvmField var enableRelay: Int = 0
    @JvmField var enableClearBackoffOnRetry: Int = 0
    @JvmField var enableWifiAware: Int = 0
    @JvmField var wifiAwareBackends: String? = null
    @JvmField var p2pPrivateKey: Pointer? = null
    @JvmField var p2pPrivateKeyLen: Int = 0

    @JvmField var httpAddress: String? = null
    @JvmField var httpAllowedOrigins: String? = null
    @JvmField var tlsCertPath: String? = null
    @JvmField var tlsKeyPath: String? = null
    @JvmField var httpReadTimeoutMs: Long = 0
    @JvmField var httpWriteTimeoutMs: Long = 0
    @JvmField var httpIdleTimeoutMs: Long = 0

    @JvmField var documentACPType: String? = null
    @JvmField var documentACPPath: String? = null
    @JvmField var sourceHubChainID: String? = null
    @JvmField var sourceHubGRPCAddress: String? = null
    @JvmField var sourceHubCometRPCAddress: String? = null

    @JvmField var nodeACPPath: String? = null

    class ByValue : NodeInitOptions(), Structure.ByValue
}
