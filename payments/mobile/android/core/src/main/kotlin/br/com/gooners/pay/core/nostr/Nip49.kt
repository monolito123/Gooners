package br.com.gooners.pay.core.nostr

import br.com.gooners.pay.core.randomBytes
import java.security.GeneralSecurityException
import java.text.Normalizer
import javax.crypto.Cipher
import javax.crypto.Mac
import javax.crypto.spec.IvParameterSpec
import javax.crypto.spec.SecretKeySpec

/**
 * A secret key under a password (NIP-49), which other Nostr apps read too. scrypt makes every guess of the
 * password cost 64 MiB of memory; XChaCha20-Poly1305 tells the right one from the wrong ones.
 */
object Nip49 {
    const val HRP = "ncryptsec"
    private const val VERSION: Byte = 2
    private const val LOG_N = 16
    /** Another app's copy may cost four times ours; above that a phone has not the memory. */
    private const val MOST_LOG_N = 18
    /** Whether the key was ever kept openly: this app does not follow what the owner did with the paper. */
    private const val NOT_TRACKED: Byte = 2
    private const val SALT = 16
    private const val NONCE = 24
    private const val SIZE = 2 + SALT + NONCE + 1 + 32 + 16

    /** Not the password, or a copy with a letter wrong in the right places. */
    class WrongPassword : IllegalArgumentException("not the password")

    /** [salt], [nonce] and [logN] are given only in tests. */
    fun encrypt(keys: NostrKeys, password: String, logN: Int = LOG_N, salt: ByteArray = randomBytes(SALT), nonce: ByteArray = randomBytes(NONCE)): String {
        val secret = keys.exportSecret()
        val key = scrypt(password, salt, logN)
        try {
            val about = byteArrayOf(NOT_TRACKED)
            return Bech32.encode(HRP, byteArrayOf(VERSION, logN.toByte()) + salt + nonce + about + xchacha20(Cipher.ENCRYPT_MODE, key, nonce, about, secret))
        } finally {
            secret.fill(0)
            key.fill(0)
        }
    }

    /** The key, which the caller wipes. [WrongPassword] when it does not open; another [IllegalArgumentException] when it is no copy at all. */
    fun decrypt(copy: String, password: String): NostrKeys {
        val raw = Bech32.decode(HRP, copy)
        require(raw.size == SIZE && raw[0] == VERSION) { "not a key under a password" }
        val logN = raw[1].toInt()
        require(logN in 1..MOST_LOG_N) { "scrypt with 2^$logN blocks" }
        val nonce = raw.copyOfRange(2 + SALT, 2 + SALT + NONCE)
        val about = raw.copyOfRange(2 + SALT + NONCE, 3 + SALT + NONCE)
        val key = scrypt(password, raw.copyOfRange(2, 2 + SALT), logN)
        val secret = try {
            xchacha20(Cipher.DECRYPT_MODE, key, nonce, about, raw.copyOfRange(3 + SALT + NONCE, SIZE))
        } catch (_: GeneralSecurityException) {
            throw WrongPassword()
        } finally {
            key.fill(0)
        }
        return try {
            NostrKeys(secret)
        } finally {
            secret.fill(0)
        }
    }

    private fun scrypt(password: String, salt: ByteArray, logN: Int): ByteArray {
        val typed = Normalizer.normalize(password, Normalizer.Form.NFKC).toByteArray(Charsets.UTF_8)
        return try {
            Scrypt.key(typed, salt, logN, r = 8, p = 1, size = 32)
        } finally {
            typed.fill(0)
        }
    }

    /** XChaCha20-Poly1305 (draft-irtf-cfrg-xchacha): ChaCha20-Poly1305 with a key made of the first 16 bytes of the nonce. */
    private fun xchacha20(mode: Int, key: ByteArray, nonce: ByteArray, about: ByteArray, data: ByteArray): ByteArray {
        val own = ChaCha20.derive(key, nonce.copyOf(16))
        return try {
            Cipher.getInstance("ChaCha20-Poly1305").run {
                init(mode, SecretKeySpec(own, "ChaCha20"), IvParameterSpec(ByteArray(4) + nonce.copyOfRange(16, NONCE)))
                updateAAD(about)
                doFinal(data)
            }
        } finally {
            own.fill(0)
        }
    }
}

/** scrypt (RFC 7914), which neither Java nor Android offers. */
internal object Scrypt {
    fun key(password: ByteArray, salt: ByteArray, logN: Int, r: Int, p: Int, size: Int): ByteArray {
        val part = 128 * r
        val mixed = pbkdf2(password, salt, p * part)
        val kept = IntArray((part / 4) shl logN)
        repeat(p) { mix(mixed, it * part, kept, 1 shl logN, r) }
        kept.fill(0)
        return pbkdf2(password, mixed, size).also { mixed.fill(0) }
    }

    /** PBKDF2 with HMAC-SHA-256 and a single round. */
    private fun pbkdf2(password: ByteArray, salt: ByteArray, size: Int): ByteArray {
        val mac = Mac.getInstance("HmacSHA256").apply { init(SecretKeySpec(password, "HmacSHA256")) }
        val out = ByteArray(size)
        for (i in 0..(size - 1) / 32) {
            mac.update(salt)
            val n = i + 1
            val block = mac.doFinal(byteArrayOf((n ushr 24).toByte(), (n ushr 16).toByte(), (n ushr 8).toByte(), n.toByte()))
            block.copyInto(out, 32 * i, 0, minOf(32, size - 32 * i))
        }
        return out
    }

    /** ROMix (§5): fills [kept] with the block's states, then goes through them in an order only the password gives. */
    private fun mix(b: ByteArray, at: Int, kept: IntArray, n: Int, r: Int) {
        val words = 32 * r
        var x = IntArray(words) { ChaCha20.word(b, at + 4 * it) }
        var y = IntArray(words)
        val s = IntArray(16)
        val start = IntArray(16)
        for (i in 0 until n) {
            x.copyInto(kept, i * words)
            blocks(x, y, s, start, r)
            x = y.also { y = x }
        }
        repeat(n) {
            val from = (x[words - 16] and (n - 1)) * words
            for (i in 0 until words) x[i] = x[i] xor kept[from + i]
            blocks(x, y, s, start, r)
            x = y.also { y = x }
        }
        for (i in 0 until 4 * words) b[at + i] = (x[i ushr 2] ushr (8 * (i and 3))).toByte()
    }

    /** BlockMix (§4): each block of [x] goes through Salsa20/8 with the one before; the even ones come out first. */
    private fun blocks(x: IntArray, y: IntArray, s: IntArray, start: IntArray, r: Int) {
        x.copyInto(s, 0, 16 * (2 * r - 1))
        for (i in 0 until 2 * r) {
            for (j in 0 until 16) {
                s[j] = s[j] xor x[16 * i + j]
                start[j] = s[j]
            }
            repeat(4) {
                quarter(s, 0, 4, 8, 12); quarter(s, 5, 9, 13, 1); quarter(s, 10, 14, 2, 6); quarter(s, 15, 3, 7, 11)
                quarter(s, 0, 1, 2, 3); quarter(s, 5, 6, 7, 4); quarter(s, 10, 11, 8, 9); quarter(s, 15, 12, 13, 14)
            }
            val to = 16 * (i / 2 + if (i % 2 == 0) 0 else r)
            for (j in 0 until 16) {
                s[j] += start[j]
                y[to + j] = s[j]
            }
        }
    }

    /** Salsa20's quarter round. */
    private fun quarter(s: IntArray, a: Int, b: Int, c: Int, d: Int) {
        s[b] = s[b] xor (s[a] + s[d]).rotateLeft(7)
        s[c] = s[c] xor (s[b] + s[a]).rotateLeft(9)
        s[d] = s[d] xor (s[c] + s[b]).rotateLeft(13)
        s[a] = s[a] xor (s[d] + s[c]).rotateLeft(18)
    }
}
