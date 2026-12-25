package br.com.gooners.pay.core.nostr

import kotlinx.serialization.json.Json

/**
 * An event only one key can read (NIP-59): its author seals it, and a key used once wraps the seal,
 * so that whoever passes it on learns neither who wrote it nor what it says.
 */
object GiftWrap {
    /** A wrap that relays pass on and never keep. */
    const val EPHEMERAL = 21059
    private const val SEAL = 13
    private val json = Json { ignoreUnknownKeys = true }

    /** [inner], which [author] signed, for the holder of [to]. */
    fun wrap(inner: Event, author: NostrKeys, to: String): Event {
        val seal = Event(createdAt = inner.createdAt, kind = SEAL, tags = emptyList(),
            content = Nip44.encrypt(json.encodeToString(inner), Nip44.conversationKey(author, to))).signedBy(author)
        val once = NostrKeys.generate()
        return try {
            Event(createdAt = inner.createdAt, kind = EPHEMERAL, tags = listOf(listOf("p", to)),
                content = Nip44.encrypt(json.encodeToString(seal), Nip44.conversationKey(once, to))).signedBy(once)
        } finally {
            once.wipe()
        }
    }

    /** What a wrap for [mine] holds; null when a layer is not what it says it is. */
    fun open(wrap: Event, mine: NostrKeys): Event? = try {
        require(wrap.kind == EPHEMERAL && wrap.verify())
        val seal = json.decodeFromString<Event>(Nip44.decrypt(wrap.content, Nip44.conversationKey(mine, wrap.pubkey)))
        require(seal.kind == SEAL && seal.tags.isEmpty() && seal.verify())
        val inner = json.decodeFromString<Event>(Nip44.decrypt(seal.content, Nip44.conversationKey(mine, seal.pubkey)))
        inner.takeIf { it.pubkey == seal.pubkey && it.verify() }
    } catch (_: IllegalArgumentException) { // includes JSON that is none
        null
    }
}
