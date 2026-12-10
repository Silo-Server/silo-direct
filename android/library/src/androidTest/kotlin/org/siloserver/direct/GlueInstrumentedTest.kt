package org.siloserver.direct

import android.content.Context
import android.content.pm.PackageManager
import android.os.ParcelFileDescriptor
import android.os.PowerManager
import android.os.SystemClock
import androidx.test.platform.app.InstrumentationRegistry
import io.github.darthshadow.shunpike.device.NodeKeyStore
import io.github.darthshadow.shunpike.device.NodeKeyStoreException
import io.github.darthshadow.shunpike.device.PlatformObserver
import org.json.JSONObject
import org.junit.After
import org.junit.Assume.assumeTrue
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test
import java.io.File
import java.io.IOException
import java.security.KeyStore
import java.security.MessageDigest
import java.util.UUID
import java.util.concurrent.CopyOnWriteArrayList
import javax.crypto.SecretKey

// These tests run the shunpike glue on a real device or emulator: the Android Keystore and the platform's network and
// power services are what they check, so no fake could stand in for them.

private val context: Context get() = InstrumentationRegistry.getInstrumentation().targetContext

private fun sha256Hex(text: String) = MessageDigest.getInstance("SHA-256").digest(text.toByteArray()).joinToString("") { "%02x".format(it) }

class NodeKeyStoreInstrumentedTest {
    private val name = "test-" + UUID.randomUUID()
    private val key = ByteArray(32) { it.toByte() }

    @After
    fun clean() {
        File(context.noBackupFilesDir, "shunpike-node-key-${sha256Hex(name)}.bin").delete()
        runCatching { KeyStore.getInstance("AndroidKeyStore").apply { load(null) }.deleteEntry("shunpike-node-key.${sha256Hex(name)}") }
    }

    @Test
    fun saveThenLoadReturnsTheKeyAndAnotherNameNeverSharesIt() {
        val store = NodeKeyStore(context, name)
        assertNull(store.load())
        store.save(key)
        assertArrayEquals(key, store.load())
        assertArrayEquals(key, NodeKeyStore(context, name).load())
        assertNull(NodeKeyStore(context, "$name-other").load())
    }

    @Test
    fun theStorageKeyIsAnyOneToThousandAndTwentyFourBytes() {
        NodeKeyStore(context, "é".repeat(512)) // 1024 bytes
        for (bad in listOf("", "a".repeat(1025), "é".repeat(513))) {
            try {
                NodeKeyStore(context, bad)
                fail("accepted a storage key of ${bad.toByteArray().size} bytes")
            } catch (expected: IllegalArgumentException) {
            }
        }
    }

    @Test
    fun aLostKeystoreKeyIsPermanentLossSoLoadReturnsNullAndSaveMakesANewKey() {
        val store = NodeKeyStore(context, name)
        store.save(key)
        KeyStore.getInstance("AndroidKeyStore").apply { load(null) }.deleteEntry("shunpike-node-key.${sha256Hex(name)}")
        assertNull(store.load())
        val fresh = ByteArray(32) { (it + 1).toByte() }
        store.save(fresh)
        assertArrayEquals(fresh, store.load())
    }

    @Test
    fun aTransientKeystoreErrorThrowsAndLeavesTheFileAlone() {
        NodeKeyStore(context, name).save(key)
        val file = File(context.noBackupFilesDir, "shunpike-node-key-${sha256Hex(name)}.bin")
        val before = file.readBytes()
        val flaky = object : NodeKeyStore.KeyAccess {
            override fun existing(): SecretKey? = throw IOException("the Keystore is busy")
            override fun create(): SecretKey = throw IOException("the Keystore is busy")
        }
        try {
            NodeKeyStore(file, flaky).load()
            fail("a transient error returned instead of throwing")
        } catch (expected: NodeKeyStoreException) {
        }
        assertArrayEquals(before, file.readBytes())
        // The real store still finds the key once the error has passed.
        assertArrayEquals(key, NodeKeyStore(context, name).load())
    }

    @Test
    fun aFileCopiedOverAnotherStoresFailsToDecryptAndCountsAsLost() {
        val a = NodeKeyStore(context, name)
        a.save(key)
        val other = "$name-other"
        val b = NodeKeyStore(context, other)
        b.save(ByteArray(32) { 9 })
        val fileA = File(context.noBackupFilesDir, "shunpike-node-key-${sha256Hex(name)}.bin")
        val fileB = File(context.noBackupFilesDir, "shunpike-node-key-${sha256Hex(other)}.bin")
        try {
            fileA.copyTo(fileB, overwrite = true)
            // The file name is the ciphertext's associated data, and the Keystore alias differs: store B cannot open A's file.
            assertNull(b.load())
        } finally {
            fileB.delete()
            runCatching { KeyStore.getInstance("AndroidKeyStore").apply { load(null) }.deleteEntry("shunpike-node-key.${sha256Hex(other)}") }
        }
    }
}

class PlatformObserverInstrumentedTest {
    private val states = CopyOnWriteArrayList<JSONObject>()

    @After
    fun stop() {
        PlatformObserver.stop()
        shell("settings put global low_power 0")
        shell("dumpsys battery reset")
    }

    private fun shell(command: String): String =
        // Reading to the end waits for the command to finish.
        ParcelFileDescriptor.AutoCloseInputStream(InstrumentationRegistry.getInstrumentation().uiAutomation.executeShellCommand(command)).use { String(it.readBytes()) }

    private fun waitFor(what: String, seconds: Int = 20, extra: () -> String = { "" }, check: () -> Boolean) {
        val until = SystemClock.elapsedRealtime() + seconds * 1000L
        while (SystemClock.elapsedRealtime() < until) {
            if (check()) return
            Thread.sleep(100)
        }
        fail("no state with $what within $seconds s; states seen: $states ${extra()}")
    }

    private fun hasWifiInterface(state: JSONObject): Boolean {
        val interfaces = state.getJSONArray("interfaces")
        return (0 until interfaces.length()).any { interfaces.getJSONObject(it).getString("name").startsWith("wlan") }
    }

    // A system image's networks come up some seconds after the boot completes, each one a route change. Wait until none has
    // changed for three seconds, so a later change is the test's own.
    private fun settle() {
        repeat(10) {
            val epoch = states.last().getLong("route_epoch")
            Thread.sleep(3000)
            if (states.last().getLong("route_epoch") == epoch) return
        }
        fail("the network did not settle in 30 s; states seen: $states")
    }

    @Test
    fun theFirstStateIsPushedAtOnceAndCarriesTheInterfaces() {
        PlatformObserver.start(context) { states.add(JSONObject(it)) }
        assertTrue("no state pushed by start", states.isNotEmpty())
        val first = states.first()
        assertTrue(first.getLong("route_epoch") >= 1)
        assertTrue(first.getBoolean("foreground"))
        assertFalse(first.getBoolean("background_media"))
        assertTrue("no interfaces in $first", first.getJSONArray("interfaces").length() > 0)
    }

    @Test
    fun reportNetworkChangeRaisesTheEpochWithoutAnInterfaceChange() {
        PlatformObserver.start(context) { states.add(JSONObject(it)) }
        settle()
        val before = states.last().getLong("route_epoch")
        PlatformObserver.reportNetworkChange()
        waitFor("a higher epoch") { states.last().getLong("route_epoch") > before }
    }

    // A phone that leaves Wi-Fi for cellular changes its default route. The device core needs that as a new route_epoch: it is
    // the signal that makes each engine rebind (the rebind itself is the core's own test). This checks the input on a real
    // platform: with Wi-Fi off, the interface list changes and the epoch rises.
    //
    // The API 24 system image has no Wi-Fi: its only network is eth0, so there is no Wi-Fi to leave. The test then does not run
    // and says why (scripts/run-android-tests.sh lists it as skipped on that API and shows the image's features); API 36 runs it.
    @Test
    fun leavingWifiRaisesTheEpochAndChangesTheInterfaces() {
        assumeTrue(
            "this system image has no Wi-Fi (android.hardware.wifi is not among its features), so leaving Wi-Fi cannot be driven",
            context.packageManager.hasSystemFeature(PackageManager.FEATURE_WIFI),
        )
        PlatformObserver.start(context) { states.add(JSONObject(it)) }
        waitFor("a Wi-Fi interface", seconds = 90) { hasWifiInterface(states.last()) }
        settle()
        val before = states.last()
        shell("svc wifi disable")
        try {
            waitFor("a higher epoch after Wi-Fi went off") { states.last().getLong("route_epoch") > before.getLong("route_epoch") }
            assertTrue(
                "the interfaces did not change: ${before.getJSONArray("interfaces")} then ${states.last().getJSONArray("interfaces")}",
                before.getJSONArray("interfaces").toString() != states.last().getJSONArray("interfaces").toString() ||
                    before.optString("default_route_interface") != states.last().optString("default_route_interface"),
            )
        } finally {
            shell("svc wifi enable")
        }
    }

    // Battery Saver turns on only while the device is unplugged, and the emulator reports AC power. The test unplugs it first, as
    // Android's power-testing guide does (https://developer.android.com/topic/performance/power/test-power); stop() undoes both.
    @Test
    fun batterySaverRaisesLowPowerAndLoweringItClearsIt() {
        PlatformObserver.start(context) { states.add(JSONObject(it)) }
        assertFalse(states.last().getBoolean("low_power"))
        val power = {
            "low_power setting=${shell("settings get global low_power").trim()}; " +
                shell("dumpsys battery").lines().filter { it.contains("powered") || it.contains("status") }.joinToString(",") { it.trim() } +
                "; " + shell("dumpsys power").lines().filter { it.contains("mLowPowerModeEnabled") || it.contains("mIsPowered") || it.contains("Battery Saver") }.joinToString(",") { it.trim() }
        }
        // The unplug reaches the power services asynchronously, and the Battery Saver state machine drops a `low_power 1` write
        // that arrives while it still thinks the device is plugged in: the setting then stays 1, nothing re-reads it and Battery
        // Saver stays off (run 13 showed exactly that: setting 1, unplugged, Battery Saver OFF). So wait for the unplug to be
        // seen, and write the setting again (0, then 1: the state machine acts on a change) until the OS itself reports Battery
        // Saver ON. The observer's reading of that switch is what the test then checks.
        shell("dumpsys battery unplug")
        waitFor("the power service to see the unplug", extra = power) { !shell("dumpsys power").contains("mIsPowered=true") }
        val powerManager = context.getSystemService(Context.POWER_SERVICE) as PowerManager
        val batterySaverOn = { powerManager.isPowerSaveMode }
        var on = false
        for (attempt in 1..5) {
            shell("settings put global low_power 0")
            shell("settings put global low_power 1")
            val until = SystemClock.elapsedRealtime() + 4000
            while (SystemClock.elapsedRealtime() < until && !on) {
                on = batterySaverOn()
                if (!on) Thread.sleep(200)
            }
            if (on) break
        }
        assertTrue("the OS never turned Battery Saver on after the setting was written five times; ${power()}", on)
        waitFor("low_power true", extra = power) { states.last().getBoolean("low_power") }
        shell("settings put global low_power 0")
        waitFor("low_power false", extra = power) { !states.last().getBoolean("low_power") }
        assertEquals(true, states.last().getBoolean("foreground"))
    }
}
