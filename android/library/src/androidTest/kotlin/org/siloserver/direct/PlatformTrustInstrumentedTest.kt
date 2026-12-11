package org.siloserver.direct

import androidx.test.platform.app.InstrumentationRegistry
import io.github.darthshadow.shunpike.device.PlatformTrust
import org.junit.Assert.fail
import org.junit.Test
import java.security.cert.CertificateException

// PlatformTrust asks the platform's trust manager, which applies the test app's network security configuration
// (androidTest/res/xml/network_security_config.xml): the fixture CA is a trust anchor for trusted.test only. The chains come
// from the mock server's -trust-fixtures mode (examples/mockserver/trustfixtures.go): a leaf and its CA, joined as DER.
// This class calls the check directly, with the fixture chains. LiveInstrumentedTest runs the same cases, and the user-installed
// CA, through the registration and signaling connections of a real client.
class PlatformTrustInstrumentedTest {
    private val trust = PlatformTrust()

    private fun chain(name: String): ByteArray =
        InstrumentationRegistry.getInstrumentation().context.assets.open(name).use { it.readBytes() }

    private fun mustFail(what: String, block: () -> Unit) {
        try {
            block()
        } catch (expected: CertificateException) {
            return
        }
        fail("the platform trusted $what")
    }

    @Test
    fun aChainThatTheConfigurationAnchorsForTheHostIsTrusted() {
        trust.verify("trusted.test", chain("good.der"))
    }

    @Test
    fun theSameChainForAnotherHostIsRefused() {
        mustFail("a chain whose anchor is configured for another host") { trust.verify("untrusted.test", chain("good.der")) }
    }

    @Test
    fun aChainFromACAOutsideTheConfigurationIsRefused() {
        mustFail("a chain from a CA the configuration does not name") { trust.verify("trusted.test", chain("otherca.der")) }
    }

    @Test
    fun anExpiredLeafIsRefused() {
        mustFail("an expired certificate") { trust.verify("trusted.test", chain("expired.der")) }
    }

    @Test
    fun anEmptyHostAnEmptyChainAndGarbageAreRefused() {
        mustFail("an empty host") { trust.verify("", chain("good.der")) }
        mustFail("an empty chain") { trust.verify("trusted.test", ByteArray(0)) }
        mustFail("garbage") { trust.verify("trusted.test", ByteArray(64) { 7 }) }
    }
}
