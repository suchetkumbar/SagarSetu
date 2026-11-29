package org.sagarsetu.app.sync

import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import kotlin.random.Random

class BackoffTest {
    @Test
    fun growsExponentiallyWithinJitterBounds() {
        val r = Random(1)
        for (attempt in 1..8) {
            val exp = minOf(Backoff.CAP_MILLIS, Backoff.BASE_MILLIS shl (attempt - 1))
            repeat(200) {
                val d = Backoff.delayMillis(attempt, r)
                assertTrue("attempt $attempt: $d", d in exp / 2..exp)
            }
        }
    }

    @Test
    fun capsAtThirtyMinutes() {
        repeat(100) { assertTrue(Backoff.delayMillis(50) <= Backoff.CAP_MILLIS) }
    }

    @Test
    fun jitterActuallySpreadsRetries() {
        // 1000 phones regaining signal at once must not retry in lockstep.
        val delays = (1..1000).map { Backoff.delayMillis(3, Random(it)) }.toSet()
        assertTrue("expected spread, got ${delays.size} distinct values", delays.size > 900)
    }

    @Test
    fun serverRetryAfterWinsWhenLonger() {
        assertEquals(120_000L, Backoff.next(1, 120_000L, Random(0)))
        assertTrue(Backoff.next(5, 1_000L, Random(0)) >= 80_000L)
    }
}
