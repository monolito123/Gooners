package br.com.gooners.pay.core

import br.com.gooners.pay.core.api.ApiException
import br.com.gooners.pay.core.api.Clock
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.LinkCreate
import br.com.gooners.pay.core.api.PublicProfileUpdate
import br.com.gooners.pay.core.api.Session
import br.com.gooners.pay.core.links.ShopLinks
import br.com.gooners.pay.core.nostr.Event
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.wording.Wording
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import mockwebserver3.SocketEffect
import okhttp3.OkHttpClient
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test
import java.io.IOException
import java.time.LocalDate
import java.time.ZoneOffset
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicLong

/** Payment links, and what a shop shows of itself (docs/05 §2.10). */
class ShopLinksTest {
    private val server = MockWebServer()
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    /** Every request as "METHOD /path?query", with its Idempotency-Key and body. */
    private val seen = CopyOnWriteArrayList<Triple<String, String?, String>>()
    private val answers = ConcurrentHashMap<String, () -> MockResponse>()
    private val time = AtomicLong(1_793_295_000)
    private val s = ShopLinks(scope, everyMillis = 20, clock = Clock { time.get() })
    private val device = NostrKeys(sha256("a phone"))
    private val root = NostrKeys(sha256("its owner"))
    private lateinit var a: GoonersPayApi.Authed

    private val typed = LinkCreate("Cappuccino", 990)
    private val sign = "PUT /v1/payment-links/plink_1/event"
    private val public = "/v1/merchants/mer_1/public-profile"

    private fun ok(body: String) = MockResponse.Builder().code(200).body(body).build()
    private fun refused(status: Int, code: String, detail: String = "") =
        MockResponse.Builder().code(status).body("""{"title":"x","status":$status,"code":"$code","detail":"$detail"}""").build()
    private fun lost() = MockResponse.Builder().onResponseStart(SocketEffect.CloseSocket()).build()

    private fun link(id: String = "plink_1", status: String = "open", amount: Int = 990, once: Boolean = false, more: String = "") =
        """{"id":"$id","object":"payment_link","merchant_id":"mer_1","status":"$status","url":"https://pay.example/l/cafe/cappuccino","title":"Cappuccino","amount":$amount,"currency":"BRL",
            "single_use":$once,"payments":{"count":0,"amount":0},"created_by":"device:dev_1","created_at":"2026-10-29T17:30:00Z"$more}"""
    private fun shop(name: String = "cafe", more: String = "") =
        """{"object":"public_profile","merchant_id":"mer_1","name":"$name","links_url":"https://pay.example/l/$name","profile":{"v":1,"display_name":"Café","nip05":"$name@api.example","city":"Natal",
            "methods":["pix","payment_link"],"receipts":{"relays":["wss://relay.example"],"signer":"${"ab".repeat(32)}"}}$more}"""

    @Before
    fun start() {
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val path = "${request.method} ${request.url.encodedPath}"
                seen += Triple(path + request.url.encodedQuery?.let { "?$it" }.orEmpty(), request.headers["Idempotency-Key"], request.body?.utf8().orEmpty())
                answers[path]?.let { return it() }
                return when (path) {
                    "POST /v1/payment-links", "GET /v1/payment-links/plink_1", sign -> ok(link())
                    "GET $public" -> ok(shop())
                    else -> refused(404, "not_found")
                }
            }
        }
        server.start()
        val api = GoonersPayApi(server.url("/").toString(), OkHttpClient(), clock = Clock { time.get() })
        a = api.Authed({ error("the device key was asked for") }, SoftwareSigner(), Session("tok", "DPoP", 100_000, "mer_1", "dev_1", "T0000001", "acc_1"))
    }

    @After
    fun stop() {
        scope.cancel()
        server.close()
    }

    private fun asked(line: String) = seen.filter { it.first == line }
    private suspend fun until(what: () -> Boolean) = withTimeout(PATIENCE) { while (!what()) delay(5) }
    private suspend fun make(l: LinkCreate = typed) = s.create(a, l, root.publicKeyHex) { NostrKeys(device.exportSecret()) }
    /** Runs what should fail, and returns how. */
    private suspend fun failure(block: suspend () -> Unit): Throwable = checkNotNull(runCatching { block() }.exceptionOrNull()) { "it did not fail" }
    private fun calm(e: Throwable) = (e as ApiException).let { Wording.calm(it.status, it.problem?.detail, code = it.problem?.code) }

    @Test
    fun linksAsPeopleTypeThem() {
        val today = LocalDate.parse("2026-12-24")
        assertEquals(LinkCreate("Assinatura de dezembro", 4_500), LinkCreate.typed("  Assinatura\u00a0 de\ndezembro ", "45,00", false, null, today))
        assertEquals(LinkCreate("Bolo", 123_456, true, "2026-12-31T23:59:59-03:00"), LinkCreate.typed("Bolo", " 1.234,56", true, 7, today))
        assertEquals("2026-12-24T23:59:59-03:00", LinkCreate.typed("Bolo", "1", false, 0, today).expiresAt)
        assertEquals(80, LinkCreate.typed("🎂".repeat(80), "1", false, null, today).title.codePointCount(0, 160))
        for (title in listOf("", "  ", "a".repeat(81))) assertEquals(Wording.NO_TITLE, runCatching { LinkCreate.typed(title, "1", false, null, today) }.exceptionOrNull()?.message)
        for (amount in listOf("", "0", "0,00", "12.34", "-1", "dez")) assertEquals(Wording.NOT_REAIS, runCatching { LinkCreate.typed("Bolo", amount, false, null, today) }.exceptionOrNull()?.message)
    }

    @Test
    fun aLinkIsMadeShownAndSigned() = runBlocking {
        make()
        val sent = asked("POST /v1/payment-links").single()
        assertEquals("""{"title":"Cappuccino","amount":990,"single_use":false}""", sent.third)
        assertEquals("plink_1", s.state.value.shown?.id)
        assertEquals(listOf("plink_1"), s.state.value.links?.map { it.id })
        until { asked(sign).isNotEmpty() }
        val ev = Json.decodeFromString(Event.serializer(), asked(sign).first().third)
        assertTrue(ev.verify())
        assertEquals(device.publicKeyHex, ev.pubkey)
        assertEquals(37710, ev.kind)
        assertEquals(1_793_295_000, ev.createdAt)
        assertEquals(listOf(listOf("d", "cappuccino"), listOf("title", "Cappuccino"), listOf("price", "9.90", "BRL"), listOf("merchant", root.publicKeyHex)), ev.tags)
        make() // another customer, another link: another request
        assertEquals(2, asked("POST /v1/payment-links").map { it.second }.distinct().size)
        assertEquals(1, s.state.value.links?.size) // the same ID is the same link
    }

    @Test
    fun whoDoesNotUnlockMakesNoLink() = runBlocking {
        assertEquals("cancelled", failure { s.create(a, typed, root.publicKeyHex) { error("cancelled") } }.message)
        assertTrue(seen.isEmpty())
        assertNull(s.state.value.shown)
    }

    /** The platform's answer is not what somebody typed: the link is there, and the phone does not vouch for it. */
    @Test
    fun thePhoneSignsOnlyWhatWasTyped() = runBlocking {
        val until = "2026-11-05T23:59:59-03:00"
        val wrong = listOf(link(amount = 99), link(once = true), link().replace("\"title\":\"Cappuccino\"", "\"title\":\"Café\""), link().replace("BRL", "USD"))
        for (answer in wrong) {
            answers["POST /v1/payment-links"] = { ok(answer) }
            make()
        }
        answers["POST /v1/payment-links"] = { ok(link(more = ""","expires_at":"2026-11-07T02:59:59Z"""")) } // two days later than it was typed
        make(typed.copy(expiresAt = until))
        answers["POST /v1/payment-links"] = { ok(link()) }
        make(typed.copy(expiresAt = until))
        delay(100)
        assertEquals("plink_1", s.state.value.shown?.id)
        assertTrue(asked(sign).isEmpty())
        answers["POST /v1/payment-links"] = { ok(link(more = ""","expires_at":"2026-11-06T02:59:59Z"""")) }
        make(typed.copy(expiresAt = until))
        until { asked(sign).isNotEmpty() }
        assertTrue(""""expiration","1793933999"""" in asked(sign).first().third)
    }

    @Test
    fun aSignatureWithoutAnAnswerIsSentAgain() = runBlocking {
        val times = AtomicInteger()
        answers[sign] = { when (times.incrementAndGet()) { 1 -> ok("<html></html>"); 2 -> refused(502, "bad_gateway"); else -> ok(link()) } } // a page of the café's Wi-Fi, a gateway's error
        make()
        until { times.get() >= 3 }
        delay(200)
        assertEquals(3, times.get())
        assertEquals("one signature", 1, asked(sign).map { it.third }.distinct().size)
        // Refused: the link was paid or closed meanwhile.
        answers[sign] = { times.incrementAndGet(); refused(409, "conflict", "conflict: the link is closed") }
        make()
        until { times.get() >= 4 }
        delay(100)
        assertEquals(4, times.get())
        // The platform takes no signature older than ten minutes.
        answers[sign] = { times.incrementAndGet(); time.addAndGet(601); refused(503, "unavailable") }
        make()
        until { times.get() >= 5 }
        delay(100)
        assertEquals(5, times.get())
    }

    @Test
    fun askingAgainAfterALostAnswerIsTheSameLink() = runBlocking {
        answers["POST /v1/payment-links"] = { lost() }
        assertTrue(failure { make() } is IOException)
        assertNull(s.state.value.shown)
        answers.remove("POST /v1/payment-links")
        make()
        assertEquals(1, asked("POST /v1/payment-links").map { it.second }.distinct().size)
    }

    @Test
    fun aLinkIsFollowedWhileItIsOnTheScreen() = runBlocking {
        answers["POST /v1/payment-links"] = { ok(link(once = true, more = ""","expires_at":"2026-11-05T17:30:00Z"""")) }
        answers["GET /v1/payment-links/plink_1"] = { ok(link(once = true)) }
        make(typed.copy(singleUse = true))
        assertEquals("Aguardando", Wording.link(checkNotNull(s.state.value.shown)))
        answers["GET /v1/payment-links/plink_1"] = { ok(link(status = "paid", once = true)) }
        until { s.state.value.shown?.status == "paid" }
        assertEquals("paid", s.state.value.links?.single()?.status)
        delay(100)
        val n = asked("GET /v1/payment-links/plink_1").size
        delay(200)
        assertEquals("a paid link is asked about no more", n, asked("GET /v1/payment-links/plink_1").size)
        s.show(a, checkNotNull(s.state.value.links).single().copy(status = "open"))
        until { asked("GET /v1/payment-links/plink_1").size > n }
        s.hide()
        assertNull(s.state.value.shown)
        assertEquals("paid", s.state.value.links?.single()?.status)
    }

    @Test
    fun closingALink() = runBlocking {
        make()
        answers["POST /v1/payment-links/plink_1/close"] = { ok(link(status = "closed")) }
        s.close(a)
        assertEquals("closed", s.state.value.shown?.status)
        assertEquals("closed", s.state.value.links?.single()?.status)
        // The customer had just paid, and the screen has not heard of it.
        val s = ShopLinks(scope, everyMillis = 60_000, clock = Clock { time.get() })
        s.create(a, typed, root.publicKeyHex) { NostrKeys(device.exportSecret()) }
        answers["GET /v1/payment-links/plink_1"] = { ok(link(status = "paid")) }
        for ((code, detail) in listOf("already_paid" to "conflict: the customer had already paid; refund the payment", "conflict" to "conflict: the link was already paid")) {
            answers["POST /v1/payment-links/plink_1/close"] = { refused(409, code, detail) }
            assertEquals("O cliente já tinha pago. O link já acabou, e a venda está em Dinheiro.", calm(failure { s.close(a) }))
        }
        assertEquals("paid", s.state.value.shown?.status)
        s.hide()
        s.close(a) // nothing on the screen
        assertEquals(3, asked("POST /v1/payment-links/plink_1/close").map { it.second }.distinct().size)
    }

    @Test
    fun theListAPageAtATime() = runBlocking {
        answers["GET /v1/payment-links"] = {
            val after = seen.last { it.first.startsWith("GET /v1/payment-links?") }.first.substringAfter("starting_after=", "")
            ok(when (after) {
                "" -> """{"object":"list","data":[${link("plink_3")},${link("plink_2")}],"has_more":true,"next_cursor":"plink_2"}"""
                else -> """{"object":"list","data":[${link("plink_1")}],"has_more":false,"next_cursor":null}"""
            })
        }
        s.refresh(a)
        assertEquals(listOf("plink_3", "plink_2"), s.state.value.links?.map { it.id })
        s.more(a)
        assertEquals(listOf("plink_3", "plink_2", "plink_1"), s.state.value.links?.map { it.id })
        s.more(a) // there are no more
        assertEquals(listOf("GET /v1/payment-links?limit=5", "GET /v1/payment-links?limit=5&starting_after=plink_2"), seen.map { it.first })
        s.refresh(a)
        coroutineScope { repeat(2) { launch { s.more(a) } } } // two taps, one page
        assertEquals(listOf("plink_3", "plink_2", "plink_1"), s.state.value.links?.map { it.id })
        s.forget()
        assertEquals(ShopLinks.State(), s.state.value)
    }

    @Test
    fun theOwnerSignsTheProfile() = runBlocking {
        s.loadProfile(a)
        val p = checkNotNull(s.state.value.profile?.profile)
        assertEquals(listOf("Nome" to "Café", "Endereço no Nostr" to "cafe@api.example", "Cidade" to "Natal", "Recebe por" to "Pix, link de pagamento",
            "Recibos assinados por" to "ab".repeat(32), "Relays" to "wss://relay.example"), Wording.profile(p))
        answers["PUT $public"] = { ok(shop(more = ""","published":{"event_id":"${"cd".repeat(32)}","at":"2026-10-29T17:30:00Z","current":true}""")) }
        s.publish(a, p, setOf("ab".repeat(32))) { NostrKeys(root.exportSecret()) }
        assertEquals(true, s.state.value.profile?.published?.current)
        val body = asked("PUT $public").single().third
        assertEquals(setOf("event"), Json.parseToJsonElement(body).jsonObject.keys)
        val ev = checkNotNull(Json.decodeFromString(PublicProfileUpdate.serializer(), body).event)
        assertTrue(ev.verify())
        assertEquals(root.publicKeyHex, ev.pubkey)
        assertEquals(listOf(listOf("v", "1"), listOf("relay", "wss://relay.example")), ev.tags)
        assertFalse("cnpj" in ev.content) // a shop without one says nothing of it

        answers["DELETE $public"] = { MockResponse.Builder().code(204).build() }
        answers["GET $public"] = { ok(shop()) }
        s.withdraw(a)
        assertNull(s.state.value.profile?.published)
        assertEquals("cafe", s.state.value.profile?.name)
    }

    /** Receipts signed by a key this app does not know, or a profile of another version: the root key is not even asked for. */
    @Test
    fun whatTheOwnerCannotCheckIsNotSigned() = runBlocking {
        s.loadProfile(a)
        val p = checkNotNull(s.state.value.profile?.profile)
        assertEquals(Wording.PROFILE_UNKNOWN, failure { s.publish(a, p, setOf("cd".repeat(32))) { error("the root key was asked for") } }.message)
        assertEquals(Wording.PROFILE_UNKNOWN, failure { s.publish(a, p.copy(v = 2)) { error("the root key was asked for") } }.message)
        assertTrue(asked("PUT $public").isEmpty())
    }

    @Test
    fun anotherName() = runBlocking {
        answers["PUT $public"] = { ok(shop("aurora")) }
        s.rename(a, " aurora ")
        assertEquals("""{"name":"aurora"}""", asked("PUT $public").single().third)
        assertEquals("https://pay.example/l/aurora", s.state.value.profile?.linksUrl)
        val said = mapOf(
            409 to "conflict: the name aurora is taken" to "Este nome já é de outra loja. Nada mudou. Escolha outro.",
            409 to "conflict: the name aurora was withdrawn" to "Este nome não pode mais ser usado. Nada mudou. A operação da goonersPAY o retirou; escolha outro.",
            409 to "conflict: a shop has at most 5 names; it can go back to one it had" to "Esta loja já teve cinco nomes. Nada mudou. Ela pode voltar a um que já foi dela.",
            422 to "invalid request: name has 3 to 30 small letters, digits and single hyphens between them" to
                "Este nome não serve. Nada mudou. Use de 3 a 30 letras minúsculas sem acento, números e hífens.",
            422 to "invalid request: name: pix is kept free, because customers would take it for somebody else" to
                "Este nome é reservado. Nada mudou. Um cliente o tomaria por outra empresa; escolha outro.",
        )
        for ((refusal, words) in said) {
            answers["PUT $public"] = { refused(refusal.first, if (refusal.first == 409) "conflict" else "invalid_request", refusal.second) }
            assertEquals(words, calm(failure { s.rename(a, "aurora") }))
        }
        assertEquals("aurora", s.state.value.profile?.name)
    }

    @Test
    fun whatALinkSays() {
        val json = Json { ignoreUnknownKeys = true }
        fun read(l: String) = json.decodeFromString(br.com.gooners.pay.core.api.PaymentLink.serializer(), l)
        assertEquals(listOf("Aberto", "Aguardando", "Pago", "Venceu", "Encerrado"),
            listOf(link(), link(once = true), link(status = "paid", once = true), link(status = "expired"), link(status = "closed")).map { Wording.link(read(it)) })
        val l = read(link())
        assertEquals("Nenhum pagamento ainda", Wording.linkPaid(l))
        assertEquals("1 pagamento, R$\u00a09,90", Wording.linkPaid(l.copy(payments = l.payments.copy(count = 1, amount = 990))))
        assertEquals("12 pagamentos, R$\u00a0118,80", Wording.linkPaid(l.copy(payments = l.payments.copy(count = 12, amount = 11_880))))
        assertNull(Wording.linkPaid(l.copy(singleUse = true)))
        assertEquals("Café Aurora: Cappuccino, R$\u00a09,90. Pague com Pix em https://pay.example/l/cafe/cappuccino", Wording.linkMessage("Café Aurora", l))
        assertNull(Wording.linkUntil(l, ZoneOffset.UTC))
        assertEquals("Vale até 05/11 às 17:30.", Wording.linkUntil(l.copy(expiresAt = "2026-11-05T17:30:00Z"), ZoneOffset.UTC))
        assertNull(Wording.linkUntil(l.copy(status = "closed", expiresAt = "2026-11-05T17:30:00Z"), ZoneOffset.UTC))
        assertNotEquals(Wording.closeLink(l), Wording.closeLink(l.copy(singleUse = true)))
        assertEquals("Já há muitos links com este título. Nada foi feito. Escreva outro.", Wording.calm(409, "conflict: the shop has too many links with this title", code = "conflict"))
        assertEquals("Valor alto demais. Nada foi feito. O máximo por pagamento é R$\u00a01.000.000,00.",
            Wording.calm(422, "invalid request: amount is above the limit of 100000000 centavos per payment", code = "invalid_request"))
        assertEquals(Wording.NO_TITLE, Wording.calm(422, "invalid request: title says what is paid for, in 1 to 80 characters", code = "invalid_request"))
        assertEquals("A loja não pode receber nem sacar agora. Nada foi feito. Fale com o suporte.", Wording.calm(409, "merchant mer_1 is restricted", code = "merchant_not_active"))
    }
}
