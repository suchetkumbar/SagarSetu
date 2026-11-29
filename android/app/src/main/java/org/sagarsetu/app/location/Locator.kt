package org.sagarsetu.app.location

import android.annotation.SuppressLint
import android.content.Context
import android.location.Location
import android.location.LocationListener
import android.location.LocationManager
import android.os.Build
import android.os.Looper
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.withTimeoutOrNull
import java.util.concurrent.Executors
import kotlin.coroutines.resume

data class Fix(val lat: Double, val lon: Double, val accuracyM: Double, val timeMillis: Long)

/**
 * One-shot location using the platform LocationManager, not Google Play
 * Services. GPS needs no network, so it works in airplane-mode-like
 * conditions, and it works on phones without Play Services.
 * Callers must hold ACCESS_FINE_LOCATION or ACCESS_COARSE_LOCATION.
 */
class Locator(context: Context) {
    private val lm = context.getSystemService(Context.LOCATION_SERVICE) as LocationManager

    @SuppressLint("MissingPermission")
    suspend fun current(timeoutMillis: Long = 30_000): Fix? {
        val providers = listOf(LocationManager.GPS_PROVIDER, LocationManager.NETWORK_PROVIDER).filter {
            runCatching { lm.isProviderEnabled(it) }.getOrDefault(false)
        }
        if (providers.isEmpty()) return lastKnown()
        val fresh = withTimeoutOrNull(timeoutMillis) { single(providers.first()) }
        return fresh?.toFix() ?: lastKnown()
    }

    @SuppressLint("MissingPermission")
    private suspend fun single(provider: String): Location? = suspendCancellableCoroutine { cont ->
        if (Build.VERSION.SDK_INT >= 30) {
            val exec = Executors.newSingleThreadExecutor()
            lm.getCurrentLocation(provider, null, exec) { loc ->
                exec.shutdown()
                if (cont.isActive) cont.resume(loc)
            }
        } else {
            val listener = object : LocationListener {
                override fun onLocationChanged(location: Location) {
                    if (cont.isActive) cont.resume(location)
                }
                @Deprecated("Deprecated in API 29")
                override fun onStatusChanged(provider: String?, status: Int, extras: android.os.Bundle?) {}
                override fun onProviderEnabled(provider: String) {}
                override fun onProviderDisabled(provider: String) {}
            }
            @Suppress("DEPRECATION")
            lm.requestSingleUpdate(provider, listener, Looper.getMainLooper())
            cont.invokeOnCancellation { lm.removeUpdates(listener) }
        }
    }

    /** A cached fix up to 10 minutes old is better than none in an emergency. */
    @SuppressLint("MissingPermission")
    private fun lastKnown(): Fix? = listOf(LocationManager.GPS_PROVIDER, LocationManager.NETWORK_PROVIDER, LocationManager.PASSIVE_PROVIDER)
        .mapNotNull { runCatching { lm.getLastKnownLocation(it) }.getOrNull() }
        .filter { System.currentTimeMillis() - it.time < 10 * 60_000 }
        .maxByOrNull { it.time }
        ?.toFix()

    private fun Location.toFix() = Fix(latitude, longitude, if (hasAccuracy()) accuracy.toDouble() else 100.0, time)
}
