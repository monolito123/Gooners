package br.com.gooners.pay.core.links

import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.api.PaymentLink
import br.com.gooners.pay.core.api.ProfileContent
import br.com.gooners.pay.core.nostr.CanonicalJson
import br.com.gooners.pay.core.nostr.Event
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.add
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.put
import kotlinx.serialization.json.putJsonArray
import kotlinx.serialization.json.putJsonObject
import java.time.Instant

/**
 * What a shop signs for everybody to read (docs/03 §4.5). The platform makes the same events from
 * what it knows and takes no other, so both sides build them by one rule (conformance vectors,
 * public_events).
 */
object PublicEvents {
    /**
     * A link, for the key of the phone that made it: one that anybody pays is for everybody to find
     * (kind 37710), and what one customer owes goes only where its address goes (7710). [root] is
     * the shop's root key.
     */
    fun link(l: PaymentLink, root: String, at: Long): Event {
        val content = buildJsonObject {
            put("v", 1)
            putJsonObject("amount") {
                put("value", l.amount)
                put("currency", l.currency)
                put("exponent", 2)
            }
            putJsonArray("methods") { add("pix") }
            put("checkout_url", l.url)
            if (l.singleUse) {
                put("request_id", l.id)
                put("description", l.title)
                put("expires_at", l.expiresAt)
            } else {
                put("title", l.title)
            }
        }
        val names = if (l.singleUse) emptyList() else listOf(listOf("d", l.url.substringAfterLast('/')), listOf("title", l.title), listOf("price", Money(l.amount).decimal(), l.currency))
        val ends = l.expiresAt?.let { listOf(listOf("expiration", Instant.parse(it).epochSecond.toString())) }.orEmpty()
        return Event(createdAt = at, kind = if (l.singleUse) 7710 else 37710, tags = names + listOf(listOf("merchant", root)) + ends, content = CanonicalJson.encode(content))
    }

    /** The shop's profile, for its root key (kind 17711). */
    fun profile(p: ProfileContent, at: Long): Event =
        Event(createdAt = at, kind = 17711, tags = listOf(listOf("v", "1")) + p.receipts.relays.map { listOf("relay", it) }, content = CanonicalJson.encode(json.encodeToJsonElement(ProfileContent.serializer(), p)))

    private val json = Json { explicitNulls = false; encodeDefaults = true }
}
