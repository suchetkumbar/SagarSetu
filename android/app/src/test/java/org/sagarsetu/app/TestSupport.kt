package org.sagarsetu.app

import org.sagarsetu.app.crypto.ReportSigner
import java.security.KeyFactory
import java.security.KeyPairGenerator
import java.security.Signature
import java.security.spec.ECGenParameterSpec
import java.security.spec.X509EncodedKeySpec
import java.util.Base64

/**
 * JVM stand-in for KeystoreSigner: the same algorithm (EC P-256,
 * SHA256withECDSA, DER) and encodings, without Android Keystore.
 */
class JvmSigner : ReportSigner {
    private val pair = KeyPairGenerator.getInstance("EC").apply { initialize(ECGenParameterSpec("secp256r1")) }.generateKeyPair()

    override val publicKeyB64: String = Base64.getEncoder().encodeToString(pair.public.encoded)

    override fun sign(data: ByteArray): String = Base64.getEncoder().encodeToString(
        Signature.getInstance("SHA256withECDSA").run {
            initSign(pair.private)
            update(data)
            sign()
        },
    )
}

/** Verifies like the Go server does: SPKI DER key, DER signature over SHA-256. */
fun verify(publicKeyB64: String, data: ByteArray, signatureB64: String): Boolean {
    val key = KeyFactory.getInstance("EC").generatePublic(X509EncodedKeySpec(Base64.getDecoder().decode(publicKeyB64)))
    return Signature.getInstance("SHA256withECDSA").run {
        initVerify(key)
        update(data)
        verify(Base64.getDecoder().decode(signatureB64))
    }
}
