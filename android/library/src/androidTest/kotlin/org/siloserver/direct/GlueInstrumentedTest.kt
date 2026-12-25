package org.siloserver.direct

import android.content.Context
import android.content.pm.PackageManager
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.os.ParcelFileDescriptor
import android.os.PowerManager
import android.os.SystemClock
import android.security.keystore.KeyPermanentlyInvalidatedException
import androidx.test.platform.app.InstrumentationRegistry
import io.github.darthshadow.shunpike.device.NodeKeyStore
import io.github.darthshadow.shunpike.device.NodeKeyStoreException
import io.github.darthshadow.shunpike.device.PlatformObserver
import org.json.JSONException
import org.json.JSONObject
import org.junit.After
import org.junit.Before
import org.junit.Assume.assumeTrue
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test
import java.io.File
import java.io.IOException
import java.security.KeyStore
import java.security.MessageDigest
import java.security.UnrecoverableKeyException
import java.util.UUID
import java.util.concurrent.CopyOnWriteArrayList
import kotlin.coroutines.cancellation.CancellationException
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import kotlin.concurrent.thread
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import silodirect.Silodirect

// These tests run the shunpike glue on a real device or emulator: the Android Keystore and the platform's network and
// power services are what they check, so no fake could stand in for them.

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

    // Android's Keystore reports a transient service error from getKey as an UnrecoverableKeyException whose cause is the
    // KeyStoreException, and answers containsAlias with false for it. Neither means the key is gone.
    private class FakeKeys(private val failure: Throwable) : NodeKeyStore.KeyAccess {
        var creates = 0
        override fun existing(): SecretKey? = throw failure
        override fun create(): SecretKey {
            creates++
            return KeyGenerator.getInstance("AES").apply { init(256) }.generateKey()
        }
    }

    private fun transientFailure() = UnrecoverableKeyException("Failed to obtain information about key").apply { initCause(IOException("SYSTEM_ERROR")) }

    private fun invalidated() = UnrecoverableKeyException("Failed to obtain information about key").apply { initCause(KeyPermanentlyInvalidatedException("invalidated")) }

    @Test
    fun anUnrecoverableKeyExceptionWithATransientCauseFailsLoadAndLeavesTheFileAlone() {
        NodeKeyStore(context, name).save(key)
        val file = File(context.noBackupFilesDir, "shunpike-node-key-${sha256Hex(name)}.bin")
        val before = file.readBytes()
        try {
            NodeKeyStore(file, FakeKeys(transientFailure())).load()
            fail("a transient Keystore error returned instead of throwing")
        } catch (expected: NodeKeyStoreException) {
        }
        assertArrayEquals(before, file.readBytes())
        assertArrayEquals(key, NodeKeyStore(context, name).load())
    }

    @Test
    fun anUnrecoverableKeyExceptionWithATransientCauseFailsSaveWithoutMakingAKey() {
        NodeKeyStore(context, name).save(key)
        val file = File(context.noBackupFilesDir, "shunpike-node-key-${sha256Hex(name)}.bin")
        val before = file.readBytes()
        val keys = FakeKeys(transientFailure())
        try {
            NodeKeyStore(file, keys).save(ByteArray(32) { 5 })
            fail("a transient Keystore error did not fail the save")
        } catch (expected: NodeKeyStoreException) {
        }
        assertEquals("a Keystore key was replaced on a transient error", 0, keys.creates)
        assertArrayEquals(before, file.readBytes())
        assertArrayEquals(key, NodeKeyStore(context, name).load())
    }

    @Test
    fun anUnrecoverableKeyExceptionCausedByInvalidationIsPermanentLoss() {
        NodeKeyStore(context, name).save(key)
        val file = File(context.noBackupFilesDir, "shunpike-node-key-${sha256Hex(name)}.bin")
        assertNull(NodeKeyStore(file, FakeKeys(invalidated())).load())
        val keys = FakeKeys(invalidated())
        NodeKeyStore(file, keys).save(ByteArray(32) { 6 })
        assertEquals("an invalidated key was not made again", 1, keys.creates)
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

    // The observer is process-wide and keeps the first sink: a client that an earlier test class made has started it with the
    // client's sink, and these tests would then read an empty list. Start from no observer.
    @Before
    fun startWithNoObserver() {
        PlatformObserver.stop()
    }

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

    // The last state says about the default network what Android says, once the callbacks are in.
    private fun assertAgreesWithAndroid(moment: String) {
        settle()
        val connectivity = context.getSystemService(ConnectivityManager::class.java)
        val network = connectivity.activeNetwork!!
        val metered = connectivity.restrictBackgroundStatus == ConnectivityManager.RESTRICT_BACKGROUND_STATUS_ENABLED ||
            !connectivity.getNetworkCapabilities(network)!!.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED)
        val name = connectivity.getLinkProperties(network)!!.interfaceName
        val state = states.last()
        assertEquals("the cost $moment; states seen: $states", if (metered) "metered" else "unmetered", state.getString("network_cost"))
        assertEquals("the default route $moment; states seen: $states", name, state.getString("default_route_interface"))
        val interfaces = state.getJSONArray("interfaces")
        assertTrue("$name is not listed $moment: $state", (0 until interfaces.length()).any { interfaces.getJSONObject(it).getString("name") == name })
    }

    // The state is all the engine knows of the network: it agrees with Android at start, and for a network that connects
    // afterwards. Android before 8.0 sends a new network's capabilities and link properties only when they next change.
    @Test
    fun theStateAgreesWithAndroidAtStartAndForANetworkThatConnectsAgain() {
        PlatformObserver.start(context) { states.add(JSONObject(it)) }
        assertTrue("no state pushed by start", states.isNotEmpty())
        val first = states.first()
        assertTrue(first.getLong("route_epoch") >= 1)
        assertTrue(first.getBoolean("foreground"))
        assertFalse("the platform state names a background claim, which each client holds now: $first", first.has("background_media"))
        assertTrue("no interfaces in $first", first.getJSONArray("interfaces").length() > 0)
        assertAgreesWithAndroid("after start")

        // The default network's transport goes off and on again, so a network connects while the observer runs.
        val connectivity = context.getSystemService(ConnectivityManager::class.java)
        val before = connectivity.activeNetwork
        val wifi = connectivity.getNetworkCapabilities(before)!!.hasTransport(NetworkCapabilities.TRANSPORT_WIFI)
        val transport = if (wifi) NetworkCapabilities.TRANSPORT_WIFI else NetworkCapabilities.TRANSPORT_CELLULAR
        val service = if (wifi) "wifi" else "data"
        shell("svc $service disable")
        try {
            waitFor("the default network gone") { connectivity.activeNetwork != before }
        } finally {
            shell("svc $service enable")
        }
        waitFor("the default network back", seconds = 90) {
            connectivity.getNetworkCapabilities(connectivity.activeNetwork)?.hasTransport(transport) == true
        }
        assertAgreesWithAndroid("after the network connected again")
    }

    @Test
    fun reportNetworkChangeRaisesTheEpochWithoutAnInterfaceChange() {
        PlatformObserver.start(context) { states.add(JSONObject(it)) }
        settle()
        val before = states.last().getLong("route_epoch")
        PlatformObserver.reportNetworkChange()
        waitFor("a higher epoch") { states.last().getLong("route_epoch") > before }
    }

    // The sink is the engine's platform state: an older epoch that arrives after a newer one would put the engine back on a
    // network it has left. Four threads report changes at once, and each state must reach the sink after every older one, with no
    // epoch missing. The system may push a state of its own meanwhile (a network callback, a Battery Saver change), so the count
    // is a floor and the epochs must form one unbroken run: a lost push would leave a gap.
    @Test
    fun concurrentChangesReachTheSinkInEpochOrder() {
        PlatformObserver.start(context) { states.add(JSONObject(it)) }
        settle()
        val first = states.size
        val workers = List(4) { thread { repeat(500) { PlatformObserver.reportNetworkChange() } } }
        workers.forEach { it.join() }
        val epochs = states.drop(first).map { it.getLong("route_epoch") }
        assertTrue("every report pushes a state: ${epochs.size} states for 2000 reports", epochs.size >= 2000)
        assertEquals("a state arrived after a newer one", epochs.sorted(), epochs)
        val distinct = epochs.distinct()
        assertEquals("an epoch never reached the sink", (distinct.first()..distinct.last()).toList(), distinct)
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

class ClientConstructionInstrumentedTest {
    private val name = "test-" + UUID.randomUUID()
    private val dir: File get() = context.noBackupFilesDir

    @After
    fun clean() {
        dir.setWritable(true)
        File(dir, "shunpike-node-key-${sha256Hex(name)}.bin").delete()
        runCatching { KeyStore.getInstance("AndroidKeyStore").apply { load(null) }.deleteEntry("shunpike-node-key.${sha256Hex(name)}") }
    }

    // status() still answers after close(), so it cannot tell. waitChange(0) reports the current generation of an open client at
    // once and fails with the code "closed" for a closed one.
    private fun isOpen(go: silodirect.Client) = try {
        go.waitChange(0)
        true
    } catch (e: Exception) {
        false
    }

    // A first launch has no stored key, so the first Keystore and file call is the save after the Go client exists. When it fails
    // the constructor throws and nothing holds the client: it must be closed, or it keeps running for the life of the process.
    @Test
    fun aFirstKeySaveThatFailsClosesTheGoClient() {
        var started: silodirect.Client? = null
        val control = runBlocking { SiloDirectClient.create(context, "https://media.example.test", "test-device", "$name-control", false) { config -> Silodirect.new_(config).also { started = it } } }
        try {
            assertTrue("the control: a constructed client is not open", isOpen(started!!))
        } finally {
            runBlocking { control.close() }
            File(dir, "shunpike-node-key-${sha256Hex("$name-control")}.bin").delete()
            runCatching { KeyStore.getInstance("AndroidKeyStore").apply { load(null) }.deleteEntry("shunpike-node-key.${sha256Hex("$name-control")}") }
        }

        started = null
        assertTrue("the app's no-backup folder cannot be made read-only here", dir.setWritable(false))
        try {
            runBlocking { SiloDirectClient.create(context, "https://media.example.test", "test-device", name, false) { config -> Silodirect.new_(config).also { started = it } } }
            fail("the constructor returned although the key could not be saved")
        } catch (expected: SiloDirectException) {
            assertEquals(ErrorCode.INTERNAL, expected.code)
        } finally {
            dir.setWritable(true)
        }
        assertNotNull("no Go client was made before the save failed", started)
        assertFalse("the Go client of a constructor that threw is still open", isOpen(started!!))
    }
}

class LatestStatusInstrumentedTest {
    private fun status(generation: Long) =
        Status(generation, EngineState.OFF, PathLabel.REGULAR, MediaTransport.REGULAR, AdviceReason.EMPTY, emptyList(), false, emptyList(), false, AdviceReason.EMPTY, false)

    // The wait thread and status() read the Go status and then publish it; when the older read publishes last it must not win.
    @Test
    fun anOlderGenerationNeverReplacesANewerOne() {
        val latest = LatestStatus()
        latest.publish(status(5))
        latest.publish(status(4))
        assertEquals(5L, runBlocking { latest.statuses.first() }.generation)
        latest.publish(status(6))
        assertEquals(6L, runBlocking { latest.statuses.first() }.generation)
    }
}

class ErrorMappingInstrumentedTest {
    private val url = "https://media.example.test/stream?st=SECRET"

    // gomobile gives a Go error as an Exception whose message is the error's text.
    private fun native(text: String): Exception = Exception(text).asDirect()

    private fun direct(text: String) = native(text) as SiloDirectException

    @Test
    fun aKnownCodeKeepsItsDetail() {
        val e = direct("""{"code":"invalid_argument","detail":"the base URL is an http or https URL"}""")
        assertEquals(ErrorCode.INVALID_ARGUMENT, e.code)
        assertEquals("the base URL is an http or https URL", e.detail)
        val bare = direct("""{"code":"closed"}""")
        assertEquals(ErrorCode.CLOSED, bare.code)
        assertNull(bare.detail)
    }

    @Test
    fun anUnknownCodeKeepsTheCodeAndDropsTheDetail() {
        val e = direct("""{"code":"ticket_rejected","detail":"GET $url failed"}""")
        assertEquals(ErrorCode("ticket_rejected"), e.code)
        assertNull(e.detail)
        assertFalse("the message names the URL: ${e.message}", e.message.orEmpty().contains("SECRET"))
    }

    @Test
    fun textThatIsNotTheErrorJsonIsInternalWithNoDetailAndNoCause() {
        val texts = listOf(
            "closed", "invalid_argument: $url", "{", "[]", """{"detail":"$url"}""", """{"code":"Has Space","detail":"$url"}""",
            """{"code":"","detail":"$url"}""", """{"code":"${"a".repeat(65)}","detail":"$url"}""", """{"code":7,"detail":"$url"}""",
        )
        for (text in texts) {
            val e = direct(text)
            assertEquals("$text became ${e.code}", ErrorCode.INTERNAL, e.code)
            assertNull(text, e.detail)
            assertNull("$text kept a cause", e.cause)
        }
        assertEquals(ErrorCode.INTERNAL, (Exception(null as String?).asDirect() as SiloDirectException).code)
    }

    // A JSONException's message can quote the text it failed on, which can be a URL. It is never kept as a detail or a cause.
    @Test
    fun aJsonExceptionIsInternalWithNoDetailAndNoCause() {
        val failures = listOf(
            JSONException("Value $url of type java.lang.String cannot be converted to JSONObject").asDirect(),
            runCatching { parseStatus(url) }.exceptionOrNull()!!,
            runCatching { parsePlanRoute(url) }.exceptionOrNull()!!,
            runCatching { parseProbeRoute(url) }.exceptionOrNull()!!,
        )
        for (failure in failures) {
            val e = failure as SiloDirectException
            assertEquals(ErrorCode.INTERNAL, e.code)
            assertNull(e.detail)
            assertNull(e.cause)
            assertFalse("the trace names the URL: ${e.stackTraceToString()}", e.stackTraceToString().contains("SECRET"))
        }
    }

    @Test
    fun aCancelledNativeErrorIsACancellationException() {
        assertTrue(native("""{"code":"cancelled"}""") is CancellationException)
    }
}

class ContractDecodingInstrumentedTest {
    @Test
    fun aStatusWithAValueTheLibraryHasNoNameForStillParses() {
        val status = parseStatus(
            """{"generation":3,"engine":"active","path":"quantum","advice":"regular","advice_reason":"ticket_rejected",""" +
                """"facts":["udp_slow","mystery"],"low_power":false,"actions":[]}""",
        )
        assertEquals(EngineState.ACTIVE, status.engine)
        assertEquals(PathLabel("quantum"), status.path)
        assertEquals(MediaTransport.REGULAR, status.advice)
        assertEquals(AdviceReason("ticket_rejected"), status.adviceReason)
        assertEquals(listOf(Fact.UDP_SLOW, Fact("mystery")), status.facts)
    }

    @Test
    fun aStatusWhoseAdviceIsNotAMediaTransportIsInternal() {
        val failure = runCatching {
            parseStatus("""{"generation":3,"engine":"active","path":"direct","advice":"sideways","advice_reason":"","facts":[],"low_power":false,"actions":[]}""")
        }.exceptionOrNull()
        assertEquals(ErrorCode.INTERNAL, (failure as SiloDirectException).code)
    }

    @Test
    fun eachActionCarriesTheFieldsTheContractNames() {
        val actions = parseStatus(
            """{"generation":4,"engine":"active","path":"direct","advice":"direct","advice_reason":"","facts":[],"low_power":false,"actions":[""" +
                """{"id":"a1","generation":4,"type":"enroll","enroll_id":"e1","reason":"key_rotated","node_key":"nodekey:aa","connection_path":"direct_only"},""" +
                """{"id":"a2","generation":4,"type":"refresh_capability","operation":"register","status":401},""" +
                """{"id":"a3","generation":4,"type":"replan","plan_id":"p1","media_transport":"regular","require_http11":true,"reason":"udp_slow"},""" +
                """{"id":"a4","generation":4,"type":"stop_direct_only","plan_id":"p2","reason":"path_lost"},""" +
                """{"id":"a6","generation":4,"type":"reopen_plans","plan_ids":["p1","p2"]},""" +
                """{"id":"a7","generation":4,"type":"teleport","beam":"x"}]}""",
        ).actions
        assertEquals(
            listOf(
                Action.Enroll("a1", 4, "e1", "key_rotated", "nodekey:aa", ConnectionPath.DIRECT_ONLY),
                Action.RefreshCapability("a2", 4, "register", 401),
                Action.Replan("a3", 4, "p1", MediaTransport.REGULAR, true, FailureReason.UDP_SLOW),
                Action.StopDirectOnly("a4", 4, "p2", FailureReason("path_lost")),
                Action.ReopenPlans("a6", 4, listOf("p1", "p2")),
                Action.Unknown("a7", 4, "teleport"),
            ),
            actions,
        )
    }

    @Test
    fun aReplanWithAnUnknownTransportIsInternal() {
        val failure = runCatching {
            parseStatus(
                """{"generation":1,"engine":"active","path":"direct","advice":"direct","advice_reason":"","facts":[],"low_power":false,""" +
                    """"actions":[{"id":"a","generation":1,"type":"replan","plan_id":"p","media_transport":"sideways","require_http11":false,"reason":"x"}]}""",
            )
        }.exceptionOrNull()
        assertEquals(ErrorCode.INTERNAL, (failure as SiloDirectException).code)
    }

    @Test
    fun aRouteWhoseExecutorOrTransportIsNotInTheSetIsInternal() {
        fun route(executor: String, transport: String) =
            """{"plan":{},"plan_id":"p","executor":"$executor","media_transport":"$transport","require_http11":false,"handle":"1:p"}"""
        assertEquals(PlanRoute.Executor.GATEWAY, parsePlanRoute(route("gateway", "direct")).executor)
        assertEquals(PlanRoute.Executor.APP, parsePlanRoute(route("app", "regular")).executor)
        for (bad in listOf(route("robot", "direct"), route("gateway", "sideways"), route("", "regular"))) {
            val failure = runCatching { parsePlanRoute(bad) }.exceptionOrNull()
            assertEquals(bad, ErrorCode.INTERNAL, (failure as SiloDirectException).code)
        }
    }
}
