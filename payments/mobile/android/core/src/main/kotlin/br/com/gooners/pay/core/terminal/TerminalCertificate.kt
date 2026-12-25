package br.com.gooners.pay.core.terminal

import br.com.gooners.pay.core.base64
import br.com.gooners.pay.core.sha256
import okhttp3.OkHttpClient
import java.io.ByteArrayOutputStream
import java.net.Socket
import java.security.KeyStore
import java.security.Principal
import java.security.PrivateKey
import java.security.PublicKey
import java.security.cert.CertificateFactory
import java.security.cert.X509Certificate
import java.util.concurrent.TimeUnit
import javax.net.ssl.SSLContext
import javax.net.ssl.SSLEngine
import javax.net.ssl.TrustManagerFactory
import javax.net.ssl.X509ExtendedKeyManager
import javax.net.ssl.X509TrustManager

/**
 * The terminal's mutual-TLS certificate (docs/05 §2.4). The phone generates the terminal key in
 * its secure hardware, sends a CSR for it, and gets a 30-day client certificate for its terminal
 * ID; card sales then go to the terminal host over mutual TLS with that key. Only the request's
 * format and the TLS plumbing live here: where the key lives is the app's (Keystore, Secure
 * Enclave), and a software key serves the tests.
 */
object TerminalCertificate {
    /** Renew once a third of the 30 days is left, as the platform expects (docs/02 §8). */
    const val RENEW_WITHIN_SECONDS = 10L * 24 * 3600

    /** The attestation challenge of a terminal's key: SHA-256("goonerspay/v1/terminal-key:" + ID). */
    fun challenge(terminalId: String): ByteArray = sha256("goonerspay/v1/terminal-key:$terminalId")

    /**
     * A PKCS#10 request (PEM) for [publicKey], signed with its private key by [sign], which
     * returns a DER ECDSA signature over SHA-256 of what it is given (SHA256withECDSA). The
     * platform names the certificate after the terminal; the request's subject only says which.
     */
    fun csr(terminalId: String, publicKey: PublicKey, sign: (ByteArray) -> ByteArray): String {
        val name = seq(set(seq(oid(OID_COMMON_NAME), tlv(0x0C, terminalId.toByteArray(Charsets.UTF_8)))))
        val info = seq(tlv(0x02, byteArrayOf(0)), name, publicKey.encoded, tlv(0xA0, ByteArray(0)))
        val der = seq(info, seq(oid(OID_ECDSA_SHA256)), tlv(0x03, byteArrayOf(0) + sign(info)))
        return pem("CERTIFICATE REQUEST", der)
    }

    /** The certificates in a PEM text, in order. */
    fun certificates(pem: String): List<X509Certificate> =
        CertificateFactory.getInstance("X.509").generateCertificates(pem.byteInputStream()).map { it as X509Certificate }

    /** A trust manager for [caPem]'s certificates only; null [caPem] trusts the system's roots. */
    fun trust(caPem: String? = null): X509TrustManager {
        val store = caPem?.let { pem ->
            KeyStore.getInstance(KeyStore.getDefaultType()).apply {
                load(null)
                certificates(pem).forEachIndexed { i, c -> setCertificateEntry("ca$i", c) }
            }
        }
        val tmf = TrustManagerFactory.getInstance(TrustManagerFactory.getDefaultAlgorithm()).apply { init(store) }
        return tmf.trustManagers.filterIsInstance<X509TrustManager>().first()
    }

    /**
     * The HTTP client of the terminal host: it presents [key] with [chain] (the issued
     * certificate first) and trusts [trust].
     */
    fun client(key: PrivateKey, chain: List<X509Certificate>, trust: X509TrustManager = trust()): OkHttpClient {
        val tls = SSLContext.getInstance("TLS").apply { init(arrayOf(KeyManager(key, chain.toTypedArray())), arrayOf(trust), null) }
        return OkHttpClient.Builder()
            .sslSocketFactory(tls.socketFactory, trust)
            .connectTimeout(10, TimeUnit.SECONDS)
            .readTimeout(30, TimeUnit.SECONDS) // a card authorization may take the host's full timeout
            .followRedirects(false)
            .followSslRedirects(false)
            .build()
    }

    /** Presents the one terminal key and its certificate to every server that asks. */
    private class KeyManager(private val key: PrivateKey, private val chain: Array<X509Certificate>) : X509ExtendedKeyManager() {
        override fun chooseClientAlias(keyType: Array<out String>?, issuers: Array<out Principal>?, socket: Socket?) = ALIAS
        override fun chooseEngineClientAlias(keyType: Array<out String>?, issuers: Array<out Principal>?, engine: SSLEngine?) = ALIAS
        override fun getClientAliases(keyType: String?, issuers: Array<out Principal>?) = arrayOf(ALIAS)
        override fun getCertificateChain(alias: String?) = chain
        override fun getPrivateKey(alias: String?) = key
        override fun getServerAliases(keyType: String?, issuers: Array<out Principal>?): Array<String>? = null
        override fun chooseServerAlias(keyType: String?, issuers: Array<out Principal>?, socket: Socket?): String? = null
    }

    private const val ALIAS = "terminal"
    private const val OID_COMMON_NAME = "2.5.4.3"
    private const val OID_ECDSA_SHA256 = "1.2.840.10045.4.3.2"

    private fun pem(type: String, der: ByteArray): String =
        "-----BEGIN $type-----\n" + base64(der).chunked(64).joinToString("\n") + "\n-----END $type-----\n"

    // DER, just what a CSR needs.
    private fun tlv(tag: Int, value: ByteArray): ByteArray {
        val out = ByteArrayOutputStream()
        out.write(tag)
        val n = value.size
        when {
            n < 0x80 -> out.write(n)
            n < 0x100 -> { out.write(0x81); out.write(n) }
            else -> { out.write(0x82); out.write(n shr 8); out.write(n and 0xff) }
        }
        out.write(value)
        return out.toByteArray()
    }

    private fun seq(vararg parts: ByteArray) = tlv(0x30, parts.fold(ByteArray(0)) { a, b -> a + b })

    private fun set(vararg parts: ByteArray) = tlv(0x31, parts.fold(ByteArray(0)) { a, b -> a + b })

    private fun oid(dotted: String): ByteArray {
        val arcs = dotted.split('.').map { it.toLong() }
        val out = ByteArrayOutputStream()
        out.write((arcs[0] * 40 + arcs[1]).toInt())
        for (arc in arcs.drop(2)) {
            val groups = mutableListOf<Int>()
            var v = arc
            do { groups.add(0, (v and 0x7f).toInt()); v = v shr 7 } while (v > 0)
            groups.forEachIndexed { i, g -> out.write(if (i < groups.size - 1) g or 0x80 else g) }
        }
        return tlv(0x06, out.toByteArray())
    }
}
