package org.sagarsetu.app

import android.util.Base64
import android.util.Log
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import com.google.firebase.messaging.FirebaseMessaging
import kotlinx.coroutines.delay
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.withTimeout
import org.junit.Assert.assertTrue
import org.junit.Test
import org.junit.runner.RunWith
import org.sagarsetu.app.push.PushRegistrar
import java.security.MessageDigest
import kotlin.coroutines.resume
import kotlin.coroutines.resumeWithException

/**
 * Phase 2 push E2E, phone half: obtain a real FCM token and register it with
 * the API for the area given by instrumentation args (pushLat/pushLon). The
 * host half (tests/e2e TestAlertReachesPhone) then raises an incident there,
 * verifies it, issues an alert, and checks this phone got the notification.
 */
@RunWith(AndroidJUnit4::class)
class PushRegistrationE2ETest {
    private val context = InstrumentationRegistry.getInstrumentation().targetContext
    private val args = InstrumentationRegistry.getArguments()

    @Test
    fun registersRealFcmTokenForArea() = runBlocking<Unit> {
        assertTrue("build has no google-services.json", BuildConfig.PUSH_ENABLED)
        val lat = args.getString("pushLat")?.toDouble() ?: 12.9
        val lon = args.getString("pushLon")?.toDouble() ?: 80.2

        val token = withTimeout(60_000) {
            suspendCancellableCoroutine { cont ->
                FirebaseMessaging.getInstance().token
                    .addOnSuccessListener { cont.resume(it) }
                    .addOnFailureListener { cont.resumeWithException(it) }
            }
        }
        assertTrue("FCM token looks wrong", token.length > 100)

        PushRegistrar.onToken(context, token)
        PushRegistrar.onLocation(context, lat, lon)
        val prefs = context.getSharedPreferences("push", 0)
        withTimeout(90_000) { while (prefs.getBoolean("dirty", true)) delay(500) }

        val app = context.applicationContext as SagarSetuApp
        val spki = Base64.decode(app.signer.publicKeyB64, Base64.NO_WRAP)
        val deviceId = MessageDigest.getInstance("SHA-256").digest(spki).take(16).joinToString("") { "%02x".format(it) }
        Log.i("SagarSetuE2E", "PUSH REGISTERED device_id=$deviceId lat=${PushRegistrar.coarse(lat)} lon=${PushRegistrar.coarse(lon)}")
    }
}
