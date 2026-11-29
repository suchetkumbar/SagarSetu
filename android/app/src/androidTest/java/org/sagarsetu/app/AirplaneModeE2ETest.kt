package org.sagarsetu.app

import android.content.Context
import android.graphics.Bitmap
import android.graphics.Color
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.util.Log
import androidx.exifinterface.media.ExifInterface
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import kotlinx.coroutines.delay
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.junit.runner.RunWith
import org.sagarsetu.app.data.OutboxState
import org.sagarsetu.app.media.PhotoCompressor
import org.sagarsetu.app.report.Attachment
import org.sagarsetu.app.report.Hazard
import org.sagarsetu.app.report.MediaKind
import org.sagarsetu.app.report.ReportDraft
import java.io.File
import java.time.Instant

/**
 * Phase 1 acceptance, on a real device or emulator against the local stack:
 *
 *   airplane mode ON → report with photo saved → nothing sent (stays queued)
 *   → airplane mode OFF → WorkManager delivers it, with no user action
 *   → report SENT and photo uploaded.
 *
 * `task android:e2e` then checks the database for exactly one row with
 * this test's marker. Run it with `task dev` active (port-forwards
 * 8090 and 1080).
 */
@RunWith(AndroidJUnit4::class)
class AirplaneModeE2ETest {
    private val instrumentation = InstrumentationRegistry.getInstrumentation()
    private val context: Context = instrumentation.targetContext
    private val app = context.applicationContext as SagarSetuApp
    private val marker = InstrumentationRegistry.getArguments().getString("e2eMarker") ?: "e2e-local-${System.currentTimeMillis()}"

    private fun shell(cmd: String) {
        instrumentation.uiAutomation.executeShellCommand(cmd).close()
    }

    private fun online(): Boolean {
        val cm = context.getSystemService(ConnectivityManager::class.java)
        val caps = cm.getNetworkCapabilities(cm.activeNetwork) ?: return false
        return caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
    }

    private suspend fun waitFor(what: String, timeoutMs: Long, cond: suspend () -> Boolean) =
        withTimeout(timeoutMs) { while (!cond()) delay(500) }.also { Log.i(TAG, "ok: $what") }

    @After
    fun restoreNetwork() = shell("cmd connectivity airplane-mode disable")

    @Test
    fun reportMadeInAirplaneModeIsDeliveredWhenConnectivityReturns() = runBlocking<Unit> {
        // 1. A camera-like photo with GPS EXIF, then the app's compression.
        val raw = File(context.cacheDir, "raw.jpg")
        Bitmap.createBitmap(3000, 2000, Bitmap.Config.ARGB_8888).apply { eraseColor(Color.rgb(20, 90, 160)) }
            .also { b -> raw.outputStream().use { b.compress(Bitmap.CompressFormat.JPEG, 95, it) } }
        ExifInterface(raw.absolutePath).apply { setLatLong(13.0827, 80.2707); saveAttributes() }
        assertTrue("fixture photo must carry GPS", ExifInterface(raw.absolutePath).latLong != null)

        val photo = PhotoCompressor.compress(raw, File(context.filesDir, "e2e-photo-$marker.jpg"))
        assertNull("compressed photo must not carry GPS EXIF", ExifInterface(photo.absolutePath).latLong)
        assertTrue("compressed photo should be small", photo.length() < 300_000)

        // 2. Use mobile data only, then go offline. The emulator's virtual Wi-Fi
        //    can't reach the host alias 10.0.2.2, and Android prefers Wi-Fi after
        //    airplane mode ends. Mobile data is also what fishermen actually use.
        shell("svc wifi disable")
        waitFor("on mobile data", 30_000) { online() }
        shell("cmd connectivity airplane-mode enable")
        waitFor("offline", 30_000) { !online() }

        // 3. Report through the real repository: signed by the Keystore key, enqueued, sync scheduled.
        val id = app.reports.submit(
            ReportDraft(
                Hazard.ABNORMAL_WAVES, 3, 13.0827, 80.2707, 15.0, Instant.now(),
                note = marker, lang = "en", attachments = listOf(Attachment(MediaKind.PHOTO, photo)),
            ),
        )
        Log.i(TAG, "report id=$id marker=$marker")

        // 4. While offline, nothing may leave the phone.
        delay(10_000)
        assertEquals(OutboxState.PENDING, app.db.outbox().report(id)!!.state)

        // 5. Connectivity returns. No user action from here on.
        shell("cmd connectivity airplane-mode disable")
        waitFor("online", 60_000) { online() }

        waitFor("report sent", 120_000) { app.db.outbox().report(id)!!.state == OutboxState.SENT }
        waitFor("photo uploaded", 120_000) { app.db.outbox().mediaOf(id).single().state == OutboxState.DONE }
        assertTrue("uploaded media is deleted from the phone", !photo.exists())
        Log.i(TAG, "E2E PASS id=$id marker=$marker")
    }

    private companion object {
        const val TAG = "SagarSetuE2E"
    }
}
