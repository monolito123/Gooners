package br.com.gooners.pay.core

import br.com.gooners.pay.core.terminal.TerminalCertificate
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import java.security.KeyPairGenerator
import java.security.Signature
import java.security.spec.ECGenParameterSpec
import java.util.Base64

/** The terminal's CSR (docs/05 §2.4), checked field by field; the sandbox test has the platform sign one. */
class TerminalCertificateTest {
    private fun children(der: ByteArray): List<ByteArray> {
        fun header(b: ByteArray, at: Int): Pair<Int, Int> { // (content offset, content length)
            val first = b[at + 1].toInt() and 0xff
            if (first < 0x80) return at + 2 to first
            var n = 0
            repeat(first and 0x7f) { n = (n shl 8) or (b[at + 2 + it].toInt() and 0xff) }
            return at + 2 + (first and 0x7f) to n
        }
        val (start, len) = header(der, 0)
        val out = mutableListOf<ByteArray>()
        var at = start
        while (at < start + len) {
            val (off, n) = header(der, at)
            out += der.copyOfRange(at, off + n)
            at = off + n
        }
        return out
    }

    @Test fun aCsrCarriesTheTerminalKeyAndItsSignatureVerifies() {
        val kp = KeyPairGenerator.getInstance("EC").apply { initialize(ECGenParameterSpec("secp256r1")) }.generateKeyPair()
        val pem = TerminalCertificate.csr("T0000001", kp.public) { Signature.getInstance("SHA256withECDSA").apply { initSign(kp.private); update(it) }.sign() }
        assertTrue(pem, pem.startsWith("-----BEGIN CERTIFICATE REQUEST-----\n") && pem.endsWith("-----END CERTIFICATE REQUEST-----\n"))
        val der = Base64.getMimeDecoder().decode(pem.lines().filter { it.isNotEmpty() && !it.startsWith("-----") }.joinToString(""))

        val (info, algorithm, signature) = children(der)
        assertEquals("300a06082a8648ce3d040302", algorithm.toHex()) // ecdsa-with-SHA256, no parameters
        assertEquals(0, signature[2].toInt()) // a BIT STRING with no unused bits
        val verifier = Signature.getInstance("SHA256withECDSA").apply { initVerify(kp.public); update(info) }
        assertTrue(verifier.verify(signature.copyOfRange(3, signature.size)))

        val (version, subject, spki, attributes) = children(info)
        assertEquals("020100", version.toHex())
        assertTrue(String(subject, Charsets.ISO_8859_1).contains("T0000001"))
        assertArrayEquals(kp.public.encoded, spki)
        assertEquals("a000", attributes.toHex())
    }

    @Test fun theKeyChallengeIsThePlatforms() {
        // attest.TerminalChallenge: SHA-256("goonerspay/v1/terminal-key:" + terminal ID).
        assertEquals("6d446d3fb8542271bc91ffd4b22bdb507f22aa0aa7058103883e54d5fa99bb40", TerminalCertificate.challenge("T0000001").toHex())
    }
}
