package org.sagarsetu.app.sync

import android.app.Application
import androidx.room.Room
import androidx.test.core.app.ApplicationProvider
import androidx.test.ext.junit.runners.AndroidJUnit4
import kotlinx.coroutines.test.runTest
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import okhttp3.OkHttpClient
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder
import org.junit.runner.RunWith
import org.robolectric.annotation.Config
import org.sagarsetu.app.JvmSigner
import org.sagarsetu.app.data.OutboxDatabase
import org.sagarsetu.app.data.OutboxState
import org.sagarsetu.app.net.FakeTusServer
import org.sagarsetu.app.net.ReportApi
import org.sagarsetu.app.net.TusUploader
import org.sagarsetu.app.report.Attachment
import org.sagarsetu.app.report.Hazard
import org.sagarsetu.app.report.MediaKind
import org.sagarsetu.app.report.ReportDraft
import org.sagarsetu.app.report.ReportRepository
import org.sagarsetu.app.verify
import java.time.Instant
import java.util.concurrent.CopyOnWriteArrayList

/**
 * The outbox end to end on the JVM: a real Room database (Robolectric), a
 * fake API and a fake tus server over real HTTP.
 */
@RunWith(AndroidJUnit4::class)
@Config(sdk = [35], application = Application::class)
class SyncEngineTest {
    @get:Rule val tmp = TemporaryFolder()

    private lateinit var db: OutboxDatabase
    private val signer = JvmSigner()
    private val server = MockWebServer()
    private val tus = FakeTusServer()
    private val apiRequests = CopyOnWriteArrayList<RecordedRequest>()
    private val requestLog = CopyOnWriteArrayList<String>()

    /** What the fake API answers: 202, or a status code to return instead. */
    @Volatile private var apiStatus = 202
    @Volatile private var retryAfter: String? = null

    @Before
    fun setUp() {
        db = Room.inMemoryDatabaseBuilder(ApplicationProvider.getApplicationContext(), OutboxDatabase::class.java)
            .allowMainThreadQueries().build()
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                requestLog += "${request.method} ${request.url.encodedPath}"
                return if (request.url.encodedPath == "/v1/reports") {
                    apiRequests += request
                    MockResponse.Builder().code(apiStatus).apply {
                        retryAfter?.let { addHeader("Retry-After", it) }
                        if (apiStatus == 202) body("""{"id":"x","status":"accepted","duplicate":${apiRequests.size > 1}}""")
                    }.build()
                } else {
                    tus.dispatch(request)
                }
            }
        }
        server.start()
    }

    @After
    fun tearDown() {
        db.close()
        server.close()
    }

    private fun engine(apiBase: String = server.url("/").toString()) = SyncEngine(
        db.outbox(), ReportApi(OkHttpClient(), apiBase), TusUploader(OkHttpClient(), server.url("/files/").toString()),
        deviceKeyB64 = { signer.publicKeyB64 },
    )

    private val repo get() = ReportRepository(db.outbox(), signer, "test") {}

    private fun draft(withPhoto: Boolean = false) = ReportDraft(
        Hazard.COASTAL_FLOODING, 4, 19.07, 72.87, 8.0, Instant.now(), "water entering houses", "en",
        if (withPhoto) listOf(Attachment(MediaKind.PHOTO, tmp.newFile("p.jpg").apply { writeBytes(ByteArray(300_000) { it.toByte() }) })) else emptyList(),
    )

    @Test
    fun offlineReportStaysQueuedThenSendsOnceOnline() = runTest {
        val id = repo.submit(draft(withPhoto = true))

        // Offline: nothing is listening on the API address.
        val offline = engine(apiBase = "http://127.0.0.1:9").runOnce()
        assertTrue(offline is SyncOutcome.RetryIn)
        assertEquals(OutboxState.PENDING, db.outbox().report(id)!!.state)
        assertEquals(1, db.outbox().report(id)!!.attempts)

        // Back online.
        assertEquals(SyncOutcome.Idle, engine().runOnce())
        assertEquals(OutboxState.SENT, db.outbox().report(id)!!.state)
        assertEquals(OutboxState.DONE, db.outbox().mediaOf(id).single().state)
        assertEquals(1, apiRequests.size)
        assertEquals(1, tus.uploads.size)
    }

    @Test
    fun retriesResendIdenticalSignedBytes() = runTest {
        repo.submit(draft())
        apiStatus = 503
        engine().runOnce()
        apiStatus = 202
        engine().runOnce()

        assertEquals(2, apiRequests.size)
        val (a, b) = apiRequests
        val bodyA = a.body!!.toByteArray()
        assertTrue("retry must resend the same bytes", bodyA.contentEquals(b.body!!.toByteArray()))
        assertEquals(a.headers["X-Signature"], b.headers["X-Signature"])
        assertTrue(verify(signer.publicKeyB64, bodyA, a.headers["X-Signature"]!!))
    }

    @Test
    fun reportsGoBeforeMedia() = runTest {
        repo.submit(draft(withPhoto = true))
        repo.submit(draft())
        engine().runOnce()
        assertEquals(listOf("POST /v1/reports", "POST /v1/reports"), requestLog.take(2))
        assertTrue("media uploaded after the reports", requestLog.drop(2).all { it.contains("/files") })
        assertTrue(requestLog.size > 2)
    }

    @Test
    fun rejectedReportStopsRetryingAndDropsItsMedia() = runTest {
        apiStatus = 400
        val id = repo.submit(draft(withPhoto = true))
        assertEquals(SyncOutcome.Idle, engine().runOnce())
        assertEquals(OutboxState.REJECTED, db.outbox().report(id)!!.state)
        assertEquals(OutboxState.REJECTED, db.outbox().mediaOf(id).single().state)
        assertEquals(0, tus.uploads.size)
    }

    @Test
    fun serverRetryAfterIsHonoured() = runTest {
        repo.submit(draft())
        apiStatus = 503
        retryAfter = "300"
        val out = engine().runOnce()
        assertTrue(out is SyncOutcome.RetryIn && out.millis >= 300_000)
    }

    @Test
    fun flakyMediaUploadResumesOnNextPass() = runTest {
        val id = repo.submit(draft(withPhoto = true))
        tus.failNextPatches = 1
        assertTrue(engine().runOnce() is SyncOutcome.RetryIn)
        val m = db.outbox().mediaOf(id).single()
        assertEquals(OutboxState.PENDING, m.state)
        assertTrue("upload URL persisted for resume", m.uploadUrl != null)

        assertEquals(SyncOutcome.Idle, engine().runOnce())
        assertEquals(OutboxState.DONE, db.outbox().mediaOf(id).single().state)
        assertEquals(1, tus.uploads.size)
        assertEquals(300_000, tus.uploads.values.single().data.size())
    }
}
