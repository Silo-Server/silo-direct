package org.siloserver.direct

import org.json.JSONObject
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertTrue
import org.junit.Test
import silodirect.Silodirect
import java.io.ByteArrayInputStream
import java.security.KeyStore
import java.security.cert.CertificateFactory

// Row 16 (the platform decides trust on both TLS legs) and row 8 (a network switch rebinds each engine once), through the real
// client, the real engine and a mock host. Each test starts clients of its own: a device ID that the mock has not seen.

class LiveTrustInstrumentedTest {
    private val lab = MockLab()
    private val clients = mutableListOf<SiloDirectClient>()

    @After
    fun close() {
        clients.forEach { it.close() }
        lab.setMode("good", "good")
    }

    private fun client(device: String) = lab.enrolledClient(device).also { clients.add(it) }

    @Test
    fun aCertificateThatTheConfigurationAnchorsIsTrustedOnBothLegs() {
        lab.setMode("good", "good")
        val before = lab.seen().refused
        val device = lab.newDevice("trust-good")
        client(device)
        val seen = waitFor("$device to register and open the signaling socket", 30) { lab.seen().takeIf { device in it.registered && device in it.signaled } }
        assertEquals("the client refused a handshake that the configuration trusts", before["coord"] ?: 0, seen.refused["coord"] ?: 0)
        assertEquals("the client refused a handshake that the configuration trusts", before["signal"] ?: 0, seen.refused["signal"] ?: 0)
    }

    @Test
    fun theUserInstalledCaReallyIsInTheUserStore() {
        // The control for the userca cases below: without it a failure there could come from the install, not from the trust rules.
        val pem = context.assets.open("userca.pem").use { it.readBytes() }
        val cert = CertificateFactory.getInstance("X.509").generateCertificate(ByteArrayInputStream(pem))
        val alias = KeyStore.getInstance("AndroidCAStore").apply { load(null) }.getCertificateAlias(cert)
        assertNotNull("the user CA is not in the store; scripts/run-android-tests.sh installs it", alias)
        assertTrue("the alias $alias is not a user certificate's", alias!!.startsWith("user:"))
    }

    // Coordination leg: the registration is never made, and the mock saw the client end the handshake.
    private fun coordinationRefuses(mode: String) {
        lab.setMode(mode, "good")
        val before = lab.seen().refused["coord"] ?: 0
        val device = lab.newDevice("coord-$mode")
        client(device)
        waitFor("the client to refuse the $mode certificate on the coordination leg", 30) { lab.seen().takeIf { (it.refused["coord"] ?: 0) > before } }
        val seen = lab.seen()
        assertFalse("$device registered over a $mode certificate", device in seen.registered)
        assertFalse("$device opened signaling after a refused registration", device in seen.signaled)
    }

    // Signaling leg: the registration is made over a trusted certificate, the signaling socket is never opened.
    private fun signalingRefuses(mode: String) {
        lab.setMode("good", mode)
        val before = lab.seen().refused["signal"] ?: 0
        val device = lab.newDevice("signal-$mode")
        client(device)
        waitFor("the client to refuse the $mode certificate on the signaling leg", 30) { lab.seen().takeIf { (it.refused["signal"] ?: 0) > before } }
        val seen = lab.seen()
        assertTrue("$device did not register over the trusted coordination leg", device in seen.registered)
        assertFalse("$device opened the signaling socket over a $mode certificate", device in seen.signaled)
    }

    @Test fun coordinationRefusesAWrongHost() = coordinationRefuses("wronghost")

    @Test fun coordinationRefusesAnExpiredCertificate() = coordinationRefuses("expired")

    @Test fun coordinationRefusesACaTheConfigurationDoesNotName() = coordinationRefuses("otherca")

    @Test fun coordinationRefusesAUserInstalledCa() = coordinationRefuses("userca")

    @Test fun signalingRefusesAWrongHost() = signalingRefuses("wronghost")

    @Test fun signalingRefusesAnExpiredCertificate() = signalingRefuses("expired")

    @Test fun signalingRefusesACaTheConfigurationDoesNotName() = signalingRefuses("otherca")

    @Test fun signalingRefusesAUserInstalledCa() = signalingRefuses("userca")
}

class RebindInstrumentedTest {
    private val lab = MockLab()
    private val clients = mutableListOf<SiloDirectClient>()
    private val log = GoLog()

    @After
    fun close() {
        clients.forEach { it.close() }
        log.close()
    }

    // The platform state as the glue pushes it: one interface that is the default route.
    private fun platform(epoch: Long, name: String, address: String) = JSONObject()
        .put("low_power", false)
        .put("foreground", true)
        .put("background_media", false)
        .put("route_epoch", epoch)
        .put("default_route_interface", name)
        .put(
            "interfaces",
            org.json.JSONArray().put(
                JSONObject().put("name", name).put("index", 90).put("mtu", 1400).put("up", true).put("addrs", org.json.JSONArray().put(address)),
            ),
        )
        .toString()

    private fun rebinds(device: String, through: String? = null) =
        log.lines.count { it.contains("Rebind; defIf=") && it.contains("device=$device") && (through == null || it.contains(through)) }

    // The engine reads a network switch from the platform state, so the switch is the state that a phone pushes when it leaves
    // Wi-Fi for cellular: a new default route interface with its own address and a new epoch. The two clients are two engines in
    // one process; the debug log names the device on every line, so each engine's rebinds are counted apart.
    @Test
    fun aWifiToCellularSwitchRebindsEachEngineOnce() {
        lab.setMode("good", "good")
        val a = lab.newDevice("rebind-a")
        val b = lab.newDevice("rebind-b")
        for (device in listOf(a, b)) {
            val client = lab.enrolledClient(device, debug = true).also { clients.add(it) }
            waitFor("the engine of $device to be active", 30) { client.status().takeIf { it.engine == "active" } }
        }
        val epoch = System.currentTimeMillis()
        Silodirect.setPlatform(platform(epoch, "wlan0", "192.168.50.20/24"))
        Thread.sleep(4000) // the move from the emulator's own network to Wi-Fi may rebind once; the switch is counted from here
        val beforeA = rebinds(a)
        val beforeB = rebinds(b)

        Silodirect.setPlatform(platform(epoch + 1, "rmnet_data0", "100.70.1.2/30"))
        waitFor("each engine to rebind onto rmnet_data0", 20) { true.takeIf { rebinds(a, "rmnet_data0") >= 1 && rebinds(b, "rmnet_data0") >= 1 } }
        Thread.sleep(4000) // a second rebind of either engine would show up here
        assertEquals("engine $a rebinds for one switch", beforeA + 1, rebinds(a))
        assertEquals("engine $b rebinds for one switch", beforeB + 1, rebinds(b))
    }
}
