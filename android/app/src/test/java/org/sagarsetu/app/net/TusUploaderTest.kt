package org.sagarsetu.app.net

import kotlinx.coroutines.test.runTest
import mockwebserver3.MockWebServer
import okhttp3.OkHttpClient
import org.junit.After
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder
import java.io.File
import java.util.Base64
import kotlin.random.Random

class TusUploaderTest {
    @get:Rule val tmp = TemporaryFolder()

    private val server = MockWebServer()
    private val tus = FakeTusServer()
    private lateinit var uploader: TusUploader

    @Before
    fun setUp() {
        server.dispatcher = tus
        server.start()
        uploader = TusUploader(
            OkHttpClient(), server.url("/files/").toString(), chunkSize = 64 * 1024,
            encode = { Base64.getEncoder().encodeToString(it) },
        )
    }

    @After
    fun tearDown() = server.close()

    private fun file(size: Int): File = tmp.newFile().apply { writeBytes(Random(7).nextBytes(size)) }

    private fun item(f: File, url: String? = null) =
        UploadItem("media-1", "report-1", "photo", f, f.length(), "KEY", "SIG", url)

    @Test
    fun uploadsInChunksWithSignedMetadata() = runTest {
        val f = file(200_000)
        val progress = mutableListOf<Long>()
        val result = uploader.upload(item(f)) { _, off -> progress += off }

        assertEquals(UploadResult.Done, result)
        val up = tus.uploads.values.single()
        assertArrayEquals(f.readBytes(), up.data.toByteArray())
        assertEquals(mapOf("report_id" to "report-1", "media_id" to "media-1", "kind" to "photo", "device_key" to "KEY", "sig" to "SIG"), up.metadata)
        assertEquals(listOf(0L, 65_536L, 131_072L, 196_608L, 200_000L), progress) // progress saved after every chunk
    }

    @Test
    fun resumesFromServerOffsetAfterFlakyLink() = runTest {
        val f = file(200_000)
        var savedUrl: String? = null
        var savedOffset = 0L
        val save: suspend (String?, Long) -> Unit = { u, o -> savedUrl = u; savedOffset = o }

        tus.failNextPatches = 0
        // First attempt: link dies after two chunks.
        val first = uploader.upload(item(f)) { u, o ->
            save(u, o)
            if (o >= 131_072) tus.failNextPatches = 1
        }
        assertTrue(first is UploadResult.Retryable)
        assertEquals(131_072L, savedOffset)

        // Second attempt with the persisted URL: HEAD, then continue, never re-sending confirmed bytes.
        val patchesBefore = tus.patchCount.get()
        val second = uploader.upload(item(f, savedUrl), save)
        assertEquals(UploadResult.Done, second)
        assertEquals(2, tus.patchCount.get() - patchesBefore) // only the remaining 68 KB, in 2 chunks
        assertEquals(1, tus.uploads.size) // resumed, not re-created
        assertArrayEquals(f.readBytes(), tus.uploads.values.single().data.toByteArray())
    }

    @Test
    fun expiredUploadStartsOver() = runTest {
        val f = file(10_000)
        val result = uploader.upload(item(f, server.url("/files/does-not-exist").toString())) { _, _ -> }
        assertEquals(UploadResult.Done, result)
        assertEquals(1, tus.uploads.size)
    }

    @Test
    fun rejectedAuthorisationIsPermanent() = runTest {
        tus.rejectCreateWith = 401
        val result = uploader.upload(item(file(1_000))) { _, _ -> }
        assertTrue(result is UploadResult.Rejected && result.status == 401)
    }

    @Test
    fun serverDownIsRetryable() = runTest {
        server.close()
        val result = uploader.upload(item(file(1_000))) { _, _ -> }
        assertTrue(result is UploadResult.Retryable)
    }
}
