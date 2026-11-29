package org.sagarsetu.app.net

import android.util.Base64
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import java.io.File
import java.io.IOException
import java.io.RandomAccessFile

/** What the uploader needs to know about one attachment. */
data class UploadItem(
    val mediaId: String,
    val reportId: String,
    val kind: String,
    val file: File,
    val size: Long,
    val deviceKeyB64: String,
    val signature: String,
    val uploadUrl: String?,
)

sealed interface UploadResult {
    data object Done : UploadResult
    data class Rejected(val status: Int, val reason: String) : UploadResult
    data class Retryable(val reason: String) : UploadResult
}

/**
 * Minimal tus 1.0 client (creation + core) on OkHttp. It uploads in small
 * chunks and reports progress after each one, so a dropped 2G connection
 * resumes from the last confirmed byte instead of from zero.
 *
 * [encode] turns bytes into base64 for Upload-Metadata. It is injectable so
 * JVM tests don't need android.util.Base64.
 */
class TusUploader(
    private val http: OkHttpClient,
    private val endpoint: String,
    private val chunkSize: Int = 256 * 1024,
    private val encode: (ByteArray) -> String = { Base64.encodeToString(it, Base64.NO_WRAP) },
) {
    /**
     * [onProgress] persists (url, offset). It is called after creation and
     * after every accepted chunk.
     */
    suspend fun upload(item: UploadItem, onProgress: suspend (String?, Long) -> Unit): UploadResult = withContext(Dispatchers.IO) {
        try {
            var url = item.uploadUrl
            var offset: Long
            if (url != null) {
                when (val head = head(url)) {
                    is Head.Offset -> offset = head.offset
                    Head.Gone -> { url = null; offset = 0 } // expired upload: start again
                    is Head.Failed -> return@withContext head.result
                }
            } else {
                offset = 0
            }
            if (url == null) {
                when (val created = create(item)) {
                    is Created.Url -> url = created.url
                    is Created.Failed -> return@withContext created.result
                }
                onProgress(url, 0)
            }
            while (offset < item.size) {
                val (status, newOffset, reason) = patch(url, item.file, offset)
                when {
                    status == 204 && newOffset != null -> {
                        offset = newOffset
                        onProgress(url, offset)
                    }
                    status == 409 -> { // offset mismatch: ask the server where we are
                        when (val head = head(url)) {
                            is Head.Offset -> offset = head.offset
                            Head.Gone -> { onProgress(null, 0); return@withContext UploadResult.Retryable("upload expired") }
                            is Head.Failed -> return@withContext head.result
                        }
                    }
                    status == 404 || status == 410 -> { onProgress(null, 0); return@withContext UploadResult.Retryable("upload expired") }
                    status in 400..499 -> return@withContext UploadResult.Rejected(status, reason)
                    else -> return@withContext UploadResult.Retryable("PATCH HTTP $status")
                }
            }
            UploadResult.Done
        } catch (e: IOException) {
            UploadResult.Retryable(e.javaClass.simpleName + ": " + (e.message ?: ""))
        }
    }

    private sealed interface Created {
        data class Url(val url: String) : Created
        data class Failed(val result: UploadResult) : Created
    }

    private fun create(item: UploadItem): Created {
        val metadata = listOf(
            "report_id" to item.reportId,
            "media_id" to item.mediaId,
            "kind" to item.kind,
            "device_key" to item.deviceKeyB64,
            "sig" to item.signature,
        ).joinToString(",") { (k, v) -> "$k ${encode(v.toByteArray(Charsets.UTF_8))}" }
        val req = Request.Builder().url(endpoint)
            .header("Tus-Resumable", TUS_VERSION)
            .header("Upload-Length", item.size.toString())
            .header("Upload-Metadata", metadata)
            .post(ByteArray(0).toRequestBody(null))
            .build()
        http.newCall(req).execute().use { resp ->
            val location = resp.header("Location")
            return when {
                resp.code == 201 && location != null -> Created.Url(resolve(location))
                resp.code in 400..499 -> Created.Failed(UploadResult.Rejected(resp.code, resp.body.string().take(500)))
                else -> Created.Failed(UploadResult.Retryable("create HTTP ${resp.code}"))
            }
        }
    }

    private sealed interface Head {
        data class Offset(val offset: Long) : Head
        data object Gone : Head
        data class Failed(val result: UploadResult) : Head
    }

    private fun head(url: String): Head {
        val req = Request.Builder().url(url).header("Tus-Resumable", TUS_VERSION).head().build()
        http.newCall(req).execute().use { resp ->
            val off = resp.header("Upload-Offset")?.toLongOrNull()
            return when {
                resp.isSuccessful && off != null -> Head.Offset(off)
                resp.code == 404 || resp.code == 410 || resp.code == 403 -> Head.Gone
                else -> Head.Failed(UploadResult.Retryable("HEAD HTTP ${resp.code}"))
            }
        }
    }

    private data class PatchResult(val status: Int, val newOffset: Long?, val reason: String)

    private fun patch(url: String, file: File, offset: Long): PatchResult {
        val length = minOf(chunkSize.toLong(), file.length() - offset).toInt()
        val chunk = ByteArray(length)
        RandomAccessFile(file, "r").use { raf ->
            raf.seek(offset)
            raf.readFully(chunk)
        }
        val req = Request.Builder().url(url)
            .header("Tus-Resumable", TUS_VERSION)
            .header("Upload-Offset", offset.toString())
            .patch(chunk.toRequestBody(OFFSET_OCTET_STREAM))
            .build()
        http.newCall(req).execute().use { resp ->
            return PatchResult(resp.code, resp.header("Upload-Offset")?.toLongOrNull(), resp.body.string().take(500))
        }
    }

    private fun resolve(location: String): String =
        if (location.startsWith("http://") || location.startsWith("https://")) location
        else endpoint.substringBefore("/files").trimEnd('/') + location

    companion object {
        private const val TUS_VERSION = "1.0.0"
        private val OFFSET_OCTET_STREAM = "application/offset+octet-stream".toMediaType()
    }
}
