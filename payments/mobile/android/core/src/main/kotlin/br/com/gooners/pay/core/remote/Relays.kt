package br.com.gooners.pay.core.remote

import br.com.gooners.pay.core.api.Clock
import br.com.gooners.pay.core.api.SystemClock
import br.com.gooners.pay.core.nostr.Event
import br.com.gooners.pay.core.nostr.GiftWrap
import br.com.gooners.pay.core.nostr.NostrKeys
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.channels.BufferOverflow
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableSharedFlow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.add
import kotlinx.serialization.json.booleanOrNull
import kotlinx.serialization.json.buildJsonArray
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.put
import kotlinx.serialization.json.putJsonArray
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.TimeUnit
import kotlin.random.Random

/** How this phone and the shop's other phones reach each other while their apps are open. */
interface Line {
    /** Something sent now goes out. */
    val up: StateFlow<Boolean>

    /** The wraps that came for this phone's message key, each once. */
    val heard: Flow<Event>

    /** Passes a wrap on; nobody says whether it arrived, so whoever needs an answer asks again. */
    fun send(wrap: Event)

    /** Somebody is waiting: a connection that was lost is tried again now. */
    fun wake() {}

    /** Keeps the line up over [relays] until cancelled. */
    suspend fun stay(relays: List<String>)
}

/**
 * What a phone and one relay say to each other (NIP-01, NIP-42), without the socket between them. The
 * phone asks for the wraps to its message key; a relay that wants to know who asks is told, and asked again.
 */
class RelayTalk(private val url: String, private val me: NostrKeys, private val clock: Clock = SystemClock) {
    /** The relay passes on what comes for this phone. */
    var listening = false
        private set
    private var saidWhoIAm: String? = null

    /** What to say once connected. */
    fun hello(): String = buildJsonArray {
        add("REQ")
        add(SUBSCRIPTION)
        add(buildJsonObject {
            putJsonArray("kinds") { add(GiftWrap.EPHEMERAL) }
            putJsonArray("#p") { add(me.publicKeyHex) }
        })
    }.toString()

    /** What to answer to something the relay said, and the wrap it brought. */
    class Heard(val answer: String? = null, val wrap: Event? = null)

    fun hear(text: String): Heard {
        val said = runCatching { Json.parseToJsonElement(text) as? JsonArray }.getOrNull() ?: return Heard()
        fun word(i: Int) = (said.getOrNull(i) as? JsonPrimitive)?.takeIf { it.isString }?.contentOrNull
        when (word(0)) {
            "AUTH" -> {
                val me = Event(createdAt = clock.now(), kind = 22242, content = "",
                    tags = listOf(listOf("relay", url), listOf("challenge", word(1) ?: return Heard()))).signedBy(me)
                saidWhoIAm = me.id
                return Heard(answer = message("AUTH", me))
            }
            "OK" -> if (word(1) == saidWhoIAm && (said.getOrNull(2) as? JsonPrimitive)?.booleanOrNull == true) return Heard(answer = hello())
            "EOSE" -> if (word(1) == SUBSCRIPTION) listening = true
            "CLOSED" -> if (word(1) == SUBSCRIPTION) listening = false
            "EVENT" -> if (word(1) == SUBSCRIPTION) {
                val wrap = said.getOrNull(2)?.let { runCatching { json.decodeFromJsonElement(Event.serializer(), it) }.getOrNull() }
                // Its ID counts only once it is its own: another relay may bring the real one.
                return Heard(wrap = wrap?.takeIf { it.kind == GiftWrap.EPHEMERAL && it.tag("p")?.getOrNull(1) == me.publicKeyHex && it.verify() })
            }
        }
        return Heard()
    }

    companion object {
        private const val SUBSCRIPTION = "shop"
        private val json = Json { ignoreUnknownKeys = true }

        /** ["EVENT", …] or ["AUTH", …], with the event exactly as it was signed. */
        fun message(verb: String, e: Event): String = JsonArray(listOf<JsonElement>(JsonPrimitive(verb), json.encodeToJsonElement(Event.serializer(), e))).toString()
    }
}

/**
 * The line over the shop's relays (docs/03 §8.2): connected to all of them, so that one that is down is
 * not missed, for as long as the app is on screen.
 */
class RelayLine(
    private val me: NostrKeys, client: OkHttpClient = OkHttpClient(), private val clock: Clock = SystemClock,
    private val firstWaitMillis: Long = 1_000, private val longestWaitMillis: Long = 30_000,
) : Line {
    // The pings notice a connection that died without a word, as they do when the phone changes networks.
    private val http = client.newBuilder().readTimeout(0, TimeUnit.MILLISECONDS).pingInterval(20, TimeUnit.SECONDS).build()
    private val listening = ConcurrentHashMap<String, WebSocket>()
    private val _up = MutableStateFlow(false)
    override val up: StateFlow<Boolean> get() = _up
    private val _heard = MutableSharedFlow<Event>(extraBufferCapacity = 64, onBufferOverflow = BufferOverflow.DROP_OLDEST)
    override val heard: Flow<Event> get() = _heard
    private val passed = LinkedHashSet<String>()
    private val wakes = MutableStateFlow(0)

    override fun send(wrap: Event) {
        val text = RelayTalk.message("EVENT", wrap)
        listening.values.forEach { it.send(text) }
    }

    override fun wake() = wakes.update { it + 1 }

    override suspend fun stay(relays: List<String>) = coroutineScope {
        relays.distinct().forEach { launch { hold(it) } }
    }

    private suspend fun hold(relay: String) {
        var wait = firstWaitMillis
        while (true) {
            val woken = wakes.value
            if (connect(relay)) wait = firstWaitMillis
            // Not all phones at the same moment, when a relay comes back.
            withTimeoutOrNull(wait + Random.nextLong(wait / 4 + 1)) { wakes.first { it != woken } }
            wait = (wait * 2).coerceAtMost(longestWaitMillis)
        }
    }

    /** One connection, for as long as it lasts; whether the relay ever listened. */
    private suspend fun connect(relay: String): Boolean {
        val talk = RelayTalk(relay, me, clock)
        val over = CompletableDeferred<Unit>()
        var listened = false
        fun left(s: WebSocket) {
            mark(relay, s, false)
            over.complete(Unit)
        }
        val request = try {
            Request.Builder().url(relay).build()
        } catch (_: IllegalArgumentException) {
            return false // not an address: the others may be
        }
        val socket = http.newWebSocket(request, object : WebSocketListener() {
            override fun onOpen(webSocket: WebSocket, response: Response) {
                webSocket.send(talk.hello())
            }

            override fun onMessage(webSocket: WebSocket, text: String) {
                val said = talk.hear(text)
                said.answer?.let(webSocket::send)
                mark(relay, webSocket, talk.listening)
                listened = listened || talk.listening
                said.wrap?.let(::pass)
            }

            override fun onClosing(webSocket: WebSocket, code: Int, reason: String) {
                webSocket.close(code.takeIf { it in 1000..1003 || it in 3000..4999 } ?: 1000, null)
                left(webSocket)
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) = left(webSocket)

            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) = left(webSocket)
        })
        try {
            over.await()
        } finally {
            socket.cancel()
            mark(relay, socket, false)
        }
        return listened
    }

    @Synchronized
    private fun mark(relay: String, s: WebSocket, listens: Boolean) {
        if (listens) listening[relay] = s else listening.remove(relay, s)
        _up.value = listening.isNotEmpty()
    }

    /** Several relays bring the same wrap: it is heard once. */
    @Synchronized
    private fun pass(wrap: Event) {
        if (!passed.add(wrap.id)) return
        if (passed.size > REMEMBERED) passed.remove(passed.first())
        _heard.tryEmit(wrap)
    }

    private companion object {
        const val REMEMBERED = 512
    }
}
