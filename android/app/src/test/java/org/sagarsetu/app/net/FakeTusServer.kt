package org.sagarsetu.app.net

import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.RecordedRequest
import java.io.ByteArrayOutputStream
import java.util.Base64
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.atomic.AtomicInteger

/**
 * A small in-memory tus 1.0 server (creation, HEAD, PATCH), with failure
 * injection, for testing the client's resume logic without tusd.
 */
class FakeTusServer : Dispatcher() {
    class Upload(val length: Long, val metadata: Map<String, String>) {
        val data = ByteArrayOutputStream()
    }

    val uploads = ConcurrentHashMap<String, Upload>()
    private val seq = AtomicInteger()

    /** Fail this many upcoming PATCHes with 503 (a flaky link). */
    @Volatile var failNextPatches = 0

    /** Answer creation with this status instead (e.g. 401 when the signature is rejected). */
    @Volatile var rejectCreateWith: Int? = null
    val patchCount = AtomicInteger()

    override fun dispatch(request: RecordedRequest): MockResponse {
        val path = request.url.encodedPath
        return when (request.method) {
            "POST" -> create(request)
            "HEAD" -> uploads[path.substringAfterLast('/')]?.let {
                MockResponse.Builder().code(200).addHeader("Upload-Offset", it.data.size().toString()).build()
            } ?: MockResponse.Builder().code(404).build()
            "PATCH" -> patch(path.substringAfterLast('/'), request)
            else -> MockResponse.Builder().code(405).build()
        }
    }

    private fun create(request: RecordedRequest): MockResponse {
        rejectCreateWith?.let { return MockResponse.Builder().code(it).body("""{"error":"rejected"}""").build() }
        val length = request.headers["Upload-Length"]!!.toLong()
        val md = request.headers["Upload-Metadata"]!!.split(",").associate {
            val (k, v) = it.split(" ")
            k to String(Base64.getDecoder().decode(v))
        }
        val id = "u${seq.incrementAndGet()}"
        uploads[id] = Upload(length, md)
        return MockResponse.Builder().code(201).addHeader("Location", "/files/$id").build()
    }

    private fun patch(id: String, request: RecordedRequest): MockResponse {
        patchCount.incrementAndGet()
        val up = uploads[id] ?: return MockResponse.Builder().code(404).build()
        if (failNextPatches > 0) {
            failNextPatches--
            return MockResponse.Builder().code(503).build()
        }
        val offset = request.headers["Upload-Offset"]!!.toLong()
        if (offset != up.data.size().toLong()) return MockResponse.Builder().code(409).build()
        val bytes = request.body!!.toByteArray()
        up.data.write(bytes)
        return MockResponse.Builder().code(204).addHeader("Upload-Offset", up.data.size().toString()).build()
    }
}
