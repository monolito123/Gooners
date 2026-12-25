package br.com.gooners.pay.security

import android.content.Context
import android.content.pm.PackageManager
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.security.keystore.StrongBoxUnavailableException
import androidx.core.content.edit
import br.com.gooners.pay.core.api.CertificateRequest
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.TerminalLink
import br.com.gooners.pay.core.base64
import br.com.gooners.pay.core.terminal.TerminalCertificate
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import java.security.KeyPairGenerator
import java.security.KeyStore
import java.security.PrivateKey
import java.security.Signature
import java.security.spec.ECGenParameterSpec

/**
 * The terminal's mutual-TLS certificate on this phone (docs/05 §2.4). The key is generated in
 * the Keystore (StrongBox when present) with the terminal's attestation challenge, so the
 * platform can check it never left the hardware; the certificate the platform issues for it is
 * kept with the settings (it is public). Card sales then go to the terminal host over mutual
 * TLS. The first certificate is asked for with the session; later ones are renewals over the
 * mutual-TLS connection, once a third of the 30 days is left.
 */
class TerminalCertificates(context: Context) {
    private val ks = KeyStore.getInstance(KEYSTORE).apply { load(null) }
    private val prefs = context.getSharedPreferences("goonerspay.terminal", Context.MODE_PRIVATE)
    private val hasStrongBox = context.packageManager.hasSystemFeature(PackageManager.FEATURE_STRONGBOX_KEYSTORE)
    private val mutex = Mutex()
    @Volatile private var cached: TerminalLink? = null

    /** The terminal host, while this phone holds a valid certificate the platform said where to use. */
    fun link(): TerminalLink? {
        // An expired certificate is no link: the next renewal then asks with the session.
        if (prefs.getLong(EXPIRES, 0) <= now()) return null
        cached?.let { return it }
        val pem = prefs.getString(CERTIFICATE, null) ?: return null
        val url = prefs.getString(URL, null)?.takeIf { it.isNotEmpty() } ?: return null
        val key = ks.getKey(ALIAS, null) as? PrivateKey ?: return null
        return TerminalLink(url, TerminalCertificate.client(key, TerminalCertificate.certificates(pem))).also { cached = it }
    }

    /**
     * Makes sure the terminal holds a certificate with time left. Errors are the caller's: a
     * platform without a terminal CA answers 501, and its sandbox takes sales with the session.
     */
    suspend fun ensure(api: GoonersPayApi, authed: GoonersPayApi.Authed) = mutex.withLock {
        val terminalId = authed.session.terminalId ?: return@withLock
        val sameTerminal = prefs.getString(TERMINAL, null) == terminalId
        if (sameTerminal && prefs.getLong(EXPIRES, 0) - now() > TerminalCertificate.RENEW_WITHIN_SECONDS) return@withLock
        val current = link().takeIf { sameTerminal }
        val req = withContext(Dispatchers.Default) { request(terminalId) } // Keystore generation can take seconds
        val issued = if (current != null) api.renewTerminal(current, terminalId, req) else authed.certifyTerminal(req)
        val pem = issued.certificate ?: error("the platform issued no certificate")
        val expires = TerminalCertificate.certificates(pem).first().notAfter.time / 1000
        prefs.edit(commit = true) {
            putString(TERMINAL, terminalId)
            putString(CERTIFICATE, pem)
            putString(URL, issued.terminalUrl.orEmpty()) // none: the platform names no terminal host, sales keep the session
            putLong(EXPIRES, expires)
        }
        cached = null
    }

    /** A CSR for this terminal's key, made for it (with its challenge) when missing or for another terminal. */
    private fun request(terminalId: String): CertificateRequest {
        if (!ks.containsAlias(ALIAS) || prefs.getString(KEY_TERMINAL, null) != terminalId) generate(terminalId)
        val chain = ks.getCertificateChain(ALIAS)
        val key = ks.getKey(ALIAS, null) as PrivateKey
        val csr = TerminalCertificate.csr(terminalId, chain[0].publicKey) { Signature.getInstance("SHA256withECDSA").apply { initSign(key); update(it) }.sign() }
        return CertificateRequest(csr, chain.map { base64(it.encoded) }.takeIf { it.size >= 2 })
    }

    private fun generate(terminalId: String) {
        if (ks.containsAlias(ALIAS)) ks.deleteEntry(ALIAS)
        fun spec(strongBox: Boolean) = KeyGenParameterSpec.Builder(ALIAS, KeyProperties.PURPOSE_SIGN)
            .setAlgorithmParameterSpec(ECGenParameterSpec("secp256r1"))
            // NONE: TLS hands the Keystore the handshake's digest to sign; SHA-256 signs the CSR.
            .setDigests(KeyProperties.DIGEST_NONE, KeyProperties.DIGEST_SHA256)
            .setAttestationChallenge(TerminalCertificate.challenge(terminalId))
            .setIsStrongBoxBacked(strongBox)
            .build()
        val gen = KeyPairGenerator.getInstance(KeyProperties.KEY_ALGORITHM_EC, KEYSTORE)
        try {
            gen.initialize(spec(hasStrongBox))
            gen.generateKeyPair()
        } catch (e: StrongBoxUnavailableException) {
            gen.initialize(spec(false))
            gen.generateKeyPair()
        }
        prefs.edit(commit = true) { clear(); putString(KEY_TERMINAL, terminalId) }
        cached = null
    }

    /** Forgets the key and the certificate: unpairing this phone. */
    fun forget() {
        cached = null
        if (ks.containsAlias(ALIAS)) ks.deleteEntry(ALIAS)
        prefs.edit { clear() }
    }

    private fun now() = System.currentTimeMillis() / 1000

    private companion object {
        const val KEYSTORE = "AndroidKeyStore"
        const val ALIAS = "goonerspay.terminal"
        const val KEY_TERMINAL = "key_terminal"
        const val TERMINAL = "terminal"
        const val CERTIFICATE = "certificate"
        const val URL = "url"
        const val EXPIRES = "expires"
    }
}
