package br.com.gooners.pay.core.remote

import br.com.gooners.pay.core.nostr.CanonicalJson
import br.com.gooners.pay.core.nostr.Event
import br.com.gooners.pay.core.nostr.NostrKeys
import kotlinx.serialization.Required
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json

/**
 * What a phone of the shop says to another about a card sale (kind 27710, docs/03 §4.6). It decides
 * nothing: what was paid is what the platform says of the payment it names.
 */
@Serializable
data class ChargeMessage(
    val action: Action,
    @SerialName("payment_intent_id") val payment: String,
    val amount: Amount,
    /** credit or debit, of a charge. */
    val method: Method? = null,
    val installments: Int? = null,
    /** What the sale is for, to show on the other phone. */
    val display: String? = null,
    /** How it goes there, of a status. */
    val state: State? = null,
    /** The bank asked for the PIN, which ends a payment: this one goes on for the same sale. */
    @SerialName("goes_on_as") val goesOnAs: String? = null,
    /** For how many seconds it holds. */
    @Required @SerialName("ttl_s") val ttl: Long = TTL,
    @Required val v: Int = 1,
) {
    @Serializable
    enum class Action {
        @SerialName("charge") CHARGE, @SerialName("cancel") CANCEL, @SerialName("status") STATUS
    }

    @Serializable
    enum class Method {
        @SerialName("credit") CREDIT, @SerialName("debit") DEBIT
    }

    @Serializable
    enum class State {
        /** It waits for somebody at the phone. */
        @SerialName("shown") SHOWN,
        /** The phone is in the middle of another sale. */
        @SerialName("busy") BUSY,
        /** The phone takes no cards now: it has no reader, or its version was stopped. */
        @SerialName("unable") UNABLE,
        /** Somebody there said no. */
        @SerialName("refused") REFUSED,
        /** The phone waits for the card. */
        @SerialName("charging") CHARGING,
        /** The card was sent. */
        @SerialName("authorizing") AUTHORIZING,
        @SerialName("approved") APPROVED,
        @SerialName("declined") DECLINED,
        /** Given up: nothing was charged. */
        @SerialName("ended") ENDED,
    }

    @Serializable
    data class Amount(val value: Long, @Required val currency: String = "BRL", @Required val exponent: Int = 2)

    /** The event for the message key [to] of a phone of the shop whose root key is [root]; [aux] is fixed only in tests. */
    fun event(to: String, root: String, from: NostrKeys, vouched: MessageIdentity.Vouched, at: Long, aux: ByteArray? = null): Event =
        Event(createdAt = at, kind = KIND, content = CanonicalJson.encode(json.encodeToJsonElement(serializer(), this)),
            tags = listOf(listOf("p", to), listOf("merchant", root), listOf("device", vouched.device, vouched.key.expiresAt, vouched.key.sig))).signedBy(from, aux)

    companion object {
        const val KIND = 27710
        /** A phone that hears nothing for so long takes the sale off its screen. */
        const val TTL = 20L
        private val PAYMENT = Regex("pi_[0-9A-HJKMNP-TV-Z]{26}")
        private val json = Json { explicitNulls = false; encodeDefaults = true; ignoreUnknownKeys = true }

        /**
         * The message in an event of a phone of the shop whose root key is [root]; null for anything else.
         * The device key it names vouches for the key that signed it: whether that device key is one of the
         * shop's is for the caller to know.
         */
        fun read(e: Event, root: String, now: Long): Heard? {
            if (e.kind != KIND || root.isEmpty() || e.tag("merchant")?.getOrNull(1) != root) return null
            val (device, until, sig) = e.tag("device")?.takeIf { it.size == 4 }?.drop(1) ?: return null
            if (!MessageKey(e.pubkey, until, sig).vouchedBy(device, now)) return null
            val m = try { json.decodeFromString(serializer(), e.content) } catch (_: IllegalArgumentException) { return null }
            // An ID goes into the address of a request, so it is nothing else.
            if (!PAYMENT.matches(m.payment) || m.goesOnAs?.let(PAYMENT::matches) == false) return null
            val fresh = m.ttl in 1..600 && now <= e.createdAt + m.ttl + MessageKey.SKEW && now >= e.createdAt - MessageKey.SKEW
            return if (m.v == 1 && fresh) Heard(m, device, e.pubkey) else null
        }
    }

    /** A message that arrived, the device key of the phone that sent it, and the message key to answer. */
    class Heard(val message: ChargeMessage, val device: String, val key: String)
}
