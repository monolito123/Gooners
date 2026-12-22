package br.com.gooners.pay.core

import br.com.gooners.pay.core.api.ApiException
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.Session
import br.com.gooners.pay.core.checkout.CheckoutController
import br.com.gooners.pay.core.checkout.CheckoutState
import br.com.gooners.pay.core.checkout.CryptoChoice
import br.com.gooners.pay.core.checkout.InMemorySales
import br.com.gooners.pay.core.checkout.OpenSale
import br.com.gooners.pay.core.checkout.PayMethod
import br.com.gooners.pay.core.journal.Journal
import br.com.gooners.pay.core.journal.MemoryJournalStore
import br.com.gooners.pay.core.pix.BrCode
import br.com.gooners.pay.core.sandbox.SandboxCardReader
import br.com.gooners.pay.core.wording.Wording
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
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
    private fun again(api: GoonersPayApi, expiresIn: Long = 3600): GoonersPayApi.Authed {
        this.api = api
        return api.Authed({ logins.incrementAndGet(); error("the finger was not given") }, SoftwareSigner(), Session("tok", "DPoP", expiresIn, "mer_1", "dev_1", "T0000001", "acc_1"))
    }

    private val journal = Journal(store, "aa".repeat(32), "bb".repeat(32), "1")
    /** The results the journal has, in order. */
    private fun results(): List<String> = store.read()?.let { Json.parseToJsonElement(it).jsonObject["entries"]!!.jsonArray }.orEmpty()
        .map { Json.parseToJsonElement(it.jsonObject["event"]!!.jsonObject["content"]!!.jsonPrimitive.content).jsonObject }
        .filter { it["type"]!!.jsonPrimitive.content == "auth_result" }.map { it["result"]!!.jsonPrimitive.content }

    private fun phone(authed: () -> GoonersPayApi.Authed, unanswered: Long = 60_000): CheckoutController {
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
        scopes += scope
        return CheckoutController(authed, { SandboxCardReader(ByteArray(32)) }, { "000007" }, scope, pixPollMillis = 20,
            journal = { journal }, cryptoOffer = { CryptoChoice() }, autoReturnMillis = 60_000, sales = memory, unansweredMillis = unanswered)
    }

    private fun CheckoutController.sell(method: PayMethod, installments: Int = 1) {
        listOf(4, 5, 0, 0).forEach(::digit)
        charge()
        choose(method, installments)
    }

    private suspend inline fun <reified S : CheckoutState> CheckoutController.reaches(): S = withTimeout(5_000) { state.first { it is S } } as S
    private suspend fun CheckoutController.ended(): OpenSale = withTimeout(5_000) { openSales.list.first { l -> l.any { it.end != null } } }.single()
    private suspend fun until(what: () -> Boolean) = withTimeout(5_000) { while (!what()) delay(5) }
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
        withTimeout(5_000) { c.state.first { it == CheckoutState.Checking(Money(4_500), unanswered = true) } }
        c.nextSale()
        assertEquals(CheckoutState.Entering(Money.zero(), PayMethod.CREDIT), c.state.value)
        val open = c.openSales.list.value.single()
        assertTrue(open.showsOnKeypad)
        assertTrue(open.words, open.words.startsWith("Ainda sem resposta."))
        assertTrue(results().isEmpty()) // nothing is known, so nothing is written

        // The connection is back: the sale had passed. Its result waits for the cashier.
        payment = intent("captured", ""","receipt":{"claim_url":"https://r.example/c#k=1"}""")
        answers.remove("GET $PAYMENT")
        val found = c.ended()
        assertEquals("A venda foi aprovada.", found.words)
        c.digit(7)
        assertEquals(Money(7), (c.state.value as CheckoutState.Entering).amount)
        c.see(found)
        val shown = c.state.value as CheckoutState.Approved
        assertEquals("https://r.example/c#k=1", shown.claimUrl)
        assertNull(shown.returnsInMillis)
        assertTrue(c.openSales.list.value.isEmpty())
        assertEquals(listOf("approved"), results())
        c.cancelSale() // and can still be taken back
        assertEquals(Wording.CANCELLED, c.reaches<CheckoutState.Cancelled>().message)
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
        third.see(third.openSales.list.value.single())
        assertEquals("[]", memory.text)

        // Text nobody can read, or a payment this merchant does not have, stops nothing.
        memory.text = "{broken"
        assertTrue(phone({ a }).openSales.list.value.isEmpty())
        memory.text = written.replace("pi_1", "pi_other")
        val none = phone({ a })
        withTimeout(5_000) { none.openSales.list.first { it.isEmpty() } }
        assertEquals("[]", memory.text)
    }

    @Test
    fun aQrCodeOutlastsTheConnection() = runBlocking {
        val a = authed()
        val c = phone({ a })
        answers["GET $PAYMENT"] = { lost() }
        c.sell(PayMethod.PIX)
        withTimeout(5_000) { c.state.first { it is CheckoutState.PixQr && it.offline } }
        answers["GET $PAYMENT"] = { refused(503, "upstream_unavailable") }
        delay(100)
        assertTrue((c.state.value as CheckoutState.PixQr).offline)
        answers.remove("GET $PAYMENT")
        withTimeout(5_000) { c.state.first { it is CheckoutState.PixQr && !it.offline } }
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
        withTimeout(5_000) { c.openSales.list.first { it.isEmpty() } }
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
        withTimeout(5_000) { c.openSales.list.first { it.isEmpty() } }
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
        withTimeout(5_000) { c.state.first { it == CheckoutState.Arriving(Money(4_500), "confirming", offline = true) } }
        answers.remove("GET $PAYMENT")
        payment = sent("processing", "selling")
        withTimeout(5_000) { c.state.first { it == CheckoutState.Arriving(Money(4_500), "selling") } }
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
        val open = withTimeout(5_000) { c.openSales.list.first { l -> l.any { it.showsOnKeypad && it.givenUp } } }.single()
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
        withTimeout(5_000) { c.openSales.list.first { it.isEmpty() } }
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
        withTimeout(5_000) { c.openSales.list.first { it.isEmpty() } }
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
        withTimeout(5_000) { c.state.first { it is CheckoutState.Checking && it.unanswered } }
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
        withTimeout(5_000) { state.first { it is CheckoutState.Cancelled } } as CheckoutState.Cancelled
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
        assertEquals(CheckoutState.Cancelled(Money(4_500), true, Wording.RETURNED_CARD), c.undo())
        assertEquals(1, asked("POST /v1/refunds"))

        c.nextSale()
        c.sold(PayMethod.CREDIT)
        answers["POST $PAYMENT/cancel"] = { refused(409, "conflict", "conflict: a chargeback already returns this money to the customer") }
        val kept = c.undo()
        assertTrue(!kept.done && kept.message.startsWith("Esta venda não pode ser cancelada pelo app."))
        // The cancellation had gone through, and only its answer was lost.
        payment = intent("canceled")
        assertEquals(CheckoutState.Cancelled(Money(4_500), true, Wording.CANCELLED), c.undo())
        assertEquals(1, asked("POST /v1/refunds"))
    }

    /** A payout asked twice because its answer was lost goes once. */
    @Test
    fun aRepeatedPayoutIsTheSameRequest() = runBlocking {
        val a = authed()
        answers["POST /v1/payouts"] = { lost() }
        repeat(2) { runCatching { a.payout("pq_1") } }
        answers["POST /v1/payouts"] = { refused(401, "unauthorized") } // about the session, not the payout
        assertEquals("the finger was not given", runCatching { a.payout("pq_1") }.exceptionOrNull()!!.message)
        answers["POST /v1/payouts"] = { refused(409, "conflict", "conflict: quote not found or already used") }
        val b = again(api)
        assertEquals(409, (runCatching { b.payout("pq_1") }.exceptionOrNull() as ApiException).status)
        val keys = seen.filter { it.first == "POST /v1/payouts" }.map { it.second }
        assertEquals(1, keys.dropLast(1).toSet().size)
        assertFalse(keys.last() in keys.dropLast(1))
    }

    private companion object {
        const val PAYMENT = "/v1/payment-intents/pi_1"
        fun pixCode(): String {
            fun f(id: String, value: String) = id + value.length.toString().padStart(2, '0') + value
            val body = f("00", "01") + f("01", "12") + f("26", f("00", "br.gov.bcb.pix") + f("25", "pix.example/qr/v2/1")) + f("52", "0000") + f("53", "986") +
                f("54", "45.00") + f("58", "BR") + f("59", "Banca") + f("60", "Natal") + f("62", f("05", "***")) + "6304"
            return body + BrCode.crc16(body)
        }
    }
}
