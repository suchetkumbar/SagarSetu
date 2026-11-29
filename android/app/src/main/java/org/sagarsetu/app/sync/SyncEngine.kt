package org.sagarsetu.app.sync

import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import org.sagarsetu.app.data.OutboxDao
import org.sagarsetu.app.net.ReportApi
import org.sagarsetu.app.net.SubmitResult
import org.sagarsetu.app.net.TusUploader
import org.sagarsetu.app.net.UploadItem
import org.sagarsetu.app.net.UploadResult
import java.io.File

/** What the scheduler should do after a pass. */
sealed interface SyncOutcome {
    data object Idle : SyncOutcome
    data class RetryIn(val millis: Long) : SyncOutcome
}

/**
 * Drains the outbox. It has no WorkManager dependency, so it can be
 * unit-tested.
 *
 * Order matters (the on-device priority lane): every pending report goes
 * first, and media only after its report is accepted. On a 2G link, a 3 MB
 * photo must never hold back a 1 KB life-safety report.
 */
class SyncEngine(
    private val dao: OutboxDao,
    private val api: ReportApi,
    private val tus: TusUploader,
    private val deviceKeyB64: () -> String,
    private val now: () -> Long = System::currentTimeMillis,
    /** Operational log: IDs and error reasons only, never location or note text. */
    private val log: (String) -> Unit = {},
) {
    suspend fun runOnce(): SyncOutcome = lock.withLock {
        // Keep going until the outbox is empty or something must wait, so
        // reports created mid-pass are not left behind.
        while (true) {
            val reports = dao.pendingReports()
            for (r in reports) {
                when (val res = api.submit(r.body, r.signature)) {
                    is SubmitResult.Accepted -> {
                        dao.markSent(r.id, now())
                        log("report ${r.id} accepted after ${r.attempts + 1} attempt(s)${if (res.duplicate) " (duplicate)" else ""}")
                    }
                    is SubmitResult.Rejected -> {
                        dao.markRejected(r.id, "HTTP ${res.status}: ${res.reason}")
                        dao.rejectMediaOf(r.id, "report rejected")
                    }
                    is SubmitResult.Retryable -> {
                        dao.recordReportAttempt(r.id, now(), res.reason)
                        val wait = Backoff.next(r.attempts + 1, res.retryAfterMillis)
                        log("report ${r.id} attempt ${r.attempts + 1} failed (${res.reason}); retry in ${wait / 1000}s")
                        return SyncOutcome.RetryIn(wait)
                    }
                }
            }

            val media = dao.pendingMedia()
            for (m in media) {
                val file = File(m.filePath)
                if (!file.exists()) {
                    dao.markMediaRejected(m.id, "file missing")
                    log("media ${m.id} rejected (file missing)")
                    continue
                }
                val item = UploadItem(m.id, m.reportId, m.kind, file, m.size, deviceKeyB64(), m.signature, m.uploadUrl)
                when (val res = tus.upload(item) { url, offset -> dao.saveUploadProgress(m.id, url, offset) }) {
                    UploadResult.Done -> {
                        dao.markMediaDone(m.id)
                        log("media ${m.id} uploaded")
                        file.delete() // uploaded media is not kept on the phone
                    }
                    is UploadResult.Rejected -> {
                        dao.markMediaRejected(m.id, "HTTP ${res.status}: ${res.reason}")
                        log("media ${m.id} rejected (HTTP ${res.status})")
                    }
                    is UploadResult.Retryable -> {
                        dao.recordMediaAttempt(m.id, res.reason)
                        log("media ${m.id} upload interrupted (${res.reason}); will resume")
                        return SyncOutcome.RetryIn(Backoff.next(m.attempts + 1, null))
                    }
                }
            }

            // Nothing was left to do this pass, so the outbox is drained.
            // Otherwise loop: accepted reports may have unlocked their media,
            // and new reports may have arrived.
            if (reports.isEmpty() && media.isEmpty()) return SyncOutcome.Idle
        }
        @Suppress("UNREACHABLE_CODE")
        error("unreachable")
    }

    companion object {
        /** One drain at a time per process, whichever worker triggered it. */
        private val lock = Mutex()
    }
}
