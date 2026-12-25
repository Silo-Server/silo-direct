package org.siloserver.direct

import android.os.SystemClock
import android.util.Base64
import io.github.darthshadow.shunpike.device.NodeKeyStoreException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import kotlinx.coroutines.yield
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import silodirect.Client as GoClient
import silodirect.Silodirect
import java.io.IOException
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicReference

// These checks need no mock lab: a capability document for a made-up host makes the client ask to enroll, which is all they use.

private const val BASE = "https://media.example.test"

private fun capabilityDocument(): String {
    val pin = Base64.encodeToString(ByteArray(32) { 0x5a }, Base64.NO_WRAP)
    val hostKey = "nodekey:" + "ab".repeat(32)
    return """{"state":"available","allowed":true,"protocol_revision":"1","coordination_url":"/coordination","tls_pin":"$pin",""" +
        """"hosts":[{"host_id":"api","state":"available","node_key":"$hostKey"}]}"""
}

private fun Status.enroll(): Action.Enroll? = actions.filterIsInstance<Action.Enroll>().firstOrNull()

// A key store that keeps its keys in memory and refuses a save on request.
private class FakeKeys : KeyStorage {
    @Volatile var failing = false
    val saved = CopyOnWriteArrayList<ByteArray>()

    override fun load(): ByteArray? = null

    override fun save(key: ByteArray) {
        if (failing) throw NodeKeyStoreException("a test refused the save", IOException("refused"))
        saved.add(key)
    }
}

private fun newClient(keys: KeyStorage, waitMs: Long = 100) =
    runBlocking { SiloDirectClient.create(context, BASE, "test-device", "unused", false, keys, waitMs) { config -> Silodirect.new_(config) } }

// A regular plan, which the library stages and activates with no host and no capability.
private fun regularPlan(id: String) = """{"plan_id":"$id","session_id":"session-1","media_transport":"regular","effective_recipe":{"bitrate_kbps":8000}}"""

// Updating the authorization of a live open succeeds, and of any other handle (staged, closed, replaced) is stale.
private fun isLive(client: SiloDirectClient, route: PlanRoute) = runCatching { client.go.updateAuthorization(route.handle, """{"bearer":"token"}""") }.isSuccess

class ClientLifecycleInstrumentedTest {
    // The rotation's enroll action must not reach the app before its key is stored: an enrollment that is answered with a key
    // that a restart then forgets leaves the device unable to use its ticket.
    @Test
    fun aNodeKeyThatCannotBeSavedKeepsItsEnrollActionOutOfEveryStatusUntilASaveWorks() {
        val keys = FakeKeys()
        val client = newClient(keys)
        val seen = CopyOnWriteArrayList<Status>()
        Thread { runBlocking { client.statuses.collect { seen.add(it) } } }.apply { isDaemon = true }.start()
        try {
            runBlocking { client.setCapability(capabilityDocument()) }
            client.setConnectionPath(ConnectionPath.AUTOMATIC)
            client.noteIntent(Intent.PLAY)
            val first = waitFor("the first enroll action", 15) { client.status().enroll() }
            assertEquals("missing", first.reason)

            keys.failing = true
            runBlocking { client.enrollFailed(first.enrollId, "direct_node_key_conflict") }
            Thread.sleep(700)
            repeat(5) {
                val status = client.status()
                assertNull("a status offered an enroll while its node key was unsaved: ${status.actions}", status.enroll())
                Thread.sleep(50)
            }
            assertFalse("the stream offered the rotated key's enroll before the save", seen.any { it.enroll()?.reason == "key_rotated" })

            keys.failing = false
            val second = runBlocking { withTimeout(15_000) { client.statuses.first { it.enroll()?.reason == "key_rotated" } } }.enroll()!!
            assertTrue("the rotated key is the old key", second.nodeKey != first.nodeKey)
            assertEquals("the saves are the first key and the rotated key", 2, keys.saved.size)
            assertFalse(keys.saved[0].contentEquals(keys.saved[1]))
        } finally {
            runBlocking { client.close() }
        }
    }

    // After close() the client answers like the closed client it is: status() does not return the last snapshot, and the flow
    // ends with the status the app last read.
    @Test
    fun afterCloseCallsAnswerClosedAndTheFlowEndsWithTheLastStatus() {
        val client = newClient(FakeKeys(), waitMs = 10_000)
        val seen = CopyOnWriteArrayList<Status>()
        var ended = false
        val collector = Thread {
            runBlocking { client.statuses.collect { seen.add(it) } }
            ended = true
        }.apply { isDaemon = true; start() }
        runBlocking { client.setCapability(capabilityDocument()) }
        client.noteIntent(Intent.PLAY)
        val last = client.status()
        runBlocking { client.close() }
        collector.join(10_000)
        assertTrue("the flow did not end at close", ended)
        assertTrue("the flow ended at generation ${seen.last().generation}, the app last read ${last.generation}", seen.last().generation >= last.generation)

        client.setConnectionPath(ConnectionPath.DIRECT_ONLY)
        client.setLocalRoute(true)
        client.noteIntent(Intent.DETAIL)
        client.retryEnrollment()
        client.setKeepWarm(true)
        runBlocking { client.close() }
        fun closed(call: suspend () -> Unit) = assertEquals(ErrorCode.CLOSED, (runCatching { runBlocking { call() } }.exceptionOrNull() as? SiloDirectException)?.code)
        closed { client.status() }
        closed { client.setCapability(capabilityDocument()) }
        closed { client.refreshCapability(capabilityDocument()) }
        closed { client.setTicket("e", "t", 4_102_444_800_000) }
        closed { client.enrollFailed("e", "x") }
        closed { client.mediaTransport() }
        closed { client.awaitPath() }
        closed { client.openPlan("{}", MediaAuthorization("token")) }
        closed { client.openProbe(1, MediaAuthorization("token")) }
    }

    @Test
    fun anOpenCancelledBeforeItAsksLeavesThePlanThatPlays() {
        val client = newClient(FakeKeys())
        try {
            val auth = MediaAuthorization("token")
            val playing = runBlocking { client.openPlan(regularPlan("plan:a"), auth) }
            assertTrue("the control: the opened plan is not live", isLive(client, playing))
            runBlocking {
                // The coroutine is cancelled before it asks for the open, the case where no wait can end the call.
                val attempt = launch(Dispatchers.Default) {
                    while (isActive) yield()
                    client.openPlan(regularPlan("plan:b"), auth)
                }
                attempt.cancel()
                attempt.join()
                assertTrue("the cancelled open was not cancelled", attempt.isCancelled)
            }
            assertTrue("the cancelled open replaced the plan that plays", isLive(client, playing))
        } finally {
            runBlocking { client.close() }
        }
    }

    @Test
    fun aCancellationThatOvertakesTheStageResultDiscardsTheStagedPlan() {
        val client = newClient(FakeKeys())
        try {
            val auth = MediaAuthorization("token")
            val playing = runBlocking { client.openPlan(regularPlan("plan:a"), auth) }
            assertTrue("the control: the opened plan is not live", isLive(client, playing))
            val attempt = AtomicReference<Job>()
            val ready = CountDownLatch(1)
            val staged = AtomicReference<String>()
            val workerEnded = CountDownLatch(1)
            client.onCallEnded = { workerEnded.countDown() }
            // The coroutine is cancelled on the thread that staged the plan, after the plan exists and before the caller has it.
            client.onStaged = { text ->
                staged.set(JSONObject(text).getString("handle"))
                ready.await()
                attempt.get().cancel()
            }
            runBlocking {
                val job = launch(Dispatchers.Default) { client.openPlan(regularPlan("plan:b"), auth) }
                attempt.set(job)
                ready.countDown()
                job.join()
                assertTrue("the open that was cancelled returned", job.isCancelled)
            }
            // The discard runs on the worker that staged the plan, so wait for it before looking.
            assertTrue("the worker of the open did not end", workerEnded.await(10, TimeUnit.SECONDS))
            assertTrue("the cancelled open replaced the plan that plays", isLive(client, playing))
            assertTrue("the staged plan of the cancelled open can still go live", runCatching { client.go.activatePlan(staged.get()) }.isFailure)
            assertTrue("the plan that plays was closed by the failed activation", isLive(client, playing))
        } finally {
            client.onStaged = null
            client.onCallEnded = null
            runBlocking { client.close() }
        }
    }

    @Test
    fun anActionThatNoStatusListsIsStaleToDismissWithOrWithoutAPlanId() {
        val client = newClient(FakeKeys())
        try {
            for (call in listOf({ client.dismissAction("no-such-action") }, { client.dismissAction("no-such-action", "plan:a") })) {
                assertEquals(ErrorCode.STALE, (runCatching { call() }.exceptionOrNull() as? SiloDirectException)?.code)
            }
        } finally {
            runBlocking { client.close() }
        }
    }

    @Test
    fun aStrictClientWithNoCapabilityIsToldToStopAndAnAutomaticOneIsNot() {
        val client = newClient(FakeKeys())
        try {
            client.setConnectionPath(ConnectionPath.DIRECT_ONLY)
            val strict = runBlocking { client.mediaTransport() }
            assertTrue("the strict advice is $strict", strict.stop && strict.mediaTransport == MediaTransport.REGULAR && strict.reason == AdviceReason.CAPABILITY_UNAVAILABLE)
            client.setConnectionPath(ConnectionPath.AUTOMATIC)
            val automatic = runBlocking { client.mediaTransport() }
            assertTrue("the automatic advice is $automatic", !automatic.stop && automatic.mediaTransport == MediaTransport.REGULAR)
        } finally {
            runBlocking { client.close() }
        }
    }

    // The strict start waits for a 10 s budget. The coroutine's own cancellation is immediate, so the check looks at the native call:
    // it must return soon after the cancel, which only `go.cancel` makes happen.
    @Test
    fun cancellingTheCallerOfAStrictWaitEndsTheNativeCallPromptly() {
        val client = newClient(FakeKeys())
        try {
            runBlocking { client.setCapability(capabilityDocument()) }
            client.setConnectionPath(ConnectionPath.DIRECT_ONLY)
            client.noteIntent(Intent.PLAY)
            val workerEnded = CountDownLatch(1)
            client.onCallEnded = { workerEnded.countDown() }
            runBlocking {
                // The device never enrolls, so the strict start waits for its budget unless the cancellation ends it.
                val waiting = launch(Dispatchers.Default) { client.mediaTransport() }
                delay(300)
                waiting.cancel()
                waiting.join()
                assertTrue("the cancelled wait was not cancelled", waiting.isCancelled)
            }
            assertTrue("the native call was still waiting 3 s after the cancel", workerEnded.await(3, TimeUnit.SECONDS))
        } finally {
            client.onCallEnded = null
            runBlocking { client.close() }
        }
    }

    @Test
    fun aStrictWaitThatIsStillWaitingEndsWithClosedWhenTheClientCloses() {
        val client = newClient(FakeKeys())
        try {
            runBlocking { client.setCapability(capabilityDocument()) }
            client.setConnectionPath(ConnectionPath.DIRECT_ONLY)
            client.noteIntent(Intent.PLAY)
            val started = SystemClock.elapsedRealtime()
            val outcome = AtomicReference<Throwable?>()
            val caller = Thread { outcome.set(runCatching { runBlocking { client.mediaTransport() } }.exceptionOrNull()) }.apply { isDaemon = true; start() }
            // The device never enrolls, so the strict start waits for its budget unless the close ends it.
            Thread.sleep(300)
            runBlocking { client.close() }
            caller.join(5_000)
            assertFalse("the wait was still running 5 s after the close", caller.isAlive)
            assertEquals(ErrorCode.CLOSED, (outcome.get() as? SiloDirectException)?.code)
            assertTrue("the wait took ${SystemClock.elapsedRealtime() - started} ms to end", SystemClock.elapsedRealtime() - started < 8_000)
        } finally {
            runBlocking { client.close() }
        }
    }

    // The status at close comes from the Go client. The wait thread is held before it reads, so the flow lags behind the Go
    // client when the check closes it; a close that republished the flow's own newest would end the flow at the old generation.
    @Test
    fun theStatusAtCloseIsReadFromTheGoClientNotTakenFromTheFlow() {
        val client = newClient(FakeKeys(), waitMs = 10_000)
        val holding = AtomicBoolean(false)
        val wake = CountDownLatch(1)
        client.onWake = { if (holding.get()) wake.await() }
        val seen = CopyOnWriteArrayList<Status>()
        val collector = Thread { runBlocking { client.statuses.collect { seen.add(it) } } }.apply { isDaemon = true; start() }
        try {
            val delivered = client.status().generation
            holding.set(true)
            runBlocking { client.setCapability(capabilityDocument()) }
            client.setConnectionPath(ConnectionPath.AUTOMATIC)
            client.noteIntent(Intent.PLAY)
            val live = parseStatus(client.go.status()).generation
            assertTrue("the control: the Go client is at generation $live, the flow at $delivered", live > delivered)
            runBlocking { client.close() }
            collector.join(10_000)
            assertFalse("the flow did not end at close", collector.isAlive)
            assertTrue("the flow ended at generation ${seen.last().generation}, the Go client was at $live at close", seen.last().generation >= live)
        } finally {
            wake.countDown()
            runBlocking { client.close() }
        }
    }

    // `withContext` throws instead of returning a client when the caller is cancelled once the client has started.
    @Test
    fun aCreateThatIsCancelledAfterTheClientStartedClosesIt() {
        val goClient = AtomicReference<GoClient>()
        val creating = AtomicReference<Job>()
        val ready = CountDownLatch(1)
        val keys = object : KeyStorage {
            override fun load(): ByteArray? = null

            // The first key is saved while the client starts: the caller is cancelled then, so it is cancelled by the time create returns.
            override fun save(key: ByteArray) {
                ready.await()
                creating.get().cancel()
            }
        }
        runBlocking {
            val job = launch(Dispatchers.Default) {
                SiloDirectClient.create(context, BASE, "test-device", "unused", false, keys, 100) { config -> Silodirect.new_(config).also(goClient::set) }
            }
            creating.set(job)
            ready.countDown()
            job.join()
            assertTrue("the cancelled create returned a client", job.isCancelled)
        }
        assertNotNull("no Go client was made", goClient.get())
        // A closed Go client answers a wait with an error; an open one returns when the zero-length wait times out.
        assertTrue("the Go client of the cancelled create is still open", runCatching { goClient.get().waitChange(0) }.isFailure)
    }

    @Test
    fun aCancelledCallerStillClosesTheClient() {
        val client = newClient(FakeKeys())
        try {
            val reached = CountDownLatch(1)
            val gate = CountDownLatch(1)
            runBlocking {
                // The coroutine is cancelled after it started and before it calls close(): a close that is not shielded from the
                // cancellation throws at its entry and leaves the client open.
                val closing = launch(Dispatchers.Default) {
                    reached.countDown()
                    gate.await()
                    client.close()
                }
                reached.await()
                closing.cancel()
                gate.countDown()
                closing.join()
            }
            assertEquals(ErrorCode.CLOSED, (runCatching { client.status() }.exceptionOrNull() as? SiloDirectException)?.code)
        } finally {
            runBlocking { client.close() }
        }
    }

    // A read that was slow must not publish over a newer one: here the held read has no enroll action (the key was unsaved when it
    // checked), and the wait thread saves the key and reads again while it is held.
    @Test
    fun aReadHeldBeforeItPublishesCannotPublishOverANewerOne() {
        val keys = FakeKeys()
        val client = newClient(keys)
        val release = CountDownLatch(1)
        try {
            runBlocking { client.setCapability(capabilityDocument()) }
            client.setConnectionPath(ConnectionPath.AUTOMATIC)
            client.noteIntent(Intent.PLAY)
            val first = waitFor("the first enroll action", 15) { client.status().enroll() }
            keys.failing = true
            runBlocking { client.enrollFailed(first.enrollId, "direct_node_key_conflict") }
            val armed = AtomicBoolean(true)
            val held = CountDownLatch(1)
            val parkWake = AtomicBoolean(false)
            val parked = CountDownLatch(1)
            val wake = CountDownLatch(1)
            // The wait thread parks at its next wake, before it saves or reads. While it is parked it cannot fail a save and queue
            // behind the held read, so the save that follows the hold is the one that stores the rotated key.
            client.onWake = {
                if (parkWake.compareAndSet(true, false)) {
                    parked.countDown()
                    wake.await()
                }
            }
            // Only this check's read is held: the wait thread's reads are the ones it races against.
            client.beforePublish = {
                if (Thread.currentThread().name != "silodirect-wait" && armed.compareAndSet(true, false)) {
                    held.countDown()
                    release.await()
                }
            }
            parkWake.set(true)
            assertTrue("the wait thread did not park at its wake", parked.await(10, TimeUnit.SECONDS))
            val read = AtomicReference<Status>()
            val reader = Thread { read.set(client.status()) }.apply { isDaemon = true; start() }
            assertTrue("the read was not held", held.await(10, TimeUnit.SECONDS))
            // The saves work again, and the wait thread goes on: it saves the rotated key, then queues behind the held read.
            keys.failing = false
            wake.countDown()
            waitFor("the wait thread to save the rotated key", 15) { if (keys.saved.size == 2) true else null }
            release.countDown()
            reader.join(10_000)
            assertNull("the held read offered an enroll action: ${read.get().actions}", read.get().enroll())
            waitFor("the rotated key's enroll action", 15) { runBlocking { client.statuses.first() }.enroll()?.takeIf { it.reason == "key_rotated" } }
            assertEquals("key_rotated", runBlocking { client.statuses.first() }.enroll()?.reason)
        } finally {
            client.beforePublish = null
            client.onWake = null
            release.countDown()
            runBlocking { client.close() }
        }
    }

    @Test
    fun anAdviceWithNoReasonHasANullReasonAndARegularAdviceNamesIt() {
        assertNull(parseTransportAdvice("""{"media_transport":"direct","stop":false}""").reason)
        assertEquals(AdviceReason.UDP_SLOW, parseTransportAdvice("""{"media_transport":"regular","reason":"udp_slow","stop":false}""").reason)
    }

    @Test
    fun aPlanRouteAndAProbeRoutePrintWithNoUrl() {
        val plan = PlanRoute("""{"stream":{"url":"http://127.0.0.1:1/SECRET-PATH"}}""", "plan:a", PlanRoute.Executor.GATEWAY, MediaTransport.DIRECT, false, "1:plan:a")
        val probe = ProbeRoute("http://127.0.0.1:2/SECRET-PROBE")
        for (text in listOf(plan.toString(), "$plan", probe.toString(), "$probe")) {
            assertFalse("a text of a route holds its URL: $text", text.contains("SECRET") || text.contains("127.0.0.1"))
        }
    }

    @Test
    fun anAuthorizationUpdateReachesALiveOpenAndIsStaleForAClosedOne() {
        val client = newClient(FakeKeys())
        try {
            val auth = MediaAuthorization("token")
            val route = runBlocking { client.openPlan(regularPlan("plan:a"), auth) }
            client.updateAuthorization(route, MediaAuthorization("refreshed"))
            val invalid = runCatching { client.updateAuthorization(route, MediaAuthorization("")) }.exceptionOrNull()
            assertEquals(ErrorCode.INVALID_ARGUMENT, (invalid as? SiloDirectException)?.code)
            client.closePlan(route)
            val stale = runCatching { client.updateAuthorization(route, auth) }.exceptionOrNull()
            assertEquals(ErrorCode.STALE, (stale as? SiloDirectException)?.code)
        } finally {
            runBlocking { client.close() }
        }
    }

    @Test
    fun aMediaAuthorizationPrintsAsRedacted() {
        val auth = MediaAuthorization("SECRET-BEARER", mapOf("X-Token" to "SECRET-HEADER"))
        assertEquals("MediaAuthorization([redacted])", auth.toString())
        assertFalse("$auth".contains("SECRET"))
    }
}
