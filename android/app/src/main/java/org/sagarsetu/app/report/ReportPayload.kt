package org.sagarsetu.app.report

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json
import java.time.Instant
import java.time.temporal.ChronoUnit

/** Hazard types: must match the server enum (contracts/openapi). */
enum class Hazard(val wire: String) {
    ABNORMAL_WAVES("abnormal_waves"),
    COASTAL_FLOODING("coastal_flooding"),
    EROSION("erosion"),
    UNUSUAL_SEA("unusual_sea"),
    OTHER("other"),
}

enum class MediaKind(val wire: String) { PHOTO("photo"), VIDEO("video"), AUDIO("audio") }

@Serializable
data class MediaRef(val id: String, val kind: String)

/**
 * Wire format v1 of POST /v1/reports. Field names are the contract; the
 * server rejects unknown fields, and a JVM test checks this class against
 * the shared contract fixture.
 */
@Serializable
data class ReportPayload(
    val v: Int = 1,
    val id: String,
    @SerialName("device_key") val deviceKey: String,
    val hazard: String,
    val severity: Int,
    val lat: Double,
    val lon: Double,
    @SerialName("accuracy_m") val accuracyM: Double,
    @SerialName("observed_at") val observedAt: String,
    val note: String? = null,
    val lang: String? = null,
    val media: List<MediaRef>? = null,
    @SerialName("app_version") val appVersion: String? = null,
) {
    /** The exact bytes that are signed, stored in the outbox and resent on every retry. */
    fun toBytes(): ByteArray = json.encodeToString(serializer(), this).toByteArray(Charsets.UTF_8)

    companion object {
        const val MAX_NOTE_CHARS = 500
        const val MAX_MEDIA = 4

        val json = Json {
            encodeDefaults = true // "v":1 must always be present
            explicitNulls = false // omit absent optional fields
        }

        /** RFC 3339 in UTC with second precision, as the server parses it. */
        fun timestamp(instant: Instant): String = instant.truncatedTo(ChronoUnit.SECONDS).toString()
    }
}

/**
 * The bytes a device signs to authorise one tus upload. They bind it to a
 * report, a kind and an exact size; this must match the server byte for byte.
 */
fun mediaSigningString(mediaId: String, reportId: String, kind: String, size: Long): ByteArray =
    "sagarsetu-media-v1\n$mediaId\n$reportId\n$kind\n$size".toByteArray(Charsets.UTF_8)
