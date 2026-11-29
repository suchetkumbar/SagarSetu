package org.sagarsetu.app

import android.app.Application
import okhttp3.OkHttpClient
import org.sagarsetu.app.crypto.KeystoreSigner
import org.sagarsetu.app.crypto.ReportSigner
import org.sagarsetu.app.data.OutboxDatabase
import org.sagarsetu.app.net.ReportApi
import org.sagarsetu.app.net.TusUploader
import com.google.firebase.messaging.FirebaseMessaging
import org.sagarsetu.app.push.AlertMessagingService
import org.sagarsetu.app.push.PushRegistrar
import org.sagarsetu.app.report.ReportRepository
import org.sagarsetu.app.sync.SyncEngine
import org.sagarsetu.app.sync.SyncScheduler
import java.util.concurrent.TimeUnit

/** Manual dependency wiring: a DI framework would cost APK size and start-up time for six objects. */
class SagarSetuApp : Application() {
    val signer: ReportSigner by lazy { KeystoreSigner() }

    val db by lazy { OutboxDatabase.get(this) }

    /** Timeouts sized for 2G: slow but alive links must not be cut off. */
    private val http by lazy {
        OkHttpClient.Builder()
            .connectTimeout(30, TimeUnit.SECONDS)
            .readTimeout(60, TimeUnit.SECONDS)
            .writeTimeout(60, TimeUnit.SECONDS)
            .retryOnConnectionFailure(false) // the outbox owns retries
            .build()
    }

    val api by lazy { ReportApi(http, BuildConfig.API_BASE_URL) }

    val syncEngine by lazy {
        SyncEngine(
            dao = db.outbox(),
            api = api,
            tus = TusUploader(http, BuildConfig.TUS_URL),
            deviceKeyB64 = { signer.publicKeyB64 },
            log = { android.util.Log.i("SagarSetuSync", it) },
        )
    }

    val reports by lazy {
        ReportRepository(db.outbox(), signer, BuildConfig.VERSION_NAME) { SyncScheduler.syncNow(this) }
    }

    override fun onCreate() {
        super.onCreate()
        // Anything left in the outbox (app killed, phone rebooted) is retried.
        SyncScheduler.syncNow(this)
        AlertMessagingService.createChannel(this)
        if (BuildConfig.PUSH_ENABLED) {
            // The token can rotate; onNewToken covers that, and this covers first start.
            FirebaseMessaging.getInstance().token.addOnSuccessListener { PushRegistrar.onToken(this, it) }
        }
    }
}
