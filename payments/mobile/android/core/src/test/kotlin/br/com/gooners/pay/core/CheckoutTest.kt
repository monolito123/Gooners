package br.com.gooners.pay.core

import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.IntegrityTokens
import br.com.gooners.pay.core.api.Session
import br.com.gooners.pay.core.api.requestHash
import br.com.gooners.pay.core.checkout.CheckoutController
import br.com.gooners.pay.core.checkout.CheckoutState
import br.com.gooners.pay.core.checkout.CryptoChoice
import br.com.gooners.pay.core.checkout.InMemoryMethods
import br.com.gooners.pay.core.checkout.PayMethod
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.mpoc.Dukpt
import br.com.gooners.pay.core.mpoc.MpocCardReader
import br.com.gooners.pay.core.mpoc.MpocRequest
import br.com.gooners.pay.core.mpoc.MpocResult
import br.com.gooners.pay.core.mpoc.MpocSdk
import br.com.gooners.pay.core.sandbox.CardReadException
import br.com.gooners.pay.core.sandbox.CardReader
import br.com.gooners.pay.core.sandbox.SandboxCardReader
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import okhttp3.OkHttpClient
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.time.Instant
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.atomic.AtomicBoolean

/** The two-tap checkout of docs/06 §5, against a scripted platform. */
class CheckoutTest {
    @Test fun localTimeAlwaysHasSeconds() {
        // On the minute, OffsetDateTime.toString() would write "2026-11-07T22:03Z": not RFC 3339.
        assertEquals("2026-11-07T22:03:00Z", CheckoutController.localTime(Instant.parse("2026-11-07T22:03:00Z")))
        assertEquals("2026-11-07T22:03:07Z", CheckoutController.localTime(Instant.parse("2026-11-07T22:03:07.912Z")))
        assertEquals("2026-01-01T00:00:00Z", CheckoutController.localTime(Instant.parse("2026-01-01T00:00:00Z")))
    }

    private val server = MockWebServer()
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    private val seen = CopyOnWriteArrayList<String>()
    @Volatile private var cancelFails = false
    @Volatile private var paidStatus = "captured"
    /** Each card authorization's body and Play-Integrity-Token header. */
    private val authorizations = CopyOnWriteArrayList<Pair<String, String?>>()

    @After
    fun stop() {
        scope.cancel()
        server.close()
    }

    private fun intent(status: String, extra: String = "") =
        """{"id":"pi_1","status":"$status","amount":12990,"merchant_id":"mer_1","channel":"crypto"$extra}"""

    private fun platform(integrity: IntegrityTokens? = null): GoonersPayApi.Authed {
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val line = "${request.method} ${request.url.encodedPath}"
                seen += line + " " + request.body?.utf8().orEmpty()
                if (line == "POST /v1/terminal/authorizations") authorizations += request.body?.utf8().orEmpty() to request.headers["Play-Integrity-Token"]
                val body = when (line) {
                    "POST /v1/payment-intents" -> intent("requires_payment_method")
                    "POST /v1/payment-intents/pi_1/confirm" -> intent("requires_action",
                        ""","next_action":{"type":"crypto_transfer","asset":"USDT","network":"tron","address":"TQ1","amount":"24.054000","uri":"tron:TQ1?amount=24.054","expires_at":"2026-10-31T12:15:00Z"}""")
                    "GET /v1/payment-intents/pi_1" -> intent(paidStatus, ""","receipt":{"claim_url":"https://r.example/c#k=1"}""")
                    "POST /v1/terminal/authorizations" ->
                        """{"status":"approved","payment_intent_id":"pi_1","card":{"brand":"visa","last4":"1111"},"settlement":{"mode":"instant","net_available":12576}}"""
                    "POST /v1/payment-intents/pi_1/cancel" -> if (cancelFails) return MockResponse.Builder().code(503).body("{}").build() else intent("canceled")
                    else -> return MockResponse.Builder().code(404).body("{}").build()
                }
                return MockResponse.Builder().code(200).body(body).build()
            }
        }
        server.start()
        val api = GoonersPayApi(server.url("/").toString(), OkHttpClient())
        val session = Session("tok", "DPoP", 3600, "mer_1", "dev_1", "T0000001", "acc_1")
        return api.Authed({ NostrKeys.generate() }, SoftwareSigner(), session, integrity = integrity)
    }

    private fun controller(
        authed: () -> GoonersPayApi.Authed, memory: InMemoryMethods = InMemoryMethods(), crypto: CryptoChoice? = CryptoChoice(),
        reader: () -> CardReader = { SandboxCardReader(ByteArray(32)) },
    ) = CheckoutController(authed, reader, { "000001" }, scope, pixPollMillis = 20,
        memory = memory, cryptoOffer = { crypto }, autoReturnMillis = 300)

    @Test
    fun theLastMethodComesFirst() {
        val memory = InMemoryMethods()
        val c = controller({ error("offline") }, memory, crypto = null)
        assertEquals(listOf(PayMethod.CREDIT, PayMethod.DEBIT, PayMethod.PIX), c.methods())
        assertNull((c.state.value as CheckoutState.Entering).repeat)
        listOf(5, 0, 0).forEach(c::digit)
        c.charge()
        c.choose(PayMethod.PIX)
        assertEquals(PayMethod.PIX, memory.last)
        c.nextSale()
        assertEquals(CheckoutState.Entering(Money.zero(), PayMethod.PIX), c.state.value)
        assertEquals(listOf(PayMethod.PIX, PayMethod.CREDIT, PayMethod.DEBIT), c.methods())
        // Crypto appears only where the merchant takes it, and a remembered method that went away is dropped.
        memory.last = PayMethod.CRYPTO
        assertEquals(listOf(PayMethod.CREDIT, PayMethod.DEBIT, PayMethod.PIX), c.methods())
        assertEquals(listOf(PayMethod.CRYPTO, PayMethod.CREDIT, PayMethod.DEBIT, PayMethod.PIX), controller({ error("offline") }, memory).methods())
        // Quick amounts replace what was typed.
        c.nextSale()
        c.set(Money(5_000))
        assertEquals(Money(5_000), (c.state.value as CheckoutState.Entering).amount)
    }

    @Test
    fun aCryptoSaleReturnsToTheKeypadAndCanBeCancelled() = runBlocking {
        val authed = platform()
        val c = controller({ authed })
        listOf(1, 2, 9, 9, 0).forEach(c::digit)
        c.charge()
        assertEquals(PayMethod.CRYPTO, (c.state.value as CheckoutState.ChoosingMethod).methods.last())
        c.choose(PayMethod.CRYPTO)
        val qr = withTimeout(5_000) { c.state.first { it is CheckoutState.CryptoQr } } as CheckoutState.CryptoQr
        assertEquals("24.054000", qr.units)
        assertEquals("tron:TQ1?amount=24.054", qr.uri)
        val paid = withTimeout(5_000) { c.state.first { it is CheckoutState.Approved } } as CheckoutState.Approved
        assertEquals(300L, paid.returnsInMillis)
        assertEquals(PayMethod.CRYPTO, paid.paidWith)
        assertEquals("USDT (Tron)", paid.method)
        // Nobody touches the phone: the keypad is back, ready to repeat the method with a long press.
        val back = withTimeout(5_000) { c.state.first { it is CheckoutState.Entering } } as CheckoutState.Entering
        assertEquals(PayMethod.CRYPTO, back.repeat)

        // One tap: a long press on Cobrar repeats crypto.
        listOf(1, 2, 9, 9, 0).forEach(c::digit)
        c.repeatLast()
        val again = withTimeout(5_000) { c.state.first { it is CheckoutState.Approved } } as CheckoutState.Approved
        c.stay() // the cashier is about to cancel: the result stays on screen
        delay(500)
        assertEquals(again.copy(returnsInMillis = null), c.state.value)
        // Crypto goes back only to an address the customer gives: the app says how, and asks nothing of the API.
        c.cancelSale()
        assertEquals(CheckoutState.Cancelled(again.amount, false, CheckoutController.CRYPTO_RETURN), c.state.value)
        assertTrue(seen.toString(), seen.none { it.startsWith("POST /v1/refunds") || it.endsWith("/cancel") })
    }

    @Test
    fun aCryptoPaymentUnderReviewIsNeitherApprovedNorDeclined() = runBlocking {
        paidStatus = "processing" // the platform holds it while compliance checks the sender
        val authed = platform()
        val c = controller({ authed })
        listOf(8, 0, 0, 0).forEach(c::digit)
        c.charge()
        c.choose(PayMethod.CRYPTO)
        val review = withTimeout(5_000) { c.state.first { it is CheckoutState.Reviewing } } as CheckoutState.Reviewing
        assertEquals(CheckoutState.Reviewing(Money(8_000), CheckoutController.CRYPTO_REVIEW), review)
        delay(200) // the checkout stops polling and stays put until the cashier moves on
        assertEquals(review, c.state.value)
        c.nextSale()
        assertEquals(CheckoutState.Entering(Money.zero(), PayMethod.CRYPTO), c.state.value)
    }

    @Test
    fun aCardSaleIsCancelledAndAFailedCancellationIsOfferedAgain() = runBlocking {
        val authed = platform()
        val c = controller({ authed })
        listOf(1, 2, 9, 9, 0).forEach(c::digit)
        c.charge()
        c.choose(PayMethod.CREDIT, installments = 3)
        val paid = withTimeout(5_000) { c.state.first { it is CheckoutState.Approved } } as CheckoutState.Approved
        assertEquals("Visa •••• 1111 · 3×", paid.method)
        assertEquals(PayMethod.CREDIT, paid.paidWith)
        assertTrue(seen.toString(), seen.any { it.startsWith("POST /v1/payment-intents ") && "\"installments\":{\"count\":3,\"type\":\"merchant\"}" in it })
        c.stay()
        cancelFails = true
        c.cancelSale()
        val failed = withTimeout(5_000) { c.state.first { it is CheckoutState.Cancelled } } as CheckoutState.Cancelled
        assertTrue(!failed.done && failed.sale == paid.copy(returnsInMillis = null))
        cancelFails = false
        c.cancelSale() // "Tentar de novo"
        val done = withTimeout(5_000) { c.state.first { it is CheckoutState.Cancelled && it.done } } as CheckoutState.Cancelled
        assertEquals("Venda cancelada. O cliente não será cobrado.", done.message)
        assertTrue(seen.toString(), seen.count { it.startsWith("POST /v1/payment-intents/pi_1/cancel") } == 2)
    }

    @Test
    fun aCardTheReaderCouldNotReadEndsWithTheReadersSentenceAndCancelsTheIntent() = runBlocking {
        val authed = platform()
        val sdk = object : MpocSdk {
            override val readerName = "SDK de teste"
            override val format = Dukpt.FORMAT_TDES
            override suspend fun readCard(request: MpocRequest) = MpocResult.Failed(MpocResult.Reason.TIMED_OUT)
        }
        val c = controller({ authed }, reader = { MpocCardReader(sdk) })
        listOf(1, 2, 9, 9, 0).forEach(c::digit)
        c.charge()
        c.choose(PayMethod.CREDIT)
        val declined = withTimeout(5_000) { c.state.first { it is CheckoutState.Declined } } as CheckoutState.Declined
        assertEquals(MpocResult.Reason.TIMED_OUT.message, declined.message)
        // Nothing was sent for authorization, so the app cancels the intent itself.
        withTimeout(5_000) { while (seen.none { it.startsWith("POST /v1/payment-intents/pi_1/cancel") }) delay(10) }
        assertTrue(authorizations.isEmpty())

        // A phone without a reader says so, rather than blaming the connection.
        val none = controller({ authed }, reader = { throw CardReadException("Nenhum leitor de cartão disponível neste aparelho. Use Pix.") })
        listOf(5, 0, 0).forEach(none::digit)
        none.charge()
        none.choose(PayMethod.DEBIT)
        val noReader = withTimeout(5_000) { none.state.first { it is CheckoutState.Declined } } as CheckoutState.Declined
        assertEquals("Nenhum leitor de cartão disponível neste aparelho. Use Pix.", noReader.message)
    }

    @Test
    fun aCardSaleCarriesAPlayIntegrityTokenRequestedOverItsExactBody() = runBlocking {
        // The platform's RequestHash: SHA-256 in lowercase hex (internal/attest/playintegrity.go).
        assertEquals("ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", requestHash("abc"))
        val asked = CopyOnWriteArrayList<String>()
        val give = AtomicBoolean(true)
        val authed = platform(IntegrityTokens { hash -> asked += hash; if (give.get()) "token-for-$hash" else null })
        val c = controller({ authed })
        listOf(1, 2, 9, 9, 0).forEach(c::digit)
        c.charge()
        c.choose(PayMethod.DEBIT)
        withTimeout(5_000) { c.state.first { it is CheckoutState.Approved } }
        val (body, header) = authorizations.single()
        assertEquals(requestHash(body), asked.single())
        assertEquals("token-for-${requestHash(body)}", header)

        // Play has no token to give (no Play services): the sale goes without one, and the
        // platform decides.
        give.set(false)
        c.nextSale()
        listOf(5, 0, 0).forEach(c::digit)
        c.charge()
        c.choose(PayMethod.DEBIT)
        withTimeout(5_000) { c.state.first { it is CheckoutState.Approved } }
        assertEquals(2, authorizations.size)
        assertNull(authorizations[1].second)
    }
}
