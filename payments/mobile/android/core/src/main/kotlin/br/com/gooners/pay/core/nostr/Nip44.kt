package br.com.gooners.pay.core.nostr

import br.com.gooners.pay.core.base64
import br.com.gooners.pay.core.randomBytes
import java.security.MessageDigest
import java.util.Base64
import javax.crypto.Mac
import javax.crypto.spec.SecretKeySpec

/**
 * NIP-44 v2: a text that only the holders of two keys can read or have written. The shared vectors
 * hold this one to the platform's and to nostr-tools'.
 */
object Nip44 {
    private const val VERSION: Byte = 2
    private const val NONCE = 32
    private const val MAC = 32
    private const val MAX_TEXT = 65_535

    /** The key two people share: each makes it of the own secret and the other's public key. */
    fun conversationKey(mine: NostrKeys, theirsHex: String): ByteArray {
        val x = mine.sharedX(theirsHex)
        return hmac("nip44-v2".toByteArray(), x).also { x.fill(0) } // HKDF-Extract
    }

    /** [nonce] is fixed only in tests: used twice with a key, it gives both texts away. */
    fun encrypt(text: String, key: ByteArray, nonce: ByteArray = randomBytes(NONCE)): String {
        val plain = text.toByteArray(Charsets.UTF_8)
        require(plain.size in 1..MAX_TEXT) { "NIP-44 takes 1 to $MAX_TEXT bytes" }
        require(nonce.size == NONCE) { "a nonce has $NONCE bytes" }
        val padded = ByteArray(2 + paddedLength(plain.size))
        padded[0] = (plain.size ushr 8).toByte()
        padded[1] = plain.size.toByte()
        plain.copyInto(padded, 2)
        val keys = MessageKeys(key, nonce)
        val hidden = ChaCha20.xor(keys.cipherKey, keys.cipherNonce, padded)
        return base64(byteArrayOf(VERSION) + nonce + hidden + hmac(keys.macKey, nonce, hidden))
    }

    /** Throws [IllegalArgumentException] for anything the other key did not write. */
    fun decrypt(payload: String, key: ByteArray): String {
        require(payload.length in 132..87_472) { "not a NIP-44 payload" }
        val raw = Base64.getDecoder().decode(payload)
        require(raw.size in 99..65_603 && raw[0] == VERSION) { "not NIP-44 v2" }
        val nonce = raw.copyOfRange(1, 1 + NONCE)
        val hidden = raw.copyOfRange(1 + NONCE, raw.size - MAC)
        val keys = MessageKeys(key, nonce)
        require(MessageDigest.isEqual(hmac(keys.macKey, nonce, hidden), raw.copyOfRange(raw.size - MAC, raw.size))) { "not written with this key" }
        val padded = ChaCha20.xor(keys.cipherKey, keys.cipherNonce, hidden)
        val size = (padded[0].toInt() and 0xff shl 8) or (padded[1].toInt() and 0xff)
        require(size > 0 && padded.size == 2 + paddedLength(size)) { "wrong padding" }
        return try {
            padded.decodeToString(2, 2 + size, throwOnInvalidSequence = true)
        } catch (e: CharacterCodingException) {
            throw IllegalArgumentException("not a text", e)
        }
    }

    /** A text's length shows only in steps: 32 bytes at first, then an eighth of the next power of two. */
    internal fun paddedLength(size: Int): Int {
        if (size <= 32) return 32
        val next = Integer.highestOneBit(size - 1) shl 1
        val step = if (next <= 256) 32 else next / 8
        return step * ((size - 1) / step + 1)
    }

    /** One message's keys (HKDF-Expand, 76 bytes with the nonce as its info). */
    private class MessageKeys(key: ByteArray, nonce: ByteArray) {
        val cipherKey: ByteArray
        val cipherNonce: ByteArray
        val macKey: ByteArray

        init {
            require(key.size == 32) { "a conversation key has 32 bytes" }
            var out = ByteArray(0)
            var block = ByteArray(0)
            for (i in 1..3) {
                block = hmac(key, block, nonce, byteArrayOf(i.toByte()))
                out += block
            }
            cipherKey = out.copyOfRange(0, 32)
            cipherNonce = out.copyOfRange(32, 44)
            macKey = out.copyOfRange(44, 76)
        }
    }

    private fun hmac(key: ByteArray, vararg parts: ByteArray): ByteArray =
        Mac.getInstance("HmacSHA256").apply { init(SecretKeySpec(key, "HmacSHA256")); parts.forEach(::update) }.doFinal()
}

/**
 * ChaCha20 (RFC 8439 §2.4). Java and Android both have it, under different names and with different
 * parameters; this one is the same on both, and on the iPhone.
 */
internal object ChaCha20 {
    fun xor(key: ByteArray, nonce: ByteArray, data: ByteArray, counter: Int = 0): ByteArray {
        require(key.size == 32 && nonce.size == 12) { "ChaCha20 takes a key of 32 bytes and a nonce of 12" }
        val start = state(key)
        for (i in 0 until 3) start[13 + i] = word(nonce, 4 * i)
        val out = data.copyOf()
        val s = IntArray(16)
        for (block in 0..(data.size - 1) / 64) {
            start[12] = counter + block
            start.copyInto(s)
            rounds(s)
            for (i in block * 64 until minOf(block * 64 + 64, data.size)) {
                val w = (i and 63) ushr 2
                out[i] = (out[i].toInt() xor ((s[w] + start[w]) ushr (8 * (i and 3)))).toByte()
            }
        }
        return out
    }

    /** HChaCha20: a key of its own for each nonce of 16 bytes, which is how XChaCha20 gets by with random ones. */
    fun derive(key: ByteArray, nonce: ByteArray): ByteArray {
        require(key.size == 32 && nonce.size == 16) { "HChaCha20 takes a key of 32 bytes and a nonce of 16" }
        val s = state(key)
        for (i in 0 until 4) s[12 + i] = word(nonce, 4 * i)
        rounds(s)
        return ByteArray(32) { i -> (s[if (i < 16) i / 4 else 8 + i / 4] ushr (8 * (i and 3))).toByte() }
    }

    /** "expand 32-byte k", then the key; the rest is the nonce's. */
    private fun state(key: ByteArray): IntArray = IntArray(16) {
        when (it) {
            0 -> 0x61707865
            1 -> 0x3320646e
            2 -> 0x79622d32
            3 -> 0x6b206574
            in 4..11 -> word(key, 4 * (it - 4))
            else -> 0
        }
    }

    private fun rounds(s: IntArray) = repeat(10) {
        quarter(s, 0, 4, 8, 12); quarter(s, 1, 5, 9, 13); quarter(s, 2, 6, 10, 14); quarter(s, 3, 7, 11, 15)
        quarter(s, 0, 5, 10, 15); quarter(s, 1, 6, 11, 12); quarter(s, 2, 7, 8, 13); quarter(s, 3, 4, 9, 14)
    }

    fun word(b: ByteArray, at: Int): Int =
        (b[at].toInt() and 0xff) or (b[at + 1].toInt() and 0xff shl 8) or (b[at + 2].toInt() and 0xff shl 16) or (b[at + 3].toInt() shl 24)

    private fun quarter(s: IntArray, a: Int, b: Int, c: Int, d: Int) {
        s[a] += s[b]; s[d] = (s[d] xor s[a]).rotateLeft(16)
        s[c] += s[d]; s[b] = (s[b] xor s[c]).rotateLeft(12)
        s[a] += s[b]; s[d] = (s[d] xor s[a]).rotateLeft(8)
        s[c] += s[d]; s[b] = (s[b] xor s[c]).rotateLeft(7)
    }
}
