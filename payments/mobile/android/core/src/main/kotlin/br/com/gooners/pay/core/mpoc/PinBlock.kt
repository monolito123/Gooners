package br.com.gooners.pay.core.mpoc

import br.com.gooners.pay.core.hexToBytes

/**
 * ISO 9564-1 PIN block format 0, as a reader builds it before encrypting it: the PIN field (0,
 * the PIN's length, the PIN, F fill) XOR the PAN field (0000, then the PAN's twelve rightmost
 * digits before its check digit). Only the sandbox's readers build one here, with the sandbox's
 * test PIN; a real reader builds it inside its secure boundary, and the app never sees the PIN.
 */
object PinBlock {
    /** The sandbox issuer's PIN for every test card (cmd/schemesim's -test-pin). */
    const val TEST_PIN = "1234"

    fun format0(pin: String, pan: String): ByteArray {
        require(pin.length in 4..12 && pin.all { it in '0'..'9' }) { "a PIN has 4 to 12 digits" }
        require(pan.length in 12..19 && pan.all { it in '0'..'9' }) { "a PAN has 12 to 19 digits" }
        val pinField = ("0" + pin.length.toString(16).uppercase() + pin).padEnd(16, 'F').hexToBytes()
        val panField = ("0000" + pan.dropLast(1).takeLast(12).padStart(12, '0')).hexToBytes()
        return ByteArray(8) { (pinField[it].toInt() xor panField[it].toInt()).toByte() }
    }
}
