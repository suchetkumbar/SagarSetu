package org.sagarsetu.app.report

import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import org.sagarsetu.app.JvmSigner
import org.sagarsetu.app.verify
import java.io.File
import java.time.Instant

/**
 * Cross-language contract: contracts/fixtures/report-v1-signed.json was
 * signed by the Go implementation. If these tests pass, the phone and the
 * server agree on keys, signatures, encodings and field names.
 */
class ContractTest {
    private val fixture: JsonObject =
        Json.parseToJsonElement(File("../../contracts/fixtures/report-v1-signed.json").readText()).jsonObject

    private fun f(key: String) = fixture[key]!!.jsonPrimitive.content

    @Test
    fun goSignedReportVerifiesWithJavaSecurity() {
        assertTrue(verify(f("device_key"), f("body").toByteArray(Charsets.UTF_8), f("signature")))
    }

    @Test
    fun mediaSigningStringIsByteIdenticalToGo() {
        val body = Json.parseToJsonElement(f("body")).jsonObject
        val reportId = body["id"]!!.jsonPrimitive.content
        val ours = mediaSigningString(f("media_id"), reportId, f("media_kind"), f("media_size").toLong())
        assertEquals(f("media_signing_string"), String(ours, Charsets.UTF_8))
        assertTrue(verify(f("device_key"), ours, f("media_signature")))
    }

    @Test
    fun ourPayloadUsesExactlyTheContractFieldNames() {
        val goKeys = Json.parseToJsonElement(f("body")).jsonObject.keys
        val ours = ReportPayload(
            id = Uuid7.generate(), deviceKey = JvmSigner().publicKeyB64, hazard = "abnormal_waves", severity = 3,
            lat = 13.0, lon = 80.0, accuracyM = 5.0, observedAt = ReportPayload.timestamp(Instant.now()),
            note = "n", lang = "ta", media = listOf(MediaRef(Uuid7.generate(), "photo")), appVersion = "t",
        )
        val ourKeys = Json.parseToJsonElement(String(ours.toBytes())).jsonObject.keys
        assertEquals(goKeys, ourKeys)
    }

    @Test
    fun optionalFieldsAreOmittedAndVersionIsAlwaysSent() {
        val p = ReportPayload(
            id = Uuid7.generate(), deviceKey = "k", hazard = "other", severity = 1,
            lat = 1.0, lon = 1.0, accuracyM = 1.0, observedAt = "2026-01-01T00:00:00Z",
        )
        val obj = Json.parseToJsonElement(String(p.toBytes())).jsonObject
        assertEquals("1", obj["v"]!!.jsonPrimitive.content)
        assertFalse("note" in obj || "media" in obj || "lang" in obj || "app_version" in obj)
    }

    @Test
    fun hazardEnumMatchesServer() {
        assertEquals(
            setOf("abnormal_waves", "coastal_flooding", "erosion", "unusual_sea", "other"),
            Hazard.entries.map { it.wire }.toSet(),
        )
    }

    @Test
    fun timestampIsRfc3339SecondsUtc() {
        assertEquals("2026-11-29T06:30:00Z", ReportPayload.timestamp(Instant.parse("2026-11-29T06:30:00.987654Z")))
    }

    @Test
    fun kotlinSignatureVerifiesLikeTheServer() {
        val s = JvmSigner()
        val body = "hello".toByteArray()
        assertTrue(verify(s.publicKeyB64, body, s.sign(body)))
        assertFalse(verify(s.publicKeyB64, "hellO".toByteArray(), s.sign(body)))
    }
}
