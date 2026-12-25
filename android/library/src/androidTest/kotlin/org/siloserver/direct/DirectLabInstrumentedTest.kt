package org.siloserver.direct

import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import io.github.darthshadow.shunpike.device.PlatformObserver
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import org.json.JSONObject
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Assume.assumeTrue
import org.junit.Test
import silodirect.Silodirect
import java.net.HttpURLConnection
import java.net.URL
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicReference

// The clients' calls that wait for a Direct path, against the mock server's lab: a path that is there, a path that cannot come
// (the coordination leg presents an expired certificate, so the device never registers), and a reopen that waits for it.

class DirectLabInstrumentedTest {
    private val lab = MockLab()
    private val clients = mutableListOf<SiloDirectClient>()
    private var platform: JSONObject? = null

    @After
    fun close() {
        runBlocking { clients.forEach { it.close() } }
        lab.setMode("good", "good")
        // The app is in the foreground again, whatever a test left.
        platform?.let { Silodirect.setPlatform(it.put("foreground", true).toString()) }
    }

    private fun client(device: String, path: ConnectionPath) = lab.enrolledClient(device, path = path).also { clients.add(it) }

    private fun directPath(client: SiloDirectClient) = waitFor("a direct path", 30) { client.status().takeIf { it.path == PathLabel.DIRECT } }

    // Opens [plan], and tries again when the path is not ready at that moment (plan_not_runnable): an app that is told the plan cannot
    // run waits for a path and opens it again.
    private fun openWhenRunnable(client: SiloDirectClient, plan: String): PlanRoute {
        var failure: SiloDirectException? = null
        repeat(5) {
            try {
                return runBlocking { client.openPlan(plan, lab.authorization()) }
            } catch (e: SiloDirectException) {
                if (e.code != ErrorCode.PLAN_NOT_RUNNABLE) throw e
                failure = e
                directPath(client)
            }
        }
        throw failure!!
    }

    @Test
    fun aStrictClientWithAPathIsToldDirect() {
        lab.setMode("good", "good")
        val client = client(lab.newDevice("strict-path"), ConnectionPath.DIRECT_ONLY)
        directPath(client)
        val advice = runBlocking { client.mediaTransport() }
        assertTrue("the advice with a path is $advice", !advice.stop && advice.mediaTransport == MediaTransport.DIRECT)
    }

    // The coordination leg presents an expired certificate, so the registration is never made and the device has no path.
    @Test
    fun aStrictClientWithNoPathIsToldToStop() {
        lab.setMode("expired", "good")
        val client = client(lab.newDevice("strict-nopath"), ConnectionPath.DIRECT_ONLY)
        val advice = runBlocking { client.mediaTransport() }
        assertTrue("the advice with no path is $advice", advice.stop && advice.mediaTransport == MediaTransport.REGULAR)
    }

    // A stream that runs below what its video needs makes the bundle check the regular path. On Android the check sends nothing
    // unless its socket is bound to the unmetered network, by the binder that setup installs.
    @Test
    fun aSlowStreamOnAnUnmeteredNetworkSendsASpeedCheck() {
        // No automatic check may use a metered network, so Android's own answer decides whether one can be sent here.
        val connectivity = context.getSystemService(ConnectivityManager::class.java)
        val defaultNetwork = connectivity.getNetworkCapabilities(connectivity.activeNetwork)
        assumeTrue(
            "Android reports the default network metered, so no automatic check may use it",
            defaultNetwork?.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED) != false,
        )
        lab.setMode("good", "good")
        // The emulator's own network, as the observer reads it now: an earlier test can have left another state.
        val cost = AtomicReference<String>()
        PlatformObserver.stop()
        PlatformObserver.start(context) {
            cost.set(JSONObject(it).getString("network_cost"))
            Silodirect.setPlatform(it)
        }
        waitFor("an unmetered default network", 15) { true.takeIf { cost.get() == "unmetered" } }
        val device = lab.newDevice("slow")
        val client = client(device, ConnectionPath.AUTOMATIC)
        directPath(client)
        val before = lab.seen().speedChecks
        val route = openWhenRunnable(client, lab.directPlan(device, slow = true))
        val stream = URL(JSONObject(route.plan).getJSONObject("stream").getString("url")).openConnection() as HttpURLConnection
        try {
            stream.readTimeout = 30_000
            stream.inputStream.use { it.readBytes() }
        } finally {
            stream.disconnect()
        }
        waitFor("a speed check on the regular path", 15) { true.takeIf { lab.seen().speedChecks > before } }
        client.closePlan(route)
    }

    // The platform state as the glue reads it now: the real interfaces under a fixed epoch, with the app in the foreground or not.
    // The state is process-wide, so the observer is read once and put back as it was.
    private fun realPlatform(): JSONObject {
        val captured = AtomicReference<String>()
        PlatformObserver.stop()
        PlatformObserver.start(context) { captured.compareAndSet(null, it) }
        PlatformObserver.stop()
        PlatformObserver.start(context) { Silodirect.setPlatform(it) }
        return JSONObject(captured.get()).put("route_epoch", System.currentTimeMillis())
    }

    private fun isLive(client: SiloDirectClient, route: PlanRoute) = runCatching { client.go.updateAuthorization(route.handle, """{"bearer":"token"}""") }.isSuccess

    // A reopen waits for the path that the client's return from the background starts again. The wait ends when the caller is
    // cancelled, and the same reopen works once the path is back.
    @Test
    fun aReopenThatWaitsForThePathEndsWhenItsCallerIsCancelledAndOpensOnceThePathIsBack() {
        lab.setMode("good", "good")
        val device = lab.newDevice("reopen")
        val client = client(device, ConnectionPath.AUTOMATIC)
        directPath(client)
        val state = realPlatform().also { platform = it }
        Silodirect.setPlatform(state.put("foreground", true).toString())
        val plan = lab.directPlan(device)
        val route = openWhenRunnable(client, plan)
        assertTrue("the control: the opened plan is not a live gateway route", route.executor == PlanRoute.Executor.GATEWAY && isLive(client, route))

        // The app leaves: the client closes its gateway and lists the route to reopen when the app returns. The return finds no
        // path, because the coordination leg presents an expired certificate.
        Silodirect.setPlatform(state.put("foreground", false).toString())
        waitFor("the route to end when the app leaves", 15) { true.takeIf { !isLive(client, route) } }
        lab.setMode("expired", "good")
        Silodirect.setPlatform(state.put("foreground", true).toString())
        waitFor("the reopen action", 15) {
            client.status().actions.filterIsInstance<Action.ReopenPlans>().firstOrNull { route.planId in it.planIds }
        }

        val workerEnded = CountDownLatch(1)
        client.onCallEnded = { workerEnded.countDown() }
        val outcome = AtomicReference<Throwable?>()
        runBlocking {
            val reopening = launch(Dispatchers.Default) {
                try {
                    client.openPlan(plan, lab.authorization())
                } catch (e: Throwable) {
                    outcome.set(e)
                    throw e
                }
            }
            delay(300)
            assertTrue("the reopen ended before it was cancelled, so it did not wait for a path", reopening.isActive)
            reopening.cancel()
            reopening.join()
        }
        assertTrue("the cancelled reopen ended with ${outcome.get()}", outcome.get() is CancellationException)
        assertTrue("the native reopen was still waiting 3 s after the cancel", workerEnded.await(3, TimeUnit.SECONDS))
        client.onCallEnded = null

        lab.setMode("good", "good")
        val reopened = openWhenRunnable(client, plan)
        assertTrue("the reopen after the path came back is not live", isLive(client, reopened))
        assertEquals("the reopened plan's ID", route.planId, reopened.planId)
        client.closePlan(reopened)
    }
}
