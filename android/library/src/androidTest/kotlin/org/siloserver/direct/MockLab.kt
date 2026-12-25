package org.siloserver.direct

import android.content.Context
import android.os.SystemClock
import androidx.test.platform.app.InstrumentationRegistry
import org.json.JSONArray
import kotlinx.coroutines.runBlocking
import org.json.JSONObject
import silodirect.Silodirect
import java.net.HttpURLConnection
import java.net.URL
import java.util.UUID
import java.util.concurrent.CopyOnWriteArrayList

// The live checks run the bundle against examples/mockserver on the machine that runs the emulator (scripts/run-android-tests.sh
// starts it with -lab). The mock is the host side of Direct: a coordination service, a signaling region and a host engine behind
// the origin's routes, and two extra TLS listeners whose certificate each test picks (examples/mockserver/lab.go). The test app's
// network security config trusts the mock's CA for 10.0.2.2, the emulator's name for that machine.

internal val context: Context get() = InstrumentationRegistry.getInstrumentation().targetContext

internal class MockLab {
    private val info: JSONObject = context.assets.open("mock.json").use { JSONObject(String(it.readBytes())) }
    private val token = info.getString("token")
    val port = info.getInt("port")
    val base = "https://10.0.2.2:$port"
    val coordPort = port + 10
    val signalPort = port + 11

    /**
     * What the mock saw: who registered, who opened the signaling socket, the TLS handshakes each listener saw refused, and
     * the speed check requests that carried an enrollment ticket.
     */
    class Seen(val registered: Set<String>, val signaled: Set<String>, val refused: Map<String, Int>, val speedChecks: Int)

    private fun request(method: String, path: String, device: String, body: String? = null): String {
        val connection = URL(base + path).openConnection() as HttpURLConnection
        try {
            connection.requestMethod = method
            connection.connectTimeout = 10_000
            connection.readTimeout = 30_000
            connection.setRequestProperty("Authorization", "Bearer $token")
            connection.setRequestProperty("X-Silo-Device-Id", device)
            if (body != null) {
                connection.doOutput = true
                connection.setRequestProperty("Content-Type", "application/json")
                connection.outputStream.use { it.write(body.toByteArray()) }
            }
            check(connection.responseCode in 200..299) { "$method $path answered ${connection.responseCode}" }
            return connection.inputStream.bufferedReader().readText()
        } finally {
            connection.disconnect()
        }
    }

    fun seen(): Seen {
        val json = JSONObject(request("GET", "/mock/seen", "test"))
        fun strings(a: JSONArray) = (0 until a.length()).map { a.getString(it) }.toSet()
        val refused = json.getJSONObject("refused")
        return Seen(strings(json.getJSONArray("registered")), strings(json.getJSONArray("signaled")), refused.keys().asSequence().associateWith { refused.getInt(it) }, json.getInt("speed_checks"))
    }

    /** Picks the certificate each lab listener presents: good, wronghost, expired, otherca or userca. */
    fun setMode(coord: String, signal: String) {
        request("POST", "/mock/mode", "test", JSONObject().put("coord", coord).put("signal", signal).toString())
    }

    fun newDevice(prefix: String) = "$prefix-" + UUID.randomUUID().toString().take(8)

    /** The media authorization of the mock's one account. */
    fun authorization() = MediaAuthorization(token)

    /** The server's playback plan for a start with the direct transport; [slow] asks for the item that the mock serves slowly. */
    fun directPlan(device: String, slow: Boolean = false): String {
        val item = info.getString("item") + if (slow) "-slow" else ""
        val start = JSONObject(request("POST", "/api/v2/playback/start", device, JSONObject().put("item_id", item).put("media_transport", "direct").toString()))
        return start.getJSONObject("playback_plan").toString()
    }

    /**
     * A client that has done what an app does before the engine can register: the capability document (with the coordination
     * leg on the lab's own listener), the connection path, the intent, and the enrollment. Close it when the test ends.
     */
    fun enrolledClient(device: String, debug: Boolean = false, path: ConnectionPath = ConnectionPath.AUTOMATIC): SiloDirectClient {
        val doc = JSONObject(request("GET", "/api/v2/capabilities/direct-connections", device))
        doc.put("coordination_url", "https://10.0.2.2:$coordPort/coordination")
        val client = runBlocking { SiloDirectClient.create(context, base, device, "$base|$device", debug) { config -> Silodirect.new_(config) } }
        try {
            runBlocking { client.setCapability(doc.toString()) }
            client.setConnectionPath(path)
            client.noteIntent(Intent.PLAY)
            val enroll = waitFor("an enroll action for $device", 15) { client.status().actions.filterIsInstance<Action.Enroll>().firstOrNull() }
            val answer = JSONObject(request("POST", "/api/v2/direct-connections/enrollment", device, JSONObject().put("node_key", enroll.nodeKey).put("connection_path", enroll.connectionPath.wire).toString()))
            client.setTicket(enroll.enrollId, answer.getString("ticket"), System.currentTimeMillis() + 3_600_000)
        } catch (e: Throwable) {
            runBlocking { client.close() }
            throw e
        }
        return client
    }
}

/** Polls [read] every 200 ms until it returns a value, and fails with [what] after [seconds]. */
internal fun <T : Any> waitFor(what: String, seconds: Int, read: () -> T?): T {
    val until = SystemClock.elapsedRealtime() + seconds * 1000L
    while (SystemClock.elapsedRealtime() < until) {
        read()?.let { return it }
        Thread.sleep(200)
    }
    throw AssertionError("no $what within $seconds s")
}

/**
 * Reads the Go side's log (logcat tag GoLog) while the test runs: logcat's own buffer is small and the debug log is large.
 *
 * The Go core logs from this process, so its own logcat shows it with no permission. `logcat` is a plain child process of the test
 * app, ended by [close]: a streaming command started through UiAutomation would stay alive until the instrumentation finishes,
 * and an instrumentation that ends with it open can crash in `UiAutomation.disconnect` (DeadObjectException) on API 24.
 */
internal class GoLog : AutoCloseable {
    val lines = CopyOnWriteArrayList<String>()
    private val process: Process = ProcessBuilder("logcat", "-v", "raw", "-s", "GoLog:D").redirectErrorStream(true).start()
    private val reader = Thread {
        runCatching { process.inputStream.bufferedReader().forEachLine { lines.add(it) } }
    }.apply {
        isDaemon = true
        start()
    }

    override fun close() {
        process.destroy()
        reader.join(2000)
    }
}
