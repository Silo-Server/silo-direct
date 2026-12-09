package org.siloserver.direct

import org.json.JSONArray
import org.json.JSONObject

// The typed form of the JSON shapes in contract/v1.schema.json. Each parser reads the fields the schema names and
// ignores the rest, so a field that a later contract version adds changes nothing here.

/** A route for one plan: [plan] is the playback plan JSON to play, with its URLs already rewritten for [executor]. */
data class PlanRoute(
    val plan: String,
    /** `gateway`: play the URLs as they are, through the loopback gateway. `app`: the plan is regular; fetch it yourself. */
    val executor: Executor,
    /** Fetch with HTTP/1.1 only. Meaningful for an `app` plan. */
    val requireHttp11: Boolean,
) {
    enum class Executor { GATEWAY, APP }
}

/** The one loopback URL of a speed probe. It serves one GET. */
data class ProbeRoute(val url: String)

/** A finished speed reading, as the app records it. [transport] is the JSON field `class`: `direct` or `regular`. */
data class Reading(
    val transport: String,
    val kbps: Long,
    val bytes: Long,
    val ms: Long,
    val startedUnixMs: Long,
    val lanes: Int,
    /** `manual`, `quick` or `sample`. */
    val source: String,
    /** `h1`, `h2` or `h3`. */
    val protocol: String,
    val lowerBound: Boolean,
    /** The `regular_sample` action's sample ID when [source] is `sample`, else empty. */
    val sampleId: String = "",
) {
    internal fun toJson(): String = JSONObject()
        .put("class", transport)
        .put("kbps", kbps)
        .put("bytes", bytes)
        .put("ms", ms)
        .put("started_unix_ms", startedUnixMs)
        .put("lanes", lanes)
        .put("source", source)
        .put("protocol", protocol)
        .put("lower_bound", lowerBound)
        .put("sample_id", sampleId)
        .toString()

    internal companion object {
        fun from(o: JSONObject) = Reading(
            transport = o.getString("class"),
            kbps = o.getLong("kbps"),
            bytes = o.getLong("bytes"),
            ms = o.getLong("ms"),
            startedUnixMs = o.getLong("started_unix_ms"),
            lanes = o.getInt("lanes"),
            source = o.getString("source"),
            protocol = o.getString("protocol"),
            lowerBound = o.getBoolean("lower_bound"),
            sampleId = o.optString("sample_id", ""),
        )
    }
}

/** A reading with its age. */
data class ComparedReading(val reading: Reading, val ageSeconds: Long)

/** The direct and regular readings side by side. A reading is null when none is held. */
data class Comparison(
    val direct: ComparedReading?,
    val regular: ComparedReading?,
    val comparable: Boolean,
    val reason: String,
)

/** Something the client needs the app to do. It stays in [Status.actions] until the call that answers it. */
sealed interface Action {
    val id: String
    val generation: Long

    /** Enroll the device: call the server's enrollment with [nodeKey] and [connectionPath], then `setTicket` or `enrollFailed` with [enrollId]. */
    data class Enroll(
        override val id: String,
        override val generation: Long,
        val enrollId: String,
        /** `missing`, `renew`, `invalid_token`, `connection_path_changed` or `key_rotated`. Never send it to the server. */
        val reason: String,
        /** The public node key as the server's enrollment takes it: `nodekey:` and 64 lowercase hex digits. */
        val nodeKey: String,
        /** `automatic` or `direct_only`. */
        val connectionPath: String,
    ) : Action

    /** Fetch the capability document again and call `setCapability`. */
    data class RefreshCapability(override val id: String, override val generation: Long) : Action

    /** Replan [planId] as a regular plan (`media_transport: regular`). */
    data class Replan(
        override val id: String,
        override val generation: Long,
        val planId: String,
        val requireHttp11: Boolean,
        /** `path_lost`, `direct_unavailable`, `no_path` or `udp_slow`. Never send it to the server. */
        val reason: String,
    ) : Action

    /** The device is direct-only and the direct path ended: stop playing [planId] and say so. */
    data class StopDirectOnly(override val id: String, override val generation: Long, val planId: String) : Action

    /** Fetch a short regular sample of [planId], then `recordReading` it with [sampleId]. */
    data class RegularSample(
        override val id: String,
        override val generation: Long,
        val sampleId: String,
        val planId: String,
        val maxBytes: Long,
        val maxMs: Long,
        val requireHttp11: Boolean,
    ) : Action

    /** The loopback port changed: call `openPlan` again for each of [planIds] and restart those plans. */
    data class ReopenPlans(override val id: String, override val generation: Long, val planIds: List<String>) : Action

    /** An action type that a later contract version adds. Skip it. */
    data class Unknown(override val id: String, override val generation: Long, val type: String) : Action
}

/** A snapshot of the client. [generation] rises with every change. */
data class Status(
    val generation: Long,
    /** `off`, `starting`, `active` or `quiet`. */
    val engine: String,
    /** `local`, `direct`, `direct_mapped` or `regular`. */
    val path: String,
    /** `direct` or `regular`: the `media_transport` for the next start. */
    val advice: String,
    /** Empty, or why [advice] is regular. */
    val adviceReason: String,
    /**
     * `udp_blocked`, `udp_slow` and `direct_unavailable` while each holds, and `local_network_denied` when the OS refused a send
     * to the local network. For the app's own UI and logs.
     */
    val facts: List<String>,
    val lowPower: Boolean,
    val actions: List<Action>,
)

internal fun parsePlanRoute(json: String): PlanRoute {
    val o = JSONObject(json)
    return PlanRoute(
        plan = o.getJSONObject("plan").toString(),
        executor = if (o.getString("executor") == "gateway") PlanRoute.Executor.GATEWAY else PlanRoute.Executor.APP,
        requireHttp11 = o.getBoolean("require_http11"),
    )
}

internal fun parseProbeRoute(json: String) = ProbeRoute(JSONObject(json).getString("url"))

internal fun parseComparison(json: String): Comparison {
    val o = JSONObject(json)
    fun compared(name: String): ComparedReading? =
        o.optJSONObject(name)?.let { ComparedReading(Reading.from(it), it.optLong("age_s", 0)) }
    return Comparison(compared("direct"), compared("regular"), o.getBoolean("comparable"), o.optString("reason", ""))
}

internal fun parseStatus(json: String): Status {
    val o = JSONObject(json)
    return Status(
        generation = o.getLong("generation"),
        engine = o.getString("engine"),
        path = o.getString("path"),
        advice = o.getString("advice"),
        adviceReason = o.optString("advice_reason", ""),
        facts = o.optJSONArray("facts").strings(),
        lowPower = o.optBoolean("low_power", false),
        actions = o.optJSONArray("actions")?.let { list -> (0 until list.length()).map { parseAction(list.getJSONObject(it)) } } ?: emptyList(),
    )
}

private fun parseAction(o: JSONObject): Action {
    val id = o.getString("id")
    val generation = o.getLong("generation")
    return when (val type = o.getString("type")) {
        "enroll" -> Action.Enroll(id, generation, o.getString("enroll_id"), o.getString("reason"), o.getString("node_key"), o.getString("connection_path"))
        "refresh_capability" -> Action.RefreshCapability(id, generation)
        "replan" -> Action.Replan(id, generation, o.getString("plan_id"), o.getBoolean("require_http11"), o.getString("reason"))
        "stop_direct_only" -> Action.StopDirectOnly(id, generation, o.getString("plan_id"))
        "regular_sample" -> Action.RegularSample(
            id, generation, o.getString("sample_id"), o.getString("plan_id"), o.getLong("max_bytes"), o.getLong("max_ms"), o.getBoolean("require_http11"),
        )
        "reopen_plans" -> Action.ReopenPlans(id, generation, o.getJSONArray("plan_ids").strings())
        else -> Action.Unknown(id, generation, type)
    }
}

private fun JSONArray?.strings(): List<String> = this?.let { list -> (0 until list.length()).map { list.getString(it) } } ?: emptyList()
