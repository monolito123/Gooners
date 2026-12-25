package br.com.gooners.pay.core

import br.com.gooners.pay.core.api.ApiException
import br.com.gooners.pay.core.api.Clock
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.Session
import br.com.gooners.pay.core.api.SuitabilityAnswers
import br.com.gooners.pay.core.invest.Investments
import br.com.gooners.pay.core.invest.Investments.Standing
import br.com.gooners.pay.core.wording.Wording
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.async
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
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
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicLong

/** Buying and selling at B3 from the owner's phone (docs/05 §2.9): one order, whatever happens to its answer. */
class InvestmentsTest {
    private val server = MockWebServer()
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    /** Every request as "METHOD /path?query", with its Idempotency-Key and body. */
    private val seen = CopyOnWriteArrayList<Triple<String, String?, String>>()
    private val answers = ConcurrentHashMap<String, () -> MockResponse>()
    /** The merchant's orders as the platform lists them. */
    private val orders = CopyOnWriteArrayList<String>()
    private val time = AtomicLong(1_000)
    private val fingers = AtomicInteger()
    private val i = Investments(scope, everyMillis = 20, clock = Clock { time.get() })
    private lateinit var a: GoonersPayApi.Authed

    private fun ok(body: String) = MockResponse.Builder().code(200).body(body).build()
    private fun refused(status: Int, code: String, detail: String = "") =
        MockResponse.Builder().code(status).body("""{"title":"x","status":$status,"code":"$code","detail":"$detail"}""").build()
    private fun lost() = MockResponse.Builder().onResponseStart(SocketEffect.CloseSocket()).build()

    private fun order(id: String, status: String = "executed", side: String = "buy", quantity: Int = 150, more: String = "") =
        """{"id":"$id","ticker":"PETR4","side":"$side","quantity":$quantity,"total":577674,"status":"$status","settles_on":"2026-12-29"$more}"""

    @Before
    fun start() {
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val path = "${request.method} ${request.url.encodedPath}"
                seen += Triple(path + request.url.encodedQuery?.let { "?$it" }.orEmpty(), request.headers["Idempotency-Key"], request.body?.utf8().orEmpty())
                answers[path]?.let { return it() }
                return when {
                    path == "GET /v1/investments/positions" -> ok("""{"positions":[],"orders":[${orders.joinToString(",")}],"available":true}""")
                    path == "GET /v1/investments/profile" -> refused(404, "investor_profile_missing")
                    path.startsWith("GET /v1/investments/quotes/") -> ok(quote())
                    path == "POST /v1/investments/orders" -> order("inv_1").let { orders.add(0, it); ok(it) }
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

    private fun quote(last: String = "38.50", open: Boolean = true) =
        """{"ticker":"PETR4","name":"PETROBRAS PN","kind":"share","lot":100,"last":"$last","at":"2026-12-23T17:32:00Z","market_open":$open,
            "estimate":{"side":"buy","quantity":150,"gross":577500,"fees":174,"total":577674,"set_aside":589224,"settles_on":"2026-12-29"}}"""

    private fun asked(line: String) = seen.filter { it.first == line }
    /** The orders asked for, by their keys: a request the network drops is sent again with its own. */
    private fun placed() = asked("POST /v1/investments/orders").map { checkNotNull(it.second) }.distinct()
    private suspend fun until(what: () -> Boolean) = withTimeout(PATIENCE) { while (!what()) delay(5) }
    private suspend fun quoted() = i.quote(a, "buy", " petr4f", "150")
    private suspend fun confirm() = i.confirm(a) { fingers.incrementAndGet() }

    /** Runs what should fail, and returns how. */
    private suspend fun failure(block: suspend () -> Unit): Throwable = checkNotNull(runCatching { block() }.exceptionOrNull()) { "it did not fail" }

    @Test
    fun codesAndQuantitiesAsPeopleTypeThem() {
        val codes = mapOf("petr4 " to "PETR4", "PETR4F" to "PETR4", "b3sa3" to "B3SA3", "M1TA34" to "M1TA34", "KLBN11F" to "KLBN11", "BOVA11" to "BOVA11")
        codes.forEach { (typed, code) -> assertEquals(typed, code, Investments.ticker(typed)) }
        listOf("", "PETR", "PETR4 VALE3", "../PETR4", "PETROBRAS", "PETR4?x", "PÉTR4").forEach { assertNull(it, Investments.ticker(it)) }
        mapOf("150" to 150L, " 1 " to 1L, "1.000" to 1_000L, "1.000.000" to 1_000_000L).forEach { (typed, n) -> assertEquals(typed, n, Investments.quantity(typed)) }
        listOf("", "0", "-1", "1,5", "1.5", "10.00", "1.000.001", "99999999999999999999", "dez").forEach { assertNull(it, Investments.quantity(it)) }
    }

    @Test
    fun thePriceFirstThenTheFingerThenTheOrder() = runBlocking {
        orders += order("inv_0")
        quoted()
        val d = checkNotNull(i.state.value.draft)
        assertEquals("PETR4", d.quote.ticker)
        assertEquals(577_674L, d.estimate.total)
        assertEquals(Standing.PRICED, d.standing)
        assertEquals(1, asked("GET /v1/investments/quotes/PETR4?side=buy&quantity=150").size)
        assertTrue(asked("POST /v1/investments/orders").isEmpty())
        confirm()
        val sent = asked("POST /v1/investments/orders").single()
        assertEquals("""{"ticker":"PETR4","side":"buy","quantity":150}""", sent.third)
        assertEquals(d.key, sent.second)
        assertEquals(1, fingers.get())
        assertNull(i.state.value.draft)
        assertEquals("inv_1", i.state.value.result?.id)
        assertEquals(listOf("inv_1", "inv_0"), i.state.value.portfolio?.orders?.map { it.id })
        quoted() // what became of the last one makes room for the next
        assertNull(i.state.value.result)
        assertNotEquals(d.key, i.state.value.draft?.key)
        i.dismiss()
        assertNull(i.state.value.draft)
    }

    @Test
    fun whatNobodyCanMeanIsNotAskedFor() = runBlocking {
        assertEquals(Wording.NOT_A_TICKER, failure { i.quote(a, "buy", "PETROBRAS", "150") }.message)
        assertEquals(Wording.NOT_A_QUANTITY, failure { i.quote(a, "buy", "PETR4", "1,5") }.message)
        assertTrue(seen.isEmpty())
    }

    @Test
    fun withoutTheFingerNothingIsSent() = runBlocking {
        quoted()
        assertEquals("cancelled", failure { i.confirm(a) { error("cancelled") } }.message)
        assertTrue(asked("POST /v1/investments/orders").isEmpty())
        assertEquals(Standing.PRICED, i.state.value.draft?.standing)
    }

    /** A price seen some minutes ago is not one to order at: the owner sees the new one first. */
    @Test
    fun anOldPriceIsAskedForAgain() = runBlocking {
        quoted()
        val old = i.state.value.draft
        time.addAndGet(Investments.FRESH_SECONDS + 1)
        answers["GET /v1/investments/quotes/PETR4"] = { ok(quote("39.10")) }
        confirm()
        val d = checkNotNull(i.state.value.draft)
        assertEquals(Standing.RENEWED, d.standing)
        assertEquals("39.10", d.quote.last)
        assertNotEquals(old?.key, d.key)
        assertEquals(0, fingers.get())
        assertTrue(asked("POST /v1/investments/orders").isEmpty())
        confirm()
        assertEquals("inv_1", i.state.value.result?.id)
    }

    /** The order went in and the answer never came: the phone finds it among the orders, and says so. */
    @Test
    fun aLostAnswerIsLookedFor() = runBlocking {
        orders += order("inv_0") // the same order, made last week
        quoted()
        answers["POST /v1/investments/orders"] = { lost() }
        assertTrue(failure { confirm() } is IOException)
        assertEquals(Standing.UNANSWERED, i.state.value.draft?.standing)
        val looked = asked("GET /v1/investments/positions").size
        until { asked("GET /v1/investments/positions").size >= looked + 2 }
        assertEquals("last week's is another", Standing.UNANSWERED, i.state.value.draft?.standing)
        orders.add(0, order("inv_9", quantity = 120, side = "sell")) // nor are these, placed from the console meanwhile
        orders.add(0, order("inv_8", quantity = 10))
        delay(60)
        assertNull(i.state.value.result)
        orders.add(0, order("inv_1", status = "processing"))
        until { i.state.value.result != null }
        assertEquals("inv_1", i.state.value.result?.id)
        assertNull(i.state.value.draft)
        orders[0] = order("inv_1", quantity = 100, more = ""","partial":true""") // and what became of it
        until { i.state.value.result?.status == "executed" }
        assertTrue(i.state.value.result!!.partial)
        delay(60)
        val done = asked("GET /v1/investments/positions").size
        delay(100)
        assertEquals("nothing is waited for any more", done, asked("GET /v1/investments/positions").size)
    }

    /** Confirmed again, it is the same request: the platform carries it out once. */
    @Test
    fun askedForAgainItIsTheSameOrder() = runBlocking {
        quoted()
        answers["POST /v1/investments/orders"] = { lost() }
        failure { confirm() }
        answers["POST /v1/investments/orders"] = { refused(409, "idempotency_in_progress") }
        assertTrue((failure { confirm() } as ApiException).inProgress)
        assertEquals(Standing.UNANSWERED, i.state.value.draft?.standing)
        answers["POST /v1/investments/orders"] = { refused(503, "upstream_unavailable") } // this says nothing of the first
        failure { confirm() }
        assertEquals(Standing.UNANSWERED, i.state.value.draft?.standing)
        time.addAndGet(60)
        answers.remove("POST /v1/investments/orders")
        confirm()
        assertEquals(1, placed().size)
        assertEquals("inv_1", i.state.value.result?.id)
    }

    /** What is not among the orders two minutes later never arrived: nothing was done, and the price is old. */
    @Test
    fun anOrderThatNeverArrived() = runBlocking {
        quoted()
        answers["POST /v1/investments/orders"] = { lost() }
        failure { confirm() }
        time.addAndGet(Investments.ARRIVES_SECONDS + 1)
        until { i.state.value.draft?.standing == Standing.NOT_RECEIVED }
        answers.remove("POST /v1/investments/orders")
        confirm()
        assertEquals(Standing.RENEWED, i.state.value.draft?.standing)
        assertEquals(1, placed().size)
        confirm()
        assertEquals("inv_1", i.state.value.result?.id)
        assertEquals("a new price is a new order", 2, placed().size)
    }

    @Test
    fun aRefusalEndsTheRequest() = runBlocking {
        quoted()
        val first = i.state.value.draft
        answers["POST /v1/investments/orders"] = { refused(422, "insufficient_funds", "insufficient funds: about R$ 5.892,24 needed, R$ 10,00 available") }
        assertEquals(422, (failure { confirm() } as ApiException).status)
        assertEquals(Standing.PRICED, i.state.value.draft?.standing)
        assertNotEquals("with the same key the platform would only repeat itself", first?.key, i.state.value.draft?.key)
        answers["POST /v1/investments/orders"] = { refused(503, "upstream_unavailable") } // no price: the broker was not asked
        failure { confirm() }
        assertEquals(Standing.PRICED, i.state.value.draft?.standing)
        answers["POST /v1/investments/orders"] = { MockResponse.Builder().code(502).body("bad gateway").build() } // nobody knows
        failure { confirm() }
        assertEquals(Standing.UNANSWERED, i.state.value.draft?.standing)
        // Nor does an answer nobody can read say that nothing was done.
        i.dismiss()
        quoted()
        answers["POST /v1/investments/orders"] = { ok("{}") }
        assertTrue(failure { confirm() } is IOException)
        assertEquals(Standing.UNANSWERED, i.state.value.draft?.standing)
    }

    /** Two taps on "Comprar" are one order, and the second does not bring the card back. */
    @Test
    fun twoTapsAreOneOrder() = runBlocking {
        quoted()
        val first = scope.async { confirm() }
        val second = scope.async { runCatching { confirm() } }
        first.await()
        second.await()
        assertEquals(1, placed().size)
        assertEquals("inv_1", i.state.value.result?.id)
        assertNull(i.state.value.draft)
    }

    @Test
    fun theQuestionsComeFirst() = runBlocking {
        i.refresh(a)
        assertTrue(i.state.value.questions)
        assertNull(i.state.value.profile)
        answers["PUT /v1/investments/profile"] = { ok("""{"merchant_id":"mer_1","profile":"conservador","answers":{"horizon":2,"tolerance":0,"experience":1},"updated_at":"2026-12-23T12:00:00Z"}""") }
        i.answer(a, SuitabilityAnswers(2, 0, 1))
        assertEquals("""{"answers":{"horizon":2,"tolerance":0,"experience":1}}""", asked("PUT /v1/investments/profile").single().third)
        assertFalse(i.state.value.questions)
        assertFalse(i.state.value.profile!!.buys)
        i.review(true)
        assertTrue(i.state.value.questions)
        answers["GET /v1/investments/profile"] = { ok("""{"merchant_id":"mer_1","profile":"moderado","answers":{"horizon":1,"tolerance":1,"experience":1},"updated_at":"2026-12-23T12:00:00Z"}""") }
        i.refresh(a)
        assertTrue("somebody is answering them", i.state.value.questions)
        assertTrue(i.state.value.profile!!.buys)
        i.review(false)
        assertFalse(i.state.value.questions)
        answers["GET /v1/investments/profile"] = { lost() } // what does not answer stays as it was
        answers["GET /v1/investments/positions"] = { lost() }
        i.refresh(a)
        assertEquals("moderado", i.state.value.profile?.profile)
        assertEquals(emptyList<Any>(), i.state.value.portfolio?.orders)
        i.forget()
        assertEquals(Investments.State(), i.state.value)
    }

    /** Looking at the orders never asks for the finger: once the session is over, it waits for one. */
    @Test
    fun lookingNeverAsksForTheFinger() = runBlocking {
        orders += order("inv_0", status = "processing")
        i.refresh(a)
        until { asked("GET /v1/investments/positions").size >= 3 }
        time.addAndGet(200_000) // the session ran out
        delay(60)
        val looked = asked("GET /v1/investments/positions").size
        delay(100)
        assertEquals(looked, asked("GET /v1/investments/positions").size)
        assertTrue(asked("POST /v1/auth/nostr").isEmpty())
    }
}
