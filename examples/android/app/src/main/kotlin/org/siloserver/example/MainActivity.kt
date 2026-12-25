package org.siloserver.example

import android.app.Activity
import android.graphics.Color
import android.os.Bundle
import android.view.Gravity
import android.view.ViewGroup
import android.widget.FrameLayout
import android.widget.TextView
import androidx.media3.ui.PlayerView
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import org.json.JSONObject
import java.io.File

/** One screen: a player. On launch it runs the integration (Integration.kt) and plays what the server planned. */
class MainActivity : Activity() {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main)
    private var integration: Integration? = null

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        val playerView = PlayerView(this).apply { useController = true }
        val message = TextView(this).apply {
            setTextColor(Color.WHITE)
            gravity = Gravity.CENTER
            text = "Starting"
        }
        setContentView(
            FrameLayout(this).apply {
                setBackgroundColor(Color.BLACK)
                addView(playerView, ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT)
                addView(message, ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT)
            },
        )

        val run = Integration(applicationContext, ExampleConfig(BuildConfig.EXAMPLE_BASE_URL, BuildConfig.EXAMPLE_TOKEN, BuildConfig.EXAMPLE_PROFILE, BuildConfig.EXAMPLE_ITEM))
        integration = run
        scope.launch {
            val result = withContext(Dispatchers.Default) { run.run { player -> playerView.player = player } }
            message.text = result.optString("error").ifEmpty { "Played" }
            // The CI job reads what the run saw from this file.
            File(filesDir, "example-result.json").writeText(result.toString())
        }
    }

    override fun onDestroy() {
        scope.cancel()
        integration?.release()
        super.onDestroy()
    }
}

/** What the example needs to reach a server. In a real app these come from the sign-in; here the build writes them in. */
data class ExampleConfig(val baseUrl: String, val token: String, val profileId: String, val itemId: String)

internal fun JSONObject.putList(name: String, values: List<String>) = put(name, org.json.JSONArray(values))
