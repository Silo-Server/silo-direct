package org.siloserver.direct

import android.content.Context
import io.github.darthshadow.shunpike.device.NodeKeyStore
import io.github.darthshadow.shunpike.device.NodeKeyStoreException
import io.github.darthshadow.shunpike.device.PlatformObserver
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.transformWhile
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.withContext
import org.json.JSONObject
import kotlin.coroutines.cancellation.CancellationException
import kotlin.coroutines.resumeWithException
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicLong
import java.util.concurrent.atomic.AtomicReference
import silodirect.Client as GoClient
import silodirect.Config as GoConfig
import silodirect.Silodirect

/**
 * One server and one account's direct-media client.
 *
 * The app keeps its own sign-in, HTTP stack and player. This client tells it when to enroll, which media transport
 * to ask for, and carries a direct plan's media through a loopback gateway. The app gives it two credentials: the enrollment
 * ticket ([setTicket]), for coordination and regular-path speed checks, and the [MediaAuthorization] of [openPlan] and
 * [openProbe]. The app's API session never enters it.
 * [storageKey] is an opaque name for one server and one account (1 to 1024 bytes of UTF-8, no secrets): build it from the
 * server's `server_id` and the account's ID with an encoding that cannot be read two ways, so every verified address of one
 * server shares it. The device's node key is stored under it, so the same name always finds the same key, and the key
 * survives [close].
 *
 * The calls are safe from any thread. A call that waits on the network is a suspend function; cancelling it ends the wait
 * and throws [CancellationException].
 */
class SiloDirectClient private constructor(
    internal val go: GoClient,
    private val keys: KeyStorage,
    savedKey: ByteArray,
    private val waitMs: Long,
) {
    // The node key last stored. Only a save writes it; a status read only compares with it.
    @Volatile
    private var savedKey: ByteArray = savedKey
    private val saveLock = Any()
    private val readLock = Any()

    private val closed = AtomicBoolean(false)
    private val latest = LatestStatus()
    private val lastCallId = AtomicLong(0)

    /** Names a call that `go.cancel` can end. Each call gets its own, from 1. */
    private fun nextCallId(): Long = lastCallId.incrementAndGet()

    // Stores the first key, reads the first status and starts the wait thread. A client that fails here is closed: it is not
    // handed out, so nothing else can close it, and it would keep its goroutines and its place in the process's client list.
    private fun start() {
        try {
            saveKeyIfChanged()
            readStatus()
        } catch (e: Exception) {
            runCatching { go.close() }
            throw e
        }
        Thread(::watch, "silodirect-wait").apply { isDaemon = true }.start()
    }

    /** The status after each change, starting with the current one. A slow collector sees the newest, never a stale one. */
    val statuses: Flow<Status> = latest.statuses

    /** Takes the capability document, as fetched. Calls that cannot use Direct leave every advice regular. */
    suspend fun setCapability(document: String) = withContext(Dispatchers.IO) { call { ensureOpen(); go.setCapability(document) } }

    /** Takes a capability document fetched again for the same sign-in. A device-limit refusal holds while the document names the same Direct server details. */
    suspend fun refreshCapability(document: String) = withContext(Dispatchers.IO) { call { ensureOpen(); go.refreshCapability(document) } }

    /** Sets the device's connection path. Call it with the setting's value at start and when it changes. */
    fun setConnectionPath(path: ConnectionPath) = go.setConnectionPath(path.wire)

    /** Says whether the app's Local route is active for this server. */
    fun setLocalRoute(active: Boolean) = go.setLocalRoute(active)

    /** Answers an [Action.Enroll] with the ticket the server gave. Throws [ErrorCode.STALE] when the action was superseded. */
    fun setTicket(enrollId: String, ticket: String, expiresAtUnixMs: Long) = call { ensureOpen(); go.setTicket(enrollId, ticket, expiresAtUnixMs) }

    /** Answers an [Action.Enroll] with the problem code the server returned, such as `direct_device_limit`. */
    suspend fun enrollFailed(enrollId: String, code: String) = withContext(Dispatchers.IO) {
        call { ensureOpen(); go.enrollFailed(enrollId, code) }
        // A node key that another device holds rotates the key, and the next enroll action names the new one: store it, then
        // publish. When the store fails the action stays withheld and the wait thread tries again.
        if (code == "direct_node_key_conflict") {
            runCatching { saveKeyIfChanged() }
            runCatching { readStatus() }
        }
        Unit
    }

    /** Reports what the user is about to do, so the engine is ready when the play starts. */
    fun noteIntent(intent: Intent) = go.noteIntent(intent.wire)

    /** Ends a device-limit refusal, so this start enrolls again. Call it on a start or speed test the user asked for, never from autoplay or a timer. It leaves a session-expired refusal in place. */
    fun retryEnrollment() = go.retryEnrollment()

    /** Keeps the engine running while the app is in the foreground and this client's account is in use. Turn it off when the app leaves the foreground: Android does not tell the bundle. */
    fun setKeepWarm(on: Boolean) = go.setKeepWarm(on)

    /**
     * The `media_transport` for the next playback start, and whether to send a start at all. On a direct-only device it waits a
     * time the bundle sets for enrollment and a path; on an automatic device it answers at once, and [awaitPath] is the wait.
     * Cancelling the caller ends the wait. Throws [ErrorCode.CLOSED] after [close].
     */
    suspend fun mediaTransport(): TransportAdvice {
        ensureOpen()
        val callId = nextCallId()
        val advice = cancellable(callId) { go.mediaTransport(callId) }
        return parseTransportAdvice(advice)
    }

    /**
     * Waits on an automatic device for the bundle's search for a direct path, and counts as a play intent. Returns once a start
     * can be encoded; read [mediaTransport] after it. Returns at once on a direct-only device. Cancelling the caller ends the wait.
     * Throws [ErrorCode.CLOSED] after [close].
     */
    suspend fun awaitPath() {
        ensureOpen()
        val callId = nextCallId()
        cancellable(callId) { go.awaitPath(callId) }
    }

    /**
     * Takes a `playback_plan` JSON and returns the route to play it by. A direct plan's URLs are loopback URLs, and the
     * gateway sends [authorization] on every media request of the route, so the player attaches nothing to them.
     *
     * The plan is staged first and goes live only if the caller is still active once it is staged. Cancelling the caller ends
     * the wait and throws [CancellationException]; whatever plays keeps playing, because only a plan that goes live replaces it.
     * A cancellation that comes after the plan went live is too late: the call returns the route, and closing it is the caller's.
     * The call moves to its own dispatcher to wait, so call it directly and do not wrap it in a `withContext` of your own.
     */
    suspend fun openPlan(plan: String, authorization: MediaAuthorization): PlanRoute {
        ensureOpen()
        val json = authorization.toJson()
        val callId = nextCallId()
        val staged = cancellable(callId, discard = ::discardStaged) { go.stagePlan(callId, plan, json).also { onStaged?.invoke(it) } }
        // No suspension point from here to the activation: a cancellation either comes before the check or comes too late.
        val route = try {
            parsePlanRoute(staged)
        } catch (e: Exception) {
            discardStaged(staged)
            throw e
        }
        if (!currentCoroutineContext().isActive) {
            go.discardPlan(route.handle)
            throw CancellationException("the open was cancelled before the plan went live")
        }
        call { go.activatePlan(route.handle) }
        return route
    }

    /** Runs at the end of each waiting call's worker, after the call's result went to the caller or to its discard. */
    @Volatile
    internal var onCallEnded: (() -> Unit)? = null

    /** Runs on the wait thread each time a wait ends with a change or a timeout, before it reads the status. */
    @Volatile
    internal var onWake: (() -> Unit)? = null

    /** Runs in each status read, after the status is read and before the node key is read. */
    @Volatile
    internal var afterStatusRead: (() -> Unit)? = null

    /** Runs in each status read, after the `enroll` actions are filtered and before the status is published. */
    @Volatile
    internal var beforePublish: (() -> Unit)? = null

    /** Runs in [openPlan] on the thread that staged the plan, before the caller is told. The instrumented tests cancel there. */
    @Volatile
    internal var onStaged: ((String) -> Unit)? = null

    // Drops a staged plan that no one will activate. Its handle is in the route JSON; JSON that has none stages nothing to drop.
    private fun discardStaged(staged: String) {
        val handle = runCatching { JSONObject(staged).optString("handle") }.getOrDefault("")
        if (handle.isNotEmpty()) go.discardPlan(handle)
    }

    /** Ends the open that [route] names, and no other: a route that a newer open replaced, or one that is not live, does nothing. Its loopback URLs stop working at once. */
    fun closePlan(route: PlanRoute) = go.closePlan(route.handle)

    /**
     * Gives the live open that [route] names a new media authorization, as when the app's token refreshes. It takes effect on
     * requests that start after the call; a request in flight keeps the old one. [MediaAuthorization.streamHeaders] null keeps the
     * stream's headers. Throws [ErrorCode.STALE] when the route is not live, and does nothing for a regular plan, whose requests the
     * app signs itself.
     */
    fun updateAuthorization(route: PlanRoute, authorization: MediaAuthorization) = call { ensureOpen(); go.updateAuthorization(route.handle, authorization.toJson()) }

    /**
     * Retires an action the app has handled or declines. [planId] retires only that plan's entry of a [Action.ReopenPlans]
     * action; the action stays while other plans remain. It closes no route. Throws [ErrorCode.STALE] when the action or the
     * entry is gone.
     */
    fun dismissAction(actionId: String, planId: String? = null) = call { ensureOpen(); go.dismissAction(actionId, planId ?: "") }

    /**
     * Waits for a direct path and returns the one loopback URL of a speed probe that fetches [sizeBytes]. The gateway sends
     * [authorization] and the device ID on the probe's one request. Cancelling the caller ends the wait.
     */
    suspend fun openProbe(sizeBytes: Long, authorization: MediaAuthorization): ProbeRoute {
        ensureOpen()
        val json = authorization.toJson()
        val callId = nextCallId()
        val route = cancellable(callId) { go.openProbe(callId, sizeBytes, json) }
        return parseProbeRoute(route)
    }

    // Runs a call of the Go client that can wait, on the IO dispatcher, and ends it with `go.cancel` when the caller is
    // cancelled. A result that the cancellation overtook before it reached the caller goes to [discard], which drops what the
    // call made. [onCallEnded] runs once the Go call has returned and its result is handled.
    @OptIn(ExperimentalCoroutinesApi::class)
    private suspend fun <T> cancellable(callId: Long, discard: (T) -> Unit = {}, block: () -> T): T = suspendCancellableCoroutine { cont ->
        cont.invokeOnCancellation { go.cancel(callId) }
        CoroutineScope(Dispatchers.IO).launch {
            try {
                val value = call { block() }
                cont.resume(value) { _, undelivered, _ -> discard(undelivered) }
            } catch (e: Throwable) {
                cont.resumeWithException(e)
            } finally {
                onCallEnded?.invoke()
            }
        }
    }

    /** The current status, with every action that waits for the app. */
    fun status(): Status {
        ensureOpen()
        return readStatus()
    }

    /**
     * Ends the client. The node key stays stored. Closing twice does nothing. After it, every call that answers, opens or waits
     * throws [ErrorCode.CLOSED] (a wait that is in progress ends with it); [setConnectionPath], [setLocalRoute], [noteIntent],
     * [retryEnrollment], [setKeepWarm] and [closePlan] do nothing; and [statuses] delivers the status that [close] read and then ends. A cancelled caller does not
     * stop the close.
     */
    suspend fun close() = withContext(Dispatchers.IO + NonCancellable) { closeNow() }

    // The flow ends with the status as it stands at close, read before the Go client goes.
    private fun closeNow() {
        if (closed.compareAndSet(false, true)) {
            runCatching { readStatus() }
            runCatching { go.close() }
            latest.finish()
        }
    }

    // Every call that answers, opens or waits throws closed after close(); the setters do nothing.
    private fun ensureOpen() {
        if (closed.get()) throw SiloDirectException(ErrorCode.CLOSED)
    }

    // One thread waits for changes and refreshes the flow; Status holds the actions, so a missed wake loses nothing. Each wake also
    // tries again to store a node key that could not be stored.
    private fun watch() {
        while (!closed.get()) {
            try {
                go.waitChange(waitMs)
            } catch (e: Exception) {
                return // closed
            }
            onWake?.invoke()
            runCatching { saveKeyIfChanged() }
            runCatching { readStatus() }
        }
    }

    // Reads the status, withholds every enroll action while the node key is not stored, and publishes it. The status is read first
    // and the key after, so a rotation that lands between the two makes the key newer than the status, never the other way: an
    // enroll action is shown only when the key it names (or a newer one) is stored. A read does no I/O: it compares the key with the
    // bytes last saved, and the saves happen in [start], in [enrollFailed] and on the wait thread. A key that is missing (null or
    // empty) counts as unsaved. Reads are serialized, so a read that was slow cannot publish over a newer one.
    private fun readStatus(): Status = synchronized(readLock) {
        val status = call { parseStatus(go.status()) }
        afterStatusRead?.invoke()
        val shown = if (isKeySaved()) status else status.withoutEnroll()
        beforePublish?.invoke()
        latest.publish(shown)
        shown
    }

    private fun isKeySaved(): Boolean {
        val key = runCatching { go.nodeKey() }.getOrNull()
        return key != null && key.isNotEmpty() && key.contentEquals(savedKey)
    }

    // Stores the node key when it differs from the one last stored. Saves run one at a time.
    private fun saveKeyIfChanged() {
        synchronized(saveLock) {
            val key = go.nodeKey()
            if (key == null || key.isEmpty() || key.contentEquals(savedKey)) return
            try {
                keys.save(key)
            } catch (e: NodeKeyStoreException) {
                throw SiloDirectException(ErrorCode.INTERNAL)
            }
            savedKey = key
        }
    }

    companion object {
        internal const val WAIT_MS = 30_000L

        /**
         * Makes the client for one server and account. It reads and writes the node key store, so it runs off the caller's
         * thread. Throws [ErrorCode.INVALID_ARGUMENT] for a [storageKey] that is not 1 to 1024 bytes of UTF-8 or a [baseUrl]
         * that is not an http or https URL, and [ErrorCode.INTERNAL] when the node key store fails. A cancelled caller closes the
         * client it started.
         */
        suspend fun create(context: Context, baseUrl: String, deviceId: String, storageKey: String): SiloDirectClient =
            create(context, baseUrl, deviceId, storageKey, debugLog = false) { config -> call { Silodirect.new_(config) } }

        // The instrumented tests read the engine's debug log (each line names the device), replace the node key store, shorten the
        // wait for a change and watch the Go client's life.
        internal suspend fun create(
            context: Context,
            baseUrl: String,
            deviceId: String,
            storageKey: String,
            debugLog: Boolean,
            keyStorage: KeyStorage? = null,
            waitMs: Long = WAIT_MS,
            newGoClient: (GoConfig) -> GoClient,
        ): SiloDirectClient {
            // A caller that is cancelled once the client is started never gets it: `withContext` throws instead of returning it.
            val started = AtomicReference<SiloDirectClient?>(null)
            try {
                return withContext(Dispatchers.IO) { createBlocking(context, baseUrl, deviceId, storageKey, debugLog, keyStorage, waitMs, newGoClient, started) }
            } catch (e: CancellationException) {
                started.get()?.let { withContext(NonCancellable + Dispatchers.IO) { it.closeNow() } }
                throw e
            }
        }

        private fun createBlocking(
            context: Context,
            baseUrl: String,
            deviceId: String,
            storageKey: String,
            debugLog: Boolean,
            keyStorage: KeyStorage?,
            waitMs: Long,
            newGoClient: (GoConfig) -> GoClient,
            started: AtomicReference<SiloDirectClient?>,
        ): SiloDirectClient {
            val app = context.applicationContext
            ProcessSetup.ensure(app)
            val keys = keyStorage ?: try {
                AndroidKeyStorage(NodeKeyStore(app, storageKey))
            } catch (e: IllegalArgumentException) {
                throw SiloDirectException(ErrorCode.INVALID_ARGUMENT, "the storage key is 1 to 1024 bytes of UTF-8")
            }
            val stored = try {
                keys.load()
            } catch (e: NodeKeyStoreException) {
                throw SiloDirectException(ErrorCode.INTERNAL)
            }
            val config = GoConfig().also {
                it.baseURL = baseUrl
                it.deviceID = deviceId
                it.nodeKey = stored ?: ByteArray(0)
                it.debug = debugLog
            }
            return SiloDirectClient(newGoClient(config), keys, stored ?: ByteArray(0), waitMs).also {
                started.set(it)
                it.start()
            }
        }

        /**
         * Tells the engine that the network changed in a way the OS does not announce. Call it after the user grants the
         * local network permission, so a Local path the missing permission blocked is tried again. The state is
         * process-wide, so the call belongs to no client; it does nothing before the first client exists.
         */
        @JvmStatic
        fun reportNetworkChange() = PlatformObserver.reportNetworkChange()
    }
}

/** Where the node key is kept. The package's own checks replace it to make a save fail. */
internal interface KeyStorage {
    fun load(): ByteArray?
    fun save(key: ByteArray)
}

private class AndroidKeyStorage(private val store: NodeKeyStore) : KeyStorage {
    override fun load(): ByteArray? = store.load()
    override fun save(key: ByteArray) = store.save(key)
}

/**
 * The newest status the client has read. The wait thread, [SiloDirectClient.status] and `close` each read the Go status and
 * publish it, and their reads and publishes interleave: a publish never replaces a status with an older generation. After
 * [finish] a publish changes nothing, and every flow ends once it has delivered the newest status.
 */
@OptIn(ExperimentalCoroutinesApi::class)
internal class LatestStatus {
    private data class State(val status: Status? = null, val finished: Boolean = false)

    private val state = MutableStateFlow(State())

    val statuses: Flow<Status> = state
        .transformWhile { current ->
            current.status?.let { emit(it) }
            !current.finished
        }
        .distinctUntilChanged()

    fun publish(status: Status) = state.update { current ->
        val held = current.status
        if (current.finished || (held != null && status.generation < held.generation)) current else current.copy(status = status)
    }

    fun finish() = state.update { it.copy(finished = true) }
}

/** A device's connection path setting. */
enum class ConnectionPath(val wire: String) { AUTOMATIC("automatic"), DIRECT_ONLY("direct_only") }

/** What the user is about to do. */
enum class Intent(internal val wire: String) { DETAIL("detail"), PLAY("play") }

/** The `media_transport` value of a playback start. */
enum class MediaTransport(val wire: String) { DIRECT("direct"), REGULAR("regular") }

// Runs a facade call, and reads what it returned, and turns a failure into the contract's error: the Go library's own
// error is JSON that asDirect reads, and anything else (a failure to read the result) is INTERNAL with no detail.
private inline fun <T> call(block: () -> T): T = try {
    block()
} catch (e: Exception) {
    throw e.asDirect()
}
