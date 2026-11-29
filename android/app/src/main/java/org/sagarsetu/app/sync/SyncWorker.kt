package org.sagarsetu.app.sync

import android.content.Context
import androidx.work.BackoffPolicy
import androidx.work.Constraints
import androidx.work.CoroutineWorker
import androidx.work.ExistingWorkPolicy
import androidx.work.NetworkType
import androidx.work.OneTimeWorkRequestBuilder
import androidx.work.WorkManager
import androidx.work.WorkerParameters
import org.sagarsetu.app.SagarSetuApp
import java.util.concurrent.TimeUnit

/**
 * Background sync. WorkManager survives process death and reboots, and its
 * network constraint means work queued in airplane mode runs by itself when
 * connectivity returns. That is the Phase 1 acceptance criterion.
 */
class SyncWorker(context: Context, params: WorkerParameters) : CoroutineWorker(context, params) {
    override suspend fun doWork(): Result {
        val engine = (applicationContext as SagarSetuApp).syncEngine
        return try {
            when (val outcome = engine.runOnce()) {
                SyncOutcome.Idle -> Result.success()
                is SyncOutcome.RetryIn -> {
                    // Our own jittered delay; WorkManager's built-in backoff
                    // has no jitter.
                    SyncScheduler.retry(applicationContext, outcome.millis)
                    Result.success()
                }
            }
        } catch (e: Exception) {
            // Unexpected (e.g. disk full). WorkManager's backoff covers it.
            Result.retry()
        }
    }
}

object SyncScheduler {
    private const val NOW = "sync-now"
    private const val RETRY = "sync-retry"

    private val online = Constraints.Builder().setRequiredNetworkType(NetworkType.CONNECTED).build()

    /** Trigger right after a report is saved. It waits for connectivity if offline. */
    fun syncNow(context: Context) {
        val req = OneTimeWorkRequestBuilder<SyncWorker>()
            .setConstraints(online)
            .setBackoffCriteria(BackoffPolicy.EXPONENTIAL, 30, TimeUnit.SECONDS)
            .build()
        // APPEND_OR_REPLACE: if a sync is running, run again after it, so a
        // report saved mid-sync is never skipped.
        WorkManager.getInstance(context).enqueueUniqueWork(NOW, ExistingWorkPolicy.APPEND_OR_REPLACE, req)
    }

    /**
     * A delayed retry. APPEND_OR_REPLACE, not REPLACE: this is usually called
     * from inside a running sync-retry worker, and REPLACE would cancel that
     * running worker (itself) and lose the newly scheduled retry. Found by the
     * airplane-mode E2E test.
     */
    fun retry(context: Context, delayMillis: Long) {
        val req = OneTimeWorkRequestBuilder<SyncWorker>()
            .setConstraints(online)
            .setInitialDelay(delayMillis, TimeUnit.MILLISECONDS)
            .setBackoffCriteria(BackoffPolicy.EXPONENTIAL, 30, TimeUnit.SECONDS)
            .build()
        WorkManager.getInstance(context).enqueueUniqueWork(RETRY, ExistingWorkPolicy.APPEND_OR_REPLACE, req)
    }
}
