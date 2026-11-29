package org.sagarsetu.app.report

import org.sagarsetu.app.crypto.ReportSigner
import org.sagarsetu.app.data.OutboxDao
import org.sagarsetu.app.data.OutboxMedia
import org.sagarsetu.app.data.OutboxReport
import java.io.File
import java.time.Instant

/** A finished attachment: compressed, in app-private storage. */
data class Attachment(val kind: MediaKind, val file: File)

/** What the user entered on the report screen. */
data class ReportDraft(
    val hazard: Hazard,
    val severity: Int,
    val lat: Double,
    val lon: Double,
    val accuracyM: Double,
    val observedAt: Instant,
    val note: String?,
    val lang: String?,
    val attachments: List<Attachment>,
)

/**
 * Turns a draft into signed, outbox-ready rows. Everything is signed at
 * creation, once: the outbox then holds immutable bytes that every retry
 * resends unchanged.
 */
class ReportRepository(
    private val dao: OutboxDao,
    private val signer: ReportSigner,
    private val appVersion: String,
    private val onEnqueued: () -> Unit,
) {
    suspend fun submit(draft: ReportDraft): String {
        require(draft.severity in 1..4) { "severity must be 1..4" }
        require(draft.attachments.size <= ReportPayload.MAX_MEDIA) { "too many attachments" }
        val reportId = Uuid7.generate()
        val mediaIds = draft.attachments.map { Uuid7.generate() }

        val payload = ReportPayload(
            id = reportId,
            deviceKey = signer.publicKeyB64,
            hazard = draft.hazard.wire,
            severity = draft.severity,
            lat = draft.lat,
            lon = draft.lon,
            accuracyM = draft.accuracyM.coerceIn(0.0, 10_000.0),
            observedAt = ReportPayload.timestamp(draft.observedAt),
            note = draft.note?.trim()?.take(ReportPayload.MAX_NOTE_CHARS)?.ifEmpty { null },
            lang = draft.lang,
            media = draft.attachments.zip(mediaIds) { a, id -> MediaRef(id, a.kind.wire) }.ifEmpty { null },
            appVersion = appVersion,
        )
        val body = payload.toBytes()
        val report = OutboxReport(
            id = reportId, body = body, signature = signer.sign(body),
            hazard = draft.hazard.wire, severity = draft.severity, createdAt = System.currentTimeMillis(),
        )
        val media = draft.attachments.zip(mediaIds) { a, id ->
            val size = a.file.length()
            OutboxMedia(
                id = id, reportId = reportId, kind = a.kind.wire, filePath = a.file.absolutePath, size = size,
                signature = signer.sign(mediaSigningString(id, reportId, a.kind.wire, size)),
            )
        }
        dao.enqueue(report, media)
        onEnqueued()
        return reportId
    }
}
