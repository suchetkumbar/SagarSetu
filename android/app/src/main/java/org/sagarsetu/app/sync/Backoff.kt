package org.sagarsetu.app.sync

import kotlin.math.min
import kotlin.random.Random

/**
 * Exponential backoff with "equal jitter": half the delay is fixed, half is
 * random. After a cyclone knocks out a cell tower, thousands of phones
 * regain signal at the same moment; jitter spreads their retries so they
 * don't hammer the API in synchronised waves. The fixed half guarantees a
 * minimum pause.
 */
object Backoff {
    const val BASE_MILLIS = 10_000L
    const val CAP_MILLIS = 30 * 60_000L

    fun delayMillis(attempt: Int, random: Random = Random.Default): Long {
        val n = attempt.coerceIn(1, 20)
        val exp = min(CAP_MILLIS, BASE_MILLIS shl (n - 1).coerceAtMost(17))
        val half = exp / 2
        return half + random.nextLong(half + 1)
    }

    /** The server's Retry-After wins if it asks for longer. */
    fun next(attempt: Int, retryAfterMillis: Long?, random: Random = Random.Default): Long =
        maxOf(delayMillis(attempt, random), retryAfterMillis ?: 0)
}
