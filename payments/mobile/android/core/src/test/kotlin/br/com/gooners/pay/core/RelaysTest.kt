package br.com.gooners.pay.core

import br.com.gooners.pay.core.nostr.Event
import br.com.gooners.pay.core.nostr.GiftWrap
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.remote.RelayLine
import br.com.gooners.pay.core.remote.RelayTalk
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.util.concurrent.CopyOnWriteArrayList

/** A phone's line to the shop's relays (docs/03 §4.6, §8.2). */
class RelaysTest {
    private val me = NostrKeys.generate()
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    private val relays = CopyOnWriteArrayList<TestRelay>()

    @After fun stop() {
        scope.cancel()
        relays.forEach { it.close() }
    }

    private fun wrapFor(k: NostrKeys, text: String = "oi"): Event = NostrKeys.generate().let { a -> GiftWrap.wrap(Event(createdAt = 1, kind = 1, tags = emptyList(), content = text).signedBy(a), a, k.publicKeyHex) }

    @Test fun aRelayIsToldWhoAsksAndAskedAgain() {
        val url = "wss://relay.example/"
        val talk = RelayTalk(url, me) { 1_793_295_730 }
        assertEquals("""["REQ","shop",{"kinds":[21059],"#p":["${me.publicKeyHex}"]}]""", talk.hello())
        assertNull(talk.hear("""["CLOSED","shop","auth-required: say who you are"]""").answer)
        assertFalse(talk.listening)
        val auth = Json.parseToJsonElement(talk.hear("""["AUTH","c-1"]""").answer!!).jsonArray
        assertEquals("AUTH", auth[0].jsonPrimitive.content)
        val who = Json.decodeFromJsonElement(Event.serializer(), auth[1])
        assertTrue(who.verify())
        assertEquals(Triple(22242, me.publicKeyHex, 1_793_295_730L), Triple(who.kind, who.pubkey, who.createdAt))
        assertEquals(listOf(listOf("relay", url), listOf("challenge", "c-1")), who.tags)
        // Only the answer to that event, and only a yes, lets it ask again.
        assertNull(talk.hear("""["OK","${"0".repeat(64)}",true,""]""").answer)
        assertNull(talk.hear("""["OK","${who.id}",false,"restricted: no"]""").answer)
        assertEquals(talk.hello(), talk.hear("""["OK","${who.id}",true,""]""").answer)
        assertFalse(talk.listening)
        talk.hear("""["EOSE","another"]""")
        assertFalse(talk.listening)
        talk.hear("""["EOSE","shop"]""")
        assertTrue(talk.listening)

        val wrap = wrapFor(me)
        fun brought(e: Event, sub: String = "shop") = talk.hear("""["EVENT","$sub",${Json.encodeToString(Event.serializer(), e)}]""").wrap
        assertEquals(wrap, brought(wrap))
        assertNull(brought(wrap, sub = "another"))
        assertNull("not for this phone", brought(wrapFor(NostrKeys.generate())))
        assertNull("not a wrap", brought(Event(createdAt = 1, kind = 1, tags = wrap.tags, content = "").signedBy(me)))
        assertNull("altered: another relay may bring the real one", brought(wrap.copy(content = "x")))
        for (noise in listOf("", "{}", "[]", "[1]", """["EVENT"]""", """["EVENT","shop",{}]""", """["AUTH"]""", """["NOTICE","hello"]""", "not json")) {
            val h = talk.hear(noise)
            assertTrue(noise, h.answer == null && h.wrap == null && talk.listening)
        }
        talk.hear("""["CLOSED","shop","error: shutting down"]""")
        assertFalse(talk.listening)
    }

    /** A relay that wants to know who asks, passes on what comes, and can hang up. */
    private inner class TestRelay(private val asks: Boolean = true) {
        val server = MockWebServer()
        val open = CopyOnWriteArrayList<WebSocket>()
        val got = CopyOnWriteArrayList<Event>()
        @Volatile var connections = 0
        @Volatile var down = false
        private val known = CopyOnWriteArrayList<WebSocket>()

        init {
            relays += this
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    connections++
                    if (down) return MockResponse.Builder().code(503).build()
                    return MockResponse.Builder().webSocketUpgrade(object : WebSocketListener() {
                        override fun onOpen(webSocket: WebSocket, response: Response) {
                            open += webSocket
                            if (asks) webSocket.send("""["AUTH","challenge-$connections"]""") else known += webSocket
                        }

                        override fun onMessage(webSocket: WebSocket, text: String) {
                            val m = Json.parseToJsonElement(text).jsonArray
                            when (m[0].jsonPrimitive.content) {
                                "AUTH" -> { known += webSocket; webSocket.send("""["OK",${m[1].jsonObject["id"]},true,""]""") }
                                "REQ" -> webSocket.send(if (webSocket in known) """["EOSE",${m[1]}]""" else """["CLOSED",${m[1]},"auth-required: "]""")
                                "EVENT" -> { got += Json.decodeFromJsonElement(Event.serializer(), m[1]) }
                            }
                        }

                        override fun onClosing(webSocket: WebSocket, code: Int, reason: String) { webSocket.close(1000, null) }
                    }).build()
                }
            }
            server.start()
        }

        val url get() = server.url("/").toString().replaceFirst("http", "ws")
        fun passes(e: Event) = open.last().send("""["EVENT","shop",${Json.encodeToString(Event.serializer(), e)}]""")
        fun hangUp() = open.last().close(1001, "going away")
        fun close() = server.close()
    }

    @Test fun theLineStaysUpWhileOneRelayDoes() = runBlocking {
        val one = TestRelay()
        val two = TestRelay(asks = false)
        val line = RelayLine(me, firstWaitMillis = 30, longestWaitMillis = 60_000)
        val heard = CopyOnWriteArrayList<Event>()
        scope.launch { line.heard.collect { heard += it } }
        assertFalse(line.up.value)
        line.send(wrapFor(me)) // nobody to pass it on: nothing happens
        val staying = scope.launch { line.stay(listOf(one.url, two.url, one.url, "not an address")) }
        withTimeout(PATIENCE) { while (one.open.isEmpty() || two.open.isEmpty()) delay(5); line.up.first { it } }
        delay(100)
        assertEquals("one connection to each relay", 1 to 1, one.connections to two.connections)

        // What both bring is heard once; what goes out goes to both.
        val wrap = wrapFor(me)
        one.passes(wrap); two.passes(wrap)
        val other = wrapFor(me, "de novo")
        two.passes(other)
        withTimeout(PATIENCE) { while (heard.size < 2) delay(5) }
        delay(50)
        assertEquals(setOf(wrap, other), heard.toSet())
        assertEquals(2, heard.size)
        val mine = wrapFor(NostrKeys.generate())
        line.send(mine)
        withTimeout(PATIENCE) { while (one.got.isEmpty() || two.got.isEmpty()) delay(5) }
        assertEquals(listOf(mine), one.got.toList())
        assertEquals(listOf(mine), two.got.toList())

        // One goes away: the other is enough, and the first is tried again.
        one.hangUp()
        withTimeout(PATIENCE) { while (one.connections < 2) delay(5) }
        assertTrue(line.up.value)
        two.down = true
        two.hangUp()
        withTimeout(PATIENCE) { while (two.connections < 4) delay(5) }
        assertTrue(line.up.value)
        one.down = true
        one.hangUp()
        withTimeout(PATIENCE) { line.up.first { !it } }

        // Left alone it waits longer each time; somebody who waits has it try at once.
        withTimeout(PATIENCE) { while (one.connections < 5) delay(5) }
        delay(200)
        val tried = one.connections
        assertTrue("$tried", tried < 12)
        one.down = false
        line.wake()
        withTimeout(PATIENCE) { line.up.first { it } }

        // The app leaves the screen: no connection stays behind.
        val sockets = one.open.size
        staying.cancel()
        withTimeout(PATIENCE) { line.up.first { !it } }
        delay(200)
        assertEquals(sockets, one.open.size)
    }
}
