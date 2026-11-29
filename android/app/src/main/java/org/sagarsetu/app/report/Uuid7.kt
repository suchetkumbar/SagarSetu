package org.sagarsetu.app.report

import java.security.SecureRandom

/**
 * UUIDv7 (RFC 9562): 48-bit Unix-millisecond timestamp + random bits.
 * Generated on the phone, it is the report's idempotency key: every retry
 * reuses it, so the server stores the report once. Time ordering keeps the
 * server's primary-key index append-friendly.
 */
object Uuid7 {
    private val random = SecureRandom()

    fun generate(nowMillis: Long = System.currentTimeMillis()): String {
        val b = ByteArray(16)
        random.nextBytes(b)
        for (i in 0 until 6) {
            b[i] = (nowMillis ushr (40 - 8 * i)).toByte()
        }
        b[6] = ((b[6].toInt() and 0x0F) or 0x70).toByte() // version 7
        b[8] = ((b[8].toInt() and 0x3F) or 0x80).toByte() // RFC 4122 variant
        val hex = b.joinToString("") { "%02x".format(it) }
        return "${hex.substring(0, 8)}-${hex.substring(8, 12)}-${hex.substring(12, 16)}-" +
            "${hex.substring(16, 20)}-${hex.substring(20)}"
    }
}
