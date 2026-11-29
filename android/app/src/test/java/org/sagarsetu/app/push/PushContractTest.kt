package org.sagarsetu.app.push

import kotlinx.serialization.json.Json
import kotlinx.serialization.json.jsonObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import org.sagarsetu.app.JvmSigner
import org.sagarsetu.app.verify

class PushContractTest {
    @Test
    fun fieldNamesMatchServerContract() {
        val p = PushRegistrationPayload(
            deviceKey = JvmSigner().publicKeyB64, pushToken = "t", lat = 13.08, lon = 80.27,
            locale = "ta", appVersion = "1", sentAt = "2026-11-29T00:00:00Z",
        )
        val keys = Json.parseToJsonElement(String(p.toBytes())).jsonObject.keys
        // pkg/report/push.go PushRegistration JSON tags.
        assertEquals(setOf("v", "device_key", "push_token", "lat", "lon", "locale", "app_version", "sent_at"), keys)
    }

    @Test
    fun locationIsRoundedToAboutOneKilometre() {
        assertEquals(13.08, PushRegistrar.coarse(13.082734), 0.0)
        assertEquals(80.27, PushRegistrar.coarse(80.270712), 0.0)
        assertEquals(-8.51, PushRegistrar.coarse(-8.514999), 0.0)
    }

    @Test
    fun signatureCoversExactBytes() {
        val s = JvmSigner()
        val body = PushRegistrationPayload(deviceKey = s.publicKeyB64, pushToken = "t", lat = 1.0, lon = 1.0, sentAt = "x").toBytes()
        assertTrue(verify(s.publicKeyB64, body, s.sign(body)))
    }
}
