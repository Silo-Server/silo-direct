package org.siloserver.direct

import android.content.Context
import io.github.darthshadow.shunpike.device.NodeKeyStore
import io.github.darthshadow.shunpike.device.NodeKeyStoreException
import io.github.darthshadow.shunpike.device.PlatformObserver
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.filterNotNull
import kotlinx.coroutines.withContext
import java.util.concurrent.atomic.AtomicBoolean
import silodirect.Client as GoClient
import silodirect.Config as GoConfig
import silodirect.Silodirect

/**
 * One server and one account's direct-media client.
 *
 * The app keeps its own sign-in, HTTP stack and player. This client tells it when to enroll, which media transport
 * to ask for, and carries a direct plan's media through a loopback gateway; the app's API credentials never enter it.
 * [storageKey] is an opaque name for the server and the account, such as the base URL and the account ID joined
 * (1 to 1024 bytes of UTF-8, no secrets). The device's node key is stored under it, so the same name always finds the
 * same key, and the key survives [close].
 *
 * The calls are safe from any thread. A call that waits on the network is a suspend function; cancelling it does not
 * stop the wait, only the caller's interest in the answer.
 */
class SiloDirectClient internal constructor(
    context: Context,
    baseUrl: String,
    deviceId: String,
    storageKey: String,
    // The instrumented tests read the engine's debug log (each line names the device) and watch the Go client's life.
    debugLog: Boolean,
    newGoClient: (GoConfig) -> GoClient,
) : AutoCloseable {
    constructor(context: Context, baseUrl: String, deviceId: String, storageKey: String) :
        this(context, baseUrl, deviceId, storageKey, false, { config -> call { Silodirect.new_(config) } })

    private val go: GoClient
    private val keys: NodeKeyStore
    private var savedKey: ByteArray

    private val closed = AtomicBoolean(false)
    private val latest = MutableStateFlow<Status?>(null)

    init {
        val app = context.applicationContext
        ProcessSetup.ensure(app)
        keys = try {
            NodeKeyStore(app, storageKey)
        } catch (e: IllegalArgumentException) {
            throw SiloDirectException(ErrorCode.INVALID_ARGUMENT, "the storage key is 1 to 1024 bytes of UTF-8", e)
        }
        val stored = try {
            keys.load()
        } catch (e: NodeKeyStoreException) {
            throw SiloDirectException(ErrorCode.INTERNAL, "the node key store failed: ${e.message}", e)
        }
        val config = GoConfig().also {
            it.baseURL = baseUrl
            it.deviceID = deviceId
            it.nodeKey = stored ?: ByteArray(0)
            it.debug = debugLog
        }
        go = newGoClient(config)
        savedKey = stored ?: ByteArray(0)
        try {
            persistKey()
            latest.value = readStatus()
        } catch (e: Exception) {
            // The client is not handed out, so nothing else can close it: it would keep its goroutines and its place in the
            // process's client list.
            runCatching { go.close() }
            throw e
        }
        Thread(::watch, "silodirect-wait").apply { isDaemon = true }.start()
    }

    /** The status after each change, starting with the current one. A slow collector sees the newest, never a stale one. */
    val statuses: Flow<Status> = latest.filterNotNull()

    /** Takes the capability document, as fetched. Calls that cannot use Direct leave every advice regular. */
    fun setCapability(document: String) = call { go.setCapability(document) }

    /** Sets the device's connection path. Call it with the setting's value at start and when it changes. */
    fun setConnectionPath(path: ConnectionPath) = go.setConnectionPath(path.wire)

    /** Says whether the app's Local route is active for this server. */
    fun setLocalRoute(active: Boolean) = go.setLocalRoute(active)

    /** Answers an [Action.Enroll] with the ticket the server gave. Throws [ErrorCode.STALE] when the action was superseded. */
    fun setTicket(enrollId: String, ticket: String, expiresAtUnixMs: Long) = call { go.setTicket(enrollId, ticket, expiresAtUnixMs) }

    /** Answers an [Action.Enroll] with the problem code the server returned, such as `direct_device_limit`. */
    fun enrollFailed(enrollId: String, code: String) = call { go.enrollFailed(enrollId, code) }

    /** Reports what the user is about to do, so the engine is ready when the play starts. */
    fun noteIntent(intent: Intent) = go.noteIntent(intent.wire)

    /** The `media_transport` for the next playback start. On a direct-only device it waits up to the readiness budget. */
    suspend fun mediaTransport(): MediaTransport = withContext(Dispatchers.IO) {
        if (go.mediaTransport() == MediaTransport.DIRECT.wire) MediaTransport.DIRECT else MediaTransport.REGULAR
    }

    /** Takes a `playback_plan` JSON and returns the route to play it by. A direct plan's URLs are loopback URLs. */
    suspend fun openPlan(plan: String): PlanRoute = withContext(Dispatchers.IO) { parsePlanRoute(call { go.openPlan(plan) }) }

    /** Ends a plan's route. Its loopback URLs stop working at once. */
    fun closePlan(planId: String) = go.closePlan(planId)

    /** Waits for a direct path and returns the one loopback URL of a speed probe that fetches [sizeBytes]. */
    suspend fun openProbe(sizeBytes: Long): ProbeRoute = withContext(Dispatchers.IO) { parseProbeRoute(call { go.openProbe(sizeBytes) }) }

    /** Records a finished speed reading. */
    fun recordReading(reading: Reading) = call { go.recordReading(reading.toJson()) }

    /** The direct and regular readings side by side. */
    fun speedComparison(): Comparison = parseComparison(go.speedComparison())

    /** The current status, with every action that waits for the app. */
    fun status(): Status = readStatus().also { latest.value = it }

    /** Ends the client. The node key stays stored. Closing twice does nothing. */
    override fun close() {
        if (closed.compareAndSet(false, true)) {
            runCatching { go.close() }
            runCatching { latest.value = readStatus() }
        }
    }

    // One thread waits for changes and refreshes the flow; Status holds the actions, so a missed wake loses nothing.
    private fun watch() {
        while (!closed.get()) {
            try {
                go.waitChange(WAIT_MS)
            } catch (e: Exception) {
                return // closed
            }
            runCatching { latest.value = readStatus() }
        }
    }

    private fun readStatus(): Status {
        val status = parseStatus(go.status())
        // A node key rotation shows up as a new enroll action: store the key before the app can enroll with it.
        if (status.actions.any { it is Action.Enroll }) persistKey()
        return status
    }

    @Synchronized
    private fun persistKey() {
        val key = go.nodeKey() ?: return
        if (key.isEmpty() || key.contentEquals(savedKey)) return
        try {
            keys.save(key)
        } catch (e: NodeKeyStoreException) {
            throw SiloDirectException(ErrorCode.INTERNAL, "the node key store failed: ${e.message}", e)
        }
        savedKey = key
    }

    companion object {
        private const val WAIT_MS = 30_000L

        /**
         * Tells the engine that the network changed in a way the OS does not announce. Call it after the user grants the
         * local network permission, so a Local path the missing permission blocked is tried again. The state is
         * process-wide, so the call belongs to no client; it does nothing before the first client exists.
         */
        @JvmStatic
        fun reportNetworkChange() = PlatformObserver.reportNetworkChange()
    }
}

/** A device's connection path setting. */
enum class ConnectionPath(internal val wire: String) { AUTOMATIC("automatic"), DIRECT_ONLY("direct_only") }

/** What the user is about to do. */
enum class Intent(internal val wire: String) { DETAIL("detail"), PLAY("play") }

/** The `media_transport` value of a playback start. */
enum class MediaTransport(val wire: String) { DIRECT("direct"), REGULAR("regular") }

// Runs a facade call and turns its failure into the contract's error.
private inline fun <T> call(block: () -> T): T = try {
    block()
} catch (e: Exception) {
    throw e.asDirect()
}
