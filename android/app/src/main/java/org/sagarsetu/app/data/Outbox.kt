package org.sagarsetu.app.data

import android.content.Context
import androidx.room.Dao
import androidx.room.Database
import androidx.room.Entity
import androidx.room.ForeignKey
import androidx.room.Index
import androidx.room.Insert
import androidx.room.PrimaryKey
import androidx.room.Query
import androidx.room.Room
import androidx.room.RoomDatabase
import androidx.room.Transaction
import kotlinx.coroutines.flow.Flow

/**
 * Outbox states. A report leaves PENDING only on a definitive server answer:
 * 202 means SENT, 4xx means REJECTED. Network errors and 5xx keep it PENDING.
 */
object OutboxState {
    const val PENDING = "pending"
    const val SENT = "sent"
    const val REJECTED = "rejected"
    const val DONE = "done" // media fully uploaded
}

@Entity(tableName = "outbox_reports")
data class OutboxReport(
    @PrimaryKey val id: String, // UUIDv7 = server idempotency key
    /** Exact signed bytes. Retries resend these, never a re-serialisation. */
    val body: ByteArray,
    val signature: String,
    val hazard: String,
    val severity: Int,
    val createdAt: Long,
    val state: String = OutboxState.PENDING,
    val attempts: Int = 0,
    val lastAttemptAt: Long? = null,
    val lastError: String? = null,
    val sentAt: Long? = null,
) {
    override fun equals(other: Any?) = other is OutboxReport && other.id == id && other.state == state && other.attempts == attempts
    override fun hashCode() = id.hashCode()
}

@Entity(
    tableName = "outbox_media",
    foreignKeys = [ForeignKey(entity = OutboxReport::class, parentColumns = ["id"], childColumns = ["reportId"], onDelete = ForeignKey.CASCADE)],
    indices = [Index("reportId")],
)
data class OutboxMedia(
    @PrimaryKey val id: String,
    val reportId: String,
    val kind: String,
    /** App-private file: already compressed and EXIF-stripped. */
    val filePath: String,
    val size: Long,
    /** Signature over mediaSigningString(id, reportId, kind, size). */
    val signature: String,
    /** tus upload URL once created, so uploads resume instead of restarting. */
    val uploadUrl: String? = null,
    val offset: Long = 0,
    val state: String = OutboxState.PENDING,
    val attempts: Int = 0,
    val lastError: String? = null,
)

/** One row of the "my reports" list. */
data class ReportStatus(
    val id: String,
    val hazard: String,
    val severity: Int,
    val createdAt: Long,
    val state: String,
    val lastError: String?,
    val mediaTotal: Int,
    val mediaDone: Int,
)

@Dao
interface OutboxDao {
    @Insert
    suspend fun insertReport(report: OutboxReport)

    @Insert
    suspend fun insertMedia(media: List<OutboxMedia>)

    /** Report and media are stored atomically: never a report without its attachments. */
    @Transaction
    suspend fun enqueue(report: OutboxReport, media: List<OutboxMedia>) {
        insertReport(report)
        if (media.isNotEmpty()) insertMedia(media)
    }

    /** Oldest first: earlier observations are usually the most urgent context. */
    @Query("SELECT * FROM outbox_reports WHERE state = 'pending' ORDER BY createdAt LIMIT :limit")
    suspend fun pendingReports(limit: Int = 50): List<OutboxReport>

    /** Media is only uploaded once its report was accepted (safety metadata first). */
    @Query(
        """SELECT m.* FROM outbox_media m JOIN outbox_reports r ON r.id = m.reportId
           WHERE m.state = 'pending' AND r.state = 'sent' ORDER BY r.createdAt LIMIT :limit""",
    )
    suspend fun pendingMedia(limit: Int = 20): List<OutboxMedia>

    @Query("UPDATE outbox_reports SET state = 'sent', sentAt = :now, lastError = NULL WHERE id = :id")
    suspend fun markSent(id: String, now: Long)

    @Query("UPDATE outbox_reports SET state = 'rejected', lastError = :reason WHERE id = :id")
    suspend fun markRejected(id: String, reason: String)

    @Query("UPDATE outbox_media SET state = 'rejected', lastError = :reason WHERE reportId = :reportId AND state = 'pending'")
    suspend fun rejectMediaOf(reportId: String, reason: String)

    @Query("UPDATE outbox_reports SET attempts = attempts + 1, lastAttemptAt = :now, lastError = :error WHERE id = :id")
    suspend fun recordReportAttempt(id: String, now: Long, error: String)

    @Query("UPDATE outbox_media SET uploadUrl = :url, offset = :offset WHERE id = :id")
    suspend fun saveUploadProgress(id: String, url: String?, offset: Long)

    @Query("UPDATE outbox_media SET state = 'done', offset = size, lastError = NULL WHERE id = :id")
    suspend fun markMediaDone(id: String)

    @Query("UPDATE outbox_media SET state = 'rejected', lastError = :reason WHERE id = :id")
    suspend fun markMediaRejected(id: String, reason: String)

    @Query("UPDATE outbox_media SET attempts = attempts + 1, lastError = :error WHERE id = :id")
    suspend fun recordMediaAttempt(id: String, error: String)

    @Query("SELECT * FROM outbox_reports WHERE id = :id")
    suspend fun report(id: String): OutboxReport?

    @Query("SELECT * FROM outbox_media WHERE reportId = :reportId")
    suspend fun mediaOf(reportId: String): List<OutboxMedia>

    @Query(
        """SELECT r.id, r.hazard, r.severity, r.createdAt, r.state, r.lastError,
                  (SELECT count(*) FROM outbox_media m WHERE m.reportId = r.id) AS mediaTotal,
                  (SELECT count(*) FROM outbox_media m WHERE m.reportId = r.id AND m.state = 'done') AS mediaDone
           FROM outbox_reports r ORDER BY r.createdAt DESC LIMIT 30""",
    )
    fun recent(): Flow<List<ReportStatus>>

    @Query("SELECT count(*) FROM outbox_reports WHERE state = 'pending'")
    suspend fun pendingReportCount(): Int

    @Query("SELECT count(*) FROM outbox_media m JOIN outbox_reports r ON r.id = m.reportId WHERE m.state = 'pending' AND r.state = 'sent'")
    suspend fun pendingMediaCount(): Int
}

@Database(entities = [OutboxReport::class, OutboxMedia::class], version = 1, exportSchema = true)
abstract class OutboxDatabase : RoomDatabase() {
    abstract fun outbox(): OutboxDao

    companion object {
        @Volatile private var instance: OutboxDatabase? = null

        fun get(context: Context): OutboxDatabase = instance ?: synchronized(this) {
            instance ?: Room.databaseBuilder(context.applicationContext, OutboxDatabase::class.java, "outbox.db")
                .build().also { instance = it }
        }
    }
}
