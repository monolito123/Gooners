package br.com.gooners.pay.core

import br.com.gooners.pay.core.api.ApiException
import br.com.gooners.pay.core.api.Clock
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.PaymentIntent
import br.com.gooners.pay.core.api.Session
import br.com.gooners.pay.core.nostr.CanonicalJson
import br.com.gooners.pay.core.nostr.Event
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.records.OwnSale
import br.com.gooners.pay.core.records.RecordStore
import br.com.gooners.pay.core.records.RecordedDay
import br.com.gooners.pay.core.records.RecordedStatement
import br.com.gooners.pay.core.records.Records
import br.com.gooners.pay.core.statements.Merkle
import br.com.gooners.pay.core.wording.Wording
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.runBlocking
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.jsonObject
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import okhttp3.OkHttpClient
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneId
import java.util.TreeMap
import java.util.concurrent.CopyOnWriteArrayList

/** Files of the phone, as a test keeps them. */
class MemoryRecords : RecordStore {
    val all = TreeMap<String, String>()
    override fun names() = all.keys.toList()
    override fun read(name: String) = all[name]
    override fun write(name: String, text: String) { all[name] = text }
    override fun delete(name: String) { all.remove(name) }
}

/** Past sales and statements on the phone (docs/03 §7.2): read without a connection, and compared with what the phone sold. */
class RecordsTest {
    private val zone = ZoneId.of("America/Sao_Paulo")
    private val server = MockWebServer()
    private val seen = CopyOnWriteArrayList<String>()

    /** The platform's payments, by the UTC moment each was created at, and the statements it has made. */
    private val payments = TreeMap<String, JsonObject>()
    private val statements = TreeMap<String, Pair<Event, Event>>()
    /** Days whose root is out though this shop has no statement. */
    private val quiet = HashSet<String>()
    /** What to do before a request is answered. */
    @Volatile private var before: (String) -> MockResponse? = { null }

    private val files = MemoryRecords()

    /** Thursday, 24 December 2026, 14:00 in Brasília. */
    @Volatile private var now = Instant.parse("2026-12-24T17:00:00Z").epochSecond
    private val clock = Clock { now }
    private val records = Records(files, clock)
    private val platform = NostrKeys(sha256("the platform"))
    private val keys = setOf(platform.publicKeyHex)
    private lateinit var a: GoonersPayApi.Authed

    @Before
    fun start() {
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val q = request.url
                val line = q.encodedPath + q.encodedQuery?.let { "?$it" }.orEmpty()
                seen += line
                before(line)?.let { return it }
                val path = q.encodedPath
                val body = when {
                    path == "/v1/payment-intents" -> {
                        assertEquals(q.queryParameter("from"), q.queryParameter("to"))
                        val day = payments.descendingMap().filterKeys { Instant.parse(it).atZone(zone).toLocalDate().toString() == q.queryParameter("from") }.values
                        val left = q.queryParameter("starting_after")?.let { after -> day.dropWhile { "\"$after\"" !in it.toString() }.drop(1) } ?: day.toList()
                        """{"data":[${left.take(2).joinToString(",")}],"has_more":${left.size > 2}}""" // short pages
                    }
                    path == "/v1/settlements" -> """{"data":[${statements.descendingMap().entries.joinToString(",") { (date, _) -> """{"id":"st_$date","merchant_id":"mer_1","date":"$date","transaction_count":7,"net":7}""" }}],"has_more":false}"""
                    path.startsWith("/v1/settlements/") -> Json.encodeToString(Event.serializer(), statements[path.substringAfter("st_").substringBefore('/')]!!.first)
                    path.startsWith("/v1/transparency/") -> {
                        val date = path.substringAfterLast('/')
                        val root = statements[date]?.second ?: if (date in quiet) root(date, "00".repeat(32)) else return MockResponse.Builder().code(404).body("""{"title":"x","status":404,"code":"not_found"}""").build()
                        """{"date":"$date","tree_size":1,"root":"00","event":${Json.encodeToString(Event.serializer(), root)}}"""
                    }
                    else -> error(line)
                }
                return MockResponse.Builder().code(200).body(body).build()
            }
        }
        server.start()
        a = session(100 * 86_400)
    }

    private fun session(expiresIn: Long) = GoonersPayApi(server.url("/").toString(), OkHttpClient(), clock = clock)
        .Authed({ error("the finger was asked for") }, SoftwareSigner(), Session("tok", "DPoP", expiresIn, "mer_1", "dev_1", "T0000001", "acc_1"))

    @After
    fun stop() = server.close()

    /** A payment the platform has: [at] is UTC. */
    private fun pay(id: String, at: String, amount: Int, status: String = "captured", more: String = "", signed: Boolean = true) {
        payments[at] = Json.parseToJsonElement("""{"id":"$id","status":"$status","amount":$amount,"amount_captured":${if (status in setOf("failed", "requires_action")) 0 else amount},"merchant_id":"mer_1","channel":"card_present",
            "installments":{"count":1,"type":"none"},"created_at":"$at","receipt":${if (signed) """{"nostr_event_id":"${receipt(id)}","claim_url":"https://r.example/c#k=$id"}""" else null},
            "latest_attempt":{"type":"card","card":{"brand":"visa","last4":"1111","funding":"credit"}},"next_action":{"type":"none"}$more}""").jsonObject
    }

    private fun payment(id: String): PaymentIntent = Json { ignoreUnknownKeys = true }.decodeFromJsonElement(PaymentIntent.serializer(), payments.values.first { "\"$id\"" in it.toString() })
    private fun receipt(id: String) = sha256(id).toHex()

    private fun root(date: String, hash: String) = Event(pubkey = platform.publicKeyHex, createdAt = 1, kind = 7715, tags = emptyList(),
        content = """{"date":"$date","root":"$hash","tree_size":1,"v":1}""").signedBy(platform)

    /** The day's statement with these sales, signed and in a public log of its own. */
    private fun state(date: String, vararg sales: Pair<String, Int>, by: NostrKeys = platform) {
        val lines = sales.joinToString(",") { (id, amount) -> """{"receipt_event_id":"${receipt(id)}","amount":$amount,"fee":10,"settles":"standard"}""" }
        val gross = sales.sumOf { it.second }
        val fees = 10 * sales.size
        val body = Json.parseToJsonElement("""{"v":1,"merchant_id":"mer_1","date":"$date","currency":"BRL","lines":[$lines],"receipts_root":"00",
            "totals":{"gross":$gross,"fees":$fees,"refunds":0,"chargebacks":0,"net":${gross - fees}}}""").jsonObject
        val commitment = sha256(CanonicalJson.encode(body)).toHex()
        val salt = "5a".repeat(32)
        val root = root(date, Merkle.leafHash(Merkle.statementLeafData(salt, commitment)).toHex())
        val whole = JsonObject(body + Json.parseToJsonElement("""{"statement_commitment":"$commitment","transparency":{"leaf_salt":"$salt","leaf_index":0,"tree_size":1,"audit_path":[],"root_event_id":"${root.id}"}}""").jsonObject)
        statements[date] = Event(pubkey = by.publicKeyHex, createdAt = 1, kind = 7713, tags = emptyList(), content = CanonicalJson.encode(whole)).signedBy(by) to root
    }

    private fun sync(r: Records = records, with: GoonersPayApi.Authed = a) = runBlocking { r.sync(with, keys) }
    private fun asked(line: String) = seen.count { line in it }
    private fun day(date: String) = records.days.value.find { it.date == date }
    private fun at(utc: String) { now = Instant.parse(utc).epochSecond }
    /** This phone sold it, just now. */
    private fun sell(id: String, at: String, amount: Int, signed: Boolean = true) {
        pay(id, at, amount, signed = signed)
        at(at)
        records.seen(payment(id))
    }

    @Test
    fun theLastDaysOpenWithoutAConnection() {
        pay("pi_1", "2026-12-24T12:00:00Z", 1_000)
        pay("pi_8", "2026-12-24T12:30:00Z", 100, "refunded", ""","amount_refunded":100""")
        pay("pi_2", "2026-12-24T13:00:00Z", 2_000, "partially_refunded", ""","amount_refunded":500""")
        pay("pi_3", "2026-12-24T14:00:00Z", 4_000, "failed")
        pay("pi_4", "2026-12-24T15:00:00Z", 8_000, "requires_payment_method")
        pay("pi_5", "2026-12-24T02:59:59Z", 16_000) // 23:59:59 of the 23rd in Brasília
        pay("pi_6", "2026-11-24T12:00:00Z", 32_000) // the first of the 31 days
        pay("pi_7", "2026-11-23T12:00:00Z", 64_000) // the day before it
        state("2026-12-23", "pi_5" to 16_000)
        sync()
        server.close()

        val offline = Records(files, clock) // the app was closed since
        val today = offline.sales("2026-12-24")
        assertEquals(listOf("pi_4", "pi_3", "pi_2", "pi_8", "pi_1"), today.payments.map { it.id })
        assertEquals(listOf("pi_3", "pi_2", "pi_8", "pi_1"), today.shown.map { it.id })
        assertEquals(3, today.count)
        assertEquals(Money(3_100), today.gross)
        assertEquals(Money(600), today.returned)
        assertNull("what is only good now is not kept", today.payments[0].nextAction)
        assertEquals("https://r.example/c#k=pi_1", today.payments[4].receipt?.claimUrl)
        assertEquals("Crédito · Visa •••• 1111", Wording.paidBy(today.payments[4]))
        assertEquals(listOf("pi_5"), offline.sales("2026-12-23").payments.map { it.id })
        assertEquals(listOf("pi_6"), offline.sales("2026-11-24").payments.map { it.id })
        assertEquals(31, offline.days.value.size)
        assertEquals(RecordedDay("2026-12-24", asked = now), offline.days.value.first())
        assertEquals(RecordedDay("2026-12-23", asked = now, whole = true, statement = RecordedStatement(1, 15_990, true)), offline.days.value[1])
        val s = offline.statement("2026-12-23", "mer_1", keys)!!
        assertTrue(s.check.toString(), s.check.ok)
        assertEquals("pi_5", offline.byReceipt("2026-12-23")[s.lines.single().receiptEventId]?.id)
        assertEquals("pi_5", offline.byReceipt("2026-12-24")[s.lines.single().receiptEventId]?.id) // one listed a day late
        assertNull(offline.statement("2026-12-22", "mer_1", keys))
        assertEquals(0, asked("2026-11-23"))
    }

    @Test
    fun onlyWhatMayHaveChangedIsAskedForAgain() {
        sync()
        assertEquals(31, asked("/v1/payment-intents?from="))
        state("2026-12-23")
        sync() // nothing is a minute old yet
        assertEquals(31, asked("/v1/payment-intents?from="))
        assertEquals(1, asked("/v1/settlements/st_2026-12-23/statement"))
        now += 60
        sync()
        assertEquals(2, asked("from=2026-12-24"))
        assertEquals(1, asked("from=2026-12-23"))
        assertEquals(1, asked("/v1/settlements/st_2026-12-23/statement"))
        // The 24th ends: at half past midnight its last sales may still be under way.
        at("2026-12-25T03:30:00Z")
        sync()
        assertFalse(day("2026-12-24")!!.whole)
        at("2026-12-25T04:00:00Z")
        sync()
        assertTrue(day("2026-12-24")!!.whole)
        now += 60
        sync()
        assertEquals(4, asked("from=2026-12-24"))
        assertEquals(1, asked("from=2026-12-23"))
        // A day on the screen is asked for whatever it is.
        pay("pi_1", "2026-12-23T12:00:00Z", 1_000, "refunded")
        runBlocking { records.ask(a, LocalDate.parse("2026-12-23")) }
        assertEquals("refunded", records.sales("2026-12-23").payments.single().status)
    }

    @Test
    fun afterAFailureItGoesOnFromThere() {
        before = { if ("from=2026-12-20" in it) MockResponse.Builder().code(503).body("{}").build() else null }
        assertEquals(503, (runCatching { sync() }.exceptionOrNull() as ApiException).status)
        assertTrue(day("2026-12-21")!!.whole)
        assertNull(day("2026-12-20"))
        before = { null }
        sync()
        assertEquals(1, asked("from=2026-12-21"))
        assertTrue(day("2026-12-20")!!.whole && day("2026-11-24")!!.whole)
    }

    @Test
    fun nobodyIsAskedForAFinger() {
        val over = session(20) // it ends in less than the half minute a request may take
        sync(with = over)
        assertEquals(emptyList<String>(), seen.toList())
        val ends = session(100)
        before = { if ("from=2026-12-22" in it) now += 80; null }
        sync(with = ends)
        assertTrue(day("2026-12-22")!!.whole)
        assertNull(day("2026-12-21"))
    }

    @Test
    fun whatThisPhoneSoldIsHereAtOnce() {
        sync()
        sell("pi_1", "2026-12-24T17:10:00Z", 1_000)
        assertEquals(listOf("pi_1"), records.sales("2026-12-24").payments.map { it.id })
        // The cashier cancels it: the same payment, as it is now. What the customer was charged stays written down.
        now += 10
        records.seen(payment("pi_1").copy(status = "canceled", amount = 1))
        val s = records.sales("2026-12-24")
        assertEquals("canceled", s.payments.single().status)
        assertEquals(mapOf("pi_1" to OwnSale(1_000, now - 10)), s.own)
        // The platform's list lacks it: it stays, and another phone's sale comes beside it.
        payments.clear()
        pay("pi_2", "2026-12-24T17:20:00Z", 2_000)
        now += 60
        sync()
        assertEquals(listOf("pi_2", "pi_1"), records.sales("2026-12-24").payments.map { it.id })
        assertEquals(setOf("pi_1"), records.sales("2026-12-24").own.keys)
        assertEquals("today's are in no statement yet", 0, asked("/v1/transparency/"))
        // Of the other phones' sales it shows what the list has now.
        val other = payments.remove("2026-12-24T17:20:00Z")!!
        now += 60
        sync()
        assertEquals(listOf("pi_1"), records.sales("2026-12-24").payments.map { it.id })
        payments["2026-12-24T17:20:00Z"] = other
        now += 60
        sync()
        // What was charged is what was captured.
        records.seen(payment("pi_2").copy(id = "pi_3", amountCaptured = 1_900))
        assertEquals(OwnSale(1_900, now), records.sales("2026-12-24").own["pi_3"])
        assertEquals(listOf("pi_3", "pi_2", "pi_1"), records.sales("2026-12-24").payments.map { it.id })
    }

    @Test
    fun aSaleOfThisPhoneIsLookedForInTheStatements() {
        sell("pi_0", "2026-12-23T17:10:00Z", 500)
        state("2026-12-23", "pi_0" to 500)
        sell("pi_1", "2026-12-24T17:10:00Z", 1_000)
        sell("pi_2", "2026-12-24T17:20:00Z", 2_000) // its receipt is ready only the day after
        sell("pi_3", "2026-12-24T17:30:00Z", 3_000)
        sell("pi_4", "2026-12-24T17:40:00Z", 4_000)
        // The 24th's statement is out, and what it lacks may be in the 25th's.
        state("2026-12-24", "pi_1" to 1_000, "pi_4" to 3_999)
        at("2026-12-25T05:00:00Z")
        sync()
        assertEquals(emptyMap<String, OwnSale>(), day("2026-12-24")!!.unlisted)
        assertFalse("the day before is settled", day("2026-12-23")!!.open)
        assertEquals("not asked for before it can matter", 0, asked("/v1/transparency/2026-12-25"))
        // Two days later, and the 25th is not closed yet.
        at("2026-12-26T03:20:00Z")
        sync()
        assertEquals(emptyMap<String, OwnSale>(), day("2026-12-24")!!.unlisted)
        // It is: one sale came in it, one is nowhere, one has another amount.
        state("2026-12-25", "pi_2" to 2_000)
        at("2026-12-26T05:00:00Z")
        sync()
        assertEquals(setOf("pi_3", "pi_4"), day("2026-12-24")!!.unlisted.keys)
        assertEquals("2 vendas feitas neste celular faltam nos extratos, ou estão lá com outro valor: R$\u00a070,00 no total, a primeira 24/12. Fale com o suporte.",
            Wording.unlisted(day("2026-12-24")!!.unlisted.values, LocalDate.parse("2026-12-26")))
        // Whoever left them out puts them into a later statement.
        state("2026-12-26", "pi_3" to 3_000, "pi_4" to 4_000)
        at("2026-12-27T05:00:00Z")
        sync()
        assertEquals(emptyMap<String, OwnSale>(), day("2026-12-24")!!.unlisted)
        assertFalse(day("2026-12-24")!!.open)
        seen.clear()
        now += 60
        sync()
        assertEquals("it looks no more", 0, asked("/v1/transparency/"))
    }

    @Test
    fun aReceiptSignedLateIsLookedForToo() {
        sell("pi_1", "2026-12-23T17:10:00Z", 1_000, signed = false) // the signer is down
        sell("pi_2", "2026-12-24T17:10:00Z", 2_000, signed = false)
        quiet += setOf("2026-12-23", "2026-12-24")
        at("2026-12-25T05:00:00Z")
        sync()
        assertEquals("in no statement yet", setOf("pi_1"), day("2026-12-23")!!.unlisted.keys)
        // Both receipts are signed that morning, when the phone has the two days already, and go into the next statement.
        pay("pi_1", "2026-12-23T17:10:00Z", 1_000)
        pay("pi_2", "2026-12-24T17:10:00Z", 2_000)
        state("2026-12-25", "pi_1" to 1_000, "pi_2" to 2_000)
        at("2026-12-26T05:00:00Z")
        before = { if ("from=2026-12-24" in it) now += 80; null }
        sync(with = session(100)) // it ends after the first of the two
        assertEquals(listOf(false, true), listOf("2026-12-24", "2026-12-23").map { day(it)!!.open })
        before = { null }
        sync()
        assertFalse(day("2026-12-23")!!.open || day("2026-12-23")!!.wrong)
    }

    @Test
    fun aDayWithoutAStatementCountsToo() {
        sell("pi_1", "2026-12-24T17:10:00Z", 1_000)
        quiet += listOf("2026-12-24", "2026-12-25") // closed, and this shop has nothing in either
        at("2026-12-26T05:00:00Z")
        sync()
        assertEquals(mapOf("pi_1" to OwnSale(1_000, Instant.parse("2026-12-24T17:10:00Z").epochSecond)), day("2026-12-24")!!.unlisted)
        assertEquals("1 venda feita neste celular falta nos extratos, ou está lá com outro valor: R$\u00a010,00, 24/12. Fale com o suporte.",
            Wording.unlisted(day("2026-12-24")!!.unlisted.values, LocalDate.parse("2026-12-26")))
    }

    @Test
    fun aSaleApprovedDaysLaterIsNotMissedTooSoon() {
        // A crypto payment of the 24th that was held for a check until the 26th.
        pay("pi_1", "2026-12-24T17:10:00Z", 1_000)
        at("2026-12-26T17:00:00Z")
        records.seen(payment("pi_1"))
        quiet += listOf("2026-12-24", "2026-12-25", "2026-12-26")
        at("2026-12-27T05:00:00Z")
        sync()
        assertEquals("it may be in the 27th's", emptyMap<String, OwnSale>(), day("2026-12-24")!!.unlisted)
        assertTrue(day("2026-12-24")!!.open)
        quiet += "2026-12-27"
        at("2026-12-28T05:00:00Z")
        sync()
        assertEquals(setOf("pi_1"), day("2026-12-24")!!.unlisted.keys)
    }

    @Test
    fun aStatementThatDoesNotCheckOutIsSaid() {
        state("2026-12-22", "pi_1" to 1_000, by = NostrKeys(sha256("somebody else")))
        state("2026-12-21", "pi_2" to 2_000)
        val (statement, root) = statements["2026-12-21"]!!
        statements["2026-12-20"] = statement to root // another day's, with its own root
        statements["2026-12-19"] = statement.copy(content = "no statement") to root
        sync()
        assertEquals(RecordedStatement(1, 990, false), day("2026-12-22")!!.statement)
        assertEquals(RecordedStatement(1, 1_990, true), day("2026-12-21")!!.statement)
        assertEquals(RecordedStatement(1, 1_990, false), day("2026-12-20")!!.statement)
        assertEquals("the platform's own figures", RecordedStatement(7, 7, false), day("2026-12-19")!!.statement)
        assertFalse(records.statement("2026-12-20", "mer_1", keys)!!.check.ok)
        assertNull(records.statement("2026-12-19", "mer_1", keys))
        // It is asked for again until it does.
        state("2026-12-22", "pi_1" to 1_000)
        sync()
        assertEquals(RecordedStatement(1, 990, true), day("2026-12-22")!!.statement)
        assertEquals(1, asked("/v1/settlements/st_2026-12-21/statement"))
        assertEquals(2, asked("/v1/settlements/st_2026-12-20/statement"))
        val today = LocalDate.parse("2026-12-24")
        assertEquals("O extrato de 20/12 não conferiu. Não use esse extrato e fale com o suporte.", Wording.failedStatements(listOf("2026-12-20"), today))
        assertEquals("2 extratos não conferiram: ontem, 20/12. Não use esses extratos e fale com o suporte.", Wording.failedStatements(listOf("2026-12-23", "2026-12-20"), today))
    }

    @Test
    fun oldDaysGoAway() {
        sell("pi_1", "2026-12-24T17:10:00Z", 1_000)
        state("2026-12-23", "pi_0" to 500)
        sync()
        assertTrue("sales-2026-12-24" in files.all && "statement-2026-12-23" in files.all)
        at("2027-01-23T12:00:00Z") // the 24th is the first of the 31 days
        sync()
        assertEquals(listOf("index", "sales-2026-12-24"), files.names())
        assertEquals("2026-12-24", records.days.value.last().date)
        at("2027-01-24T12:00:00Z")
        before = { MockResponse.Builder().code(503).body("{}").build() } // whether or not the platform answers
        runCatching { sync() }
        assertEquals(listOf("index"), files.names())
        assertEquals("2026-12-25", records.days.value.last().date)
    }

    @Test
    fun aShopThatIsLeftLeavesNothing() {
        sell("pi_1", "2026-12-24T17:10:00Z", 1_000)
        state("2026-12-23", "pi_0" to 500)
        pay("pi_9", "2026-12-22T17:10:00Z", 700)
        // It is forgotten while an answer is on its way: a day's sales, or a statement.
        for (last in listOf("from=2026-12-22", "/v1/transparency/2026-12-23")) {
            before = { if (last in it) records.forget(); null }
            assertTrue(last, runCatching { sync() }.exceptionOrNull() is CancellationException)
            assertEquals(last, emptyList<String>(), files.names())
            assertEquals(last, emptyList<RecordedDay>(), records.days.value)
        }
        before = { null }
        sync() // the next shop's
        assertEquals(31, records.days.value.size)
        assertEquals(emptySet<String>(), records.sales("2026-12-24").own.keys)
    }

    @Test
    fun aDamagedFileIsReplaced() {
        sell("pi_1", "2026-12-24T17:10:00Z", 1_000)
        files.all["index"] = "{"
        val again = Records(files, clock)
        assertEquals(emptyList<RecordedDay>(), again.days.value)
        sync(again)
        assertEquals("what this phone sold is still known", setOf("pi_1"), again.sales("2026-12-24").own.keys)
        files.all["sales-2026-12-24"] = "[]"
        assertEquals(0, again.sales("2026-12-24").payments.size)
        now += 60
        sync(again)
        assertEquals(listOf("pi_1"), again.sales("2026-12-24").payments.map { it.id })
    }

    @Test
    fun theWordsForADay() {
        val at = Instant.ofEpochSecond(now)
        val own = "Sem conexão. Aqui aparecem só as vendas feitas neste celular."
        assertEquals(own, Wording.kept(null, at, zone))
        assertEquals(own, Wording.kept(RecordedDay("2026-12-24", open = true), at, zone))
        assertEquals("Guardado neste celular hoje às 13:59. O que veio depois pode faltar.", Wording.kept(RecordedDay("2026-12-24", asked = now - 60), at, zone))
        assertEquals("Guardado neste celular ontem às 14:00.", Wording.kept(RecordedDay("2026-12-22", asked = now - 86_400, whole = true), at, zone))
        assertEquals("1 venda · R$\u00a010,00", Wording.sold(1, Money(1_000)))
        assertEquals("12 vendas · R$\u00a01.234,56", Wording.sold(12, Money(123_456)))
        assertEquals("As vendas em dinheiro não entram nesta lista.", Wording.cashApart(0, Money.zero()))
        assertEquals("Em dinheiro, neste celular: 2 vendas · R$\u00a015,00, fora desta lista.", Wording.cashApart(2, Money(1_500)))
        pay("pi_1", "2026-12-24T12:00:00Z", 1_000)
        val p = payment("pi_1")
        assertEquals("Crédito · Visa •••• 1111 · 3×", Wording.paidBy(p.copy(installments = p.installments!!.copy(count = 3))))
        assertEquals("Pix", Wording.paidBy(p.copy(channel = "pix", latestAttempt = null, installments = null)))
        assertEquals("Cartão", Wording.paidBy(p.copy(latestAttempt = null)))
    }
}
