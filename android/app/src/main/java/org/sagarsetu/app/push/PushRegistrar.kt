package org.sagarsetu.app.push

import android.content.Context
import androidx.work.BackoffPolicy
import androidx.work.Constraints
import androidx.work.CoroutineWorker
import androidx.work.ExistingWorkPolicy
import androidx.work.NetworkType
import androidx.work.OneTimeWorkRequestBuilder
import androidx.work.WorkManager
import androidx.work.WorkerParameters
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import org.sagarsetu.app.BuildConfig
import org.sagarsetu.app.SagarSetuApp
import org.sagarsetu.app.net.SubmitResult
import org.sagarsetu.app.report.ReportPayload
import java.time.Instant
import java.util.Locale
import java.util.concurrent.TimeUnit
import kotlin.math.roundToLong

/** Body of POST /v1/devices/push (contract: pkg/report/push.go). */
@Serializable
data class PushRegistrationPayload(
    val v: Int = 1,
    @SerialName("device_key") val deviceKey: String,
    @SerialName("push_token") val pushToken: String,
    val lat: Double,
    val lon: Double,
    val locale: String? = null,
    @SerialName("app_version") val appVersion: String? = null,
    @SerialName("sent_at") val sentAt: String,
) {
    fun toBytes(): ByteArray = ReportPayload.json.encodeToString(serializer(), this).toByteArray(Charsets.UTF_8)
}

/**
 * Keeps the server's record of "where to send alerts for this phone" current.
 *
 * Privacy: only a location rounded to 0.01° (about 1 km) is ever sent for push
 * targeting; the server snaps it again regardless. Re-registration happens
 * only when the token changes or the phone moves to another ~1 km cell, which
 * avoids tracking-by-frequency.
 */
object PushRegistrar {
    private const val PREFS = "push"
    private const val WORK = "push-register"

    fun coarse(v: Double): Double = (v * 100).roundToLong() / 100.0

    fun onToken(context: Context, token: String) {
        prefs(context).edit().putString("token", token).putBoolean("dirty", true).apply()
        schedule(context)
    }

    fun onLocation(context: Context, lat: Double, lon: Double) {
        val p = prefs(context)
        val cLat = coarse(lat)
        val cLon = coarse(lon)
        if (p.getFloat("lat", Float.NaN).toDouble() == cLat && p.getFloat("lon", Float.NaN).toDouble() == cLon) return
        p.edit().putFloat("lat", cLat.toFloat()).putFloat("lon", cLon.toFloat()).putBoolean("dirty", true).apply()
        schedule(context)
    }

    private fun prefs(context: Context) = context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)

    private fun schedule(context: Context) {
        if (!BuildConfig.PUSH_ENABLED) return
        val req = OneTimeWorkRequestBuilder<PushRegisterWorker>()
            .setConstraints(Constraints.Builder().setRequiredNetworkType(NetworkType.CONNECTED).build())
            .setBackoffCriteria(BackoffPolicy.EXPONENTIAL, 30, TimeUnit.SECONDS)
            .build()
        WorkManager.getInstance(context).enqueueUniqueWork(WORK, ExistingWorkPolicy.REPLACE, req)
    }

    /** Builds and signs the registration if there is something new to send. */
    internal fun pending(context: Context): Pair<ByteArray, String>? {
        val p = prefs(context)
        if (!p.getBoolean("dirty", false)) return null
        val token = p.getString("token", null) ?: return null
        val lat = p.getFloat("lat", Float.NaN)
        val lon = p.getFloat("lon", Float.NaN)
        if (lat.isNaN() || lon.isNaN()) return null // no location yet: nothing useful to register
        val signer = (context.applicationContext as SagarSetuApp).signer
        val body = PushRegistrationPayload(
            deviceKey = signer.publicKeyB64, pushToken = token, lat = lat.toDouble(), lon = lon.toDouble(),
            locale = Locale.getDefault().language, appVersion = BuildConfig.VERSION_NAME,
            sentAt = ReportPayload.timestamp(Instant.now()),
        ).toBytes()
        return body to signer.sign(body)
    }

    internal fun markClean(context: Context) = prefs(context).edit().putBoolean("dirty", false).apply()
}

class PushRegisterWorker(context: Context, params: WorkerParameters) : CoroutineWorker(context, params) {
    override suspend fun doWork(): Result {
        val (body, sig) = PushRegistrar.pending(applicationContext) ?: return Result.success()
        val api = (applicationContext as SagarSetuApp).api
        return when (val r = api.registerPush(body, sig)) {
            is SubmitResult.Accepted -> {
                PushRegistrar.markClean(applicationContext)
                android.util.Log.i("SagarSetuPush", "push registration accepted")
                Result.success()
            }
            is SubmitResult.Rejected -> {
                android.util.Log.w("SagarSetuPush", "push registration rejected: HTTP ${r.status}")
                Result.failure()
            }
            is SubmitResult.Retryable -> Result.retry()
        }
    }
}
