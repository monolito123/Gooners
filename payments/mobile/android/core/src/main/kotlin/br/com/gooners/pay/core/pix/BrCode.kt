package br.com.gooners.pay.core.pix

import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.api.PixCode
import java.security.SecureRandom

/**
 * Reads a Pix BR Code (EMV MPM, BCB Manual de Padrões para Iniciação do Pix). The app shows
 * the code the platform returns as a QR; decoding it checks the CRC and that the amount and
 * merchant are what the cashier typed before the customer sees it. While the platform cannot be
 * reached the phone makes static codes itself (docs/02 §4.4).
 */
data class BrCode(val dynamic: Boolean, val url: String?, val key: String?, val amount: String?, val merchantName: String, val merchantCity: String) {
    companion object {
        private const val GUI = "br.gov.bcb.pix"

        fun crc16(s: String): String {
            var crc = 0xFFFF
            for (b in s.toByteArray(Charsets.UTF_8)) {
                crc = crc xor ((b.toInt() and 0xff) shl 8)
                repeat(8) { crc = if (crc and 0x8000 != 0) (crc shl 1) xor 0x1021 else crc shl 1 }
                crc = crc and 0xFFFF
            }
            return "%04X".format(crc)
        }

        private fun fields(s: String): Map<String, String> {
            val out = LinkedHashMap<String, String>()
            var i = 0
            while (i < s.length) {
                require(i + 4 <= s.length) { "BR Code: truncated field header" }
                val id = s.substring(i, i + 2)
                val len = s.substring(i + 2, i + 4).toIntOrNull() ?: throw IllegalArgumentException("BR Code: bad length")
                require(i + 4 + len <= s.length) { "BR Code: field $id runs past the end" }
                out[id] = s.substring(i + 4, i + 4 + len)
                i += 4 + len
            }
            return out
        }

        fun decode(code: String): BrCode {
            require(code.length > 8 && code.substring(code.length - 8, code.length - 4) == "6304") { "BR Code: no CRC field at the end" }
            require(crc16(code.substring(0, code.length - 4)) == code.takeLast(4).uppercase()) { "BR Code: CRC mismatch" }
            val f = fields(code)
            require(f["00"] == "01") { "BR Code: payload format must be 01" }
            val mai = fields(f["26"] ?: throw IllegalArgumentException("BR Code: no Pix merchant account (26)"))
            require(mai["00"].equals(GUI, ignoreCase = true)) { "BR Code: not a Pix code" }
            val dynamic = f["01"] == "12"
            return BrCode(dynamic, mai["25"], mai["01"], f["54"], f["59"].orEmpty(), f["60"].orEmpty())
        }

        private fun field(id: String, value: String): String {
            require(value.length in 1..99) { "BR Code: field $id has ${value.length} characters" }
            return id + value.length.toString().padStart(2, '0') + value
        }

        /** A shop's static code. With [centavos] 0 the customer types the amount. */
        fun static(shop: PixCode, txid: String, centavos: Long): String {
            val account = field("00", GUI) + field("01", shop.key) + if (shop.description.isEmpty()) "" else field("02", shop.description)
            val code = field("00", "01") + field("26", account) + field("52", "0000") + field("53", "986") +
                (if (centavos > 0) field("54", Money(centavos).decimal()) else "") + field("58", "BR") +
                field("59", shop.merchantName) + field("60", shop.merchantCity) + field("62", field("05", txid)) + "6304"
            return code + crc16(code)
        }

        /** The txid of a code for one sale: the shop's own, then characters no other sale has. */
        fun saleTxid(shop: PixCode, random: SecureRandom = SecureRandom()): String =
            shop.txidPrefix + (1..SALE_CHARACTERS).joinToString("") { TXID_ALPHABET[random.nextInt(TXID_ALPHABET.length)].toString() }

        private const val SALE_CHARACTERS = 10
        private const val TXID_ALPHABET = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
    }
}
