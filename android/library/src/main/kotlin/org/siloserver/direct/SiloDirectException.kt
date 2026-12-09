package org.siloserver.direct

/** The error codes of contract v1. */
enum class ErrorCode(internal val wire: String) {
    /** The answer or action named is no longer current. Read [SiloDirectClient.status] and act on what it lists. */
    STALE("stale"),

    /** The client is closed. */
    CLOSED("closed"),

    /** The plan cannot be carried on the direct path. Play it as the server planned it. */
    PLAN_NOT_RUNNABLE("plan_not_runnable"),

    /** An argument is malformed. */
    INVALID_ARGUMENT("invalid_argument"),

    /** No direct path became ready in time. */
    NOT_READY("not_ready"),

    /** Anything else. */
    INTERNAL("internal"),
}

/**
 * A call failed. [code] says what to do; [detail] is text for a log. A detail never holds a header value, a token or
 * a URL query.
 */
class SiloDirectException(val code: ErrorCode, val detail: String? = null, cause: Throwable? = null) :
    Exception(if (detail == null) code.wire else "${code.wire}: $detail", cause)

// The Go side reports an error as its text: a code, then optionally ": " and a detail. Text that is not a code
// becomes INTERNAL with no detail, because its text could name a URL.
internal fun Throwable.asDirect(): SiloDirectException {
    if (this is SiloDirectException) return this
    val text = message.orEmpty()
    val code = text.substringBefore(": ")
    val known = ErrorCode.entries.firstOrNull { it.wire == code } ?: return SiloDirectException(ErrorCode.INTERNAL, null, this)
    val detail = if (text.contains(": ")) text.substringAfter(": ") else null
    return SiloDirectException(known, detail, this)
}
