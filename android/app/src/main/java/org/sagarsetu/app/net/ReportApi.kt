package org.sagarsetu.app.net

import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import java.io.IOException

/** Outcome of one submission, classified the way the outbox needs it. */
sealed interface SubmitResult {
    /** 202: durably accepted (possibly a duplicate). Remove from the outbox. */
    data class Accepted(val duplicate: Boolean) : SubmitResult

    /** 4xx: the same bytes will never succeed. Keep for the user, stop retrying. */
    data class Rejected(val status: Int, val reason: String) : SubmitResult

    /** Network error, 5xx or 429: retry later; honour Retry-After if given. */
    data class Retryable(val reason: String, val retryAfterMillis: Long? = null) : SubmitResult
}

class ReportApi(private val http: OkHttpClient, private val baseUrl: String) {
    suspend fun submit(body: ByteArray, signature: String): SubmitResult = post("/v1/reports", body, signature)

    /** POST /v1/devices/push: same signing and the same retry classification as reports. */
    suspend fun registerPush(body: ByteArray, signature: String): SubmitResult = post("/v1/devices/push", body, signature)

    private suspend fun post(path: String, body: ByteArray, signature: String): SubmitResult = withContext(Dispatchers.IO) {
        val request = Request.Builder()
            .url("${baseUrl.trimEnd('/')}$path")
            .header("X-Signature", signature)
            .post(body.toRequestBody(JSON))
            .build()
        try {
            http.newCall(request).execute().use { resp ->
                val text = resp.body.string().take(2000)
                when {
                    resp.code == 202 -> SubmitResult.Accepted(duplicate = text.contains("\"duplicate\":true"))
                    resp.code == 429 || resp.code >= 500 ->
                        SubmitResult.Retryable("HTTP ${resp.code}", parseRetryAfter(resp.header("Retry-After")))
                    resp.code in 400..499 -> SubmitResult.Rejected(resp.code, text)
                    else -> SubmitResult.Retryable("unexpected HTTP ${resp.code}")
                }
            }
        } catch (e: IOException) {
            SubmitResult.Retryable(e.javaClass.simpleName + ": " + (e.message ?: ""))
        }
    }

    companion object {
        private val JSON = "application/json".toMediaType()

        fun parseRetryAfter(value: String?): Long? =
            value?.trim()?.toLongOrNull()?.takeIf { it in 1..3600 }?.times(1000)
    }
}
