package br.com.gooners.pay.core.api

import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.auth.Jwk
import br.com.gooners.pay.core.nostr.Bech32
import br.com.gooners.pay.core.nostr.Event
import br.com.gooners.pay.core.remote.MessageKey
import br.com.gooners.pay.core.toHex
import br.com.gooners.pay.core.wording.Wording
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonObject
import java.time.LocalDate
import java.util.Locale

// The subset of payments/api/openapi.yaml the merchant app uses.

@Serializable
data class Problem(
    val type: String = "", val title: String = "", val status: Int = 0, val code: String = "", val detail: String? = null,
    /** With the refused login of a phone that was stopped: when, and by whom ([Device.revokedBy]). */
    @SerialName("revoked_at") val revokedAt: String? = null,
    @SerialName("revoked_by") val revokedBy: String? = null,
)

@Serializable
data class Enrollment(
    @SerialName("merchant_id") val merchantId: String,
    @SerialName("trade_name") val tradeName: String,
    /** Null when this phone creates the merchant's root key: the first one, or a lost one's replacement. */
    @SerialName("root_npub") val rootNpub: String? = null,
    @SerialName("expires_at") val expiresAt: String,
    /** The merchant's phones now: an owner's new phone signs a list that keeps the ones they still have. */
    val devices: List<EnrolledDevice> = emptyList(),
)

/** A phone as the merchant's device list names it. */
@Serializable
data class EnrolledDevice(@SerialName("device_npub") val deviceNpub: String, val platform: String, val label: String? = null)

@Serializable
data class DeviceCreate(
    @SerialName("device_npub") val deviceNpub: String,
    val platform: String,
    val model: String? = null,
    val attestation: JsonObject? = null,
    @SerialName("authorization_event") val authorizationEvent: Event,
)

@Serializable
data class Device(
    val id: String,
    @SerialName("merchant_id") val merchantId: String,
    @SerialName("device_npub") val deviceNpub: String,
    val platform: String = "",
    val label: String? = null,
    val model: String? = null,
    val status: String,
    val capabilities: List<String> = emptyList(),
    @SerialName("terminal_id") val terminalId: String? = null,
    /** Its last login. */
    @SerialName("last_seen_at") val lastSeenAt: String? = null,
    /** Whether the owner's device list names it: stopped and still listed, it waits for the owner's answer. */
    val listed: Boolean = false,
    @SerialName("revoked_at") val revokedAt: String? = null,
    /** root_key, device, partner or operator; and the phone that asked, itself when it was unpaired. */
    @SerialName("revoked_by") val revokedBy: String? = null,
    @SerialName("revoked_by_device") val revokedByDevice: String? = null,
    /** What its app reads the messages of the shop's other phones with, while its device key vouches for it (docs/03 §4.6). */
    @SerialName("message_key") val messageKey: MessageKey? = null,
) {
    /** Its device key, in hex. */
    val pubkey: String get() = Bech32.decode("npub", deviceNpub).toHex()
}

@Serializable
data class Devices(val data: List<Device> = emptyList())

@Serializable
data class StopRequest(val reason: String)

@Serializable
data class LoginBody(
    @SerialName("dpop_jwk") val dpopJwk: Jwk,
    @SerialName("device_id") val deviceId: String? = null,
    /** Sent with a first login when the platform asks for it (attestation_required). */
    val attestation: JsonObject? = null,
    /** So that the shop's other phones can say something to this one while its app is open. */
    @SerialName("message_key") val messageKey: MessageKey? = null,
)

@Serializable
data class Session(
    @SerialName("session_token") val token: String,
    @SerialName("token_type") val tokenType: String,
    @SerialName("expires_in") val expiresIn: Long,
    @SerialName("merchant_id") val merchantId: String,
    @SerialName("device_id") val deviceId: String,
    @SerialName("terminal_id") val terminalId: String? = null,
    @SerialName("account_id") val accountId: String,
    /** The merchant's root key now: it changes when operations replace a lost or stolen one. */
    @SerialName("root_npub") val rootNpub: String? = null,
    val scopes: List<String> = emptyList(),
    /** What this version of the app may not do ([AppVersion]): no_card. */
    val restrictions: List<String> = emptyList(),
    /** Where the shop's phones reach each other (docs/03 §4.6). */
    val relays: List<String> = emptyList(),
)

@Serializable
data class Merchant(
    val id: String,
    @SerialName("account_id") val accountId: String,
    @SerialName("trade_name") val tradeName: String,
    val status: String,
    @SerialName("root_npub") val rootNpub: String? = null,
)

@Serializable
data class IntentCreate(
    val amount: Long,
    val channel: String? = null,
    @SerialName("payment_method_types") val paymentMethodTypes: List<String>? = null,
    val description: String? = null,
    /** Credit in parcelas; one payment when null (docs/06 §5). */
    val installments: Installments? = null,
)

/** Parcelas the merchant finances ("parcelado lojista"). */
@Serializable
data class Installments(val count: Int, val type: String = "merchant")

@Serializable
data class NextAction(
    val type: String,
    val txid: String? = null,
    @SerialName("br_code") val brCode: String? = null,
    // crypto_transfer: send exactly amount of asset on network to address (docs/09)
    val asset: String? = null,
    val network: String? = null,
    val address: String? = null,
    val memo: String? = null,
    val amount: String? = null,
    val price: String? = null,
    val uri: String? = null,
    @SerialName("expires_at") val expiresAt: String? = null,
)

@Serializable
data class CryptoConfirm(
    val asset: String,
    val network: String,
    @SerialName("payment_method_type") val paymentMethodType: String = "crypto",
)

/** A refund of whatever was not refunded yet. */
@Serializable
data class RefundCreate(@SerialName("payment_intent_id") val paymentIntentId: String)

@Serializable
data class Refund(val id: String, val status: String, val amount: Long)

@Serializable
data class PaymentIntent(
    val id: String,
    val status: String,
    val amount: Long,
    val currency: String = "BRL",
    @SerialName("merchant_id") val merchantId: String,
    val channel: String = "",
    @SerialName("next_action") val nextAction: NextAction? = null,
    val receipt: ReceiptView? = null,
    @SerialName("latest_attempt") val latestAttempt: Attempt? = null,
    @SerialName("amount_captured") val amountCaptured: Long = 0,
    @SerialName("amount_refunded") val amountRefunded: Long = 0,
    val installments: Installments? = null,
    /** What it was for; the title of the link it was paid by. */
    val description: String? = null,
    @SerialName("created_at") val createdAt: String = "",
) {
    /** How it was paid, as the summaries name it: credit, debit, prepaid, card, pix or crypto. */
    val method: String get() = if (channel != "card_present") channel else latestAttempt?.card?.funding.orEmpty().ifEmpty { "card" }
    /** The customer paid, even if money went back since. A sale canceled on its day is none. */
    val sold: Boolean get() = status == "captured" || status == "partially_refunded" || status == "refunded"
}

/** A page of payments, the newest first. */
@Serializable
data class PaymentIntents(val data: List<PaymentIntent>, @SerialName("has_more") val hasMore: Boolean = false)

/**
 * What a shop's static Pix codes are made of, and the one for its counter (docs/02 §8.9). The
 * phone keeps it, to sell while the platform cannot be reached.
 */
@Serializable
data class PixCode(
    /** The Pix key of every code, the platform's. */
    val key: String,
    /** What tells the payer which shop it is. */
    val description: String = "",
    @SerialName("merchant_name") val merchantName: String,
    @SerialName("merchant_city") val merchantCity: String,
    /** The txid of the counter's code, and the start of the txid of a code for one sale. */
    @SerialName("txid_prefix") val txidPrefix: String,
    /** The most one payment may be, in centavos. */
    @SerialName("max_amount") val maxAmount: Long,
    /** The code for the counter: the customer types the amount. */
    @SerialName("br_code") val brCode: String,
)

/** The card of a payment and, when it failed, why. */
@Serializable
data class Attempt(
    /** Crypto only: where the payment stands (docs/02 §11.1). */
    val status: String? = null,
    val card: CardView? = null,
    @SerialName("decline_code") val declineCode: String? = null,
    @SerialName("customer_message") val customerMessage: String? = null,
)

@Serializable
data class Sred(val format: String, val ksn: String, val ciphertext: String)

/** The customer's PIN as the reader encrypted it (base64 PIN block); only the payment HSM translates it. */
@Serializable
data class OnlinePin(val format: String, val ksn: String, val ciphertext: String)

@Serializable
data class TerminalAuthorization(
    @SerialName("payment_intent_id") val paymentIntentId: String,
    @SerialName("terminal_id") val terminalId: String,
    val stan: String,
    @SerialName("emv_application") val emvApplication: String,
    @SerialName("local_time") val localTime: String,
    val sred: Sred,
    /** The device's tap_started journal entry; the receipt links to it (docs/03 §3.3). */
    @SerialName("journal_event_id") val journalEventId: String? = null,
    /** The phone's own risk score (docs/07 §3). */
    @SerialName("device_risk") val deviceRisk: DeviceRisk? = null,
    /** The PIN, when the customer typed one on a reader that encrypts it apart from the card data. */
    val pin: OnlinePin? = null,
)

@Serializable
data class DeviceRisk(val score: Double, val model: String, val signals: List<String>)

@Serializable
data class CardView(val brand: String = "", val last4: String = "", val funding: String = "")

@Serializable
data class ReceiptView(
    @SerialName("nostr_event_id") val nostrEventId: String? = null,
    @SerialName("claim_qr") val claimQr: String? = null,
    @SerialName("claim_url") val claimUrl: String? = null,
)

@Serializable
data class SettlementView(
    val mode: String = "",
    @SerialName("merchant_discount") val merchantDiscount: Long = 0,
    @SerialName("advance_fee") val advanceFee: Long = 0,
    @SerialName("net_available") val netAvailable: Long = 0,
    @SerialName("settles_on") val settlesOn: String = "",
    /** The sale waits for a risk review before it settles (docs/07 §3.6). */
    val held: Boolean = false,
    /** What the platform keeps in the rolling reserve out of this advance (docs/07 §1.4). */
    val reserve: Long = 0,
    /** The advance limit is in use: the sale settles on its date instead of now. */
    val limited: Boolean = false,
)

/** A CSR for the terminal's key and, from Android, the key's attestation chain (base64 DER, leaf first). */
@Serializable
data class CertificateRequest(
    val csr: String,
    @SerialName("key_attestation") val keyAttestation: List<String>? = null,
)

/** A terminal, with the certificate the platform just issued for it (docs/02 §8). */
@Serializable
data class Terminal(
    @SerialName("terminal_id") val terminalId: String,
    @SerialName("merchant_id") val merchantId: String,
    val status: String,
    val certificate: String? = null,
    @SerialName("certificate_sha256") val certificateSha256: String? = null,
    @SerialName("certificate_expires_at") val certificateExpiresAt: String? = null,
    @SerialName("key_security_level") val keySecurityLevel: String? = null,
    /** Where card sales go over mutual TLS with that certificate. */
    @SerialName("terminal_url") val terminalUrl: String? = null,
)

@Serializable
data class TerminalResult(
    val status: String,
    @SerialName("payment_intent_id") val paymentIntentId: String,
    @SerialName("response_code") val responseCode: String? = null,
    @SerialName("authorization_code") val authorizationCode: String? = null,
    val rrn: String? = null,
    @SerialName("decline_code") val declineCode: String? = null,
    @SerialName("customer_message") val customerMessage: String? = null,
    val card: CardView? = null,
    val receipt: ReceiptView? = null,
    val settlement: SettlementView? = null,
)

@Serializable
data class PendingDay(val date: String, val amount: Long)

@Serializable
data class Balance(
    @SerialName("account_id") val accountId: String,
    val available: Long,
    /** What the next credits pay before anything is [available]: a chargeback larger than the balance was (docs/02 §6.2). */
    val owed: Long = 0,
    val pending: Long,
    val reserved: Long = 0,
    @SerialName("instant_eligible") val instantEligible: Long = 0,
    /** Receivables a fraud shield review holds; not in [pending] (docs/07 §3.6). */
    val held: Long = 0,
    @SerialName("pending_by_date") val pendingByDate: List<PendingDay> = emptyList(),
    /** When [reserved] comes back to [available] (docs/07 §1.4). */
    @SerialName("reserved_by_date") val reservedByDate: List<PendingDay> = emptyList(),
)

@Serializable
data class Entry(
    @SerialName("journal_id") val journalId: String,
    val direction: String,
    val amount: Long,
    val type: String,
    val reference: String = "",
    @SerialName("posted_at") val postedAt: String,
)

@Serializable
data class Entries(val data: List<Entry>, @SerialName("has_more") val hasMore: Boolean = false)

@Serializable
data class PixDestination(val type: String = "pix", @SerialName("key_type") val keyType: String, val key: String) {
    companion object {
        /** A key as people type it: a CPF or CNPJ with its punctuation, a Brazilian phone without +55. */
        fun typed(type: String, key: String): PixDestination {
            val digits = key.filter { it in '0'..'9' }
            return PixDestination(keyType = type, key = when (type) {
                "cpf", "cnpj" -> key.uppercase().filter { it in '0'..'9' || it in 'A'..'Z' }
                "phone" -> if (digits.isEmpty()) "" else (if (key.trim().startsWith("+") || digits.length > 11) "+" else "+55") + digits
                else -> key.trim()
            })
        }
    }
}

@Serializable
data class QuoteRequest(
    @SerialName("account_id") val accountId: String,
    val amount: Long,
    val speed: String = "instant",
    val destination: PixDestination,
)

@Serializable
data class Quote(
    val id: String,
    val amount: Long,
    @SerialName("fee_total") val feeTotal: Long,
    @SerialName("net_to_destination") val netToDestination: Long,
    @SerialName("expires_at") val expiresAt: String,
    val funding: QuoteFunding = QuoteFunding(),
)

/** Where a payout's money comes from; [reserved] stays in the rolling reserve (docs/07 §1.4). */
@Serializable
data class QuoteFunding(
    @SerialName("from_available") val fromAvailable: Long = 0,
    val advanced: Long = 0,
    val reserved: Long = 0,
)

@Serializable
data class PayoutRequest(@SerialName("quote_id") val quoteId: String)

@Serializable
data class Payout(
    val id: String,
    val status: String,
    val amount: Long,
    @SerialName("end_to_end_id") val endToEndId: String? = null,
    /** What the bank said about one it refused, in its own words. */
    @SerialName("failure_detail") val failureDetail: String? = null,
)

/** What a standing payout does (docs/02 §7.3): on each of its dates, all that the balance has above [keep] goes to one Pix key. */
@Serializable
data class PayoutTerms(
    /** daily, weekly or monthly. */
    val frequency: String,
    /** Weekly: 1 is Monday, 7 Sunday. */
    val weekday: Int? = null,
    /** Monthly: a day of the month, or the last one of a shorter month. */
    val day: Int? = null,
    /** HH:MM, in Brasília. */
    val time: String,
    val keep: Long = 0,
    val minimum: Long = LEAST,
    val destination: PixDestination,
    @SerialName("account_id") val accountId: String? = null,
) {
    companion object {
        /** The least a standing payout sends unless it says otherwise. */
        const val LEAST = 100L

        /** What somebody filled in, as the platform takes it. Throws with the words for what is missing. */
        fun typed(frequency: String, weekday: Int, day: String, hour: Int, minute: Int, keep: String, keyType: String, key: String, minimum: Long = LEAST): PayoutTerms {
            val stays = if (keep.isBlank()) 0 else requireNotNull(Money.parseReais(keep)) { Wording.NOT_REAIS }.centavos
            val on = if (frequency == "monthly") requireNotNull(day.trim().toIntOrNull()?.takeIf { it in 1..31 }) { Wording.NOT_A_DAY } else null
            val to = PixDestination.typed(keyType, key)
            require(to.key.isNotEmpty()) { Wording.NO_KEY }
            return PayoutTerms(frequency, weekday.takeIf { frequency == "weekly" }, on, String.format(Locale.ROOT, "%02d:%02d", hour, minute), stays, minimum, to)
        }
    }
}

/** A merchant's standing payout, as the platform keeps it. */
@Serializable
data class PayoutSchedule(
    val id: String,
    val status: String,
    val frequency: String,
    val weekday: Int? = null,
    val day: Int? = null,
    val time: String,
    val keep: Long = 0,
    val minimum: Long = PayoutTerms.LEAST,
    val destination: PixDestination,
    @SerialName("next_payout_at") val nextPayoutAt: String? = null,
    @SerialName("last_run") val lastRun: PayoutRun? = null,
    @SerialName("ended_reason") val endedReason: String? = null,
) {
    val active: Boolean get() = status == "active"
    val terms: PayoutTerms get() = PayoutTerms(frequency, weekday, day, time, keep, minimum, destination)
}

/** What became of a standing payout's last date: the payout's status, or skipped and the reason. */
@Serializable
data class PayoutRun(val at: String, val result: String, val reason: String? = null, val amount: Long = 0)

@Serializable
data class PayoutSchedules(val data: List<PayoutSchedule>)

/** An address a customer pays at (docs/02 §4.8), as somebody asks for it. */
@Serializable
data class LinkCreate(
    val title: String,
    val amount: Long,
    @SerialName("single_use") val singleUse: Boolean = false,
    @SerialName("expires_at") val expiresAt: String? = null,
) {
    companion object {
        /** The platform takes a title of so many characters. */
        const val TITLE = 80

        /** What somebody typed, or why it is no link. It ends with the last minute of the day [days] from [today], in Brasília; null sets no end. */
        fun typed(title: String, amount: String, singleUse: Boolean, days: Int?, today: LocalDate): LinkCreate {
            val words = title.replace(Regex("[\\s\\p{Z}]+"), " ").trim() // as the platform writes it
            require(words.isNotEmpty() && words.codePointCount(0, words.length) <= TITLE) { Wording.NO_TITLE }
            val price = requireNotNull(Money.parseReais(amount)?.takeIf { it.centavos > 0 }) { Wording.NOT_REAIS }
            return LinkCreate(words, price.centavos, singleUse, days?.let { "${today.plusDays(it.toLong())}T23:59:59-03:00" })
        }
    }
}

@Serializable
data class PaymentLink(
    val id: String,
    /** open, paid (one that is paid once), expired or closed. */
    val status: String,
    val url: String,
    val title: String,
    val amount: Long,
    val currency: String = "BRL",
    /** What one customer owes: it is paid once, and its address cannot be guessed. */
    @SerialName("single_use") val singleUse: Boolean = false,
    @SerialName("expires_at") val expiresAt: String? = null,
    val payments: LinkPayments = LinkPayments(),
    @SerialName("created_at") val createdAt: String = "",
) {
    val open: Boolean get() = status == "open"
}

/** What was paid through a link. */
@Serializable
data class LinkPayments(val count: Int = 0, val amount: Long = 0)

@Serializable
data class PaymentLinks(val data: List<PaymentLink>, @SerialName("next_cursor") val next: String? = null)

/** What a shop shows of itself to everybody (docs/02 §8.11). */
@Serializable
data class PublicProfile(
    /** Its public name, with which the addresses of its links begin; its first link gives it one. */
    val name: String? = null,
    @SerialName("links_url") val linksUrl: String? = null,
    /** What the root key signs to publish the profile; null while there is nothing to publish. */
    val profile: ProfileContent? = null,
    val published: PublishedProfile? = null,
)

@Serializable
data class ProfileContent(
    val v: Int,
    @SerialName("display_name") val displayName: String,
    /** The shop's address in Nostr apps. */
    val nip05: String,
    val cnpj: String? = null,
    val city: String = "",
    val methods: List<String> = emptyList(),
    val receipts: ProfileReceipts,
)

/** Who signs the shop's receipts, and where they are. */
@Serializable
data class ProfileReceipts(val relays: List<String> = emptyList(), val signer: String)

/** The profile that is out. Not [current] when something in it has changed since. */
@Serializable
data class PublishedProfile(@SerialName("event_id") val eventId: String, val at: String, val current: Boolean)

@Serializable
data class PublicProfileUpdate(val name: String? = null, val event: Event? = null)

@Serializable
data class JournalUpload(val entries: List<Event>)

@Serializable
data class EnrollmentCode(val code: String, @SerialName("merchant_id") val merchantId: String, @SerialName("expires_at") val expiresAt: String)

@Serializable
data class Settlement(
    val id: String,
    @SerialName("merchant_id") val merchantId: String = "",
    val date: String,
    val currency: String = "BRL",
    val gross: Long = 0,
    val fees: Long = 0,
    val refunds: Long = 0,
    val chargebacks: Long = 0,
    val net: Long = 0,
    @SerialName("transaction_count") val transactionCount: Int = 0,
)

@Serializable
data class Settlements(val data: List<Settlement>, @SerialName("has_more") val hasMore: Boolean = false)

@Serializable
data class MerklePath(
    @SerialName("leaf_index") val leafIndex: Long,
    @SerialName("tree_size") val treeSize: Long,
    @SerialName("audit_path") val auditPath: List<String>,
    val root: String = "",
)

@Serializable
data class InclusionProof(
    @SerialName("receipt_event_id") val receiptEventId: String,
    @SerialName("statement_inclusion") val statementInclusion: MerklePath,
    @SerialName("transparency_inclusion") val transparencyInclusion: MerklePath? = null,
)

@Serializable
data class TransparencyRoot(val date: String, @SerialName("tree_size") val treeSize: Long, val root: String, val event: Event)


// ---- digital assets, international accounts and B3 (docs/09) ----

@Serializable
data class Holding(
    val asset: String,
    val kind: String,
    val units: Long,
    val amount: String,
    /** At the best price to sell now; null when no venue quotes it. */
    @SerialName("value_brl") val valueBrl: Long? = null,
)

@Serializable
data class Holdings(val data: List<Holding> = emptyList())

@Serializable
data class ReceiveDetails(
    val currency: String = "",
    val holder: String = "",
    val bank: String = "",
    val iban: String? = null,
    val bic: String? = null,
    @SerialName("account_number") val accountNumber: String? = null,
    @SerialName("routing_number") val routingNumber: String? = null,
    @SerialName("sort_code") val sortCode: String? = null,
    val reference: String = "",
)

@Serializable
data class InternationalAccount(val currency: String, val units: Long, val amount: String, val receive: ReceiveDetails)

@Serializable
data class InternationalAccounts(val data: List<InternationalAccount> = emptyList())

@Serializable
data class Position(
    val ticker: String,
    val name: String = "",
    val quantity: Long,
    val cost: Long,
    val last: String? = null,
    val value: Long? = null,
    val result: Long? = null,
)

@Serializable
data class InvestmentOrder(
    val id: String,
    val ticker: String,
    val side: String,
    val quantity: Long,
    val total: Long,
    /** processing while the broker has not said what became of it, executed, settled or failed (docs/09 §5). */
    val status: String,
    @SerialName("settles_on") val settlesOn: String = "",
    /** Only this part was traded; the rest is back with the merchant. */
    val partial: Boolean = false,
    @SerialName("failure_reason") val failureReason: String? = null,
)

@Serializable
data class Portfolio(
    val positions: List<Position> = emptyList(),
    val orders: List<InvestmentOrder> = emptyList(),
    /** Whether orders can be placed: the platform has a broker. */
    val available: Boolean = true,
)

/** The last price of a share, unit or BDR, and what an order for so many would come to. */
@Serializable
data class InstrumentQuote(
    val ticker: String,
    val name: String = "",
    val last: String,
    val at: String = "",
    @SerialName("market_open") val marketOpen: Boolean = true,
    @SerialName("opens_at") val opensAt: String? = null,
    val estimate: OrderEstimate? = null,
)

/** An order's amounts at the last price. It trades at the market, so they can differ. */
@Serializable
data class OrderEstimate(
    val side: String,
    val quantity: Long,
    val gross: Long,
    val fees: Long,
    val total: Long,
    /** What a purchase takes from the wallet until the broker answers. */
    @SerialName("set_aside") val setAside: Long = 0,
    @SerialName("settles_on") val settlesOn: String = "",
)

@Serializable
data class InvestmentRequest(val ticker: String, val side: String, val quantity: Long)

/** The answers to the suitability questions, each 0 to 2, as Wording.suitability lists them. */
@Serializable
data class SuitabilityAnswers(val horizon: Int, val tolerance: Int, val experience: Int)

@Serializable
data class ProfileUpdate(val answers: SuitabilityAnswers)

@Serializable
data class InvestorProfile(val profile: String, val answers: SuitabilityAnswers) {
    /** All that trades at B3 here is variable income, which does not fit a conservative profile. */
    val buys: Boolean get() = profile != "conservador"
}

@Serializable
data class ConversionRequest(
    val side: String,
    val asset: String,
    @SerialName("brl_amount") val brlAmount: Long? = null,
    val amount: String? = null,
)

@Serializable
data class Conversion(
    val id: String,
    val side: String,
    val asset: String,
    val amount: String,
    @SerialName("brl_units") val brlUnits: Long,
    val fee: Long,
    val tax: Long = 0,
    val total: Long,
    val price: String,
    val venue: String = "",
    /** quoted, processing while the venue has not said what became of it, executed, expired or failed (docs/09 §2.1). */
    val status: String,
    /** Only this part was traded; the rest is back with the merchant. */
    val partial: Boolean = false,
    @SerialName("expires_at") val expiresAt: String,
)

/** A merchant's day at a glance, in Brasília time (GET /v1/merchants/{id}/summary, docs/02 §8.5). */
@Serializable
data class DaySummary(
    val date: String,
    val sales: Long = 0,
    val gross: Long = 0,
    val refunded: Long = 0,
    val fees: Long = 0,
    val net: Long = 0,
    @SerialName("average_ticket") val averageTicket: Long = 0,
    @SerialName("by_method") val byMethod: List<MethodTotal> = emptyList(),
    /** What the shop's phones wrote down as sold for cash; no other total counts it. */
    val cash: CashTotal = CashTotal(),
    /** The gross captured in each hour, 0 to 23. */
    val hourly: List<Long> = emptyList(),
    @SerialName("last_week") val lastWeek: LastWeek? = null,
    val waiting: WaitingTotal = WaitingTotal(),
    val recent: List<RecentPayment> = emptyList(),
)

@Serializable
data class MethodTotal(val method: String, val sales: Long = 0, val gross: Long = 0)

/** Sales paid in cash, without those taken back. */
@Serializable
data class CashTotal(val sales: Long = 0, val gross: Long = 0) {
    operator fun plus(o: CashTotal) = CashTotal(sales + o.sales, gross + o.gross)
}

@Serializable
data class LastWeek(
    val date: String,
    val sales: Long = 0,
    val gross: Long = 0,
    /** Null when last week sold nothing: there is nothing to compare with. */
    @SerialName("change_pct") val changePct: Double? = null,
    /** That whole day by hour, for the comparison line. */
    val hourly: List<Long> = emptyList(),
)

@Serializable
data class WaitingTotal(val count: Long = 0, val amount: Long = 0)

@Serializable
data class RecentPayment(
    val id: String,
    val amount: Long,
    val method: String,
    val status: String,
    /** Brand and last four digits, for a card. */
    val card: String? = null,
    @SerialName("created_at") val createdAt: String,
)

/** A merchant's sales by day over a period (GET /v1/merchants/{id}/summary/period, docs/02 §8.6). */
@Serializable
data class PeriodSummary(
    val from: String,
    val to: String,
    val days: Int,
    val sales: Long = 0,
    val gross: Long = 0,
    val refunded: Long = 0,
    val fees: Long = 0,
    val net: Long = 0,
    @SerialName("average_ticket") val averageTicket: Long = 0,
    @SerialName("by_method") val byMethod: List<MethodTotal> = emptyList(),
    val cash: CashTotal = CashTotal(),
    val daily: List<DayTotal> = emptyList(),
    val previous: PreviousPeriod,
)

@Serializable
data class DayTotal(val date: String, val sales: Long = 0, val gross: Long = 0)

@Serializable
data class PreviousPeriod(
    val from: String,
    val to: String,
    val sales: Long = 0,
    val gross: Long = 0,
    @SerialName("change_pct") val changePct: Double? = null,
    /** Gross by day, aligned with the period's days. */
    val daily: List<Long> = emptyList(),
)
