package org.siloserver.direct

import android.content.Context
import io.github.darthshadow.shunpike.device.PlatformObserver
import io.github.darthshadow.shunpike.device.PlatformTrust
import silodirect.Silodirect
import silodirect.TrustVerifier

// The engine's platform state is process-wide: one trust verifier and one network observer serve every client.
internal object ProcessSetup {
    private var started = false

    /** Installs the platform trust check and starts the observer, once per process. Call before any client starts. */
    @Synchronized
    fun ensure(context: Context) {
        if (started) return
        val trust = PlatformTrust()
        Silodirect.setTrustVerifier(object : TrustVerifier {
            override fun verify(host: String, chainDER: ByteArray) = trust.verify(host, chainDER)
        })
        PlatformObserver.start(context) { Silodirect.setPlatform(it) }
        started = true
    }
}
