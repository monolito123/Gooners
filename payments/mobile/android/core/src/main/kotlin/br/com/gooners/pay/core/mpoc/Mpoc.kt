package br.com.gooners.pay.core.mpoc

import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.sandbox.CardReadException
import br.com.gooners.pay.core.sandbox.CardReader
import br.com.gooners.pay.core.sandbox.EmvApplication
import br.com.gooners.pay.core.sandbox.EncryptedCard
import br.com.gooners.pay.core.sandbox.EncryptedPin

/**
 * A licensed MPoC SDK (PCI Mobile Payments on COTS): it reads the card over the phone's NFC,
 * takes the PIN on screen when the card asks for one, and encrypts both inside its certified
 * boundary. The provider's SDK is wrapped behind this interface in its own module (the app finds
 * it through MpocSdkProvider); feature code only sees [MpocCardReader] (docs/05 §2.2).
 */
interface MpocSdk {
    /** Shown on the waiting screen. */
    val readerName: String

    /** The SDK's name and version, for the kill switch ([CardReader.product]). */
    val product: String

    /**
     * The format of the SDK's blobs: [Dukpt.FORMAT_TDES] or [Dukpt.FORMAT_AES128]. Its PIN blocks
     * come under the same DUKPT keys: [Dukpt.PIN_FORMAT_TDES] or [Dukpt.PIN_FORMAT_AES128].
     */
    val format: String

    /**
     * Reads one card for [request]. Cancelling the coroutine stops the read (the cashier went
     * back). The SDK's failures come back as [MpocResult.Failed], not as exceptions.
     */
    suspend fun readCard(request: MpocRequest): MpocResult
}

/**
 * One read: what the card is asked to approve, in EMV's terms. With pin the SDK takes the PIN
 * on its PIN pad even if the card did not ask for it: the bank asked (pin_required).
 */
data class MpocRequest(val amount: Money, val application: EmvApplication, val pin: Boolean = false) {
    /** EMV 9F02: the amount in centavos, 12 digits. */
    val amountAuthorised: String get() = amount.centavos.toString().padStart(12, '0')

    /** EMV 5F2A: the real (ISO 4217 986). */
    val currencyCode: String get() = "0986"

    /** EMV 9C: a purchase. */
    val transactionType: String get() = "00"
}

sealed interface MpocResult {
    /**
     * The card was read: the SDK's blob, and the KSN of the key that encrypted it. pinBlock is
     * the PIN, when the customer typed one, under the DUKPT key that pinKsn names (most SDKs use
     * the transaction's KSN for both).
     */
    class Read(val ksn: String, val ciphertext: ByteArray, val pinBlock: ByteArray? = null, val pinKsn: String = ksn) : MpocResult

    /** No card data: nothing was sent, so nothing was charged. */
    data class Failed(val reason: Reason) : MpocResult

    /** Why a read failed, with the cashier's sentence. */
    enum class Reason(val message: String) {
        TIMED_OUT("O cartão não foi aproximado a tempo. Nenhum valor foi cobrado. Tente de novo."),
        CANCELLED("Leitura cancelada. Nenhum valor foi cobrado."),
        CARD_NOT_SUPPORTED("Este cartão não funciona por aproximação. Nenhum valor foi cobrado. Use outro cartão ou Pix."),
        TRY_AGAIN("Não deu para ler o cartão. Nenhum valor foi cobrado. Aproxime de novo e segure até o sinal."),
        MULTIPLE_CARDS("Há mais de um cartão perto do celular. Nenhum valor foi cobrado. Aproxime só um."),
        PIN_CANCELLED("A senha não foi digitada. Nenhum valor foi cobrado. Tente de novo."),
        NFC_OFF("O NFC do celular está desligado. Nenhum valor foi cobrado. Ligue o NFC nas configurações e tente de novo."),
        UNAVAILABLE("O leitor do celular não está disponível agora. Nenhum valor foi cobrado. Use Pix."),
    }
}

/**
 * A [CardReader] over a licensed MPoC SDK. It forwards the SDK's blob as it is, after checking
 * that the blob is in a format the platform's decryptors take: a misconfigured SDK then fails at
 * the counter with a clear sentence, not as a decline after the sale was sent.
 */
class MpocCardReader(val sdk: MpocSdk) : CardReader {
    override val name: String get() = sdk.readerName
    override val product: String get() = sdk.product

    override suspend fun read(amount: Money, application: EmvApplication, pin: Boolean): EncryptedCard =
        when (val r = sdk.readCard(MpocRequest(amount, application, pin))) {
            is MpocResult.Failed -> throw CardReadException(r.reason.message)
            is MpocResult.Read -> {
                val (ksnDigits, block, pinFormat) = when (sdk.format) {
                    Dukpt.FORMAT_TDES -> Triple(20, 8, Dukpt.PIN_FORMAT_TDES)
                    Dukpt.FORMAT_AES128 -> Triple(24, 16, Dukpt.PIN_FORMAT_AES128)
                    else -> throw CardReadException(MISCONFIGURED)
                }
                fun ksnOf(hex: String): String = hex.uppercase().also { ksn ->
                    if (ksn.length != ksnDigits || ksn.any { it !in HEX_DIGITS }) throw CardReadException(MISCONFIGURED)
                }
                val ksn = ksnOf(r.ksn)
                if (r.ciphertext.isEmpty() || r.ciphertext.size % block != 0) throw CardReadException(MISCONFIGURED)
                // Asked for the PIN and given none: the bank would only ask again.
                if (pin && r.pinBlock == null) throw CardReadException(MISCONFIGURED)
                // One PIN block is one cipher block (ISO 9564 format 0 for TDES, format 4 for AES).
                val encryptedPin = r.pinBlock?.let {
                    if (it.size != block) throw CardReadException(MISCONFIGURED)
                    EncryptedPin(pinFormat, ksnOf(r.pinKsn), it)
                }
                EncryptedCard(sdk.format, ksn, r.ciphertext, encryptedPin)
            }
        }

    companion object {
        const val MISCONFIGURED = "O leitor do celular devolveu dados que a goonersPAY não lê. Nenhum valor foi cobrado. Use Pix e avise o suporte."
        private const val HEX_DIGITS = "0123456789ABCDEF"
    }
}
