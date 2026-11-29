package org.sagarsetu.app.report

import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import java.util.UUID

class Uuid7Test {
    @Test
    fun formatVersionAndVariant() {
        repeat(1000) {
            val s = Uuid7.generate()
            assertTrue(s, Regex("^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$").matches(s))
            val u = UUID.fromString(s)
            assertEquals(7, u.version())
            assertEquals(2, u.variant())
        }
    }

    @Test
    fun embedsTimestampAndSortsByTime() {
        val t = 1_764_398_400_000L
        val a = Uuid7.generate(t)
        val b = Uuid7.generate(t + 1)
        assertEquals(t, a.replace("-", "").substring(0, 12).toLong(16))
        assertTrue("later id must sort after earlier", a < b)
    }

    @Test
    fun unique() {
        val ids = (1..10_000).map { Uuid7.generate(42) }.toSet()
        assertEquals(10_000, ids.size)
    }
}
