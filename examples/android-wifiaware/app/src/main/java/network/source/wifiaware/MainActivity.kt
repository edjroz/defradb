package network.source.wifiaware

import android.Manifest
import android.os.Build
import android.os.Bundle
import android.widget.ScrollView
import android.widget.TextView
import androidx.activity.result.contract.ActivityResultContracts
import androidx.appcompat.app.AppCompatActivity
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.MainScope
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

class MainActivity : AppCompatActivity() {
    private val scope = MainScope()
    private lateinit var log: TextView
    private var node: DefraNode? = null
    private var aware: AwareSession? = null

    private val permissionLauncher =
        registerForActivityResult(ActivityResultContracts.RequestMultiplePermissions()) { grants ->
            if (grants.values.all { it }) startMesh() else append("permissions denied")
        }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        log = TextView(this).apply { setPadding(32, 32, 32, 32) }
        setContentView(ScrollView(this).apply { addView(log) })

        val needed = if (Build.VERSION.SDK_INT >= 33) {
            arrayOf(Manifest.permission.NEARBY_WIFI_DEVICES)
        } else {
            arrayOf(Manifest.permission.ACCESS_FINE_LOCATION)
        }
        permissionLauncher.launch(needed)
    }

    private fun startMesh() {
        scope.launch(Dispatchers.IO) {
            try {
                val n = DefraNode.start()
                node = n
                append("node started: ${n.localInfo()}")

                withContext(Dispatchers.Main) {
                    val a = AwareSession(this@MainActivity, n, ::append)
                    aware = a
                    a.start()
                }

                while (true) {
                    delay(5_000)
                    aware?.pollGeneration()
                    append("connected peers: ${n.connectedPeers()}")
                }
            } catch (e: Exception) {
                append("error: ${e.message}")
            }
        }
    }

    private fun append(line: String) {
        scope.launch(Dispatchers.Main) { log.append("$line\n") }
    }

    override fun onDestroy() {
        aware?.stop()
        node?.close()
        scope.cancel()
        super.onDestroy()
    }
}
