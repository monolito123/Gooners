package br.com.gooners.pay.core.mpoc

import br.com.gooners.pay.core.hexToBytes
import br.com.gooners.pay.core.sandbox.SandboxCardReader
import br.com.gooners.pay.core.sandbox.TestCardChoice
import br.com.gooners.pay.core.sandbox.TestCardDeck
import kotlinx.coroutines.delay

/**
 * An emulated MPoC SDK for the sandbox. It "taps" a scheme test card and encrypts the card's EMV
 * data objects under TDES DUKPT, as a certified reader does; asked for the PIN, the "customer"
 * types [testPin], encrypted under the same transaction's PIN key. The sandbox's checkout then
 * sends the readers' real formats, and the platform's DUKPT path runs end to end (in the
 * sandbox, SoftwareDUKPT with the sandbox's BDK). The sandbox's BDK is public; production keys
 * live only in readers and the payment HSM, and the platform refuses the in-memory BDK in production.
 * The "customer" taps [tapAfterMillis] after being asked.
 */
class EmulatedMpoc(
    private val bdk: ByteArray,
    override var card: SandboxCardReader.TestCard = SandboxCardReader.TestCard.VISA_CREDIT,
    private val tapAfterMillis: Long = 0,
) : MpocSdk, TestCardChoice {
    init {
        require(bdk.size == 16) { "the sandbox's BDK is a double-length TDES key (16 bytes)" }
    }

    override val readerName = "Leitor MPoC emulado (sandbox)"
    override val product = "emulated-mpoc/1"
    override val format = Dukpt.FORMAT_TDES

    /** The PIN the "customer" types when asked; the sandbox issuer takes [PinBlock.TEST_PIN]. */
    var testPin = PinBlock.TEST_PIN
    private val deck = TestCardDeck()
    private var counter = 0

    /** This reader's PAN for [c] (see [TestCardDeck]). */
    fun panOf(c: SandboxCardReader.TestCard): String = deck.panOf(c)

    override suspend fun readCard(request: MpocRequest): MpocResult {
        delay(tapAfterMillis)
        val c = card
        val (pan, atc) = deck.tap(c)
        // The reader's identity (X9.24's test KSN), then the 21-bit transaction counter.
        val ksn = synchronized(this) { counter++; "FFFF9876543210E" + "%05X".format(counter) }
        val tlv = tlv("5A", if (pan.length % 2 == 0) pan else pan + "F") + tlv("5F24", "291130") + tlv("4F", c.aid) +
            TestCardDeck.emv(atc).hexToBytes() + tlv("9F02", request.amountAuthorised) + tlv("5F2A", request.currencyCode)
        val pin = if (request.pin) Dukpt.encryptPin(bdk, ksn, PinBlock.format0(testPin, pan)) else null
        return MpocResult.Read(ksn, Dukpt.encrypt(bdk, ksn, tlv), pin)
    }

    private fun tlv(tag: String, valueHex: String): ByteArray {
        val v = valueHex.hexToBytes()
        require(v.size < 0x80)
        return tag.hexToBytes() + byteArrayOf(v.size.toByte()) + v
    }
}
