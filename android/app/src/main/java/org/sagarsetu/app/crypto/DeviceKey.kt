package org.sagarsetu.app.crypto

import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.Base64
import java.security.KeyPairGenerator
import java.security.KeyStore
import java.security.PrivateKey
import java.security.Signature
import java.security.spec.ECGenParameterSpec

/** Signs report and upload payloads as this device (ADR-0012). */
interface ReportSigner {
    /** base64 (standard, no wrap) SPKI DER of the EC P-256 public key. */
    val publicKeyB64: String

    /** base64 ASN.1 DER ECDSA-SHA256 signature over [data]. */
    fun sign(data: ByteArray): String
}

/**
 * Device identity backed by Android Keystore. The private key is generated
 * inside the Keystore (hardware-backed where the phone supports it) and never
 * leaves it. No account, phone number or email is involved.
 */
class KeystoreSigner(private val alias: String = ALIAS) : ReportSigner {
    private val keyStore: KeyStore = KeyStore.getInstance(PROVIDER).apply { load(null) }

    init {
        if (!keyStore.containsAlias(alias)) generate()
    }

    private fun generate() {
        val spec = KeyGenParameterSpec.Builder(alias, KeyProperties.PURPOSE_SIGN)
            .setAlgorithmParameterSpec(ECGenParameterSpec("secp256r1"))
            .setDigests(KeyProperties.DIGEST_SHA256)
            // No user authentication: reports must be sendable from a locked
            // phone's background sync, and in an emergency.
            .setUserAuthenticationRequired(false)
            .build()
        KeyPairGenerator.getInstance(KeyProperties.KEY_ALGORITHM_EC, PROVIDER).apply {
            initialize(spec)
            generateKeyPair()
        }
    }

    override val publicKeyB64: String by lazy {
        Base64.encodeToString(keyStore.getCertificate(alias).publicKey.encoded, Base64.NO_WRAP)
    }

    override fun sign(data: ByteArray): String {
        val key = keyStore.getKey(alias, null) as PrivateKey
        val sig = Signature.getInstance("SHA256withECDSA").run {
            initSign(key)
            update(data)
            sign()
        }
        return Base64.encodeToString(sig, Base64.NO_WRAP)
    }

    companion object {
        const val ALIAS = "sagarsetu-device-v1"
        private const val PROVIDER = "AndroidKeyStore"
    }
}
