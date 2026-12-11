package org.siloserver.example

import android.content.Context
import androidx.media3.common.MediaItem
import androidx.media3.common.Player
import androidx.media3.datasource.DefaultHttpDataSource
import androidx.media3.exoplayer.ExoPlayer
import androidx.media3.exoplayer.source.DefaultMediaSourceFactory
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.withContext
import org.json.JSONObject
import org.siloserver.direct.Action
import org.siloserver.direct.ConnectionPath
import org.siloserver.direct.Intent
import org.siloserver.direct.SiloDirectClient
import java.net.HttpURLConnection
import java.net.URL
import java.text.SimpleDateFormat
import java.util.Locale
import java.util.TimeZone

/**
 * The integration example: it walks contract v1 in order against a Silo server, and plays the result with Media3.
 *
 * The numbered steps are the order the contract tells an app to follow. The app keeps its own sign-in, HTTP stack and
 * player; the bundle sees only the capability document, the enrollment answers and the playback plan.
 */
class Integration(private val context: Context, private val config: ExampleConfig) {
    private var player: ExoPlayer? = null
    private val result = JSONObject()
    private val actionsSeen = mutableListOf<String>()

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
        //    stored under it, so the same name finds the same key on the next launch.
        val client = SiloDirectClient(context, config.baseUrl, DEVICE_ID, "${config.baseUrl}|example-account")
        try {
            playOnce(client, onPlayer)
        } finally {
            // 10. Sign-out order: withdraw with the server first (the app's own call), then close the client, then discard
            //     the app's credentials. The client keeps the node key for this server and account.
            client.close()
        }
    }

    private suspend fun playOnce(client: SiloDirectClient, onPlayer: (ExoPlayer) -> Unit) {
        // 2. Fetch the capability document and give it to the client as it is. Tell the client the device's connection
        //    path (the app's own setting; automatic here).
        client.setCapability(get("/api/v2/capabilities/direct-connections"))
        client.setConnectionPath(ConnectionPath.AUTOMATIC)

        // 3. Say what the user is about to do. In an app this is the detail screen (DETAIL) and the Play tap (PLAY); the
        //    engine starts now, so it is ready when the start request goes out.
        client.noteIntent(Intent.PLAY)

        // 4. Act on the actions the client lists until none waits. The first one is Enroll: call the server's enrollment
        //    with the node key and connection path the action carries, then answer it.
        actOnActions(client)

        // 5. Ask for the media transport at the moment of the start request. An automatic device gets its answer at once
        //    and never waits, so the example gives the engine a few seconds to find the direct path first, as the time
        //    between a detail screen and a Play tap does in an app.
        waitForDirectAdvice(client, seconds = 20)
        val transport = client.mediaTransport()
        result.put("transport", transport.wire)

        // 6. Start playback with that transport and open the plan the server answers with.
        val start = JSONObject(post("/api/v2/playback/start", JSONObject().put("item_id", config.itemId).put("media_transport", transport.wire)))
        val plan = start.optJSONObject("playback_plan") ?: throw ServerProblem("no_playback_plan")
        val openedPlanId = plan.getString("plan_id")
        val route = client.openPlan(plan.toString())
        result.put("executor", route.executor.name.lowercase())
        val stream = JSONObject(route.plan).getJSONObject("stream")
        val url = resolve(stream.getString("url"))
        // The URL holds a token (contract v1: never log a gateway URL), so the result says only where it points.
        result.put("stream_is_loopback", url.startsWith("http://127.0.0.1:"))
        result.put("stream_protocol", stream.optString("protocol"))

        // 7. Play. A gateway plan's URLs are loopback URLs and carry no credential: attach the app's own headers to every
        //    media request, as the server expects them. The gateway forwards them to the server unchanged.
        val playing = play(url, onPlayer)
        result.put("played_seconds", waitUntilPlaying(playing, client))

        // 8. Keep acting on the status while playing, then end: stop the player, then close the plan.
        actOnActions(client)
        sample(client)
        withContext(Dispatchers.Main) { playing.pause() }
        client.closePlan(openedPlanId)
    }

    // region Actions

    private suspend fun actOnActions(client: SiloDirectClient) {
        repeat(20) {
            val action = client.status().actions.firstOrNull() ?: return
            when (action) {
                is Action.Enroll -> try {
                    // The action's reason is for the app's log. It never goes to the server.
                    val answer = JSONObject(post("/api/v2/direct-connections/enrollment", JSONObject().put("node_key", action.nodeKey).put("connection_path", action.connectionPath)))
                    val expires = parseExpiry(answer.getString("expires_at"))
                    client.setTicket(action.enrollId, answer.getString("ticket"), expires)
                } catch (problem: ServerProblem) {
                    client.enrollFailed(action.enrollId, problem.code)
                    return
                }
                is Action.RefreshCapability -> client.setCapability(get("/api/v2/capabilities/direct-connections"))
                else -> {
                    // A real app replans, stops, samples or reopens here. The example plays one short stream and has no
                    // network change to react to, so it records the action and leaves it.
                    actionsSeen.add(action.toString())
                    return
                }
            }
        }
    }

    // The facts are for the app's own UI and logs; the example keeps the ones it saw, so the CI job can read them. An app watches
    // Status.generation instead of polling.
    private val factsSeen = linkedSetOf<String>()
    private var advice = ""

    private fun sample(client: SiloDirectClient) {
        val status = runCatching { client.status() }.getOrNull() ?: return
        factsSeen.addAll(status.facts)
        advice = status.advice
    }

    private suspend fun waitForDirectAdvice(client: SiloDirectClient, seconds: Int) {
        repeat(seconds * 5) {
            sample(client)
            if (advice == "direct") return
            delay(200)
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

    /** A gateway plan's URL is absolute. A regular plan's is relative to the API root, as the server sent it. */
    private fun resolve(url: String): String = if (url.startsWith("/")) config.baseUrl.trimEnd('/') + "/api/v2" + url else url

    private suspend fun play(url: String, onPlayer: (ExoPlayer) -> Unit): ExoPlayer = withContext(Dispatchers.Main) {
        // DefaultHttpDataSource sends the app's own headers with every request of the media item.
        val headers = mapOf("Authorization" to "Bearer ${config.token}", "X-Silo-Device-Id" to DEVICE_ID)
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

    private suspend fun waitUntilPlaying(player: ExoPlayer, client: SiloDirectClient): Double {
        repeat(150) {
            sample(client)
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
    }
}
