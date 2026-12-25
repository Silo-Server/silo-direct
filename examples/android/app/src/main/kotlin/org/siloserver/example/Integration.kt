package org.siloserver.example

import android.content.Context
import androidx.media3.common.MediaItem
import androidx.media3.common.Player
import androidx.media3.datasource.DefaultHttpDataSource
import androidx.media3.exoplayer.ExoPlayer
import androidx.media3.exoplayer.source.DefaultMediaSourceFactory
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import org.json.JSONArray
import org.json.JSONObject
import org.siloserver.direct.Action
import org.siloserver.direct.ConnectionPath
import org.siloserver.direct.Intent
import org.siloserver.direct.MediaAuthorization
import org.siloserver.direct.MediaTransport
import org.siloserver.direct.PlanRoute
import org.siloserver.direct.SiloDirectClient
import java.net.HttpURLConnection
import java.net.URL
import java.text.SimpleDateFormat
import java.util.Locale
import java.util.TimeZone
import java.util.UUID

/**
 * The integration example: it walks contract v2 in order against a Silo server, and plays the result with Media3.
 *
 * The numbered steps are the order the contract tells an app to follow. The app keeps its own sign-in, HTTP stack and
 * player; the bundle sees only the capability document, the enrollment answers and the playback plan.
 */
class Integration(private val context: Context, private val config: ExampleConfig) {
    private var player: ExoPlayer? = null
    private val result = JSONObject()
    private val actionsSeen = mutableListOf<String>()
    private val factsSeen = linkedSetOf<String>()

    /** Runs the walk and returns what it saw. [onPlayer] receives the player once it exists, on the main thread. */
    suspend fun run(onPlayer: (ExoPlayer) -> Unit): JSONObject {
        try {
            walk(onPlayer)
        } catch (e: Exception) {
            result.put("error", "${e.javaClass.simpleName}: ${e.message}")
        }
        result.putList("actions_seen", actionsSeen)
        result.putList("facts_seen", factsSeen.toList())
        return result
    }

    fun release() {
        player?.release()
        player = null
    }

    private suspend fun walk(onPlayer: (ExoPlayer) -> Unit) {
        // 1. Create one client per server and account. The storage key names both and holds no secret: the node key is
        //    stored under it, so the same name finds the same key on the next launch. It is made of the server's ID and the
        //    account's ID, never of an address: every address of one server gives one key, and two accounts give two.
        val client = SiloDirectClient.create(context, config.baseUrl, DEVICE_ID, storageKey())
        coroutineScope {
            // An app watches its client's statuses. The facts are for the app's own UI and logs; the example keeps the ones it
            // saw, so the CI job can read them. The flow ends once the client is closed.
            launch { client.statuses.collect { status -> factsSeen.addAll(status.facts.map { it.wire }) } }
            try {
                playOnce(client, onPlayer)
            } finally {
                // 10. Sign-out order: withdraw with the server first (the app's own call), then close the client, then discard
                //     the app's credentials. The client keeps the node key for this server and account.
                client.close()
            }
        }
    }

    private suspend fun playOnce(client: SiloDirectClient, onPlayer: (ExoPlayer) -> Unit) {
        // 2. Fetch the capability document and give it to the client as it is. Tell the client the device's connection
        //    path (the app's own setting; automatic here).
        client.setCapability(get("/api/v2/capabilities/direct-connections"))
        client.setConnectionPath(ConnectionPath.AUTOMATIC)

        // 3. Say what the user is about to do. In an app this is the detail screen (DETAIL) and the Play tap (PLAY); the
        //    engine starts now, so it is ready when the start request goes out. The user asked for this start, so call
        //    retryEnrollment before awaitPath (on a direct-only device, before mediaTransport): it ends a device-limit or
        //    capability-unavailable refusal and resets the enrollment back-off's doubling, so this start enrolls again, as the
        //    user may have freed a device slot. Never call it from autoplay, a timer or a status change.
        client.retryEnrollment()
        client.noteIntent(Intent.PLAY)

        // 4. Act on the actions the client lists until none waits. The first one is Enroll: call the server's enrollment
        //    with the node key and connection path the action carries, then answer it. This comes before the wait of step 5:
        //    the search for a direct path needs the ticket, and awaitPath answers no action.
        actOnActions(client)

        // What the start names, read with the app's own calls: the server's installation and the title's file. Read them
        // here, so that nothing sits between mediaTransport and the start.
        val installationId = JSONObject(get("/api/v2/playback/capabilities")).getString("installation_id")
        val fileId = JSONObject(get("/api/v2/watch/${config.itemId}")).getJSONArray("versions").getJSONObject(0).getString("file_id")

        // 5. Call awaitPath, then mediaTransport as the start request is encoded. On an automatic device awaitPath waits for
        //    the bundle's search for a direct path, up to 8 s from when the search began, and mediaTransport answers at once.
        client.awaitPath()
        val startAdvice = client.mediaTransport()
        // A direct-only device that found no path must not start: a real app tells the user and offers the switch to Automatic.
        if (startAdvice.stop) throw ServerProblem("direct_only_stop")
        val transport = startAdvice.mediaTransport
        result.put("transport", transport.wire)

        // 6. Start playback with that transport and open the plan the server answers with. Every start lists that the app
        //    authorizes media by header; a regular start also lists that it takes the proxy origins a plan names.
        val features = JSONArray().put("header_authenticated_media_v1")
        if (transport == MediaTransport.REGULAR) features.put("authorized_media_origins_v1")
        val body = JSONObject(START_FIELDS)
            .put("installation_id", installationId)
            .put("profile_id", config.profileId)
            .put("file_id", fileId)
            .put("playback_attempt_id", UUID.randomUUID().toString()) // New for each start; a retry of one start repeats it.
            .put("media_transport", transport.wire)
            .put("client_features", features)
        val start = JSONObject(post("/api/v2/playback/start", body))
        val plan = start.optJSONObject("playback_plan") ?: throw ServerProblem("no_playback_plan")
        val route = client.openPlan(plan.toString(), MediaAuthorization(config.token))
        result.put("executor", route.executor.name.lowercase())
        val stream = JSONObject(route.plan).getJSONObject("stream")
        val url = resolve(stream.getString("url"))
        // The URL holds a token (contract v2: never log a gateway URL), so the result says only where it points.
        result.put("stream_is_loopback", url.startsWith("http://127.0.0.1:"))
        result.put("stream_protocol", stream.optString("protocol"))

        // 7. Play. A gateway plan's URLs are loopback URLs and carry no credential, and the player attaches none: the gateway
        //    sends the media authorization given to openPlan on every media request of the route. A regular plan (executor
        //    app) is the app's own request, so the app signs it as it signs the rest of its API calls.
        val playing = play(url, route.executor, onPlayer)
        result.put("played_seconds", waitUntilPlaying(playing))

        // 8. Keep acting on the status while playing, then end: stop the player, then close the plan.
        actOnActions(client)
        withContext(Dispatchers.Main) { playing.pause() }
        client.closePlan(route)
    }

    // region Actions

    private suspend fun actOnActions(client: SiloDirectClient) {
        repeat(20) {
            val action = client.status().actions.firstOrNull() ?: return
            when (action) {
                is Action.Enroll -> try {
                    // The action's reason is for the app's log. It never goes to the server.
                    val answer = JSONObject(post("/api/v2/direct-connections/enrollment", JSONObject().put("node_key", action.nodeKey).put("connection_path", action.connectionPath.wire)))
                    val expires = parseExpiry(answer.getString("expires_at"))
                    client.setTicket(action.enrollId, answer.getString("ticket"), expires)
                } catch (problem: ServerProblem) {
                    client.enrollFailed(action.enrollId, problem.code)
                    return
                }
                is Action.RefreshCapability -> client.refreshCapability(get("/api/v2/capabilities/direct-connections"))
                else -> {
                    // A real app replans, stops or reopens here. The example plays one short stream and has no
                    // network change to react to, so it records the action and leaves it.
                    actionsSeen.add(action.toString())
                    return
                }
            }
        }
    }

    // endregion

    // region Server calls (the app's own HTTP stack)

    // The server writes RFC 3339 UTC ("2026-12-11T10:00:00Z", maybe with fractional seconds). java.time needs API 26 and the
    // example supports API 24, so this reads the seconds with SimpleDateFormat and the fraction by hand.
    private fun parseExpiry(text: String): Long {
        val whole = text.substringBefore('.').removeSuffix("Z")
        val format = SimpleDateFormat("yyyy-MM-dd'T'HH:mm:ss", Locale.US).apply { timeZone = TimeZone.getTimeZone("UTC") }
        val seconds = requireNotNull(format.parse(whole)) { "expires_at does not parse" }.time
        val fraction = text.substringAfter('.', "").takeWhile { it.isDigit() }.padEnd(3, '0').take(3)
        return seconds + (fraction.toLongOrNull() ?: 0L)
    }

    class ServerProblem(val code: String) : Exception(code)

    /** Each ID follows its own length in bytes, so no two pairs of IDs give one key. */
    private suspend fun storageKey(): String {
        val serverId = JSONObject(get("/api/v2/system/identity")).getString("server_id")
        val accountId = JSONObject(get("/api/v2/account/me")).getString("id")
        return "silo-direct-v1:" + listOf(serverId, accountId).joinToString("") { "${it.toByteArray().size}:$it" }
    }

    private suspend fun get(path: String) = request("GET", path, null)

    private suspend fun post(path: String, body: JSONObject) = request("POST", path, body.toString())

    private suspend fun request(method: String, path: String, body: String?): String = withContext(Dispatchers.IO) {
        val connection = URL(config.baseUrl.trimEnd('/') + path).openConnection() as HttpURLConnection
        try {
            connection.requestMethod = method
            connection.connectTimeout = 10_000
            connection.readTimeout = 30_000
            connection.setRequestProperty("Authorization", "Bearer ${config.token}")
            connection.setRequestProperty("X-Silo-Device-Id", DEVICE_ID)
            // The household profile that is watching. Silo refuses capability, enrollment and playback calls without it. A profile
            // with a PIN also needs the X-Profile-Token that checking the PIN returns, which this example does not send.
            connection.setRequestProperty("X-Profile-Id", config.profileId)
            if (body != null) {
                connection.doOutput = true
                connection.setRequestProperty("Content-Type", "application/json")
                connection.outputStream.use { it.write(body.toByteArray()) }
            }
            val status = connection.responseCode
            if (status !in 200..299) {
                val type = runCatching { JSONObject(connection.errorStream.bufferedReader().readText()).getString("type") }.getOrDefault("unknown")
                throw ServerProblem(type.substringAfterLast('/'))
            }
            connection.inputStream.bufferedReader().readText()
        } finally {
            connection.disconnect()
        }
    }

    // endregion

    // region Plan and playback

    /** A gateway plan's URL is absolute. A regular plan's is a path under the saved base URL (/api/v2/...) or a proxy's URL. */
    private fun resolve(url: String): String = if (url.startsWith("/")) config.baseUrl.trimEnd('/') + url else url

    private suspend fun play(url: String, executor: PlanRoute.Executor, onPlayer: (ExoPlayer) -> Unit): ExoPlayer = withContext(Dispatchers.Main) {
        // A gateway plan's media carries the app's credentials from the gateway, so the player sends none. A regular plan's
        // DefaultHttpDataSource sends the app's own headers with every request of the media item.
        val headers = if (executor == PlanRoute.Executor.GATEWAY) emptyMap() else mapOf("Authorization" to "Bearer ${config.token}", "X-Silo-Device-Id" to DEVICE_ID)
        val source = DefaultMediaSourceFactory(DefaultHttpDataSource.Factory().setDefaultRequestProperties(headers))
        val exo = ExoPlayer.Builder(context).setMediaSourceFactory(source).build()
        exo.volume = 0f
        exo.setMediaItem(MediaItem.fromUri(url))
        exo.prepare()
        exo.playWhenReady = true
        player = exo
        onPlayer(exo)
        exo
    }

    private suspend fun waitUntilPlaying(player: ExoPlayer): Double {
        repeat(150) {
            val (state, position, error) = withContext(Dispatchers.Main) { Triple(player.playbackState, player.currentPosition, player.playerError) }
            if (error != null) throw ServerProblem("playback_failed: ${error.errorCodeName}")
            if (state != Player.STATE_IDLE && position >= 1000) return position / 1000.0
            delay(200)
        }
        throw ServerProblem("playback_timeout")
    }

    // endregion

    private companion object {
        const val DEVICE_ID = "example-device"

        // What every start of this player says, whatever the title: the protocol and what the player can play. Silo requires
        // all of it and refuses a field it does not know. A real app fills the two capability blocks from its decoders.
        const val START_FIELDS = """{
            "protocol_version": 3, "quality_preference": "auto", "subtitle_fidelity_preference": "compatible",
            "client_capabilities": {
                "video_evidence": "declared", "audio_evidence": "declared", "codecs_video": ["h264"],
                "codecs_video_hardware": [], "codecs_audio": ["aac"], "containers": ["mp4"], "hdr": false
            },
            "client_playback_context": {
                "protocol_version": 3, "form_factor": "phone", "app_version": "1", "device": {"platform": "android"}, "output": {},
                "deliveries": {"original_http": {
                    "enabled": true, "supported_on_device": true, "containers": ["mp4"], "video_codecs": ["h264"],
                    "audio_decode_codecs": ["aac"], "audio_passthrough_codecs": [], "features": [], "validated_claims": [],
                    "transformations": [], "auth_header_refresh": false,
                    "subtitles": {"embedded_text": false, "sidecar_text": false, "ass_styling": false, "embedded_bitmap": false,
                        "sidecar_bitmap": false, "font_attachments": false}
                }}
            }
        }"""
    }
}
