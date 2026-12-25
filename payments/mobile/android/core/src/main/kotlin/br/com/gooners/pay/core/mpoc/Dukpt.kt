package br.com.gooners.pay.core.mpoc

import br.com.gooners.pay.core.hexToBytes
import javax.crypto.Cipher
import javax.crypto.spec.IvParameterSpec
import javax.crypto.spec.SecretKeySpec

/**
 * TDES DUKPT (ANSI X9.24-1:2009), as the platform's carddata package implements it: what a
 * certified reader does inside its secure boundary. Each transaction has its own key, derived
 * from the base derivation key (BDK) and the reader's key serial number (KSN): the reader's
 * identity, then a 21-bit transaction counter. Only the sandbox's emulated reader runs it here,
 * with the sandbox's public BDK; a real reader's keys never leave its hardware.
 */
object Dukpt {
    /** The card's EMV data objects, zero-padded, TDES-CBC with a zero IV under the data key; a 10-byte KSN. */
    const val FORMAT_TDES = "dukpt-tdes-cbc-tlv-v1"
    /** The same with AES DUKPT (ANSI X9.24-3:2017) and a 12-byte KSN: only the platform's payment HSM decrypts it. */
    const val FORMAT_AES128 = "dukpt-aes128-cbc-tlv-v1"

    /** The PIN of a [FORMAT_TDES] reader: an ISO 9564 format 0 block, TDES-ECB under the transaction's PIN key. */
    const val PIN_FORMAT_TDES = "dukpt-tdes-iso0-v1"
    /** The PIN of a [FORMAT_AES128] reader: an ISO 9564 format 4 block (16 bytes) under its AES DUKPT PIN key. */
    const val PIN_FORMAT_AES128 = "dukpt-aes128-iso4-v1"

    private val KEY_MASK = "C0C0C0C000000000C0C0C0C000000000".hexToBytes()
    private val PIN_VARIANT = "00000000000000FF00000000000000FF".hexToBytes()
    private val DATA_VARIANT = "0000000000FF00000000000000FF0000".hexToBytes()

    /** The initial key a reader is loaded with: from the BDK (16 bytes) and the reader's KSN (10 bytes). */
    fun ipek(bdk: ByteArray, ksn: ByteArray): ByteArray {
        require(bdk.size == 16 && ksn.size == 10) { "TDES DUKPT needs a 16-byte BDK and a 10-byte KSN" }
        val base = ksn.copyOf(8).also { it[7] = (it[7].toInt() and 0xE0).toByte() } // the counter's high bits cleared
        return tdes(bdk, base) + tdes(xor(bdk, KEY_MASK), base)
    }

    /**
     * The key of the transaction the KSN's counter names: the counter's set bits, from the most
     * significant, each through the non-reversible key generation process.
     */
    fun transactionKey(bdk: ByteArray, ksn: ByteArray): ByteArray {
        var key = ipek(bdk, ksn)
        val counter = ((ksn[7].toInt() and 0x1F) shl 16) or ((ksn[8].toInt() and 0xFF) shl 8) or (ksn[9].toInt() and 0xFF)
        val reg = ksn.copyOfRange(2, 10)
        reg[5] = (reg[5].toInt() and 0xE0).toByte()
        reg[6] = 0
        reg[7] = 0
        var bit = 1 shl 20
        while (bit > 0) {
            if ((counter and bit) != 0) {
                reg[5] = (reg[5].toInt() or ((bit shr 16) and 0x1F)).toByte()
                reg[6] = (reg[6].toInt() or ((bit shr 8) and 0xFF)).toByte()
                reg[7] = (reg[7].toInt() or (bit and 0xFF)).toByte()
                key = nonReversible(key, reg)
            }
            bit = bit shr 1
        }
        return key
    }

    /** The transaction's PIN-encryption key. */
    fun pinKey(bdk: ByteArray, ksn: ByteArray): ByteArray = xor(transactionKey(bdk, ksn), PIN_VARIANT)

    /** The transaction's request data-encryption key: the data variant, then encrypted with itself. */
    fun dataKey(bdk: ByteArray, ksn: ByteArray): ByteArray {
        val v = xor(transactionKey(bdk, ksn), DATA_VARIANT)
        return tdes(v, v.copyOfRange(0, 8)) + tdes(v, v.copyOfRange(8, 16))
    }

    /** A [FORMAT_TDES] blob, as a reader produces it: [tlv] zero-padded, TDES-CBC with a zero IV under the data key. */
    fun encrypt(bdk: ByteArray, ksnHex: String, tlv: ByteArray): ByteArray {
        val key = dataKey(bdk, ksnHex.hexToBytes())
        val padded = tlv.copyOf((tlv.size + 7) / 8 * 8)
        val c = Cipher.getInstance("DESede/CBC/NoPadding")
        // Every transaction has its own key, so no two messages share a key and IV.
        c.init(Cipher.ENCRYPT_MODE, SecretKeySpec(tdesKey(key), "DESede"), IvParameterSpec(ByteArray(8)))
        return c.doFinal(padded)
    }

    /** A [PIN_FORMAT_TDES] block, as a reader produces it: [block] (ISO 9564 format 0) under the transaction's PIN key. */
    fun encryptPin(bdk: ByteArray, ksnHex: String, block: ByteArray): ByteArray {
        require(block.size == 8) { "an ISO 9564 format 0 block has 8 bytes" }
        return tdes(pinKey(bdk, ksnHex.hexToBytes()), block)
    }

    /** Decrypts a [FORMAT_TDES] blob to its padded TLV: the platform's side, for tests. */
    fun decrypt(bdk: ByteArray, ksnHex: String, blob: ByteArray): ByteArray {
        val key = dataKey(bdk, ksnHex.hexToBytes())
        val c = Cipher.getInstance("DESede/CBC/NoPadding")
        c.init(Cipher.DECRYPT_MODE, SecretKeySpec(tdesKey(key), "DESede"), IvParameterSpec(ByteArray(8)))
        return c.doFinal(blob)
    }

    private fun nonReversible(key: ByteArray, data: ByteArray): ByteArray {
        fun half(k: ByteArray): ByteArray {
            val right = k.copyOfRange(8, 16)
            return xor(des(k.copyOfRange(0, 8), xor(data, right)), right)
        }
        return half(xor(key, KEY_MASK)) + half(key)
    }

    /** A double-length key as the three-key form Java takes: k1 ‖ k2 ‖ k1. */
    private fun tdesKey(k16: ByteArray): ByteArray = k16 + k16.copyOfRange(0, 8)

    private fun tdes(k16: ByteArray, block: ByteArray): ByteArray {
        val c = Cipher.getInstance("DESede/ECB/NoPadding")
        c.init(Cipher.ENCRYPT_MODE, SecretKeySpec(tdesKey(k16), "DESede"))
        return c.doFinal(block)
    }

    private fun des(k8: ByteArray, block: ByteArray): ByteArray {
        val c = Cipher.getInstance("DES/ECB/NoPadding")
        c.init(Cipher.ENCRYPT_MODE, SecretKeySpec(k8, "DES"))
        return c.doFinal(block)
    }

    private fun xor(a: ByteArray, b: ByteArray): ByteArray = ByteArray(a.size) { (a[it].toInt() xor b[it].toInt()).toByte() }
}
