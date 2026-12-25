package org.siloserver.direct

import android.content.Context
import io.github.darthshadow.shunpike.device.PlatformObserver
import io.github.darthshadow.shunpike.device.PlatformTrust
import silodirect.Silodirect
import silodirect.SocketBinder
import silodirect.TrustVerifier

// The engine's platform state is process-wide: one trust verifier, one socket binder and one network observer serve every client.
internal object ProcessSetup {
    private var started = false

    /** Installs the platform trust check and the socket binder and starts the observer, once per process. Call before any client starts. */
    @Synchronized
    fun ensure(context: Context) {
        if (started) return
        val trust = PlatformTrust()
        Silodirect.setTrustVerifier(object : TrustVerifier {
            override fun verify(host: String, chainDER: ByteArray) = trust.verify(host, chainDER)
        })
        // The automatic speed check sends nothing on a socket this does not bind to the unmetered network.
        Silodirect.setSocketBinder(object : SocketBinder {
            override fun bind(fd: Long) = PlatformObserver.bindSocket(fd.toInt())
        })
        PlatformObserver.start(context) { Silodirect.setPlatform(it) }
        started = true
    }
}
