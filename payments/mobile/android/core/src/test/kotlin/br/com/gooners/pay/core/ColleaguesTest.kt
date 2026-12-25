package br.com.gooners.pay.core

import br.com.gooners.pay.core.api.AppVersion
import br.com.gooners.pay.core.api.Clock
import br.com.gooners.pay.core.api.Device
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.PaymentIntent
import br.com.gooners.pay.core.api.Session
import br.com.gooners.pay.core.checkout.CheckoutController
import br.com.gooners.pay.core.checkout.CheckoutState
import br.com.gooners.pay.core.checkout.CryptoChoice
import br.com.gooners.pay.core.checkout.InMemoryMethods
import br.com.gooners.pay.core.checkout.InMemorySales
import br.com.gooners.pay.core.checkout.KeypadSales
import br.com.gooners.pay.core.checkout.OpenSale
import br.com.gooners.pay.core.checkout.PayMethod
import br.com.gooners.pay.core.journal.Journal
import br.com.gooners.pay.core.journal.MemoryJournalStore
import br.com.gooners.pay.core.nostr.Bech32
import br.com.gooners.pay.core.nostr.Event
import br.com.gooners.pay.core.nostr.GiftWrap
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.remote.Asked
import br.com.gooners.pay.core.remote.CardPhone
import br.com.gooners.pay.core.remote.ChargeMessage
import br.com.gooners.pay.core.remote.ChargeMessage.State
import br.com.gooners.pay.core.remote.Colleagues
import br.com.gooners.pay.core.remote.Line
import br.com.gooners.pay.core.remote.MessageIdentity
import br.com.gooners.pay.core.remote.MessageKey
import br.com.gooners.pay.core.sandbox.CardReadException
import br.com.gooners.pay.core.sandbox.CardReader
import br.com.gooners.pay.core.sandbox.EmvApplication
import br.com.gooners.pay.core.sandbox.EncryptedCard
import br.com.gooners.pay.core.sandbox.SandboxCardReader
import br.com.gooners.pay.core.wording.Wording
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.cancel
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableSharedFlow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.firstOrNull
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import kotlinx.coroutines.withTimeoutOrNull
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.decodeFromJsonElement
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.long
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import okhttp3.OkHttpClient
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.ConcurrentLinkedQueue
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicLong

/** A card sale made on one phone of the shop and paid on another (docs/05 §2.11, docs/03 §4.6). */
class ColleaguesTest {
    private val ahead = AtomicLong()
    private val began = System.currentTimeMillis() / 1000
    /** It stands still until a test moves it on: nothing here happens because the machine was slow, or fails to because it was fast. */
    private val clock = Clock { began + ahead.get() }
    private val root = NostrKeys.generate()
    private val shop = CopyOnWriteArrayList<Phone>()
    /** Phones that were stopped: the platform lists them as such. */
    private val lost = CopyOnWriteArrayList<Phone>()
    private val asked = AtomicInteger()
    private fun devices() = shop.map { it.listed() } + lost.map { it.listed("revoked") }

    // ---- a platform that keeps the shop's payments ----

    private class Payment(
        val id: String, val amount: Long, val installments: Long?, val at: String, @Volatile var status: String = "requires_payment_method", @Volatile var attempt: String = "",
        @Volatile var next: String = "null", val channel: String = "card_present",
    )

    private val server = MockWebServer()
    private val payments = ConcurrentHashMap<String, Payment>()
    private val seen = CopyOnWriteArrayList<String>()
    /** What the bank says next; it approves once they run out. */
    private val bank = ConcurrentLinkedQueue<String>()
    /** The bodies of the logins, and how they are answered. */
    private val logins = CopyOnWriteArrayList<JsonObject>()
    @Volatile private var login = 200
    /** While set, the bank takes its time. */
    @Volatile private var thinking: CountDownLatch? = null
    /** It opens no payment more. */
    @Volatile private var shut = false

    private fun payment(p: Payment) = """{"id":"${p.id}","status":"${p.status}","amount":${p.amount},"merchant_id":"mer_1","channel":"${p.channel}","created_at":"${p.at}",""" +
        p.installments?.let { """"installments":{"count":$it,"type":"merchant"},""" }.orEmpty() + (if (p.status == "captured") """"receipt":{"claim_url":"https://r.example/c#k=${p.id.takeLast(1)}"},""" else "") +
        """"next_action":${p.next},"latest_attempt":${p.attempt.ifEmpty { "null" }}}"""

    private fun id(n: Int) = "pi_" + n.toString().padStart(26, '0')

    init {
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val path = request.url.encodedPath
                val body = request.body?.utf8().orEmpty().ifEmpty { "{}" }.let { Json.parseToJsonElement(it).jsonObject }
                seen += "${request.method} $path"
                fun ok(p: Payment) = MockResponse.Builder().code(200).body(payment(p)).build()
                fun no(status: Int, code: String = "") = MockResponse.Builder().code(status).body("""{"code":"$code"}""").build()
                if (path == "/v1/auth/nostr") {
                    logins += body
                    if (login != 200) return no(login)
                    return MockResponse.Builder().code(200).body("""{"session_token":"t","token_type":"DPoP","expires_in":900,"merchant_id":"mer_1","device_id":"dev_1","account_id":"acc_1"}""").build()
                }
                if (path == "/v1/payment-intents") {
                    if (shut) return no(503, "not_configured")
                    val n = payments.size + 1
                    return ok(Payment(id(n), body["amount"]!!.jsonPrimitive.long, body["installments"]?.jsonObject?.get("count")?.jsonPrimitive?.long, "2026-10-29T17:42:%02dZ".format(n)).also { payments[it.id] = it })
                }
                if (path == "/v1/terminal/authorizations") {
                    val p = payments[body["payment_intent_id"]!!.jsonPrimitive.content] ?: return no(404)
                    synchronized(p) {
                        if (p.status != "requires_payment_method") return no(409, "invalid_state")
                        p.status = "processing"
                    }
                    thinking?.await(20, TimeUnit.SECONDS)
                    val card = """{"brand":"visa","last4":"1111","funding":"credit"}"""
                    return when (val said = bank.poll() ?: "approved") {
                        "approved" -> {
                            p.attempt = """{"card":$card}"""
                            p.status = "captured"
                            MockResponse.Builder().code(200).body("""{"status":"approved","payment_intent_id":"${p.id}","card":$card,"receipt":{"nostr_event_id":"ab","claim_qr":"https://r.example/c#k=${p.id.takeLast(1)}"},"settlement":{"mode":"instant","net_available":12576}}""").build()
                        }
                        else -> {
                            p.attempt = if (said == "pin_required") """{"decline_code":"authentication_required","card":$card}""" else """{"decline_code":"insufficient_funds","customer_message":"Saldo insuficiente.","card":$card}"""
                            p.status = "failed"
                            MockResponse.Builder().code(200).body("""{"status":"$said","payment_intent_id":"${p.id}","customer_message":"Saldo insuficiente."}""").build()
                        }
                    }
                }
                val p = payments[path.removePrefix("/v1/payment-intents/").substringBefore('/')] ?: return no(404, "not_found")
                if (path.endsWith("/confirm")) {
                    p.next = """{"type":"crypto_transfer","asset":"USDT","network":"tron","amount":"8.25","address":"TAddress","uri":"tron:TAddress"}"""
                    p.status = "requires_action"
                }
                if (path.endsWith("/cancel")) synchronized(p) {
                    if (p.status != "requires_payment_method" && p.status != "canceled") return no(409, "invalid_state")
                    p.status = "canceled"
                }
                return ok(p)
            }
        }
        server.start()
    }

    @After fun stop() {
        shop.forEach { it.scope.cancel() }
        thinking?.countDown()
        server.close()
    }

    // ---- phones, and the line between them ----

    private val lines = ConcurrentHashMap<String, Wire>()

    /** What a phone sends reaches the one it is wrapped for, when both are up. */
    private inner class Wire(key: String) : Line {
        init { lines[key] = this }
        override val up = MutableStateFlow(true)
        override val heard = MutableSharedFlow<Event>(replay = 0, extraBufferCapacity = 64)
        val sent = AtomicInteger()
        /** How often a connection that was lost was to be tried again at once. */
        val woken = AtomicInteger()
        override fun wake() {
            woken.incrementAndGet()
        }
        /** What reached it. */
        val wraps = CopyOnWriteArrayList<Event>()
        /** The relays it was last told to stay on. */
        @Volatile var over: List<String>? = null
        override suspend fun stay(relays: List<String>) {
            over = relays
            try {
                awaitCancellation()
            } finally {
                over = null
            }
        }
        override fun send(wrap: Event) {
            if (!up.value) return
            sent.incrementAndGet()
            lines[wrap.tag("p")!![1]]?.takeIf { it.up.value }?.let {
                it.wraps += wrap
                it.heard.tryEmit(wrap)
            }
        }
    }

    /** A reader whose customer waits for the test. */
    private class Patient : CardReader {
        val taps = Channel<Unit>(Channel.UNLIMITED)
        @Volatile var reading = 0
        @Volatile var fails: CardReadException? = null
        private val inner = SandboxCardReader(ByteArray(32))
        override val name = "Leitor"
        override val product = inner.product
        override suspend fun read(amount: Money, application: EmvApplication, pin: Boolean): EncryptedCard {
            reading++
            try {
                taps.receive()
                fails?.let { throw it }
                return inner.read(amount, application, pin)
            } finally {
                reading--
            }
        }
    }

    private inner class Phone(
        val name: String, val terminal: String? = "T0000001", val reads: Boolean = true, val opened: String = "2026-10-29T12:00:00Z", listed: Boolean = true, noCards: Boolean = false,
        /** How often it asks the platform about a sale by itself. */
        private val poll: Long = 20,
    ) {
        /** It has a connection. */
        @Volatile var online = true
        /** While set, a card that was read is not sent yet. */
        @Volatile var holds: CountDownLatch? = null
        /** What its session names. */
        val relays = MutableStateFlow(listOf("wss://relay"))
        val device = NostrKeys.generate()
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
        var me = MessageIdentity().also { it.accepted(it.vouch(device, clock.now())) }
        var line = Wire(me.keys.publicKeyHex)
        val reader = Patient()
        val taken = CopyOnWriteArrayList<PaymentIntent>()
        val memory = InMemoryMethods()
        val sales = InMemorySales()
        val entries = MemoryJournalStore()
        val journal = Journal(entries, device.publicKeyHex, root.publicKeyHex, "0.1.0")
        private val authed = GoonersPayApi(server.url("/").toString(), OkHttpClient()).Authed({ NostrKeys(device.exportSecret()) }, SoftwareSigner(),
            Session("tok", "DPoP", 3600, "mer_1", "dev_$name", terminal, "acc_1"))
        private val version = AppVersion { "android/1" }.also { if (noCards) it.loggedIn(authed.session.copy(restrictions = listOf("no_card"))) }
        lateinit var checkout: CheckoutController
        lateinit var team: Colleagues

        init {
            if (listed) shop += this
            start()
        }

        /** The app is opened. */
        fun start() {
            team = Colleagues(me, line, scope, { root.publicKeyHex }, { asked.incrementAndGet(); devices() }, { !checkout.state.value.idle }, { checkout.takesCards }, clock, againMillis = 60)
            checkout = CheckoutController({ authed }, { if (reads) reader else throw CardReadException("Nenhum leitor de cartão disponível neste aparelho. Use Pix.") }, { holds?.await(20, TimeUnit.SECONDS); "000001" }, scope,
                connected = { online }, pixPollMillis = poll, journal = { journal }, memory = memory, autoReturnMillis = 300, sales = sales, clock = clock, seen = { taken += it }, colleagues = team, readsCards = { reads }, version = version, cryptoOffer = { CryptoChoice() })
            scope.launch { team.stay(relays) }
            while (line.over == null) Thread.sleep(1) // the app is on screen
        }

        /** The app is closed and opened: it has another message key, and the platform knows. */
        fun opensAgain() {
            line.up.value = false
            me = MessageIdentity().also { it.accepted(it.vouch(device, clock.now())) }
            line = Wire(me.keys.publicKeyHex)
            start()
        }

        fun listed(status: String = "active") = Device("dev_$name", "mer_1", Bech32.npub(device.publicKeyHex), "android", name, status = status, terminalId = terminal, lastSeenAt = opened, messageKey = me.vouched!!.key)
        val state get() = checkout.state.value
        suspend inline fun <reified T : CheckoutState> until(crossinline also: (T) -> Boolean = { true }): T = withTimeout(PATIENCE) { checkout.state.first { it is T && also(it) } } as T
        /** The keypad, then the sheet, once the platform said which phones are open. */
        suspend fun charge(amount: Long): CheckoutState.ChoosingMethod {
            team.know(devices())
            checkout.set(Money(amount))
            checkout.charge()
            return state as CheckoutState.ChoosingMethod
        }
        suspend fun asked(): Asked = withTimeout(PATIENCE) { team.request.first { it != null } }!!
        fun accept() = checkout.take(team.accept()!!)
        /** Says [m] to [to], by hand: also what the app would not say. */
        fun says(to: Phone, m: ChargeMessage, vouched: MessageIdentity.Vouched = me.vouched!!, shop: String = root.publicKeyHex, at: Long = clock.now()) =
            line.send(GiftWrap.wrap(m.event(to.me.keys.publicKeyHex, shop, me.keys, vouched, at), me.keys, to.me.keys.publicKeyHex))
        /** What the others said to its app so far. */
        fun told(): List<ChargeMessage> = line.wraps.mapNotNull { GiftWrap.open(it, me.keys) }.mapNotNull { ChargeMessage.read(it, root.publicKeyHex, clock.now())?.message }
        fun types() = entries.read()?.let { Json.parseToJsonElement(it).jsonObject["entries"]!!.jsonArray }.orEmpty()
            .map { Json.parseToJsonElement(it.jsonObject["event"]!!.jsonObject["content"]!!.jsonPrimitive.content).jsonObject["type"]!!.jsonPrimitive.content }
    }

    private suspend fun eventually(what: String, f: () -> Boolean) {
        withTimeoutOrNull(PATIENCE) { while (!f()) delay(5); true } ?: throw AssertionError(what)
    }

    @Test fun aCardIsTakenOnAColleaguesPhone() = runBlocking {
        val counter = Phone("Balcão", terminal = null, reads = false)
        val till = Phone("Caixa 1", opened = "2026-10-29T12:00:00Z")
        val hall = Phone("Salão", opened = "2026-10-29T13:00:00Z")
        Phone("Escritório", terminal = null)
        val sheet = counter.charge(12_990)
        // The ones with a terminal, the one used last first; this phone reads no card, so it starts with one of them.
        assertEquals(listOf(CardPhone(hall.device.publicKeyHex, "Salão"), CardPhone(till.device.publicKeyHex, "Caixa 1")), sheet.phones)
        assertEquals("Salão", sheet.phone?.name)
        assertFalse(sheet.here)
        counter.checkout.cardOn(null)
        assertEquals("a phone without a reader does not choose itself", sheet, counter.state)
        counter.checkout.cardOn(sheet.phones[1])
        counter.checkout.choose(PayMethod.CREDIT, installments = 3)

        assertEquals(Asked(id(1), Money(12_990), PayMethod.CREDIT, 3, null, "Balcão"), till.asked())
        assertEquals(State.SHOWN, counter.until<CheckoutState.Handed> { it.answer.state != null }.answer.state)
        assertEquals("a connection that was lost is tried again now", 1, counter.line.woken.get())
        assertEquals(CheckoutState.Entering(), till.state)
        till.accept()
        assertNull(till.team.request.value)
        till.until<CheckoutState.WaitingForCard>()
        val going = counter.until<CheckoutState.Handed> { it.answer.state == State.CHARGING }
        assertTrue("both screens stay on", going.waits && till.state.waits)
        assertEquals("Caixa 1" to Money(12_990), going.phone to going.amount)
        assertFalse(going.answer.sent || going.idle)

        thinking = CountDownLatch(1)
        till.reader.taps.send(Unit)
        assertTrue(counter.until<CheckoutState.Handed> { it.answer.state == State.AUTHORIZING }.answer.sent)
        thinking!!.countDown()
        val paid = counter.until<CheckoutState.Approved>()
        assertEquals(CheckoutState.Approved(Money(12_990), "Visa •••• 1111 · 3×", "https://r.example/c#k=1", null, false, intentId = id(1), paidWith = PayMethod.CREDIT, returnsInMillis = 300), paid)
        assertEquals("Visa •••• 1111 · 3×", till.until<CheckoutState.Approved>().method)
        assertFalse(paid.waits || CheckoutState.Entering().waits || CheckoutState.Declined(Money(1), "").waits)

        // One payment, one card; the phone that took it writes it down, and the other does not.
        assertEquals(1, payments.size)
        assertEquals(listOf(id(1)), till.taken.map { it.id })
        assertTrue(counter.taken.isEmpty())
        assertEquals(listOf("tap_started", "auth_result"), till.types())
        assertTrue(counter.types().isEmpty())
        eventually("the sale is over on both") { counter.checkout.openSales.list.value.isEmpty() && till.checkout.openSales.list.value.isEmpty() }
        counter.until<CheckoutState.Entering>()
        // Nobody asks any more, and next time it starts with the phone it used.
        val sent = counter.line.sent.get()
        delay(200)
        assertEquals(sent, counter.line.sent.get())
        assertEquals("Caixa 1", counter.charge(500).phone?.name)
        assertEquals(0, hall.reader.reading)
        assertNull(hall.team.request.value)
        // A phone that reads cards starts with itself.
        assertNull(till.charge(500).phone)
        assertTrue(till.charge(500).here)
    }

    @Test fun theOtherPhoneSaysNoOrIsBusy() = runBlocking {
        val counter = Phone("Balcão")
        val till = Phone("Caixa 1")
        counter.charge(5_000).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.DEBIT)
        assertEquals(PayMethod.DEBIT, till.asked().method)
        till.team.refuse()
        assertEquals(CheckoutState.Declined(Money(5_000), "Caixa 1 não aceitou a cobrança. Nenhum valor foi cobrado."), counter.until<CheckoutState.Declined>())
        assertEquals("canceled", payments[id(1)]!!.status)
        assertNull(till.team.request.value)
        assertNull(till.team.accept())
        counter.checkout.back() // the amount is there for another method

        // In the middle of a sale of its own, or with another phone's on the screen.
        assertEquals(Money(5_000), (counter.state as CheckoutState.Entering).amount)
        till.charge(700)
        till.checkout.choose(PayMethod.CREDIT)
        till.until<CheckoutState.WaitingForCard>()
        counter.charge(5_000).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.CREDIT)
        assertEquals("Caixa 1 está no meio de outra venda. Nenhum valor foi cobrado.", counter.until<CheckoutState.Declined>().message)
        assertNull(till.team.request.value)
        assertEquals(Money(700), (till.state as CheckoutState.WaitingForCard).amount)
        till.checkout.back()

        val hall = Phone("Salão")
        till.team.know(devices())
        counter.checkout.back()
        counter.charge(100).let { s -> counter.checkout.cardOn(s.phones.first { it.name == "Caixa 1" }) }
        counter.checkout.choose(PayMethod.CREDIT)
        assertEquals("Balcão", till.asked().from)
        hall.charge(200).let { s -> hall.checkout.cardOn(s.phones.first { it.name == "Caixa 1" }) }
        hall.checkout.choose(PayMethod.CREDIT)
        assertEquals("Caixa 1 está no meio de outra venda. Nenhum valor foi cobrado.", hall.until<CheckoutState.Declined>().message)
        assertEquals("Balcão", till.asked().from)
        // The one that asks is busy as well.
        till.charge(300).let { s -> till.checkout.cardOn(s.phones.first { it.name == "Balcão" }) }
        till.checkout.choose(PayMethod.CREDIT)
        assertEquals("Balcão está no meio de outra venda. Nenhum valor foi cobrado.", till.until<CheckoutState.Declined>().message)
        // One without a reader does not bother the person who holds it.
        Phone("Escritório", reads = false)
        till.checkout.nextSale()
        till.charge(400).let { s -> till.checkout.cardOn(s.phones.first { it.name == "Escritório" }) }
        till.checkout.choose(PayMethod.CREDIT)
        assertEquals("Escritório não aceita cartão agora. Nenhum valor foi cobrado.", till.until<CheckoutState.Declined>().message)
    }

    @Test fun thePhoneThatAsksTakesItBack() = runBlocking {
        val counter = Phone("Balcão")
        val till = Phone("Caixa 1")
        fun hand(amount: Long) = runBlocking {
            counter.charge(amount).let { counter.checkout.cardOn(it.phones.single()) }
            counter.checkout.choose(PayMethod.CREDIT)
        }
        // Before anybody there answered.
        hand(1_000)
        till.asked()
        counter.checkout.back()
        assertEquals(CheckoutState.Entering(Money(1_000), PayMethod.CREDIT), counter.state)
        withTimeout(PATIENCE) { till.team.request.first { it == null } }
        eventually("the platform is told") { payments[id(1)]!!.status == "canceled" }

        // While it waits for the card: its reader stops, and what was being typed there is back.
        till.checkout.set(Money(4_321))
        hand(2_000)
        till.asked()
        till.accept()
        till.until<CheckoutState.WaitingForCard>()
        counter.until<CheckoutState.Handed> { it.answer.state == State.CHARGING }
        counter.checkout.nextSale()
        assertEquals(CheckoutState.Declined(Money(2_000), "Balcão cancelou a cobrança. Nenhum valor foi cobrado.", from = "Balcão"), till.until<CheckoutState.Declined>())
        assertEquals(0, till.reader.reading)
        eventually("the platform is told") { payments[id(2)]!!.status == "canceled" }
        till.checkout.back()
        assertEquals(Money(4_321), (till.state as CheckoutState.Entering).amount)
        till.checkout.nextSale()
        assertEquals(Money.zero(), (till.state as CheckoutState.Entering).amount)

        // The card got there first: nothing is taken back, and the keypad says so.
        thinking = CountDownLatch(1)
        hand(3_000)
        till.asked()
        till.accept()
        till.until<CheckoutState.WaitingForCard>()
        counter.until<CheckoutState.Handed> { it.answer.state == State.CHARGING }
        counter.line.up.value = false // it has not heard that the card was read
        till.reader.taps.send(Unit)
        till.until<CheckoutState.Authorizing>()
        eventually("the bank has the card") { payments[id(3)]!!.status == "processing" }
        counter.checkout.back()
        assertEquals(Money(3_000), (counter.state as CheckoutState.Entering).amount)
        delay(100)
        assertEquals("processing", payments[id(3)]!!.status)
        // Nor when the till hears of it after the card.
        counter.line.up.value = true
        val before = counter.told().size
        counter.says(till, ChargeMessage(ChargeMessage.Action.CANCEL, id(3), ChargeMessage.Amount(3_000)))
        eventually("the till answers") { counter.told().size > before }
        assertEquals(State.AUTHORIZING, counter.told().last().state)
        assertTrue("${till.state}", till.state is CheckoutState.Authorizing)
        thinking!!.countDown()
        till.until<CheckoutState.Approved>()
        eventually("the keypad says that it was paid") { KeypadSales.of(counter.checkout.openSales.list.value).others.singleOrNull()?.end is CheckoutState.Approved }
        val sale = counter.checkout.openSales.list.value.single()
        assertEquals("O cliente pagou depois de você cancelar. Veja a venda para ficar com ela ou devolver o valor.", sale.words)
        assertTrue(counter.types().isEmpty() && counter.taken.isEmpty())
        counter.checkout.see(sale)
        assertEquals(id(3), (counter.state as CheckoutState.Approved).intentId)
    }

    @Test fun onceTheCardWasReadTheCashierGoesOn() = runBlocking {
        val counter = Phone("Balcão")
        val till = Phone("Caixa 1")
        thinking = CountDownLatch(1)
        till.checkout.set(Money(4_321))
        counter.charge(9_900).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.DEBIT)
        till.asked()
        till.accept()
        till.reader.taps.send(Unit)
        counter.until<CheckoutState.Handed> { it.answer.sent }
        val told = counter.line.sent.get()
        counter.checkout.nextSale()
        delay(150)
        assertEquals("nothing is taken back", told, counter.line.sent.get())
        assertEquals("processing", payments[id(1)]!!.status)
        assertEquals("Ainda sem resposta. O app continua conferindo se a venda passou.", counter.checkout.openSales.list.value.single().words)
        thinking!!.countDown()
        till.until<CheckoutState.Approved>()
        eventually("the keypad says how it ended") { counter.checkout.openSales.list.value.single().words == "A venda foi aprovada." }
        assertTrue(counter.taken.isEmpty())
        assertEquals("what was being typed there is back", Money(4_321), till.until<CheckoutState.Entering>().amount)
    }

    /** "Cobrar" while a sale of its own has begun there: that one goes on, and the phone that asks hears it. */
    @Test fun aSaleUnderWayIsNotLeftForAnother() = runBlocking {
        val counter = Phone("Balcão")
        val till = Phone("Caixa 1")
        counter.charge(5_000).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.CREDIT)
        till.asked()
        till.charge(700)
        till.checkout.choose(PayMethod.CREDIT)
        till.until<CheckoutState.WaitingForCard>()
        till.accept()
        assertEquals("Caixa 1 está no meio de outra venda. Nenhum valor foi cobrado.", counter.until<CheckoutState.Declined>().message)
        assertEquals(Money(700), (till.state as CheckoutState.WaitingForCard).amount)
        till.reader.taps.send(Unit)
        assertEquals(id(2), till.until<CheckoutState.Approved>().intentId)
    }

    /** It is taken back in the moment between the card and the word that it was read: the card goes to the bank, and the platform decides. */
    @Test fun aCardThatWasReadIsNotTakenBack() = runBlocking {
        val counter = Phone("Balcão")
        val till = Phone("Caixa 1")
        payments[id(60)] = Payment(id(60), 1_000, null, "2026-10-29T17:00:00Z")
        counter.team.know(devices())
        val sale = Asked(id(60), Money(1_000), PayMethod.CREDIT)
        val answers = CopyOnWriteArrayList<State?>()
        val asking = counter.scope.launch { counter.team.hand(counter.team.cardPhones().single(), sale).collect { answers += it.state } }
        till.asked()
        till.holds = CountDownLatch(1)
        till.accept()
        till.reader.taps.send(Unit)
        till.until<CheckoutState.Authorizing>()
        counter.team.callOff(counter.team.cardPhones().single(), sale)
        eventually("the till has heard it") { State.ENDED in answers }
        delay(50)
        till.holds!!.countDown()
        assertEquals(id(60), till.until<CheckoutState.Approved>().intentId)
        eventually("and so has the other") { answers.last() == State.APPROVED }
        asking.cancel()
    }

    /** Its word that the sale went through has the platform asked at once, not at the next turn. */
    @Test fun theResultIsThereAtOnce() = runBlocking {
        val counter = Phone("Balcão", poll = 600_000)
        val till = Phone("Caixa 1")
        counter.charge(1_000).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.CREDIT)
        till.asked()
        till.accept()
        till.reader.taps.send(Unit)
        assertEquals(id(1), counter.until<CheckoutState.Approved>().intentId)
    }

    /** A crypto payment still on its way leaves the screen to the card, and is followed all the same. */
    @Test fun aPaymentThatArrivesMakesRoom() = runBlocking {
        val counter = Phone("Balcão")
        val till = Phone("Caixa 1")
        till.charge(4_500)
        till.checkout.choose(PayMethod.CRYPTO)
        till.until<CheckoutState.CryptoQr>()
        payments[id(1)]!!.apply { attempt = """{"status":"confirming"}"""; status = "processing" }
        till.until<CheckoutState.Arriving>()
        counter.charge(1_000).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.CREDIT)
        till.asked()
        till.accept()
        till.until<CheckoutState.WaitingForCard>()
        delay(100) // the platform is asked about the crypto payment all the while
        assertTrue("${till.state}", till.state is CheckoutState.WaitingForCard)
        till.reader.taps.send(Unit)
        assertEquals(id(2), till.until<CheckoutState.Approved>().intentId)
        assertEquals(id(2), counter.until<CheckoutState.Approved>().intentId)
        assertEquals("confirming", till.checkout.openSales.list.value.single().step)
        payments[id(1)]!!.status = "captured"
        eventually("the keypad says that it came") { till.checkout.openSales.list.value.single().end is CheckoutState.Approved }
    }

    @Test fun theBankWantsThePin() = runBlocking {
        val counter = Phone("Balcão")
        val till = Phone("Caixa 1")
        bank += "pin_required"
        counter.charge(25_065).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.CREDIT, installments = 2)
        till.asked()
        till.accept()
        till.reader.taps.send(Unit)
        val again = till.until<CheckoutState.WaitingForCard> { it.pin }
        assertEquals(Money(25_065), again.amount)
        assertEquals(id(2), counter.until<CheckoutState.Handed> { it.answer.goesOnAs != null }.answer.goesOnAs)
        assertEquals(listOf(id(2)), counter.checkout.openSales.list.value.map { it.intentId })
        till.reader.taps.send(Unit)
        assertEquals(id(2) to "Visa •••• 1111 · 2×", counter.until<CheckoutState.Approved>().let { it.intentId to it.method })
        assertEquals("failed" to "captured", payments[id(1)]!!.status to payments[id(2)]!!.status)
        assertEquals(2L, payments[id(2)]!!.installments)

        // The bank refuses: both say why.
        till.until<CheckoutState.Entering>(); counter.until<CheckoutState.Entering>()
        bank += "declined"
        counter.charge(100).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.DEBIT)
        till.asked()
        till.accept()
        till.reader.taps.send(Unit)
        assertEquals(CheckoutState.Declined(Money(100), "Saldo insuficiente."), counter.until<CheckoutState.Declined>())
        assertEquals("it is the other phone's to try again", CheckoutState.Declined(Money(100), "Saldo insuficiente.", from = "Balcão"), till.until<CheckoutState.Declined>())
        till.checkout.back()
        bank += "declined"
        till.charge(200)
        till.checkout.choose(PayMethod.CREDIT)
        till.reader.taps.send(Unit)
        assertEquals("its own is its own", CheckoutState.Declined(Money(200), "Saldo insuficiente."), till.until<CheckoutState.Declined>())
        till.checkout.nextSale()

        // The platform says it before the till can: the counter waits for its word.
        bank += "pin_required"
        counter.checkout.nextSale()
        counter.charge(300).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.CREDIT)
        till.asked()
        till.accept()
        counter.until<CheckoutState.Handed> { it.answer.state == State.CHARGING }
        counter.line.up.value = false
        till.reader.taps.send(Unit)
        till.until<CheckoutState.WaitingForCard> { it.pin }
        delay(200)
        assertTrue("${counter.state}", counter.state is CheckoutState.Handed)
        counter.line.up.value = true
        till.reader.taps.send(Unit)
        assertEquals(id(6), counter.until<CheckoutState.Approved>().intentId)
        till.until<CheckoutState.Entering>(); counter.until<CheckoutState.Entering>()

        // The payment for the PIN cannot be made: the sale is over on both, and the counter does not wait for it.
        bank += "pin_required"
        counter.charge(400).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.CREDIT)
        till.asked()
        shut = true
        till.accept()
        till.reader.taps.send(Unit)
        assertEquals("A goonersPAY não autorizou agora. Nenhum valor foi cobrado. Tente de novo ou use Pix.", till.until<CheckoutState.Declined>().message)
        assertEquals(CheckoutController.PIN_AGAIN, withTimeout(5_000) { counter.until<CheckoutState.Declined>() }.message)
        assertTrue("a payment that is over is left alone", seen.none { it.endsWith("/cancel") })
    }

    @Test fun aPaymentOfAnotherSaleIsNotTakenForThisOne() = runBlocking {
        val counter = Phone("Balcão")
        val till = Phone("Caixa 1")
        // Both were made before the sale, or are for another amount.
        payments[id(98)] = Payment(id(98), 5_000, null, "2026-10-29T10:00:00Z", "captured", """{"card":{"brand":"visa","last4":"1111"}}""")
        payments[id(99)] = Payment(id(99), 4_999, null, "2026-10-29T18:00:00Z", "captured", """{"card":{"brand":"visa","last4":"1111"}}""")
        for (other in listOf(98, 99)) {
            counter.charge(5_000).let { counter.checkout.cardOn(it.phones.single()) }
            counter.checkout.choose(PayMethod.CREDIT)
            val asks = till.asked()
            // The bank asked for the PIN, so the counter waits for the payment that goes on.
            payments[asks.payment]!!.apply {
                attempt = """{"decline_code":"authentication_required","card":{"brand":"visa","last4":"1111"}}"""
                status = "failed"
            }
            till.team.accept()!!.says(State.CHARGING, goesOnAs = id(other))
            assertEquals(CheckoutState.Declined(Money(5_000), Wording.NOT_THIS_SALE), counter.until<CheckoutState.Declined>())
            counter.checkout.nextSale()
        }
    }

    @Test fun whatThePlatformSaysOfThePaymentCounts() = runBlocking {
        val counter = Phone("Balcão")
        val till = Phone("Caixa 1")
        counter.team.know(devices())
        suspend fun refused(payment: String, amount: Long, message: String) {
            val answers = CopyOnWriteArrayList<State?>()
            val asking = counter.scope.launch { counter.team.hand(counter.team.cardPhones().single(), Asked(payment, Money(amount), PayMethod.CREDIT)).collect { answers += it.state } }
            till.asked()
            till.accept()
            assertEquals(message, till.until<CheckoutState.Declined>().message)
            eventually("the phone that asks hears that it ended") { State.ENDED in answers }
            assertEquals(0, till.reader.reading)
            asking.cancel()
            till.checkout.nextSale()
        }
        payments[id(50)] = Payment(id(50), 12_990, null, "2026-10-29T17:00:00Z")
        refused(id(50), 100, Wording.NOT_THIS_CHARGE) // it says another amount
        assertEquals("nobody ends a payment that is not what was asked", "requires_payment_method", payments[id(50)]!!.status)
        refused(id(51), 100, Wording.NOT_THIS_CHARGE) // no payment of this shop
        payments[id(52)] = Payment(id(52), 100, null, "2026-10-29T17:00:00Z", "captured")
        refused(id(52), 100, Wording.NOT_THIS_CHARGE) // paid already
        payments[id(53)] = Payment(id(53), 100, null, "2026-10-29T17:00:00Z", "canceled")
        refused(id(53), 100, "Balcão cancelou a cobrança. Nenhum valor foi cobrado.")
        payments[id(54)] = Payment(id(54), 100, null, "2026-10-29T17:00:00Z", channel = "ecommerce")
        refused(id(54), 100, Wording.NOT_THIS_CHARGE) // not for a card
        assertTrue(seen.none { it == "POST /v1/terminal/authorizations" })
    }

    @Test fun aCardThatCannotBeReadEndsTheSaleOnBoth() = runBlocking {
        val counter = Phone("Balcão")
        val till = Phone("Caixa 1")
        counter.charge(800).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.CREDIT)
        till.asked()
        till.accept()
        till.reader.fails = CardReadException("O cartão não pôde ser lido. Nenhum valor foi cobrado.")
        till.reader.taps.send(Unit)
        assertEquals("O cartão não pôde ser lido. Nenhum valor foi cobrado.", till.until<CheckoutState.Declined>().message)
        assertEquals("Caixa 1 não terminou a cobrança. Nenhum valor foi cobrado. Tente de novo ou use Pix.", counter.until<CheckoutState.Declined>().message)
        assertEquals("canceled", payments[id(1)]!!.status)

        // So does a cashier there who goes back.
        till.checkout.nextSale()
        counter.checkout.back()
        counter.charge(800).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.CREDIT)
        till.asked()
        till.accept()
        till.until<CheckoutState.WaitingForCard>()
        till.checkout.back()
        assertEquals(CheckoutState.Entering(), till.state)
        assertEquals("Caixa 1 não terminou a cobrança. Nenhum valor foi cobrado. Tente de novo ou use Pix.", counter.until<CheckoutState.Declined>().message)
        eventually("the platform is told") { payments[id(2)]!!.status == "canceled" }

        // Even when the phone that asked cannot be told.
        counter.checkout.back()
        counter.charge(800).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.CREDIT)
        till.asked()
        till.accept()
        till.until<CheckoutState.WaitingForCard>()
        counter.line.up.value = false
        till.checkout.back()
        assertEquals(Wording.NOT_SENT, counter.until<CheckoutState.Declined>().message)
        assertEquals("canceled", payments[id(3)]!!.status)
    }

    @Test fun aPhoneThatDoesNotAnswerIsCalledUntilItDoes() = runBlocking {
        val counter = Phone("Balcão")
        val till = Phone("Caixa 1")
        till.line.up.value = false
        counter.charge(1_000).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.CREDIT)
        val calling = counter.until<CheckoutState.Handed>()
        assertEquals("Chamando…", Wording.handed(calling.answer))
        val sent = counter.line.sent.get()
        eventually("it is asked again and again") { counter.line.sent.get() > sent + 3 }
        assertFalse((counter.state as CheckoutState.Handed).answer.silent)
        ahead.addAndGet(11)
        val silent = counter.until<CheckoutState.Handed> { it.answer.silent }
        assertEquals("Ainda sem resposta. Abra a goonersPAY nesse aparelho, com a tela ligada. O app continua chamando.", Wording.handed(silent.answer))
        // This phone's own line is down: opening the app on the other one would not help.
        counter.line.up.value = false
        assertEquals("Este aparelho não alcança os outros agora. O app continua tentando. Se preferir, digite a venda direto no outro aparelho.",
            Wording.handed(counter.until<CheckoutState.Handed> { it.answer.apart }.answer))
        counter.line.up.value = true
        counter.until<CheckoutState.Handed> { !it.answer.apart }

        // Its app is opened again: it has another message key, which the platform knows, and the sale comes up there.
        till.opensAgain()
        val known = asked.get()
        ahead.addAndGet(11)
        assertEquals("Balcão", till.asked().from)
        assertTrue("the platform is asked, not each time", asked.get() - known in 1..3)
        assertEquals("A cobrança está na tela desse aparelho. Toque em Cobrar lá.", Wording.handed(counter.until<CheckoutState.Handed> { it.answer.state == State.SHOWN && !it.answer.silent }.answer))

        // It goes quiet while it has the sale: that may go on there.
        till.accept()
        counter.until<CheckoutState.Handed> { it.answer.state == State.CHARGING }
        till.line.up.value = false
        eventually("it is quiet") { ahead.incrementAndGet(); (counter.state as CheckoutState.Handed).answer.silent } // a word still on its way starts the wait anew
        assertEquals("Sem notícias desse aparelho agora. A cobrança pode continuar lá, e o resultado aparece aqui.", Wording.handed((counter.state as CheckoutState.Handed).answer))
        ahead.addAndGet(700) // for as long as somebody here looks at it, too
        delay(100)
        assertEquals("requires_payment_method", payments[id(1)]!!.status)
        till.reader.taps.send(Unit)
        assertEquals("the platform says how it ended", id(1), counter.until<CheckoutState.Approved>().intentId)
    }

    /** The method sheet is open while the app on the other phone is closed and opened: that one is found at once, not after a silence. */
    @Test fun aPhoneOpenedMeanwhileIsFoundAtOnce() = runBlocking {
        val counter = Phone("Balcão")
        val till = Phone("Caixa 1")
        val sheet = counter.charge(1_000)
        eventually("the platform was asked for the sheet") { asked.get() > 0 }
        delay(50)
        till.opensAgain()
        ahead.addAndGet(11)
        counter.checkout.cardOn(sheet.phones.single())
        counter.checkout.choose(PayMethod.CREDIT)
        assertEquals("Balcão", till.asked().from)
        assertFalse(counter.until<CheckoutState.Handed> { it.answer.state == State.SHOWN }.answer.silent)
    }

    /** What another phone says of a sale it was not asked to take changes nothing on the screen of the one that asks. */
    @Test fun onlyThePhoneThatWasAskedAnswers() = runBlocking {
        val counter = Phone("Balcão")
        val till = Phone("Caixa 1")
        val hall = Phone("Salão")
        counter.charge(1_000).let { s -> counter.checkout.cardOn(s.phones.first { it.name == "Caixa 1" }) }
        counter.checkout.choose(PayMethod.CREDIT)
        till.asked()
        counter.until<CheckoutState.Handed> { it.answer.state == State.SHOWN }
        hall.says(counter, ChargeMessage(ChargeMessage.Action.STATUS, id(1), ChargeMessage.Amount(1_000), state = State.REFUSED))
        eventually("it came") { counter.told().any { it.state == State.REFUSED } }
        delay(100)
        assertEquals(State.SHOWN, (counter.state as CheckoutState.Handed).answer.state)
        assertEquals("requires_payment_method", payments[id(1)]!!.status)
    }

    /** At each login the device key vouches for the app's message key. What the platform did not take, the app does not say to others. */
    @Test fun eachLoginVouchesForTheMessageKey() = runBlocking {
        val device = NostrKeys.generate()
        val me = MessageIdentity()
        val api = GoonersPayApi(server.url("/").toString(), OkHttpClient(), clock)
        login = 422
        assertTrue(runCatching { api.login(device, SoftwareSigner(), me = me) }.isFailure)
        assertNull(me.vouched)
        login = 200
        api.login(device, SoftwareSigner(), me = me)
        val sent = Json.decodeFromJsonElement<MessageKey>(logins.last()["message_key"]!!)
        assertEquals(me.keys.publicKeyHex, sent.pubkey)
        assertTrue(sent.vouchedBy(device.publicKeyHex, clock.now()))
        assertEquals(device.publicKeyHex to sent, me.vouched!!.let { it.device to it.key })
        // An app that says nothing to others names no key.
        api.login(device, SoftwareSigner())
        assertFalse("message_key" in logins.last())
    }

    @Test fun aSaleNobodyAsksForAnyMoreLeavesTheScreen() = runBlocking {
        val counter = Phone("Balcão")
        val till = Phone("Caixa 1")
        counter.charge(1_000).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.CREDIT)
        till.asked()
        ahead.addAndGet(15)
        delay(200)
        assertNotNull("it is asked again before that", till.team.request.value)
        counter.line.up.value = false
        delay(100)
        ahead.addAndGet(18)
        delay(100)
        assertNotNull("twenty seconds are not over", till.team.request.value)
        eventually("it leaves the screen") { ahead.incrementAndGet(); till.team.request.value == null }
        // The connection is back, and so is the sale.
        counter.line.up.value = true
        assertEquals(id(1), till.asked().payment)
    }

    @Test fun onlyThePhonesOfTheShopAreHeard() = runBlocking {
        val till = Phone("Caixa 1")
        val counter = Phone("Balcão")
        val stranger = Phone("Estranho", listed = false)
        val stopped = Phone("Perdido", listed = false).also { lost += it }
        till.team.know(devices())
        val word = counter.me.vouched!!
        fun charge(payment: Int = 1, amount: Long = 100, method: ChargeMessage.Method? = ChargeMessage.Method.CREDIT, currency: String = "BRL", exponent: Int = 2, action: ChargeMessage.Action = ChargeMessage.Action.CHARGE) =
            ChargeMessage(action, id(payment), ChargeMessage.Amount(amount, currency, exponent), method)
        suspend fun unheard(what: String, f: () -> Unit) {
            f()
            assertNull(what, withTimeoutOrNull(150) { till.team.request.firstOrNull { it != null } })
        }
        unheard("a phone of another shop") { stranger.says(till, charge()) }
        unheard("a phone that was stopped") { stopped.says(till, charge()) }
        unheard("a stranger who names a phone of the shop") { stranger.says(till, charge(), vouched = word) }
        unheard("a word that is over") { counter.says(till, charge(), vouched = MessageIdentity.Vouched(word.device, MessageKey.sign(counter.device, word.key.pubkey, clock.now() - 1))) }
        unheard("another shop's sale") { counter.says(till, charge(), shop = stranger.device.publicKeyHex) }
        unheard("an old message") { counter.says(till, charge(), at = clock.now() - 200) }
        unheard("no method") { counter.says(till, charge(method = null)) }
        unheard("no money") { counter.says(till, charge(amount = 0)) }
        unheard("dollars") { counter.says(till, charge(currency = "USD")) }
        unheard("tenths of a centavo") { counter.says(till, charge(exponent = 3)) }
        unheard("more than a till takes") { counter.says(till, charge(amount = Money.MAX_KEYPAD + 1)) }
        unheard("what was taken back before it came") { counter.says(till, charge(payment = 2, action = ChargeMessage.Action.CANCEL)); counter.says(till, charge(payment = 2)) }
        counter.says(till, charge())
        val asks = till.asked()
        assertEquals("Balcão" to 1, asks.from to asks.installments)

        // Another phone neither takes it back nor asks in its place.
        val hall = Phone("Salão")
        till.team.know(devices())
        hall.says(till, charge(action = ChargeMessage.Action.CANCEL))
        hall.says(till, charge(amount = 999))
        delay(150)
        assertEquals(asks, till.team.request.value)
        till.team.refuse()
        eventually("the one that asked hears the answer") { counter.told().last().let { it.payment == id(1) && it.state == State.REFUSED } }
        assertTrue("and nobody else", hall.told().isEmpty())
        // Its app is opened again and asks once more: the answer goes to its new key.
        counter.opensAgain()
        counter.says(till, charge())
        eventually("it hears it once more") { counter.told().lastOrNull()?.state == State.REFUSED }
        // A phone added since then: the platform is asked who it is.
        val new = Phone("Novo")
        ahead.addAndGet(11)
        new.says(till, charge(payment = 3))
        assertEquals("Novo", till.asked().from)
    }

    @Test fun aVersionThatTakesNoCardsHandsThemOver() = runBlocking {
        val till = Phone("Caixa 1")
        val counter = Phone("Balcão", noCards = true)
        val sheet = counter.charge(1_000)
        assertTrue(sheet.cardsOff && !sheet.here)
        assertEquals("Caixa 1", sheet.phone?.name)
        assertTrue(PayMethod.CREDIT in sheet.methods)
        counter.checkout.choose(PayMethod.CREDIT)
        assertEquals(Money(1_000), till.asked().amount)
        counter.checkout.back()
        // With no other phone open, only the rest is there.
        ahead.addAndGet(MessageKey.LIFE + 1)
        val alone = counter.charge(1_000)
        assertTrue(alone.phones.isEmpty() && alone.phone == null)
        assertFalse(PayMethod.CREDIT in alone.methods || PayMethod.DEBIT in alone.methods)
    }

    @Test fun thePhonesOnTheSheetAreTheOnesOpenNow() = runBlocking {
        val counter = Phone("Balcão", reads = false)
        val till = Phone("Caixa 1")
        counter.checkout.set(Money(500))
        counter.checkout.charge() // this phone has just been opened: the platform is asked while the sheet is there
        assertEquals("Caixa 1", counter.until<CheckoutState.ChoosingMethod> { it.phones.isNotEmpty() }.phone?.name)
        counter.checkout.cardOn(CardPhone(till.device.publicKeyHex, "Caixa 1"))
        val hall = Phone("Salão", opened = "2026-10-29T15:00:00Z")
        counter.checkout.back()
        ahead.addAndGet(11)
        counter.checkout.charge()
        val sheet = counter.until<CheckoutState.ChoosingMethod> { it.phones.size == 2 }
        assertEquals(listOf("Salão", "Caixa 1"), sheet.phones.map { it.name })
        assertEquals("a phone chosen or shown first stays chosen", "Caixa 1", sheet.phone?.name)
        counter.checkout.cardOn(sheet.phones[0])
        counter.checkout.choose(PayMethod.CREDIT)
        assertEquals(hall.device.publicKeyHex, counter.memory.phone)
        // It asks at most every ten seconds.
        val n = asked.get()
        counter.checkout.back(); counter.checkout.charge(); counter.checkout.back(); counter.checkout.charge()
        delay(100)
        assertEquals(n, asked.get())
        counter.checkout.back()
        counter.online = false
        counter.checkout.charge()
        assertTrue("without a connection nobody can be asked", (counter.state as CheckoutState.ChoosingMethod).phones.isEmpty())
    }

    @Test fun theLineIsUpWhileTheShopHasAnotherPhone() = runBlocking {
        val counter = Phone("Balcão")
        assertEquals("it knows of no other", emptyList<String>(), counter.line.over)
        counter.team.know(listOf(counter.listed()))
        delay(50)
        assertEquals("alone", emptyList<String>(), counter.line.over)
        val till = Phone("Caixa 1")
        counter.team.know(listOf(counter.listed(), till.listed(status = "revoked")))
        delay(50)
        assertEquals("the other was stopped", emptyList<String>(), counter.line.over)
        counter.team.know(devices())
        eventually("two phones") { counter.line.over == listOf("wss://relay") }
        counter.relays.value = listOf("wss://b", "wss://a")
        eventually("the session names other relays") { counter.line.over == counter.relays.value }
        assertEquals(1, counter.charge(100).phones.size)
        counter.relays.value = emptyList()
        eventually("a platform without relays") { counter.line.over == emptyList<String>() }
        counter.checkout.back()
        assertTrue("nobody could be asked", counter.charge(100).phones.isEmpty())
        counter.relays.value = listOf("wss://a")
        eventually("and with one again") { counter.line.over == listOf("wss://a") }
        // This phone leaves the shop, with a sale on its screen.
        till.charge(100).let { till.checkout.cardOn(it.phones.single()) }
        till.checkout.choose(PayMethod.CREDIT)
        counter.asked()
        counter.team.forget()
        assertNull(counter.team.request.value)
        assertTrue(counter.team.phones.value.isEmpty())
        eventually("alone again") { counter.line.over == emptyList<String>() }
        counter.scope.cancel()
        eventually("the app left the screen") { counter.line.over == null }
    }

    @Test fun aSaleHandedOverSurvivesTheApp() = runBlocking {
        val counter = Phone("Balcão")
        val till = Phone("Caixa 1")
        counter.charge(1_000).let { counter.checkout.cardOn(it.phones.single()) }
        counter.checkout.choose(PayMethod.CREDIT)
        till.asked()
        till.accept()
        till.until<CheckoutState.WaitingForCard>()
        val written = counter.sales.text
        counter.scope.cancel() // the app is closed in the middle of it

        val sale = Json.decodeFromString<List<OpenSale>>(written).single()
        assertTrue(sale.handed && sale.intentId == id(1))
        val again = Phone("Balcão, aberto de novo")
        again.sales.text = written
        again.start()
        delay(150)
        assertEquals("the other phone has it still", "requires_payment_method", payments[id(1)]!!.status)
        till.reader.taps.send(Unit)
        till.until<CheckoutState.Approved>()
        eventually("the keypad says how it ended") { again.checkout.openSales.list.value.single().end is CheckoutState.Approved }
        assertTrue(again.taken.isEmpty() && again.types().isEmpty())

        // One whose card never came ends after ten minutes.
        payments[id(7)] = Payment(id(7), 100, null, "2026-10-29T17:00:00Z")
        val late = Phone("Outro")
        late.sales.text = Json.encodeToString(listOf(sale.copy(intentId = id(7), at = clock.now() - 590)))
        late.start()
        delay(150)
        assertEquals("requires_payment_method", payments[id(7)]!!.status)
        ahead.addAndGet(11)
        late.checkout.openSales.nudge()
        eventually("nobody waits for its card any more") { payments[id(7)]!!.status == "canceled" }
    }
}
