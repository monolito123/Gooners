package br.com.gooners.pay.core

import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.IntegrityTokens
import br.com.gooners.pay.core.api.PaymentIntent
import br.com.gooners.pay.core.api.Session
import br.com.gooners.pay.core.api.requestHash
import br.com.gooners.pay.core.checkout.CheckoutController
import br.com.gooners.pay.core.checkout.CheckoutState
import br.com.gooners.pay.core.checkout.CryptoChoice
import br.com.gooners.pay.core.checkout.InMemoryMethods
import br.com.gooners.pay.core.checkout.PayMethod
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.mpoc.Dukpt
import br.com.gooners.pay.core.mpoc.EmulatedMpoc
import br.com.gooners.pay.core.mpoc.MpocCardReader
import br.com.gooners.pay.core.mpoc.MpocRequest
import br.com.gooners.pay.core.mpoc.MpocResult
import br.com.gooners.pay.core.mpoc.MpocSdk
import br.com.gooners.pay.core.mpoc.PinBlock
import br.com.gooners.pay.core.sandbox.CardReadException
import br.com.gooners.pay.core.sandbox.CardReader
import br.com.gooners.pay.core.sandbox.DevFormat
import br.com.gooners.pay.core.sandbox.EmvApplication
import br.com.gooners.pay.core.sandbox.EncryptedCard
import br.com.gooners.pay.core.sandbox.SandboxCardReader
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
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
import java.util.Base64
import java.util.concurrent.ConcurrentLinkedQueue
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
    /** The platform's next answers to card authorizations; an approval once they run out. */
    private val answers = ConcurrentLinkedQueue<String>()
    /** What the phone keeps of its own sales (Records). */
    private val taken = CopyOnWriteArrayList<PaymentIntent>()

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
                    "POST /v1/terminal/authorizations" -> answers.poll() ?:
                        """{"status":"approved","payment_intent_id":"pi_1","card":{"brand":"visa","last4":"1111"},"receipt":{"nostr_event_id":"ab","claim_qr":"https://r.example/c#k=2"},"settlement":{"mode":"instant","net_available":12576}}"""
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
        memory = memory, cryptoOffer = { crypto }, autoReturnMillis = 300, seen = { taken += it })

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
        val qr = withTimeout(PATIENCE) { c.state.first { it is CheckoutState.CryptoQr } } as CheckoutState.CryptoQr
        assertEquals("24.054000", qr.units)
        assertEquals("tron:TQ1?amount=24.054", qr.uri)
        val paid = withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Approved } } as CheckoutState.Approved
        assertEquals(300L, paid.returnsInMillis)
        assertEquals(PayMethod.CRYPTO, paid.paidWith)
        assertEquals("USDT (Tron)", paid.method)
        // Nobody touches the phone: the keypad is back, ready to repeat the method with a long press.
        val back = withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Entering } } as CheckoutState.Entering
        assertEquals(PayMethod.CRYPTO, back.repeat)

        // One tap: a long press on Cobrar repeats crypto.
        listOf(1, 2, 9, 9, 0).forEach(c::digit)
        c.repeatLast()
        val again = withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Approved } } as CheckoutState.Approved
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
        val review = withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Reviewing } } as CheckoutState.Reviewing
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
        val paid = withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Approved } } as CheckoutState.Approved
        assertEquals("Visa •••• 1111 · 3×", paid.method)
        assertEquals(PayMethod.CREDIT, paid.paidWith)
        assertTrue(seen.toString(), seen.any { it.startsWith("POST /v1/payment-intents ") && "\"installments\":{\"count\":3,\"type\":\"merchant\"}" in it })
        c.stay()
        cancelFails = true
        c.cancelSale()
        val failed = withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Cancelled } } as CheckoutState.Cancelled
        assertTrue(!failed.done && failed.sale == paid.copy(returnsInMillis = null))
        cancelFails = false
        c.cancelSale() // "Tentar de novo"
        val done = withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Cancelled && it.done } } as CheckoutState.Cancelled
        assertEquals("Venda cancelada. O cliente não será cobrado.", done.message)
        // The phone keeps the sale as it was approved, and then as it is now.
        assertEquals(listOf("captured", "canceled"), taken.map { it.status })
        assertEquals(12_990L, taken[0].amountCaptured)
        assertEquals("credit", taken[0].latestAttempt?.card?.funding)
        assertEquals("https://r.example/c#k=2", taken[0].receipt?.claimUrl)
        assertEquals("ab", taken[0].receipt?.nostrEventId)
        assertTrue(seen.toString(), seen.count { it.startsWith("POST /v1/payment-intents/pi_1/cancel") } == 2)
    }

    @Test
    fun aCardTheReaderCouldNotReadEndsWithTheReadersSentenceAndCancelsTheIntent() = runBlocking {
        val authed = platform()
        val sdk = object : MpocSdk {
            override val product = "test-mpoc/1"
            override val readerName = "SDK de teste"
            override val format = Dukpt.FORMAT_TDES
            override suspend fun readCard(request: MpocRequest) = MpocResult.Failed(MpocResult.Reason.TIMED_OUT)
        }
        val c = controller({ authed }, reader = { MpocCardReader(sdk) })
        listOf(1, 2, 9, 9, 0).forEach(c::digit)
        c.charge()
        c.choose(PayMethod.CREDIT)
        val declined = withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Declined } } as CheckoutState.Declined
        assertEquals(MpocResult.Reason.TIMED_OUT.message, declined.message)
        // Nothing was sent for authorization, so the app cancels the intent itself.
        withTimeout(PATIENCE) { while (seen.none { it.startsWith("POST /v1/payment-intents/pi_1/cancel") }) delay(10) }
        assertTrue(authorizations.isEmpty())

        // A phone without a reader says so, rather than blaming the connection.
        val none = controller({ authed }, reader = { throw CardReadException("Nenhum leitor de cartão disponível neste aparelho. Use Pix.") })
        listOf(5, 0, 0).forEach(none::digit)
        none.charge()
        none.choose(PayMethod.DEBIT)
        val noReader = withTimeout(PATIENCE) { none.state.first { it is CheckoutState.Declined } } as CheckoutState.Declined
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
        withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Approved } }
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
        withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Approved } }
        assertEquals(2, authorizations.size)
        assertNull(authorizations[1].second)
    }
    /** A reader that remembers, for each read, whether it asked for the PIN and what the checkout showed meanwhile. */
    private class Watching(private val inner: CardReader, private val shown: () -> CheckoutState) : CardReader by inner {
        val reads = CopyOnWriteArrayList<Pair<Boolean, CheckoutState>>()
        override suspend fun read(amount: Money, application: EmvApplication, pin: Boolean): EncryptedCard {
            reads += pin to shown()
            return inner.read(amount, application, pin)
        }
    }

    private fun bodies() = authorizations.map { Json.parseToJsonElement(it.first).jsonObject }

    @Test
    fun whenTheBankAsksForThePinTheCustomerTapsAgainAndTypesIt() = runBlocking {
        val authed = platform()
        answers += PIN_REQUIRED
        val bdk = "0123456789ABCDEFFEDCBA9876543210".hexToBytes()
        val mpoc = EmulatedMpoc(bdk)
        lateinit var c: CheckoutController
        val reader = Watching(MpocCardReader(mpoc)) { c.state.value }
        c = controller({ authed }, reader = { reader })
        listOf(2, 5, 0, 6, 5).forEach(c::digit)
        c.charge()
        c.choose(PayMethod.DEBIT)
        val paid = withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Approved } } as CheckoutState.Approved
        assertEquals(PayMethod.DEBIT, paid.paidWith)
        // The first sale ended with pin_required; a second, on its own intent, carried the PIN.
        assertEquals(listOf(false to CheckoutState.WaitingForCard(Money(25_065), mpoc.readerName),
            true to CheckoutState.WaitingForCard(Money(25_065), mpoc.readerName, pin = true)), reader.reads.toList())
        assertEquals(2, seen.count { it.startsWith("POST /v1/payment-intents ") })
        assertTrue(seen.toString(), seen.none { "/cancel" in it }) // the first intent ended on the platform
        val (first, second) = bodies()
        assertNull(first["pin"])
        val pin = second["pin"]!!.jsonObject
        val ksn = second["sred"]!!.jsonObject["ksn"]!!.jsonPrimitive.content
        assertEquals(Dukpt.PIN_FORMAT_TDES, pin["format"]!!.jsonPrimitive.content)
        assertEquals(ksn, pin["ksn"]!!.jsonPrimitive.content)
        val pan = mpoc.panOf(SandboxCardReader.TestCard.VISA_CREDIT)
        assertEquals(Dukpt.encryptPin(bdk, ksn, PinBlock.format0(PinBlock.TEST_PIN, pan)).toHex(),
            Base64.getDecoder().decode(pin["ciphertext"]!!.jsonPrimitive.content).toHex())

        // The bank asks again after the PIN: the checkout stops there, with no third tap.
        c.nextSale()
        authorizations.clear()
        answers += PIN_REQUIRED
        answers += PIN_REQUIRED
        listOf(2, 5, 0, 6, 5).forEach(c::digit)
        c.charge()
        c.choose(PayMethod.CREDIT)
        val declined = withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Declined } } as CheckoutState.Declined
        assertEquals(CheckoutController.PIN_AGAIN, declined.message)
        assertEquals(2, authorizations.size)
    }

    @Test
    fun theSandboxReaderPutsThePinInItsDevelopmentBlob() = runBlocking {
        val authed = platform()
        answers += PIN_REQUIRED
        val sandbox = SandboxCardReader(ByteArray(32)).apply { testPin = "4321" }
        val c = controller({ authed }, reader = { sandbox })
        listOf(2, 5, 0, 6, 5).forEach(c::digit)
        c.charge()
        c.choose(PayMethod.CREDIT)
        withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Approved } }
        val cards = bodies().map {
            val sred = it["sred"]!!.jsonObject
            assertNull(it["pin"])
            DevFormat.decrypt(ByteArray(32), sred["ksn"]!!.jsonPrimitive.content, Base64.getDecoder().decode(sred["ciphertext"]!!.jsonPrimitive.content))
        }
        assertEquals(listOf(null, PinBlock.format0("4321", cards[1].pan).toHex().uppercase()), cards.map { it.pinBlock })
    }

    @Test
    fun aPinTheCardAskedForGoesWithTheFirstTapAndIsNotAskedAgain() = runBlocking {
        val authed = platform()
        answers += PIN_REQUIRED
        val pinBlock = ByteArray(8) { 0x5A }
        val asked = CopyOnWriteArrayList<MpocRequest>()
        val sdk = object : MpocSdk {
            override val product = "test-mpoc/1"
            override val readerName = "SDK de teste"
            override val format = Dukpt.FORMAT_TDES
            override suspend fun readCard(request: MpocRequest) = MpocResult.Read("FFFF9876543210E00001", ByteArray(16), pinBlock).also { asked += request }
        }
        val c = controller({ authed }, reader = { MpocCardReader(sdk) })
        listOf(2, 5, 0, 6, 5).forEach(c::digit)
        c.charge()
        c.choose(PayMethod.DEBIT)
        val declined = withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Declined } } as CheckoutState.Declined
        assertEquals(CheckoutController.PIN_AGAIN, declined.message)
        assertEquals(listOf(false), asked.map { it.pin })
        assertEquals(Base64.getEncoder().encodeToString(pinBlock), bodies().single()["pin"]!!.jsonObject["ciphertext"]!!.jsonPrimitive.content)
    }

    @Test
    fun aPinTheCustomerDidNotTypeCancelsOnlyTheNewIntent() = runBlocking {
        val authed = platform()
        answers += PIN_REQUIRED
        val sdk = object : MpocSdk {
            override val product = "test-mpoc/1"
            override val readerName = "SDK de teste"
            override val format = Dukpt.FORMAT_TDES
            override suspend fun readCard(request: MpocRequest) =
                if (request.pin) MpocResult.Failed(MpocResult.Reason.PIN_CANCELLED) else MpocResult.Read("FFFF9876543210E00001", ByteArray(16))
        }
        val c = controller({ authed }, reader = { MpocCardReader(sdk) })
        listOf(2, 5, 0, 6, 5).forEach(c::digit)
        c.charge()
        c.choose(PayMethod.DEBIT)
        val declined = withTimeout(PATIENCE) { c.state.first { it is CheckoutState.Declined } } as CheckoutState.Declined
        assertEquals(MpocResult.Reason.PIN_CANCELLED.message, declined.message)
        // The first intent ended with pin_required on the platform; the app cancels only the second.
        withTimeout(PATIENCE) { while (seen.none { "/cancel" in it }) delay(10) }
        delay(100)
        assertEquals(1, seen.count { it.startsWith("POST /v1/payment-intents/pi_1/cancel") })
        assertEquals(1, authorizations.size)
    }

    private companion object {
        const val PIN_REQUIRED = """{"status":"pin_required","payment_intent_id":"pi_1","response_code":"65","decline_code":"authentication_required",""" +
            """"customer_message":"Digite a senha do cartão.","card":{"brand":"visa","last4":"1111"}}"""
    }
}
