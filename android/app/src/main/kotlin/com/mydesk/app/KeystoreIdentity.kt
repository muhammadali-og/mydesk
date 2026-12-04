package com.mydesk.app

import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import com.mydesk.core.IdentityKey
import com.mydesk.core.Mdp
import java.security.KeyPairGenerator
import java.security.KeyStore
import java.security.PrivateKey
import java.security.Signature
import java.security.spec.ECGenParameterSpec

/** ECDSA P-256 identity whose private key never leaves the AndroidKeyStore. */
class KeystoreIdentity : IdentityKey {
    private val ks: KeyStore = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }

    init {
        if (!ks.containsAlias(ALIAS)) {
            val g = KeyPairGenerator.getInstance(KeyProperties.KEY_ALGORITHM_EC, "AndroidKeyStore")
            g.initialize(
                KeyGenParameterSpec.Builder(ALIAS, KeyProperties.PURPOSE_SIGN)
                    .setAlgorithmParameterSpec(ECGenParameterSpec("secp256r1"))
                    .setDigests(KeyProperties.DIGEST_SHA256)
                    .build(),
            )
            g.generateKeyPair()
        }
    }

    override val spki: ByteArray by lazy { ks.getCertificate(ALIAS).publicKey.encoded }

    override fun signRaw(msg: ByteArray): ByteArray {
        val s = Signature.getInstance("SHA256withECDSA")
        s.initSign(ks.getKey(ALIAS, null) as PrivateKey)
        s.update(msg)
        return Mdp.derToRaw(s.sign())
    }

    companion object { const val ALIAS = "mydesk_identity" }
}
