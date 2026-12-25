package br.com.gooners.pay.core

import br.com.gooners.pay.core.api.ApiException
import br.com.gooners.pay.core.api.Clock
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.PixCode
import br.com.gooners.pay.core.api.Session
import br.com.gooners.pay.core.api.SystemClock
import br.com.gooners.pay.core.checkout.CheckoutController
import br.com.gooners.pay.core.checkout.CheckoutState
import br.com.gooners.pay.core.checkout.Connection
import br.com.gooners.pay.core.checkout.CryptoChoice
import br.com.gooners.pay.core.checkout.InMemorySales
import br.com.gooners.pay.core.checkout.KeypadSales
import br.com.gooners.pay.core.checkout.OpenSale
import br.com.gooners.pay.core.checkout.PayMethod
import br.com.gooners.pay.core.checkout.watchConnection
import br.com.gooners.pay.core.journal.Journal
import br.com.gooners.pay.core.journal.MemoryJournalStore
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.pix.BrCode
import br.com.gooners.pay.core.sandbox.SandboxCardReader
import br.com.gooners.pay.core.wording.Wording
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
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.jsonArray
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
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.time.LocalDate
import java.time.ZoneId
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger

/** Sales whose answer is lost on the way (docs/05 §2.3): the phone asks what became of them, and never guesses. */
class OpenSalesTest {
    private val server = MockWebServer()
    private val scopes = CopyOnWriteArrayList<CoroutineScope>()
    /** Every request as "METHOD /path", and its Idempotency-Key. */
    private val seen = CopyOnWriteArrayList<Pair<String, String?>>()
    private val memory = InMemorySales()
    private val store = MemoryJournalStore()
    private val logins = AtomicInteger()

    /** The payment as the platform has it; a test changes it as the story goes on. */
    @Volatile private var payment = intent("requires_payment_method")
    /** Answers that differ from the usual one, by "METHOD /path"; LOST cuts the connection instead. */
    private val answers = java.util.concurrent.ConcurrentHashMap<String, () -> MockResponse>()
    /** The payments that static codes brought, the newest first, by txid. */
    private val came = java.util.concurrent.ConcurrentHashMap<String, String>()
    /** What the phone keeps of its own sales (Records), as ID and status. */
    private val taken = CopyOnWriteArrayList<String>()

    @After
    fun stop() {
        scopes.forEach { it.cancel() }
        server.close()
    }

    private fun intent(status: String, extra: String = "") = """{"id":"pi_1","status":"$status","amount":4500,"merchant_id":"mer_1"$extra}"""

    private fun ok(body: String) = MockResponse.Builder().code(200).body(body).build()
    private fun refused(status: Int, code: String, detail: String = "") =
        MockResponse.Builder().code(status).body("""{"title":"x","status":$status,"code":"$code","detail":"$detail"}""").build()

    private fun lost() = MockResponse.Builder().onResponseStart(SocketEffect.CloseSocket()).build()

    private fun authed(expiresIn: Long = 3600): GoonersPayApi.Authed {
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val line = "${request.method} ${request.url.encodedPath}"
                seen += line to request.headers["Idempotency-Key"]
                answers[line]?.let { return it() }
                return when (line) {
                    "POST /v1/payment-intents" -> {
                        payment = intent("requires_payment_method")
                        ok(payment)
                    }
                    "POST $PAYMENT/confirm" -> {
                        payment = intent("requires_action", ""","next_action":{"type":"pix_qr_code","br_code":"${pixCode()}"}""")
                        ok(payment)
                    }
                    "GET $PAYMENT" -> ok(payment)
                    "GET /v1/payment-intents" -> ok("""{"data":[${came[request.url.queryParameter("txid")].orEmpty()}],"has_more":false}""")
                    "POST $PAYMENT/cancel" -> {
                        payment = intent("canceled")
                        ok(payment)
                    }
                    "POST /v1/refunds" -> ok("""{"id":"re_1","status":"succeeded","amount":4500}""")
                    else -> refused(404, "not_found")
                }
            }
        }
        server.start()
        val api = GoonersPayApi(server.url("/").toString(), OkHttpClient())
        return again(api, expiresIn)
    }

    private lateinit var api: GoonersPayApi
    /** How often more somebody gives their finger. */
    private var fingers = 0
    private fun finger(): NostrKeys {
        logins.incrementAndGet()
        check(fingers-- > 0) { "the finger was not given" }
        return NostrKeys.generate()
    }

    private fun again(api: GoonersPayApi, expiresIn: Long = 3600): GoonersPayApi.Authed {
        this.api = api
        return api.Authed(::finger, SoftwareSigner(), Session("tok", "DPoP", expiresIn, "mer_1", "dev_1", "T0000001", "acc_1"))
    }

    private val journal = Journal(store, "aa".repeat(32), "bb".repeat(32), "1")
    /** The results the journal has, in order. */
    private fun results(): List<String> = store.read()?.let { Json.parseToJsonElement(it).jsonObject["entries"]!!.jsonArray }.orEmpty()
        .map { Json.parseToJsonElement(it.jsonObject["event"]!!.jsonObject["content"]!!.jsonPrimitive.content).jsonObject }
        .filter { it["type"]!!.jsonPrimitive.content == "auth_result" }.map { it["result"]!!.jsonPrimitive.content }

    private fun phone(
        authed: () -> GoonersPayApi.Authed, unanswered: Long = 60_000, connected: () -> Boolean = { true }, code: PixCode? = null,
        answer: Long = GoonersPayApi.ANSWER_MILLIS, clock: Clock = SystemClock, returns: Long = 60_000,
    ): CheckoutController {
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
        scopes += scope
        return CheckoutController(authed, { SandboxCardReader(ByteArray(32)) }, { "000007" }, scope, pixPollMillis = 20,
            journal = { journal }, cryptoOffer = { CryptoChoice() }, autoReturnMillis = returns, sales = memory, unansweredMillis = unanswered,
            clock = clock, connected = connected, pixCode = { code }, answerMillis = answer, seen = { taken += "${it.id} ${it.status}" })
    }

    private fun CheckoutController.sell(method: PayMethod, installments: Int = 1) {
        listOf(4, 5, 0, 0).forEach(::digit)
        charge()
        choose(method, installments)
    }

    private suspend inline fun <reified S : CheckoutState> CheckoutController.reaches(): S = withTimeout(PATIENCE) { state.first { it is S } } as S
    private suspend fun CheckoutController.ended(): OpenSale = withTimeout(PATIENCE) { openSales.list.first { l -> l.any { it.end != null } } }.single()
    private suspend fun until(what: () -> Boolean) = withTimeout(PATIENCE) { while (!what()) delay(5) }
    private fun asked(line: String) = seen.count { it.first == line }

    @Test
    fun aLostAnswerIsAskedForAndTheSaleIsShown() = runBlocking {
        val a = authed()
        answers["POST /v1/terminal/authorizations"] = { payment = intent("processing"); lost() }
        val c = phone({ a })
        c.sell(PayMethod.CREDIT, installments = 3)
        assertEquals(CheckoutState.Checking(Money(4_500)), c.reaches<CheckoutState.Checking>())
        assertFalse(c.state.value.idle) // no update screen takes its place
        until { asked("GET $PAYMENT") >= 2 } // not decided yet
        assertEquals(CheckoutState.Checking(Money(4_500)), c.state.value)
        payment = intent("captured", ""","receipt":{"claim_url":"https://r.example/c#k=1"},"latest_attempt":{"type":"card","card":{"brand":"visa","last4":"1111","funding":"credit"}}""")
        val sold = c.reaches<CheckoutState.Approved>()
        assertEquals(CheckoutState.Approved(Money(4_500), "Visa •••• 1111 · 3×", "https://r.example/c#k=1", null, false, intentId = "pi_1", paidWith = PayMethod.CREDIT), sold)
        assertNull("it stays until the cashier has read it", sold.returnsInMillis)
        assertEquals(0, asked("POST $PAYMENT/cancel"))
        assertTrue(c.openSales.list.value.isEmpty())
        assertEquals("[]", memory.text)
        assertEquals(listOf("approved"), results())
        assertEquals(listOf("pi_1 captured"), taken.toList())
    }

    /** Two taps on the sheet, or on two of its methods, are one sale. */
    @Test
    fun aSecondTapStartsNothing() = runBlocking {
        val a = authed()
        answers["POST /v1/terminal/authorizations"] = { payment = intent("captured"); ok("""{"status":"approved","payment_intent_id":"pi_1"}""") }
        val c = phone({ a })
        c.sell(PayMethod.CREDIT)
        assertFalse(c.state.value is CheckoutState.ChoosingMethod)
        c.choose(PayMethod.CREDIT)
        c.choose(PayMethod.PIX)
        c.reaches<CheckoutState.Approved>()
        delay(50)
        assertEquals(1, asked("POST /v1/payment-intents"))
        assertEquals(1, asked("POST /v1/terminal/authorizations"))
        assertFalse(CheckoutState.Preparing(Money(4_500)).idle)
    }

    @Test
    fun aSaleThatFailedSaysWhyInThePlatformsWords() = runBlocking {
        val a = authed()
        answers["POST /v1/terminal/authorizations"] = {
            payment = intent("failed", ""","latest_attempt":{"type":"card","decline_code":"connection_lost","customer_message":"A conexão caiu e nada foi cobrado. Tente de novo."}""")
            lost()
        }
        val c = phone({ a })
        c.sell(PayMethod.DEBIT)
        assertEquals(CheckoutState.Declined(Money(4_500), "A conexão caiu e nada foi cobrado. Tente de novo."), c.reaches<CheckoutState.Declined>())
        c.back() // "Tentar de novo" keeps the amount
        assertEquals(Money(4_500), (c.state.value as CheckoutState.Entering).amount)
        assertEquals(listOf("declined"), results())
    }

    /** The request itself was lost: the payment is canceled, so that it cannot charge anybody any more. */
    @Test
    fun aCardThatNeverArrivedIsCanceled() = runBlocking {
        val a = authed()
        answers["POST /v1/terminal/authorizations"] = { lost() }
        val c = phone({ a })
        c.sell(PayMethod.CREDIT)
        assertEquals(CheckoutState.Declined(Money(4_500), Wording.NOT_SENT), c.reaches<CheckoutState.Declined>())
        assertEquals(1, asked("POST $PAYMENT/cancel"))
        assertEquals(listOf("canceled"), results())

        // It arrived just before the cancellation did: the sale stands.
        c.nextSale()
        answers["POST $PAYMENT/cancel"] = { payment = intent("captured"); refused(409, "conflict", "conflict: cannot cancel a processing payment intent") }
        c.sell(PayMethod.CREDIT)
        c.reaches<CheckoutState.Approved>()
        assertEquals(listOf("canceled", "approved"), results())
        assertEquals("only what was sold", listOf("pi_1 captured"), taken.toList())
    }

    /** An error is no proof that nothing was charged: OkHttp may have sent the card twice, and the first one counted. */
    @Test
    fun anErrorIsCheckedToo() = runBlocking {
        val a = authed()
        val c = phone({ a })
        for (status in listOf(409, 500, 503)) {
            answers["POST /v1/terminal/authorizations"] = { payment = intent("captured"); refused(status, "conflict") }
            c.sell(PayMethod.CREDIT)
            c.reaches<CheckoutState.Approved>()
            c.nextSale()
        }
        answers["POST /v1/terminal/authorizations"] = { payment = intent("requires_payment_method"); refused(409, "conflict", "conflict: the terminal is frozen for a risk review") }
        c.sell(PayMethod.CREDIT)
        assertTrue(c.reaches<CheckoutState.Declined>().message.startsWith("Este terminal está parado"))
        c.nextSale()
        answers["POST /v1/terminal/authorizations"] = { payment = intent("requires_payment_method"); refused(403, "card_version_blocked") }
        c.sell(PayMethod.CREDIT)
        assertEquals(Wording.CARDS_OFF_SALE, c.reaches<CheckoutState.Declined>().message)
    }

    @Test
    fun aLostRequestForThePinIsAskedForAgain() = runBlocking {
        val a = authed()
        var taps = 0
        answers["POST /v1/terminal/authorizations"] = {
            when {
                "requires_payment_method" !in payment -> refused(409, "conflict") // OkHttp sent the lost request again
                ++taps == 1 -> {
                    payment = intent("failed", ""","latest_attempt":{"type":"card","decline_code":"authentication_required"}""")
                    lost()
                }
                else -> ok("""{"status":"approved","payment_intent_id":"pi_1"}""")
            }
        }
        val c = phone({ a })
        c.sell(PayMethod.DEBIT)
        c.reaches<CheckoutState.Approved>()
        assertEquals(2, taps)
        assertEquals(listOf("declined", "approved"), results())
    }

    /** No answer for a while: the cashier goes on, the app goes on asking, and says what it found on the keypad. */
    @Test
    fun theCashierGoesOnWhileNobodyKnows() = runBlocking {
        val a = authed()
        answers["POST /v1/terminal/authorizations"] = { lost() }
        answers["GET $PAYMENT"] = { lost() }
        val c = phone({ a }, unanswered = 100)
        c.sell(PayMethod.CREDIT)
        withTimeout(PATIENCE) { c.state.first { it == CheckoutState.Checking(Money(4_500), unanswered = true) } }
        c.nextSale()
        assertEquals(CheckoutState.Entering(Money.zero(), PayMethod.CREDIT), c.state.value)
        val open = c.openSales.list.value.single()
        assertTrue(open.showsOnKeypad)
        assertTrue(open.words, open.words.startsWith("Ainda sem resposta."))
        assertTrue(results().isEmpty()) // nothing is known, so nothing is written

        // The connection is back: the sale had passed. Its result waits for the cashier.
        payment = intent("captured")
        answers.remove("GET $PAYMENT")
        val found = c.ended()
        assertEquals("A venda foi aprovada.", found.words)
        c.digit(7)
        assertEquals(Money(7), (c.state.value as CheckoutState.Entering).amount)
        c.see(found)
        val shown = c.state.value as CheckoutState.Approved
        assertNull(shown.claimUrl)
        assertNull(shown.returnsInMillis)
        assertTrue(c.openSales.list.value.isEmpty())
        assertEquals(listOf("approved"), results())
        payment = intent("captured", RECEIPT) // signed only now
        assertEquals(shown.copy(claimUrl = "https://r.example/c#k=1"), withTimeout(PATIENCE) { c.state.first { it != shown } })
        c.cancelSale() // and can still be taken back
        assertEquals(Wording.CANCELLED, c.reaches<CheckoutState.Cancelled>().message)
    }

    /** The platform says that a sale is paid a moment before it has signed the receipt: the tick does not wait, and the customer's code follows. */
    @Test
    fun theReceiptComesAfterTheTick() = runBlocking {
        val a = authed()
        val c = phone({ a }, returns = 2_000)
        c.sell(PayMethod.PIX)
        c.reaches<CheckoutState.PixQr>()
        payment = intent("captured")
        val paid = c.reaches<CheckoutState.Approved>()
        assertNull(paid.claimUrl)
        payment = intent("captured", RECEIPT)
        assertEquals(paid.copy(claimUrl = "https://r.example/c#k=1"), withTimeout(PATIENCE) { c.state.first { it != paid } })
        c.reaches<CheckoutState.Entering>() // the keypad comes back by itself all the same
        // One that never comes is asked about while the sale is on the screen, and not after it.
        payment = intent("requires_payment_method")
        c.sell(PayMethod.PIX)
        c.reaches<CheckoutState.PixQr>()
        payment = intent("captured")
        c.reaches<CheckoutState.Approved>()
        val before = asked("GET $PAYMENT")
        until { asked("GET $PAYMENT") > before + 2 }
        assertNull((c.state.value as CheckoutState.Approved).claimUrl)
        c.nextSale()
        delay(50)
        val after = asked("GET $PAYMENT")
        delay(500)
        assertEquals(after, asked("GET $PAYMENT"))
        // Nobody is asked for a finger for it.
        val over = again(api, expiresIn = 0)
        assertNull(phone({ over }).openSales.receipt("pi_1"))
        assertEquals(0, logins.get())
    }

    /** The app was closed while the bank was thinking. */
    @Test
    fun theAppFindsItsOpenSalesWhenItStarts() = runBlocking {
        val a = authed()
        answers["POST /v1/terminal/authorizations"] = { payment = intent("processing"); lost() }
        val before = phone({ a })
        before.sell(PayMethod.CREDIT, installments = 2)
        before.reaches<CheckoutState.Checking>()
        scopes.forEach { it.cancel() }
        val written = memory.text
        assertTrue(written, "\"intentId\":\"pi_1\"" in written && "onScreen" !in written)

        payment = intent("captured", ""","latest_attempt":{"type":"card","card":{"brand":"visa","last4":"1111"}}""")
        var session: GoonersPayApi.Authed? = null // nobody logged in yet
        val c = phone({ session ?: error("Sessão encerrada") })
        delay(100)
        assertNull(c.openSales.list.value.single().end)
        session = a
        c.openSales.nudge()
        val found = c.ended()
        assertEquals("Visa •••• 1111 · 2×", (found.end as CheckoutState.Approved).method)
        assertEquals("Sale 4500 at 14:32", "Sale 4500 at " + found.copy(at = 1_793_467_920).title(ZoneId.of("America/Sao_Paulo"), LocalDate.of(2026, 10, 31)).substringAfterLast(" · "))
        // Started once more before anybody looked: it is found again, and written in the journal once.
        val third = phone({ a })
        third.ended()
        assertEquals(listOf("approved"), results())
        assertEquals(listOf("pi_1 captured"), taken.toList())
        third.see(third.openSales.list.value.single())
        assertEquals("[]", memory.text)

        // Text nobody can read, or a payment this merchant does not have, stops nothing.
        memory.text = "{broken"
        assertTrue(phone({ a }).openSales.list.value.isEmpty())
        memory.text = written.replace("pi_1", "pi_other")
        val none = phone({ a })
        withTimeout(PATIENCE) { none.openSales.list.first { it.isEmpty() } }
        assertEquals("[]", memory.text)
    }

    @Test
    fun aQrCodeOutlastsTheConnection() = runBlocking {
        val a = authed()
        val c = phone({ a })
        answers["GET $PAYMENT"] = { lost() }
        c.sell(PayMethod.PIX)
        withTimeout(PATIENCE) { c.state.first { it is CheckoutState.PixQr && it.offline } }
        answers["GET $PAYMENT"] = { refused(503, "upstream_unavailable") }
        delay(100)
        assertTrue((c.state.value as CheckoutState.PixQr).offline)
        answers.remove("GET $PAYMENT")
        withTimeout(PATIENCE) { c.state.first { it is CheckoutState.PixQr && !it.offline } }
        payment = intent("captured")
        val paid = c.reaches<CheckoutState.Approved>()
        assertEquals("Pix", paid.method)
        assertEquals(60_000L, paid.returnsInMillis)
        assertEquals(listOf("approved"), results())
    }

    /** "Cancelar" on a QR code: the platform is told, now or once it can be reached. */
    @Test
    fun aQrCodeTakenAwayIsCanceledOrFoundPaid() = runBlocking {
        val a = authed()
        val c = phone({ a })
        c.sell(PayMethod.PIX)
        c.reaches<CheckoutState.PixQr>()
        answers["GET $PAYMENT"] = { lost() }
        c.back()
        assertEquals(CheckoutState.Entering(Money(4_500), PayMethod.PIX), c.state.value)
        delay(100)
        val open = c.openSales.list.value.single()
        assertTrue(open.givenUp && !open.showsOnKeypad)
        answers.remove("GET $PAYMENT")
        withTimeout(PATIENCE) { c.openSales.list.first { it.isEmpty() } }
        assertEquals(1, asked("POST $PAYMENT/cancel"))
        assertEquals(listOf("canceled"), results())

        // The customer paid while the cashier canceled.
        c.nextSale()
        answers["POST $PAYMENT/cancel"] = { payment = intent("captured"); refused(409, "already_paid") }
        c.sell(PayMethod.PIX)
        c.reaches<CheckoutState.PixQr>()
        c.nextSale()
        val paid = c.ended()
        assertTrue(paid.showsOnKeypad)
        assertTrue(paid.words, paid.words.startsWith("O cliente pagou depois de você cancelar."))
        c.see(paid)
        assertEquals(PayMethod.PIX, (c.state.value as CheckoutState.Approved).paidWith)
        assertEquals(listOf("canceled", "approved"), results())
    }

    /** The app closed with a QR code on screen: the customer may be paying it, so it is watched, not canceled. */
    @Test
    fun aQrCodeOnScreenWhenTheAppClosedIsWatched() = runBlocking {
        val a = authed()
        val before = phone({ a })
        before.sell(PayMethod.PIX)
        before.reaches<CheckoutState.PixQr>()
        scopes.forEach { it.cancel() }
        val c = phone({ a })
        val polls = asked("GET $PAYMENT")
        until { asked("GET $PAYMENT") > polls + 1 }
        val open = c.openSales.list.value.single()
        assertTrue(open.showsOnKeypad && open.words.startsWith("O QR Code continua valendo."))
        assertEquals(0, asked("POST $PAYMENT/cancel"))
        c.openSales.giveUp(open.intentId) // "Cancelar cobrança" on the keypad
        withTimeout(PATIENCE) { c.openSales.list.first { it.isEmpty() } }
        assertEquals(1, asked("POST $PAYMENT/cancel"))
    }

    /** Starts a crypto sale and leaves its QR code on screen. */
    private suspend fun CheckoutController.cryptoSale() {
        answers["POST $PAYMENT/confirm"] = {
            payment = intent("requires_action", ""","next_action":{"type":"crypto_transfer","asset":"BTC","network":"bitcoin","address":"bc1q","amount":"0.00012858","expires_at":"2030-01-01T00:00:00Z"}""")
            ok(payment)
        }
        sell(PayMethod.CRYPTO)
        reaches<CheckoutState.CryptoQr>()
    }

    private fun sent(status: String, step: String) = intent(status, ""","latest_attempt":{"status":"$step"}""")

    /** The customer sent it: the code goes away at once, and the screen waits for the network and the sale of the coins. */
    @Test
    fun aCryptoPaymentIsFollowedUntilItIsReais() = runBlocking {
        val a = authed()
        val c = phone({ a })
        c.cryptoSale()
        payment = sent("processing", "confirming")
        assertEquals(CheckoutState.Arriving(Money(4_500), "confirming"), c.reaches<CheckoutState.Arriving>())
        answers["GET $PAYMENT"] = { lost() }
        withTimeout(PATIENCE) { c.state.first { it == CheckoutState.Arriving(Money(4_500), "confirming", offline = true) } }
        answers.remove("GET $PAYMENT")
        payment = sent("processing", "selling")
        withTimeout(PATIENCE) { c.state.first { it == CheckoutState.Arriving(Money(4_500), "selling") } }
        payment = sent("captured", "paid")
        assertEquals("USDT (Tron)", c.reaches<CheckoutState.Approved>().method)
        assertEquals(listOf("approved"), results())
        assertEquals(0, asked("POST $PAYMENT/cancel"))
    }

    /** The cashier goes on, or closes the app, while the network confirms: the keypad says how it ended. */
    @Test
    fun aCryptoPaymentLeftBehindIsFollowed() = runBlocking {
        val a = authed()
        val before = phone({ a })
        before.cryptoSale()
        payment = sent("processing", "confirming")
        before.reaches<CheckoutState.Arriving>()
        before.nextSale()
        assertEquals(CheckoutState.Entering(Money.zero(), PayMethod.CRYPTO), before.state.value)
        assertEquals(Wording.arriving("confirming"), before.openSales.list.value.single { it.showsOnKeypad }.words)
        scopes.forEach { it.cancel() }

        val c = phone({ a })
        assertEquals(Wording.arriving("confirming"), c.openSales.list.value.single { it.showsOnKeypad }.words)
        payment = sent("captured", "paid")
        assertEquals("A venda foi aprovada.", c.ended().words)
        assertEquals(0, asked("POST $PAYMENT/cancel"))
        assertEquals(listOf("approved"), results())
    }

    /** The cashier takes the code away as the customer sends the coins: the platform no longer cancels it, and the keypad says so. */
    @Test
    fun cryptoSentAsTheCodeWasTakenAwayIsShown() = runBlocking {
        val a = authed()
        val c = phone({ a })
        c.cryptoSale()
        answers["POST $PAYMENT/cancel"] = { payment = sent("processing", "confirming"); refused(409, "already_paid") }
        c.back()
        val open = withTimeout(PATIENCE) { c.openSales.list.first { l -> l.any { it.showsOnKeypad && it.givenUp } } }.single()
        assertEquals(Wording.arriving("confirming"), open.words)
        payment = sent("captured", "paid")
        assertTrue(c.ended().words.startsWith("O cliente pagou depois de você cancelar."))
    }

    @Test
    fun aCryptoPaymentThatCameToNothingSaysWhy() = runBlocking {
        val a = authed()
        val c = phone({ a })
        for ((step, words) in listOf("expired" to Wording.UNCONFIRMED, "blocked" to Wording.BLOCKED)) {
            c.nextSale()
            c.cryptoSale()
            payment = sent("processing", "confirming")
            c.reaches<CheckoutState.Arriving>()
            payment = sent("canceled", step)
            assertEquals(words, c.reaches<CheckoutState.Declined>().message)
        }
        c.nextSale()
        c.cryptoSale()
        payment = sent("canceled", "expired") // nobody ever sent anything
        assertTrue(c.reaches<CheckoutState.Declined>().message.startsWith("A cobrança em cripto expirou sem pagamento."))
        assertEquals(listOf("canceled", "canceled", "canceled"), results())
    }

    /** The charge was made, but the app never got its code. */
    @Test
    fun aChargeNobodySawIsGivenUp() = runBlocking {
        val a = authed()
        val c = phone({ a })
        answers["POST $PAYMENT/confirm"] = { payment = intent("requires_action"); lost() }
        c.sell(PayMethod.PIX)
        assertTrue(c.reaches<CheckoutState.Declined>().message.startsWith("Não foi possível gerar o Pix agora."))
        withTimeout(PATIENCE) { c.openSales.list.first { it.isEmpty() } }
        assertEquals(1, asked("POST $PAYMENT/cancel"))
    }

    /** The cashier goes back while the platform is making the charge, and the failure comes after: it is not the next sale's. */
    @Test
    fun aFailureOfASaleLeftBehindStaysBehind() = runBlocking {
        val a = authed()
        val c = phone({ a })
        val asked = CountDownLatch(1)
        val fail = CountDownLatch(1)
        answers["POST $PAYMENT/confirm"] = { asked.countDown(); fail.await(); lost() }
        c.sell(PayMethod.PIX)
        assertTrue(asked.await(5, TimeUnit.SECONDS))
        c.back()
        c.nextSale()
        c.digit(7)
        fail.countDown()
        withTimeout(PATIENCE) { c.openSales.list.first { it.isEmpty() } }
        delay(100)
        assertEquals(Money(7), (c.state.value as CheckoutState.Entering).amount)
        assertEquals(1, asked("POST $PAYMENT/cancel"))
    }

    /** An expired session is renewed once for the sale on screen; the watch never asks for a finger. */
    @Test
    fun onlyTheCashierIsAskedForAFinger() = runBlocking {
        authed()
        var session = again(api)
        answers["POST /v1/terminal/authorizations"] = { session = again(api, expiresIn = 0); lost() }
        val c = phone({ session }, unanswered = 50)
        c.sell(PayMethod.CREDIT)
        withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Checking && it.unanswered } }
        delay(200)
        assertEquals(1, logins.get())
        c.openSales.checkNow()
        until { logins.get() == 2 }
        c.openSales.nudge()
        delay(200)
        assertEquals(2, logins.get())
        c.nextSale()
        delay(200)
        assertEquals(2, logins.get())
        c.openSales.checkNow() // on the keypad
        until { logins.get() == 3 }
        delay(200)
        assertEquals(3, logins.get())
        payment = intent("captured")
        session = again(api) // any other call renewed it
        c.ended()
        Unit
    }

    // ---- without the platform (docs/05 §2.5) ----

    private val shop = PixCode("12345678000195", "Banca", "Banca", "Natal", "GPA43WG9TM7C", 100_000_00, "the counter's")

    /** The journal's entries of a type, in order. */
    private fun entries(type: String): List<JsonObject> = store.read()?.let { Json.parseToJsonElement(it).jsonObject["entries"]!!.jsonArray }.orEmpty()
        .map { Json.parseToJsonElement(it.jsonObject["event"]!!.jsonObject["content"]!!.jsonPrimitive.content).jsonObject }.filter { it.s("type") == type }
    private fun JsonObject.s(k: String) = this[k]!!.jsonPrimitive.content

    /** The customer pays a static code, and the platform makes a sale of it. */
    private fun paid(txid: String, id: String = "pi_9", amount: Int = 4_500) =
        """{"id":"$id","status":"captured","amount":$amount,"merchant_id":"mer_1","channel":"pix","receipt":{"claim_url":"https://r.example/c#k=9"}}""".also { came.merge(txid, it) { old, new -> "$new,$old" } }

    /** The platform is gone: every request is cut. */
    private fun gone() = listOf("POST /v1/payment-intents", "GET /v1/payment-intents", "POST $PAYMENT/confirm", "GET $PAYMENT").forEach { answers[it] = { lost() } }

    /** No answer to a Pix charge: the phone makes a code of its own, and finds the payment once it can ask. */
    @Test
    fun pixGoesOnWithoutThePlatform() = runBlocking {
        val a = authed()
        val c = phone({ a }, code = shop)
        gone()
        c.sell(PayMethod.PIX)
        val qr = c.reaches<CheckoutState.StaticQr>()
        assertTrue(qr.offline && !qr.idle)
        val code = BrCode.decode(qr.brCode)
        assertEquals(listOf<Any?>(false, "12345678000195", "45.00", "Banca"), listOf(code.dynamic, code.key, code.amount, code.merchantName))
        val shown = entries("pix_static_shown").single()
        val txid = shown.s("txid")
        assertTrue(txid, txid.startsWith("GPA43WG9TM7C") && "0522$txid" in qr.brCode)
        assertEquals("4500", shown["amount"]!!.jsonObject.s("value"))
        assertTrue(memory.text, txid in memory.text) // on disk while it is on screen

        answers.clear() // the connection is back, and then the Pix comes
        withTimeout(PATIENCE) { c.state.first { it is CheckoutState.StaticQr && !it.offline } }
        paid(txid)
        val sold = c.reaches<CheckoutState.Approved>()
        assertEquals(CheckoutState.Approved(Money(4_500), "Pix", "https://r.example/c#k=9", null, true, intentId = "pi_9", paidWith = PayMethod.PIX, returnsInMillis = 60_000), sold)
        val result = entries("auth_result").single()
        assertEquals(listOf("approved", "pi_9", txid), listOf(result.s("result"), result.s("payment_intent_id"), result.s("txid")))
        assertEquals("[]", memory.text)
        assertEquals(0, logins.get())
        c.cancelSale() // the real payment is what goes back
        assertEquals(Wording.RETURNED_PIX, c.reaches<CheckoutState.Cancelled>().message)
    }

    /** What the platform refuses is not sold behind its back, nor what no code can carry. */
    @Test
    fun aRefusalIsNoOutage() = runBlocking {
        val a = authed()
        val c = phone({ a }, code = shop)
        for ((status, code) in listOf(403 to "app_update_required", 409 to "merchant_not_active", 422 to "invalid_request")) {
            answers["POST /v1/payment-intents"] = { refused(status, code) }
            c.sell(PayMethod.PIX)
            c.reaches<CheckoutState.Declined>()
            c.nextSale()
        }
        answers["POST /v1/payment-intents"] = { refused(503, "upstream_unavailable") } // the bank is away: the code goes on
        c.sell(PayMethod.PIX)
        c.reaches<CheckoutState.StaticQr>()
        c.back()
        assertEquals(CheckoutState.Entering(Money(4_500), PayMethod.PIX), c.state.value)
        val small = phone({ a }, code = shop.copy(maxAmount = 4_499))
        small.sell(PayMethod.PIX)
        assertTrue(small.reaches<CheckoutState.Declined>().message.startsWith("Não foi possível gerar o Pix agora."))
        val untold = phone({ a })
        untold.sell(PayMethod.PIX)
        untold.reaches<CheckoutState.Declined>()
        assertEquals(1, entries("pix_static_shown").size)
    }

    /** The charge was made, and its code came too late: the customer sees one code only, and the late one is canceled. */
    @Test
    fun aLateChargeIsCanceled() = runBlocking {
        val a = authed()
        val c = phone({ a }, code = shop, answer = 200)
        val late = CountDownLatch(1)
        answers["POST $PAYMENT/confirm"] = { payment = intent("requires_action"); late.await(5, TimeUnit.SECONDS); ok(payment) }
        val from = System.nanoTime()
        c.sell(PayMethod.PIX)
        c.reaches<CheckoutState.StaticQr>()
        assertTrue((System.nanoTime() - from) / 1_000_000 < 4_000)
        until { asked("POST $PAYMENT/cancel") == 1 }
        late.countDown()
        withTimeout(PATIENCE) { c.openSales.list.first { it.size == 1 } }
        assertTrue(c.openSales.list.value.single().byCode)
        delay(100)
        assertTrue(c.state.value is CheckoutState.StaticQr)
    }

    /** The cashier saw the Pix on the customer's phone and goes on; the keypad says when it has come, also after a restart. */
    @Test
    fun aPixSeenOnTheCustomersPhoneIsConfirmedLater() = runBlocking {
        val a = authed()
        val before = phone({ a }, code = shop)
        gone()
        before.sell(PayMethod.PIX)
        before.reaches<CheckoutState.StaticQr>()
        before.sawThePix()
        assertEquals(CheckoutState.Entering(Money.zero(), PayMethod.PIX), before.state.value)
        val open = before.openSales.list.value.single()
        assertTrue(open.showsOnKeypad)
        assertEquals(Wording.CODE_WAITING, open.words)
        before.sawThePix() // nothing is on screen any more
        assertEquals(1, before.openSales.list.value.size)
        scopes.forEach { it.cancel() }

        answers.clear()
        val c = phone({ a }, code = shop)
        paid(open.intentId)
        val found = c.ended()
        assertEquals(Wording.CODE_PAID, found.words)
        c.see(found)
        assertEquals("pi_9", (c.state.value as CheckoutState.Approved).intentId)
        assertEquals(listOf("approved"), results())
        assertEquals(listOf("pi_9 captured"), taken.toList())
        assertEquals("[]", memory.text)
        assertEquals(0, asked("POST $PAYMENT/cancel"))
    }

    /** "Não pagou": the keypad forgets it, and speaks up if the money comes after all, or comes in another amount. */
    @Test
    fun aCodeNobodyPaidIsStillWatched() = runBlocking {
        val a = authed()
        val c = phone({ a }, code = shop)
        gone()
        c.sell(PayMethod.PIX)
        c.reaches<CheckoutState.StaticQr>()
        c.back()
        assertEquals(CheckoutState.Entering(Money(4_500), PayMethod.PIX), c.state.value)
        val open = c.openSales.list.value.single()
        assertTrue(open.givenUp && !open.showsOnKeypad)
        answers.clear()
        paid(open.intentId, amount = 4_000)
        val found = c.ended()
        assertTrue(found.showsOnKeypad)
        assertTrue(found.words, found.words.startsWith("O cliente pagou depois de você cancelar."))
        c.see(found)
        val shown = c.state.value as CheckoutState.Approved
        assertEquals(Money(4_000), shown.amount)
        assertEquals("O cliente pagou um valor diferente do pedido, que era R$ 45,00.", shown.note!!.replace('\u00a0', ' '))
        assertEquals("4000", entries("auth_result").single()["amount"]!!.jsonObject.s("value"))

        // Paid twice, or first something else: the sale is the first one of its amount.
        c.nextSale()
        gone()
        c.sell(PayMethod.PIX)
        c.reaches<CheckoutState.StaticQr>()
        val txid = entries("pix_static_shown").last().s("txid")
        paid(txid, "pi_10", 100)
        paid(txid, "pi_11")
        paid(txid, "pi_12")
        answers.clear()
        assertEquals("pi_11", c.reaches<CheckoutState.Approved>().intentId)
    }

    /** A Pix that does not come: said after a while, asked about ever less often, and over after a day. */
    @Test
    fun aPixThatNeverCameIsSaid() = runBlocking {
        val a = authed()
        val now = java.util.concurrent.atomic.AtomicLong(1_793_295_000)
        val c = phone({ a }, code = shop, clock = { now.get() })
        gone()
        c.sell(PayMethod.PIX)
        c.reaches<CheckoutState.StaticQr>()
        c.sawThePix()
        now.addAndGet(3_600)
        delay(100)
        assertEquals(Wording.CODE_WAITING, c.openSales.list.value.single().words) // nobody could be asked: nothing is known
        answers.clear()
        withTimeout(PATIENCE) { c.openSales.list.first { it.single().missing } }
        assertEquals(Wording.CODE_MISSING, c.openSales.list.value.single().words)
        delay(100)
        val polls = asked("GET /v1/payment-intents")
        delay(300)
        assertEquals("an hour later it is asked about every three minutes", polls, asked("GET /v1/payment-intents"))
        now.addAndGet(200)
        until { asked("GET /v1/payment-intents") > polls }
        delay(100)
        assertEquals(polls + 1, asked("GET /v1/payment-intents"))
        now.addAndGet(24 * 3_600)
        val over = c.ended()
        assertEquals(Wording.CODE_UNPAID, over.words)
        c.see(over) // "OK"
        assertTrue(c.openSales.list.value.isEmpty())
        assertTrue(c.state.value is CheckoutState.Entering)
        assertTrue(results().isEmpty()) // no payment, so no result
    }

    /** Opened without a connection: Pix by code and cash, nobody is asked for a finger, and it all comes together at the login. */
    @Test
    fun aPhoneWithoutASessionSellsWhatItCan() = runBlocking {
        val a = authed()
        var session: GoonersPayApi.Authed? = null
        val c = phone({ session ?: error("Sessão encerrada") }, connected = { session != null }, code = shop)
        listOf(4, 5, 0, 0).forEach(c::digit)
        c.charge()
        assertEquals(CheckoutState.ChoosingMethod(Money(4_500), listOf(PayMethod.PIX, PayMethod.CASH), offline = true), c.state.value)
        c.choose(PayMethod.CREDIT)
        assertTrue(c.state.value is CheckoutState.ChoosingMethod)
        c.choose(PayMethod.PIX)
        c.reaches<CheckoutState.StaticQr>()
        c.sawThePix()
        assertEquals(0, seen.size)
        assertEquals(0, logins.get())
        assertEquals(listOf(PayMethod.CASH), phone({ error("Sessão encerrada") }, connected = { false }).methods())
        session = a
        paid(c.openSales.list.value.single().intentId)
        c.openSales.nudge()
        assertEquals(Wording.CODE_PAID, c.ended().words)
        assertEquals(listOf(PayMethod.PIX, PayMethod.CREDIT, PayMethod.DEBIT, PayMethod.CASH, PayMethod.CRYPTO), c.methods())
    }

    /** With no connection, one failure speaks for every open sale: they are not all tried in vain, and none is left behind. */
    @Test
    fun oneFailureSpeaksForAll() = runBlocking {
        val a = authed()
        val c = phone({ a }, code = shop)
        gone()
        repeat(3) {
            c.sell(PayMethod.PIX)
            c.reaches<CheckoutState.StaticQr>()
            c.sawThePix()
        }
        val sales = c.openSales.list.value.map { it.intentId }
        // On the keypad they are one card, whether they are to come or have come; one by itself keeps its own.
        var keypad = KeypadSales.of(c.openSales.list.value)
        assertEquals(sales, keypad.waiting.map { it.intentId })
        assertEquals("3 Pix por código a confirmar, R$ 135,00 no total. O app avisa aqui quando chegarem.",
            Wording.codesWaiting(3, KeypadSales.total(keypad.waiting)).replace('\u00a0', ' '))
        assertTrue(keypad.paid.isEmpty() && keypad.others.isEmpty())
        val late = c.openSales.list.value.map { if (it.intentId == sales[0]) it.copy(missing = true) else it }
        assertEquals(sales.drop(1) to sales.take(1), KeypadSales.of(late).let { k -> k.waiting.map { it.intentId } to k.others.map { it.intentId } })
        answers.clear()
        sales.forEach { paid(it, "pi_$it") }
        withTimeout(PATIENCE) { c.openSales.list.first { l -> l.all { it.end != null } } }
        assertEquals(3, results().size)
        c.openSales.list.value.forEach { assertEquals("pi_" + it.intentId, (it.end as CheckoutState.Approved).intentId) }
        keypad = KeypadSales.of(c.openSales.list.value)
        assertEquals(3, keypad.paid.size)
        assertEquals("3 Pix por código chegaram, R$ 135,00 no total.", Wording.codesPaid(3, KeypadSales.total(keypad.paid)).replace('\u00a0', ' '))
        assertTrue(keypad.waiting.isEmpty() && keypad.others.isEmpty())
        val one = c.openSales.list.value.first()
        assertEquals(listOf(one), KeypadSales.of(listOf(one)).others)
        val odd = one.copy(end = (one.end as CheckoutState.Approved).copy(note = "outro valor"))
        assertEquals(listOf(odd), KeypadSales.of(c.openSales.list.value.drop(1) + odd).others) // what is to be read has a card of its own
        c.openSales.done(keypad.paid.map { it.intentId }.toSet())
        assertEquals("[]", memory.text)
    }

    /** A session that ended without a connection: the finger is given once, and signs the journal although the login fails. */
    @Test
    fun aFailedLoginStillSignsTheJournal() = runBlocking {
        authed()
        val device = NostrKeys.generate()
        val own = Journal(MemoryJournalStore(), device.publicKeyHex, "bb".repeat(32), "1")
        own.cashSale(1_250)
        val a = api.Authed({ logins.incrementAndGet(); NostrKeys(device.exportSecret()) }, SoftwareSigner(), Session("tok", "DPoP", 0, "mer_1", "dev_1", "T0000001", "acc_1"),
            onKey = { own.signPending(it) })
        answers["POST /v1/auth/nostr"] = { lost() }
        assertTrue(runCatching { a.balance() }.exceptionOrNull() is java.io.IOException)
        assertEquals(1, own.toUpload().size)
        val c = phone({ a }, code = shop)
        c.sell(PayMethod.PIX)
        c.reaches<CheckoutState.StaticQr>()
        delay(100)
        assertEquals("asked once for the sale, and not again for the code", 2, logins.get())
    }

    /** Cash needs nobody: the journal keeps the sale, and "Desfazer" takes it back. */
    @Test
    fun cashIsWrittenDownAndUndone() = runBlocking {
        val c = phone({ error("no session") }, connected = { false })
        c.sell(PayMethod.CASH)
        val sold = c.state.value as CheckoutState.Approved
        val entry = entries("cash_sale").single()
        assertEquals("4500", entry["amount"]!!.jsonObject.s("value"))
        assertEquals(CheckoutState.Approved(Money(4_500), "Dinheiro", null, null, false, intentId = journal.head!!, paidWith = PayMethod.CASH, returnsInMillis = 60_000), sold)
        c.cancelSale()
        assertEquals(CheckoutState.Cancelled(Money(4_500), true, Wording.CASH_UNDONE), c.state.value)
        assertEquals(sold.intentId, entries("cash_sale_voided").single().s("voids"))
        c.nextSale()
        assertEquals(CheckoutState.Entering(Money.zero(), PayMethod.CASH), c.state.value)
        assertTrue(c.openSales.list.value.isEmpty() && results().isEmpty())
        assertEquals(0, seen.size)
    }

    /** What the last request came to says whether the platform is there; while it is not, it is asked now and then. */
    @Test
    fun thePlatformIsAskedForWhileItIsAway() = runBlocking {
        authed()
        val reached = kotlinx.coroutines.flow.MutableStateFlow(true)
        val far = GoonersPayApi(server.url("/").toString(), OkHttpClient(), reached = reached)
        val a = far.Authed({ error("no finger") }, SoftwareSigner(), Session("tok", "DPoP", 3_600, "mer_1", "dev_1", "T0000001", "acc_1"))
        a.intent("pi_1")
        assertTrue(reached.value)
        answers["GET $PAYMENT"] = { refused(500, "internal") } // its own error: it is there
        runCatching { a.intent("pi_1") }
        assertTrue(reached.value)
        answers["GET $PAYMENT"] = { MockResponse.Builder().code(502).body("<html>").build() } // somebody else's
        runCatching { a.intent("pi_1") }
        assertFalse(reached.value)
        answers["GET /healthz"] = { MockResponse.Builder().code(503).build() }
        assertFalse(far.reachable())
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default).also { scopes += it }
        scope.launch { watchConnection(reached, everyMillis = 20) { far } }
        until { asked("GET /healthz") >= 3 }
        assertFalse(reached.value)
        answers["GET /healthz"] = { MockResponse.Builder().code(200).build() }
        withTimeout(PATIENCE) { reached.first { it } }
        delay(50)
        val asked = asked("GET /healthz")
        delay(150)
        assertEquals("it is there: nobody asks any more", asked, asked("GET /healthz"))
        answers["GET $PAYMENT"] = { lost() }
        runCatching { a.intent("pi_1") }
        until { asked("GET /healthz") > asked }

        // What the app says of it, and when it offers to connect.
        assertNull(Connection.of(session = true, reached = true, pix = true))
        assertEquals(Connection(Wording.offline(true), false), Connection.of(session = true, reached = false, pix = true))
        assertEquals(Connection(Wording.offline(false), true), Connection.of(session = false, reached = false, pix = false))
        assertEquals(Connection(Wording.BACK_ONLINE, true), Connection.of(session = false, reached = true, pix = true))
    }

    /** The shop's code is kept while nobody answers, and forgotten once the platform says there is none. */
    @Test
    fun theShopsCodeIsKeptWhileNobodyAnswers() = runBlocking {
        val a = authed()
        val line = "GET /v1/merchants/mer_1/pix-code"
        answers[line] = { ok("""{"merchant_id":"mer_1","key":"12345678000195","description":"Banca","merchant_name":"Banca","merchant_city":"Natal",""" +
            """"txid_prefix":"GPA43WG9TM7C","max_amount":10000000,"br_code":"the counter's"}""") }
        assertEquals(shop, a.pixCode(null))
        for (answer in listOf({ lost() }, { refused(503, "upstream_unavailable") }, { refused(500, "internal") }, { refused(429, "rate_limited") })) {
            answers[line] = answer
            assertEquals(shop, a.pixCode(shop))
        }
        for ((status, code) in listOf(404 to "not_found", 409 to "merchant_not_active", 503 to "not_configured")) {
            answers[line] = { refused(status, code) }
            assertNull(a.pixCode(shop))
        }
    }

    // ---- "Cancelar venda" ----

    private fun CheckoutController.sold(method: PayMethod) = runBlocking {
        answers["POST /v1/terminal/authorizations"] = { payment = intent("captured"); ok("""{"status":"approved","payment_intent_id":"pi_1"}""") }
        sell(method)
        if (method == PayMethod.PIX) {
            reaches<CheckoutState.PixQr>()
            payment = intent("captured")
        }
        reaches<CheckoutState.Approved>()
    }

    private fun CheckoutController.undo(): CheckoutState.Cancelled = runBlocking {
        cancelSale()
        withTimeout(PATIENCE) { state.first { it is CheckoutState.Cancelled } } as CheckoutState.Cancelled
    }

    @Test
    fun aCancellationWithoutAnAnswerIsAskedAgainAsTheSameRequest() {
        val a = authed()
        val c = phone({ a })
        c.sold(PayMethod.PIX)
        answers["POST /v1/refunds"] = { lost() }
        val lost = c.undo()
        assertFalse(lost.done)
        assertTrue(lost.message, "Ainda não se sabe" in lost.message)
        answers["POST /v1/refunds"] = { refused(409, "idempotency_in_progress") }
        assertTrue("Ainda não se sabe" in c.undo().message)
        answers["POST /v1/refunds"] = { refused(503, "upstream_unavailable") }
        assertTrue("Ainda não se sabe" in c.undo().message)
        answers.remove("POST /v1/refunds")
        assertEquals(CheckoutState.Cancelled(Money(4_500), true, Wording.RETURNED_PIX), c.undo())
        val keys = seen.filter { it.first == "POST /v1/refunds" }.map { it.second }
        assertTrue(keys.toString(), keys.size >= 4 && keys.toSet().size == 1)

        // A refusal is an answer: the next try is a new request.
        c.nextSale()
        c.sold(PayMethod.PIX)
        answers["POST /v1/refunds"] = { refused(422, "insufficient_funds") }
        assertTrue(c.undo().message.startsWith("O saldo da loja não cobre a devolução."))
        assertTrue(c.undo().message.startsWith("O saldo da loja não cobre a devolução."))
        assertEquals(3, seen.filter { it.first == "POST /v1/refunds" }.map { it.second }.toSet().size)
        // Refused because an earlier try had given it all back.
        payment = intent("refunded")
        answers["POST /v1/refunds"] = { refused(409, "conflict", "conflict: only captured payments can be refunded") }
        assertTrue(c.undo().done)
    }

    @Test
    fun aCardSaleOfAnotherDayIsRefunded() {
        val a = authed()
        val c = phone({ a })
        c.sold(PayMethod.CREDIT)
        answers["POST $PAYMENT/cancel"] = { refused(409, "cancel_window_closed") }
        answers["POST /v1/refunds"] = { payment = intent("refunded"); ok("""{"id":"re_1","status":"succeeded","amount":4500}""") }
        assertEquals(CheckoutState.Cancelled(Money(4_500), true, Wording.RETURNED_CARD), c.undo())
        assertEquals(1, asked("POST /v1/refunds"))
        runBlocking { until { taken.size == 2 } }
        assertEquals(listOf("pi_1 captured", "pi_1 refunded"), taken.toList())

        c.nextSale()
        c.sold(PayMethod.CREDIT)
        answers["POST $PAYMENT/cancel"] = { refused(409, "conflict", "conflict: a chargeback already returns this money to the customer") }
        val kept = c.undo()
        assertTrue(!kept.done && kept.message.startsWith("Esta venda não pode ser cancelada pelo app."))
        // The cancellation had gone through, and only its answer was lost.
        payment = intent("canceled")
        assertEquals(CheckoutState.Cancelled(Money(4_500), true, Wording.CANCELLED), c.undo())
        assertEquals("pi_1 canceled", taken.last())
        assertEquals(1, asked("POST /v1/refunds"))
    }

    /** A payout asked twice because its answer was lost goes once. */
    @Test
    fun aRepeatedPayoutIsTheSameRequest() = runBlocking {
        val a = authed()
        fingers = 3 // each payout is confirmed anew; the login after the third is not
        answers["POST /v1/payouts"] = { lost() }
        repeat(2) { runCatching { a.payout("pq_1") } }
        answers["POST /v1/payouts"] = { refused(401, "unauthorized") } // about the session, not the payout
        assertEquals("the finger was not given", runCatching { a.payout("pq_1") }.exceptionOrNull()!!.message)
        answers["POST /v1/payouts"] = { refused(409, "conflict", "conflict: quote not found or already used") }
        val b = again(api)
        fingers = 1
        assertEquals(409, (runCatching { b.payout("pq_1") }.exceptionOrNull() as ApiException).status)
        val keys = seen.filter { it.first == "POST /v1/payouts" }.map { it.second }
        assertEquals(1, keys.dropLast(1).toSet().size)
        assertFalse(keys.last() in keys.dropLast(1))
    }

    private companion object {
        const val PAYMENT = "/v1/payment-intents/pi_1"
        const val RECEIPT = ""","receipt":{"claim_url":"https://r.example/c#k=1"}"""
        fun pixCode(): String {
            fun f(id: String, value: String) = id + value.length.toString().padStart(2, '0') + value
            val body = f("00", "01") + f("01", "12") + f("26", f("00", "br.gov.bcb.pix") + f("25", "pix.example/qr/v2/1")) + f("52", "0000") + f("53", "986") +
                f("54", "45.00") + f("58", "BR") + f("59", "Banca") + f("60", "Natal") + f("62", f("05", "***")) + "6304"
            return body + BrCode.crc16(body)
        }
    }
}
