package br.com.gooners.pay.core

import br.com.gooners.pay.core.api.ApiException
import br.com.gooners.pay.core.api.AppVersion
import br.com.gooners.pay.core.api.CertificateRequest
import br.com.gooners.pay.core.api.DeviceCreate
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.LinkCreate
import br.com.gooners.pay.core.api.PaymentLink
import br.com.gooners.pay.core.api.PayoutTerms
import br.com.gooners.pay.core.api.PixDestination
import br.com.gooners.pay.core.api.SuitabilityAnswers
import br.com.gooners.pay.core.api.TerminalLink
import br.com.gooners.pay.core.auth.DeviceList
import br.com.gooners.pay.core.auth.ShopPhone
import br.com.gooners.pay.core.auth.leadsBack
import br.com.gooners.pay.core.auth.WrittenRootKey
import br.com.gooners.pay.core.checkout.CheckoutController
import br.com.gooners.pay.core.checkout.CheckoutState
import br.com.gooners.pay.core.checkout.PayMethod
import br.com.gooners.pay.core.invest.Investments
import br.com.gooners.pay.core.journal.Journal
import br.com.gooners.pay.core.journal.MemoryJournalStore
import br.com.gooners.pay.core.links.ShopLinks
import br.com.gooners.pay.core.nostr.Event
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.pix.BrCode
import br.com.gooners.pay.core.mpoc.EmulatedMpoc
import br.com.gooners.pay.core.mpoc.MpocCardReader
import br.com.gooners.pay.core.sandbox.EmvApplication
import br.com.gooners.pay.core.sandbox.SandboxCardReader
import br.com.gooners.pay.core.terminal.TerminalCertificate
import br.com.gooners.pay.core.records.Records
import br.com.gooners.pay.core.remote.Colleagues
import br.com.gooners.pay.core.remote.MessageIdentity
import br.com.gooners.pay.core.remote.RelayLine
import br.com.gooners.pay.core.sandbox.CardReadException
import br.com.gooners.pay.core.wording.Wording
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.flowOf
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.put
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assume.assumeTrue
import org.junit.Test
import java.io.File
import java.security.KeyPairGenerator
import java.security.Signature
import java.security.spec.ECGenParameterSpec
import java.time.LocalDate
import java.util.UUID
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicReference

/**
 * The app's protocol against a live sandbox (go run ./cmd/smoke -serve FILE, then
 * GOONERSPAY_SANDBOX=FILE). Skipped when the variable is not set.
 */
class SandboxIntegrationTest {
    /**
     * The owner's phone is lost and the root key is on paper (docs/03 §4.4): a new phone types
     * it, keeps the cashier's phone and drops the lost one, which stops at once.
     */
    @Test fun aNewPhoneTakesTheLostOnesPlace() = runBlocking {
        val file = System.getenv("GOONERSPAY_SANDBOX")
        assumeTrue("GOONERSPAY_SANDBOX not set", file != null)
        val info = Json.parseToJsonElement(File(file!!).readText()).jsonObject
        val base = info["api_url"]!!.jsonPrimitive.content
        val http = OkHttpClient()
        fun partner(path: String, body: String) = http.newCall(Request.Builder().url(base + path).header("Authorization", "Bearer ${info["api_key"]!!.jsonPrimitive.content}")
            .header("Idempotency-Key", UUID.randomUUID().toString()).post(body.toRequestBody("application/json".toMediaType())).build()).execute().use {
            assertEquals(201, it.code)
            Json.parseToJsonElement(it.body.string()).jsonObject
        }
        val merchant = partner("/v1/merchants", """{"legal":{"document":{"type":"cnpj","number":"12345678000195"},"legal_name":"Banca Kotlin Ltda",""" +
            """"trade_name":"Banca Kotlin","mcc":"5994","city":"Natal"}}""")["id"]!!.jsonPrimitive.content
        fun code() = partner("/v1/merchants/$merchant/enrollment-codes", "")["code"]!!.jsonPrimitive.content
        val api = GoonersPayApi(base)
        val now = System.currentTimeMillis() / 1000
        val root = NostrKeys.generate()
        val (lost, cashier, fresh) = List(3) { NostrKeys.generate() }
        fun entry(k: NostrKeys, label: String) = DeviceList.Entry(k.publicKeyHex, "android", label)
        fun create(k: NostrKeys, signer: NostrKeys, list: List<DeviceList.Entry>, at: Long) =
            DeviceCreate(k.npub, "android", "JVM test", buildJsonObject { put("type", "none") }, DeviceList.event(signer, merchant, list, at))

        api.enroll(code(), create(lost, root, listOf(entry(lost, "Dono")), now - 2))
        val dpop = SoftwareSigner()
        val owner = api.Authed({ NostrKeys(lost.exportSecret()) }, dpop, api.login(lost, dpop))
        assertEquals(root.npub, owner.session.rootNpub)
        owner.registerDevice(create(cashier, root, listOf(entry(lost, "Dono"), entry(cashier, "Caixa")), now - 1))

        val again = code()
        val e = api.lookupEnrollment(again)
        assertEquals(root.npub, e.rootNpub)
        assertEquals(setOf(lost.npub, cashier.npub), e.devices.map { it.deviceNpub }.toSet())
        val typed = WrittenRootKey.read(root.nsec().chunked(4).joinToString(" "), e.rootNpub!!)
        val stay = e.devices.filter { it.deviceNpub != lost.npub }.map(DeviceList::entry)
        assertEquals(listOf(entry(cashier, "Caixa")), stay)
        api.enroll(again, create(fresh, typed, DeviceList.first(entry(fresh, "Dono novo"), stay), now))

        assertEquals(root.npub, api.login(fresh, SoftwareSigner()).rootNpub)
        assertEquals(merchant, api.login(cashier, SoftwareSigner()).merchantId)
        val gone = runCatching { api.login(lost, SoftwareSigner()) }.exceptionOrNull() as ApiException
        assertTrue("$gone", gone.deviceNotListed)
    }

    /** What a shop shows on the internet (docs/05 §2.10): links customers pay, signed by the phone that made them, and a profile signed by the owner. */
    @Test fun aShopOnTheInternet() = runBlocking {
        val file = System.getenv("GOONERSPAY_SANDBOX")
        assumeTrue("GOONERSPAY_SANDBOX not set", file != null)
        val info = Json.parseToJsonElement(File(file!!).readText()).jsonObject
        val base = info["api_url"]!!.jsonPrimitive.content
        val http = OkHttpClient()
        fun ask(method: String, url: String, body: String? = null, key: Boolean = false): Pair<Int, String> {
            val r = Request.Builder().url(url).method(method, if (method == "POST") body.orEmpty().toRequestBody("application/json".toMediaType()) else null)
            if (key) r.header("Authorization", "Bearer ${info["api_key"]!!.jsonPrimitive.content}").header("Idempotency-Key", UUID.randomUUID().toString())
            return http.newCall(r.build()).execute().use { it.code to it.body.string() }
        }
        fun partner(path: String, body: String) = ask("POST", base + path, body, key = true).let { (code, text) ->
            assertTrue("$path: $code $text", code in 200..201)
            Json.parseToJsonElement(text).jsonObject
        }
        val merchant = partner("/v1/merchants", """{"legal":{"document":{"type":"cnpj","number":"12345678000195"},"legal_name":"Sorveteria Kotlin Ltda",""" +
            """"trade_name":"Sorveteria Kotlin","mcc":"5451","city":"Natal"}}""")["id"]!!.jsonPrimitive.content
        val api = GoonersPayApi(base)
        val (root, device) = List(2) { NostrKeys.generate() }
        val list = DeviceList.event(root, merchant, listOf(DeviceList.Entry(device.publicKeyHex, "android", "Dono")), System.currentTimeMillis() / 1000)
        api.enroll(partner("/v1/merchants/$merchant/enrollment-codes", "")["code"]!!.jsonPrimitive.content, DeviceCreate(device.npub, "android", "JVM test", buildJsonObject { put("type", "none") }, list))
        val dpop = SoftwareSigner()
        val a = api.Authed({ NostrKeys(device.exportSecret()) }, dpop, api.login(device, dpop))
        val scope = CoroutineScope(SupervisorJob())
        val links = ShopLinks(scope, everyMillis = 200)
        suspend fun make(title: String, price: String, once: Boolean): PaymentLink {
            links.create(a, LinkCreate.typed(title, price, once, null, LocalDate.now()), root.publicKeyHex) { NostrKeys(device.exportSecret()) }
            return checkNotNull(links.state.value.shown)
        }
        suspend fun shown(what: (PaymentLink) -> Boolean) = withTimeout(PATIENCE) { links.state.first { s -> s.shown?.let(what) == true } }
        fun pays(l: PaymentLink) { // the customer presses the page's button, then pays in the bank's app
            val (code, text) = ask("POST", l.url + "/payments", "")
            assertEquals(text, 200, code)
            partner("/v1/sandbox/pix/payments/" + Json.parseToJsonElement(text).jsonObject["id"]!!.jsonPrimitive.content, "")
        }

        // One that anybody pays, signed by the phone: whoever has the address can read what it signed.
        val scoop = make("Uma bola", "9,90", once = false)
        assertTrue(scoop.url, scoop.url.endsWith("/uma-bola"))
        val signed = withTimeout(PATIENCE) {
            while (true) {
                val (code, text) = ask("GET", scoop.url + "/event")
                if (code == 200) return@withTimeout Json.decodeFromString(Event.serializer(), text)
                delay(50)
            }
            error("never")
        }
        assertTrue(signed.verify())
        assertEquals(device.publicKeyHex, signed.pubkey)
        pays(scoop)
        shown { it.payments.count == 1 && it.payments.amount == 990L }
        links.close(a)
        assertEquals("closed", links.state.value.shown?.status)
        assertEquals(409, ask("POST", scoop.url + "/payments", "").first)

        // What one customer owes: the screen changes when it is paid.
        val cake = make("Torta de sorvete", "129,90", once = true)
        assertTrue(cake.open && cake.expiresAt != null)
        pays(cake)
        shown { it.status == "paid" }
        links.refresh(a)
        assertEquals(listOf("paid", "closed"), links.state.value.links?.map { it.status })

        // The owner's signature makes the shop's name an address in Nostr apps.
        links.loadProfile(a)
        links.rename(a, "sorveteria-" + merchant.takeLast(6).lowercase())
        val profile = checkNotNull(links.state.value.profile)
        val content = checkNotNull(profile.profile)
        assertEquals("Sorveteria Kotlin", content.displayName)
        links.publish(a, content) { NostrKeys(root.exportSecret()) }
        assertEquals(true, links.state.value.profile?.published?.current)
        fun known() = Json.parseToJsonElement(ask("GET", "$base/.well-known/nostr.json?name=${profile.name}").second).jsonObject["names"]?.jsonObject?.get(profile.name)?.jsonPrimitive?.content
        assertEquals(root.publicKeyHex, known())
        links.withdraw(a)
        assertNull(links.state.value.profile?.published)
        assertNull(known())
        scope.cancel()
    }

    /**
     * A phone is lost (docs/02 §8.10): the cashier's stops it at once, and payouts wait until the
     * owner signs a list without it. Then somebody stops the owner's own, which comes back with a
     * code and the root key it still holds.
     */
    @Test fun aLostPhoneIsStoppedFromAnother() = runBlocking {
        val file = System.getenv("GOONERSPAY_SANDBOX")
        assumeTrue("GOONERSPAY_SANDBOX not set", file != null)
        val info = Json.parseToJsonElement(File(file!!).readText()).jsonObject
        val base = info["api_url"]!!.jsonPrimitive.content
        val http = OkHttpClient()
        fun partner(path: String, body: String) = http.newCall(Request.Builder().url(base + path).header("Authorization", "Bearer ${info["api_key"]!!.jsonPrimitive.content}")
            .header("Idempotency-Key", UUID.randomUUID().toString()).post(body.toRequestBody("application/json".toMediaType())).build()).execute().use {
            assertEquals(201, it.code)
            Json.parseToJsonElement(it.body.string()).jsonObject
        }
        val merchant = partner("/v1/merchants", """{"legal":{"document":{"type":"cnpj","number":"12345678000195"},"legal_name":"Feira Kotlin Ltda",""" +
            """"trade_name":"Feira Kotlin","mcc":"5812","city":"Belém"},"settlement":{"default_speed":"instant"}}""")["id"]!!.jsonPrimitive.content
        val api = GoonersPayApi(base)
        val root = NostrKeys.generate()
        val (ownKey, tillKey, lostKey) = List(3) { NostrKeys.generate() }
        fun entry(k: NostrKeys, label: String) = DeviceList.Entry(k.publicKeyHex, "android", label)
        var at = System.currentTimeMillis() / 1000 - 10
        fun create(k: NostrKeys, vararg list: DeviceList.Entry) =
            DeviceCreate(k.npub, "android", "JVM test", buildJsonObject { put("type", "none") }, DeviceList.event(root, merchant, list.toList(), at++))
        suspend fun phone(k: NostrKeys) = SoftwareSigner().let { dpop -> api.Authed({ NostrKeys(k.exportSecret()) }, dpop, api.login(k, dpop)) }
        val (dono, caixa, perdido) = listOf(entry(ownKey, "Dono"), entry(tillKey, "Caixa"), entry(lostKey, "Entrega"))
        api.enroll(partner("/v1/merchants/$merchant/enrollment-codes", "")["code"]!!.jsonPrimitive.content, create(ownKey, dono))
        var owner = phone(ownKey)
        owner.registerDevice(create(tillKey, dono, caixa))
        val lostId = owner.registerDevice(create(lostKey, dono, caixa, perdido)).id
        val till = phone(tillKey)
        val lost = phone(lostKey)

        val stan = AtomicInteger(0)
        val sale = CheckoutController({ till }, { SandboxCardReader(info["dev_card_key"]!!.jsonPrimitive.content.hexToBytes()) },
            { (stan.incrementAndGet() % 1_000_000).toString().padStart(6, '0') }, this)
        listOf(5, 0, 0, 0).forEach(sale::digit)
        sale.charge()
        sale.card(EmvApplication.CREDIT)
        assertTrue(withTimeout(PATIENCE) { sale.state.first { it is CheckoutState.Approved || it is CheckoutState.Declined } } is CheckoutState.Approved)
        val quote = owner.quote(1_000, PixDestination(keyType = "cnpj", key = "12345678000195"))

        assertEquals("revoked", till.stopDevice(lostId, Wording.STOP_REASONS.first()).status)
        val gone = runCatching { lost.payout(quote.id) }.exceptionOrNull() as ApiException
        assertTrue("$gone", gone.deviceNotListed && gone.problem?.revokedBy == "device" && gone.problem?.revokedAt != null)
        val row = ShopPhone.of(owner.devices(), ownKey.publicKeyHex).first()
        assertTrue("$row", row.name == "Entrega" && row.holdsPayouts && row.line.endsWith("por Caixa"))
        val waits = runCatching { owner.payout(quote.id) }.exceptionOrNull() as ApiException
        assertTrue("$waits", Wording.calm(waits.status, waits.problem?.detail, code = waits.problem?.code).contains("esperam o dono confirmar"))
        // The owner answers: a list without it. The same quote goes on from there.
        owner.registerDevice(create(ownKey, dono, caixa))
        assertEquals(listOf("Dono", "Caixa"), ShopPhone.of(owner.devices(), ownKey.publicKeyHex).map { it.name })
        assertEquals("paid", owner.payout(quote.id).status)

        // The owner's own phone is stopped, and found.
        till.stopDevice(owner.session.deviceId, "perdido ou roubado")
        assertTrue((runCatching { phone(ownKey) }.exceptionOrNull() as ApiException).deviceNotListed)
        val code = till.createEnrollmentCode().code
        val e = api.lookupEnrollment(code)
        e.leadsBack(merchant, root.publicKeyHex)
        assertEquals(listOf(caixa), e.devices.map(DeviceList::entry))
        api.enroll(code, create(ownKey, *DeviceList.first(dono, e.devices.map(DeviceList::entry)).toTypedArray()))
        owner = phone(ownKey)
        // The cashier's phone is unpaired: nobody has to answer for that, and nothing waits.
        assertEquals("revoked", till.leave().status)
        val left = ShopPhone.of(owner.devices(), ownKey.publicKeyHex).first()
        assertTrue("$left", left.stopped && !left.holdsPayouts && left.line.startsWith("Saiu da loja"))
        assertEquals("paid", owner.payout(owner.quote(1_000, PixDestination(keyType = "cnpj", key = "12345678000195")).id).status)
    }

    /**
     * A card sale made at the counter, on a phone without a reader, is paid on the phone in the hall
     * (docs/05 §2.11). They talk over the sandbox's relay, and know each other from the platform's list alone.
     */
    @Test fun aCardIsTakenOnAColleaguesPhone() = runBlocking {
        val file = System.getenv("GOONERSPAY_SANDBOX")
        assumeTrue("GOONERSPAY_SANDBOX not set", file != null)
        val info = Json.parseToJsonElement(File(file!!).readText()).jsonObject
        val base = info["api_url"]!!.jsonPrimitive.content
        val http = OkHttpClient()
        fun partner(path: String, body: String) = http.newCall(Request.Builder().url(base + path).header("Authorization", "Bearer ${info["api_key"]!!.jsonPrimitive.content}")
            .header("Idempotency-Key", UUID.randomUUID().toString()).post(body.toRequestBody("application/json".toMediaType())).build()).execute().use {
            assertEquals(201, it.code)
            Json.parseToJsonElement(it.body.string()).jsonObject
        }
        val merchant = partner("/v1/merchants", """{"legal":{"document":{"type":"cnpj","number":"12345678000195"},"legal_name":"Bar Kotlin Ltda",""" +
            """"trade_name":"Bar Kotlin","mcc":"5812","city":"Olinda"},"settlement":{"default_speed":"instant"}}""")["id"]!!.jsonPrimitive.content
        val api = GoonersPayApi(base)
        val root = NostrKeys.generate()
        val (counterKey, hallKey) = List(2) { NostrKeys.generate() }
        val counterEntry = DeviceList.Entry(counterKey.publicKeyHex, "android", "Balcão")
        val hallEntry = DeviceList.Entry(hallKey.publicKeyHex, "android", "Salão")
        val at = System.currentTimeMillis() / 1000 - 10
        fun create(k: NostrKeys, at: Long, vararg list: DeviceList.Entry) =
            DeviceCreate(k.npub, "android", "JVM test", buildJsonObject { put("type", "none") }, DeviceList.event(root, merchant, list.toList(), at))
        api.enroll(partner("/v1/merchants/$merchant/enrollment-codes", "")["code"]!!.jsonPrimitive.content, create(counterKey, at, counterEntry))
        val running = SupervisorJob()
        val stan = AtomicInteger(0)

        class Phone(key: NostrKeys, reader: SandboxCardReader?) {
            val scope = CoroutineScope(running + Dispatchers.Default)
            val me = MessageIdentity()
            val authed = SoftwareSigner().let { s -> api.Authed({ NostrKeys(key.exportSecret()) }, s, runBlocking { api.login(key, s, me = me) }, me = me) }
            val line = RelayLine(me.keys)
            val taken = java.util.concurrent.CopyOnWriteArrayList<String>()
            lateinit var checkout: CheckoutController
            val team = Colleagues(me, line, scope, { root.publicKeyHex }, { authed.devices() }, { !checkout.state.value.idle }, { checkout.takesCards })

            init {
                checkout = CheckoutController({ authed }, { reader ?: throw CardReadException("Nenhum leitor de cartão disponível neste aparelho. Use Pix.") },
                    { (stan.incrementAndGet() % 1_000_000).toString().padStart(6, '0') }, scope, seen = { taken += it.id }, colleagues = team, readsCards = { reader != null })
                scope.launch { team.stay(flowOf(authed.session.relays)) }
            }

            suspend fun <T : CheckoutState> until(what: Class<T>): T = what.cast(withTimeout(PATIENCE) { checkout.state.first { what.isInstance(it) || it is CheckoutState.Declined } })!!
        }
        val devKey = info["dev_card_key"]!!.jsonPrimitive.content.hexToBytes()
        val counter = Phone(counterKey, null)
        counter.authed.registerDevice(create(hallKey, at + 1, counterEntry, hallEntry))
        val hall = Phone(hallKey, SandboxCardReader(devKey))
        assertTrue("${counter.authed.session}", counter.authed.session.relays.single().startsWith("ws://"))
        for (p in listOf(counter, hall)) {
            p.team.know(p.authed.devices()) // as the app does at each login
            withTimeout(PATIENCE) { p.line.up.first { it } }
        }

        // R$ 129,90 in three parcelas, then an amount for which the bank wants the PIN.
        for ((amount, parcelas) in listOf(12_990L to 3, 25_065L to 1)) {
            counter.checkout.set(Money(amount))
            counter.checkout.charge()
            val sheet = withTimeout(PATIENCE) { counter.checkout.state.first { it is CheckoutState.ChoosingMethod && it.phones.isNotEmpty() } } as CheckoutState.ChoosingMethod
            assertEquals("Salão", sheet.phone?.name)
            counter.checkout.choose(PayMethod.CREDIT, parcelas)
            val asked = withTimeout(PATIENCE) { hall.team.request.first { it != null } }!!
            assertEquals(Triple(Money(amount), parcelas, "Balcão"), Triple(asked.amount, asked.installments, asked.from))
            hall.checkout.take(hall.team.accept()!!)
            val here = hall.until(CheckoutState.Approved::class.java)
            val there = counter.until(CheckoutState.Approved::class.java)
            assertEquals(here.method, there.method)
            assertEquals("signed a moment later", here.claimUrl, counter.checkout.receipt())
            val pi = counter.authed.intent(there.intentId!!)
            assertTrue("$pi", pi.sold && pi.amount == amount && (pi.installments?.count ?: 1) == parcelas)
            assertEquals(pi.id, hall.taken.last())
            assertEquals("a PIN makes one payment more", amount == 25_065L, pi.id != asked.payment)
            for (p in listOf(counter, hall)) {
                p.checkout.nextSale()
                assertTrue(p.checkout.openSales.list.value.isEmpty())
            }
        }
        assertTrue("the phone that asked wrote nothing down", counter.taken.isEmpty())

        // Taken back while it waits for somebody there: both phones and the platform know.
        counter.checkout.set(Money(700))
        counter.checkout.charge()
        counter.checkout.choose(PayMethod.DEBIT)
        val asked = withTimeout(PATIENCE) { hall.team.request.first { it != null } }!!
        counter.checkout.back()
        withTimeout(PATIENCE) { hall.team.request.first { it == null } }
        withTimeout(PATIENCE) { while (counter.authed.intent(asked.payment).status != "canceled") delay(50) }
        running.cancel()
    }

    /**
     * The kill switch (docs/05 §2.4) with the versions the sandbox keeps stopped: a phone whose
     * reader was stopped goes on by Pix; one whose app was stopped finishes the sale it is in
     * and has to update.
     */
    @Test fun aStoppedVersionLosesCardsOrHasToUpdate() = runBlocking {
        val file = System.getenv("GOONERSPAY_SANDBOX")
        assumeTrue("GOONERSPAY_SANDBOX not set", file != null)
        val info = Json.parseToJsonElement(File(file!!).readText()).jsonObject
        val base = info["api_url"]!!.jsonPrimitive.content
        val http = OkHttpClient()
        fun partner(path: String, body: String) = http.newCall(Request.Builder().url(base + path).header("Authorization", "Bearer ${info["api_key"]!!.jsonPrimitive.content}")
            .header("Idempotency-Key", UUID.randomUUID().toString()).post(body.toRequestBody("application/json".toMediaType())).build()).execute().use {
            assertEquals(201, it.code)
            Json.parseToJsonElement(it.body.string()).jsonObject
        }
        val merchant = partner("/v1/merchants", """{"legal":{"document":{"type":"cnpj","number":"12345678000195"},"legal_name":"Quiosque Kotlin Ltda",""" +
            """"trade_name":"Quiosque Kotlin","mcc":"5812","city":"Maceió"}}""")["id"]!!.jsonPrimitive.content
        val code = partner("/v1/merchants/$merchant/enrollment-codes", "")["code"]!!.jsonPrimitive.content

        val running = AtomicReference("android/7")
        val version = AppVersion { running.get() }
        val api = GoonersPayApi(base, version = version)
        val device = NostrKeys.generate()
        assertTrue((runCatching { api.lookupEnrollment(code) }.exceptionOrNull() as ApiException).updateRequired)
        assertTrue(version.mustUpdate.value)
        running.set("android/100 sandbox-reader/0.7")
        api.enroll(code, DeviceCreate(device.npub, "android", "JVM test", buildJsonObject { put("type", "none") },
            DeviceList.event(NostrKeys.generate(), merchant, listOf(DeviceList.Entry(device.publicKeyHex, "android", "Dono")), System.currentTimeMillis() / 1000)))
        val dpop = SoftwareSigner()
        val authed = api.Authed({ NostrKeys(device.exportSecret()) }, dpop, api.login(device, dpop))
        assertTrue(version.cardsOff.value && !version.mustUpdate.value)

        val stan = AtomicInteger(0)
        val controller = CheckoutController({ authed }, { SandboxCardReader(info["dev_card_key"]!!.jsonPrimitive.content.hexToBytes()) },
            { (stan.incrementAndGet() % 1_000_000).toString().padStart(6, '0') }, this, pixPollMillis = 200, version = version)
        suspend fun until(ended: (CheckoutState) -> Boolean) = withTimeout(PATIENCE) { controller.state.first(ended) }
        listOf(1, 5, 0, 0).forEach(controller::digit)
        controller.charge()
        val pixOnly = CheckoutState.ChoosingMethod(Money(1_500), listOf(PayMethod.PIX), cardsOff = true, here = false)
        assertEquals(pixOnly, controller.state.value)
        controller.choose(PayMethod.CREDIT)
        assertEquals(pixOnly, controller.state.value)
        controller.choose(PayMethod.PIX)
        val qr = until { it is CheckoutState.PixQr || it is CheckoutState.Declined }
        assertTrue("$qr", qr is CheckoutState.PixQr && !qr.idle)

        // The app itself is stopped while the customer pays: this sale ends as any other, the next does not start.
        running.set("android/7 sandbox-reader/0.7")
        val waiting = (qr as CheckoutState.PixQr).intentId
        assertEquals("requires_action", authed.intent(waiting).status)
        assertEquals("canceled", authed.cancel(waiting).status)
        controller.nextSale()
        listOf(5, 0, 0).forEach(controller::digit)
        controller.charge()
        controller.choose(PayMethod.PIX)
        assertEquals(CheckoutState.Declined(Money(500), Wording.UPDATE_SALE), until { it is CheckoutState.PixQr || it is CheckoutState.Declined })
        assertTrue(version.mustUpdate.value && controller.state.value.idle)
        assertTrue((runCatching { api.login(device, SoftwareSigner()) }.exceptionOrNull() as ApiException).updateRequired)

        // Updated, it sells by card again; a reader stopped later is refused at the card sale.
        running.set("android/101 sandbox-reader/1")
        val fresh = SoftwareSigner()
        val updated = api.Authed({ NostrKeys(device.exportSecret()) }, fresh, api.login(device, fresh))
        assertTrue(!version.mustUpdate.value && !version.cardsOff.value)
        val cards = CheckoutController({ updated }, { SandboxCardReader(info["dev_card_key"]!!.jsonPrimitive.content.hexToBytes()) },
            { (stan.incrementAndGet() % 1_000_000).toString().padStart(6, '0') }, this, version = version)
        suspend fun sell(): CheckoutState {
            listOf(8, 0, 0).forEach(cards::digit)
            cards.charge()
            cards.choose(PayMethod.CREDIT)
            return withTimeout(PATIENCE) { cards.state.first { it is CheckoutState.Approved || it is CheckoutState.Declined } }.also { cards.nextSale() }
        }
        val approved = sell()
        assertTrue("$approved", approved is CheckoutState.Approved)
        running.set("android/101 sandbox-reader/0.7")
        assertEquals(CheckoutState.Declined(Money(800), Wording.CARDS_OFF_SALE), sell())
        assertEquals(listOf(PayMethod.PIX), cards.methods())
    }

    @Test fun enrollLoginSellAndPayOut() = runBlocking {
        val file = System.getenv("GOONERSPAY_SANDBOX")
        assumeTrue("GOONERSPAY_SANDBOX not set", file != null)
        val info = Json.parseToJsonElement(File(file!!).readText()).jsonObject
        val base = info["api_url"]!!.jsonPrimitive.content
        val apiKey = info["api_key"]!!.jsonPrimitive.content
        // The partner creates the merchant and its enrollment code (the only steps the app does not do).
        val http = OkHttpClient()
        fun partner(path: String, body: String): kotlinx.serialization.json.JsonObject =
            http.newCall(Request.Builder().url(base + path).header("Authorization", "Bearer $apiKey").header("Idempotency-Key", UUID.randomUUID().toString())
                .post(body.toRequestBody("application/json".toMediaType())).build()).execute().use {
                assertEquals(201, it.code)
                Json.parseToJsonElement(it.body.string()).jsonObject
            }
        val merchantId = partner("/v1/merchants", """{"legal":{"document":{"type":"cnpj","number":"12345678000195"},"legal_name":"Padaria Kotlin Ltda",""" +
            """"trade_name":"Padaria Kotlin","mcc":"5812","city":"Recife"},"settlement":{"default_speed":"instant"}}""")["id"]!!.jsonPrimitive.content
        val code = partner("/v1/merchants/$merchantId/enrollment-codes", "")["code"]!!.jsonPrimitive.content

        // The phone: lookup, root key and device key, device list, enrollment, login.
        val api = GoonersPayApi(base)
        val enrollment = api.lookupEnrollment(code)
        assertEquals(merchantId, enrollment.merchantId)
        val root = NostrKeys.generate()
        val device = NostrKeys.generate()
        val dpop = SoftwareSigner()
        val list = DeviceList.event(root, merchantId, listOf(DeviceList.Entry(device.publicKeyHex, "android", "Caixa 1")), System.currentTimeMillis() / 1000)
        val bound = api.enroll(code, DeviceCreate(device.npub, "android", "JVM test", buildJsonObject { put("type", "none") }, list))
        assertNotNull(bound.terminalId)
        val journal = Journal(MemoryJournalStore(), device.publicKeyHex, root.publicKeyHex, "test")
        journal.append("session_start")
        val authed = api.Authed({ NostrKeys(device.exportSecret()) }, dpop, api.login(device, dpop), onKey = { journal.signPending(it) })
        assertEquals(merchantId, authed.merchant().id)

        // A card sale through the real checkout controller and the sandbox reader.
        val stan = AtomicInteger(0)
        val controller = CheckoutController({ authed }, { SandboxCardReader(info["dev_card_key"]!!.jsonPrimitive.content.hexToBytes()) },
            { (stan.incrementAndGet() % 1_000_000).toString().padStart(6, '0') }, this, pixPollMillis = 200, journal = { journal })
        listOf(1, 2, 9, 9, 0).forEach(controller::digit)
        controller.charge()
        controller.card(EmvApplication.CREDIT)
        val done = withTimeout(PATIENCE) { controller.state.first { it is CheckoutState.Approved || it is CheckoutState.Declined } }
        assertTrue("$done", done is CheckoutState.Approved)
        assertTrue((done as CheckoutState.Approved).claimUrl!!.contains("#k="))

        // The same sale as a licensed MPoC SDK sends it: TDES DUKPT under the sandbox's BDK, which
        // the platform decrypts as it would with the payment HSM.
        info["card_bdk"]?.jsonPrimitive?.content?.let { bdk ->
            val mpoc = CheckoutController({ authed }, { MpocCardReader(EmulatedMpoc(bdk.hexToBytes(), SandboxCardReader.TestCard.ELO)) },
                { (stan.incrementAndGet() % 1_000_000).toString().padStart(6, '0') }, this, pixPollMillis = 200, journal = { journal })
            listOf(4, 2, 0, 0).forEach(mpoc::digit)
            mpoc.charge()
            mpoc.card(EmvApplication.DEBIT)
            val r = withTimeout(PATIENCE) { mpoc.state.first { it is CheckoutState.Approved || it is CheckoutState.Declined } }
            assertTrue("$r", r is CheckoutState.Approved)
            assertTrue((r as CheckoutState.Approved).method, r.method.contains("7013"))

            // Online PIN: the sandbox issuer asks for the PIN of amounts ending in 65. The customer
            // taps again and types it; the platform translates the reader's PIN block to the
            // network's key, and the issuer checks it.
            val pinReader = EmulatedMpoc(bdk.hexToBytes(), SandboxCardReader.TestCard.MASTERCARD)
            val pinSales = CheckoutController({ authed }, { MpocCardReader(pinReader) },
                { (stan.incrementAndGet() % 1_000_000).toString().padStart(6, '0') }, this, pixPollMillis = 200, journal = { journal })
            suspend fun sellWithPin(digits: List<Int>): CheckoutState {
                digits.forEach(pinSales::digit)
                pinSales.charge()
                pinSales.card(EmvApplication.DEBIT)
                return withTimeout(PATIENCE) { pinSales.state.first { it is CheckoutState.Approved || it is CheckoutState.Declined } }
                    .also { pinSales.nextSale() }
            }
            val withPin = sellWithPin(listOf(2, 5, 0, 6, 5))
            assertTrue("$withPin", withPin is CheckoutState.Approved)
            pinReader.testPin = "4321"
            assertEquals(CheckoutState.Declined(Money(31_065), "Senha incorreta. Tente de novo."), sellWithPin(listOf(3, 1, 0, 6, 5)))
        }

        // The development format carries the PIN inside its blob.
        val devPin = CheckoutController({ authed }, { SandboxCardReader(info["dev_card_key"]!!.jsonPrimitive.content.hexToBytes(), SandboxCardReader.TestCard.ELO) },
            { (stan.incrementAndGet() % 1_000_000).toString().padStart(6, '0') }, this, pixPollMillis = 200, journal = { journal })
        listOf(2, 7, 0, 6, 5).forEach(devPin::digit)
        devPin.charge()
        devPin.card(EmvApplication.CREDIT)
        val devPinDone = withTimeout(PATIENCE) { devPin.state.first { it is CheckoutState.Approved || it is CheckoutState.Declined } }
        assertTrue("$devPinDone", devPinDone is CheckoutState.Approved)
        devPin.nextSale()

        // The terminal's certificate (docs/05 §2.4): a CSR for the phone's terminal key, signed by the
        // platform's terminal CA; then card sales over mutual TLS with it, without the session.
        val terminalId = authed.session.terminalId!!
        val terminalKey = KeyPairGenerator.getInstance("EC").apply { initialize(ECGenParameterSpec("secp256r1")) }.generateKeyPair()
        val csr = TerminalCertificate.csr(terminalId, terminalKey.public) { Signature.getInstance("SHA256withECDSA").apply { initSign(terminalKey.private); update(it) }.sign() }
        val issued = authed.certifyTerminal(CertificateRequest(csr))
        assertEquals(terminalId, issued.terminalId)
        assertEquals(info["terminal_url"]!!.jsonPrimitive.content, issued.terminalUrl)
        val trust = TerminalCertificate.trust(info["tls_ca_pem"]!!.jsonPrimitive.content)
        fun linkFor(pem: String) = TerminalLink(issued.terminalUrl!!, TerminalCertificate.client(terminalKey.private, TerminalCertificate.certificates(pem), trust))
        var link = linkFor(issued.certificate!!)
        val overTls = api.Authed({ NostrKeys(device.exportSecret()) }, dpop, authed.session, onKey = { journal.signPending(it) }, terminal = { link })
        val tlsSales = CheckoutController({ overTls }, { SandboxCardReader(info["dev_card_key"]!!.jsonPrimitive.content.hexToBytes()) },
            { (stan.incrementAndGet() % 1_000_000).toString().padStart(6, '0') }, this, pixPollMillis = 200, journal = { journal })
        suspend fun sellOverTls(digits: List<Int>) {
            digits.forEach(tlsSales::digit)
            tlsSales.charge()
            tlsSales.card(EmvApplication.CREDIT)
            val r = withTimeout(PATIENCE) { tlsSales.state.first { it is CheckoutState.Approved || it is CheckoutState.Declined } }
            assertTrue("$r", r is CheckoutState.Approved)
            tlsSales.nextSale()
        }
        sellOverTls(listOf(4, 5, 0, 0))
        // It renews over that connection; the new certificate sells, and the API refuses a renewal without one.
        val renewed = api.renewTerminal(link, terminalId, CertificateRequest(csr))
        assertTrue(renewed.certificateSha256 != issued.certificateSha256)
        link = linkFor(renewed.certificate!!)
        sellOverTls(listOf(3, 2, 0, 0))
        val plain = TerminalLink(issued.terminalUrl!!, OkHttpClient.Builder().sslSocketFactory(
            javax.net.ssl.SSLContext.getInstance("TLS").apply { init(null, arrayOf(trust), null) }.socketFactory, trust).build())
        assertTrue(runCatching { api.renewTerminal(plain, terminalId, CertificateRequest(csr)) }.isFailure)

        // Pix: a dynamic QR whose amount the app checks before showing it.
        controller.nextSale()
        listOf(2, 3, 9, 0).forEach(controller::digit)
        controller.charge()
        controller.pix()
        val qr = withTimeout(PATIENCE) { controller.state.first { it is CheckoutState.PixQr || it is CheckoutState.Declined } }
        assertTrue("$qr", qr is CheckoutState.PixQr)
        // A dynamic code may leave the amount to its payload location (the payer's bank fetches it).
        val decoded = BrCode.decode((qr as CheckoutState.PixQr).brCode)
        assertTrue(decoded.dynamic && decoded.url != null && (decoded.amount == null || decoded.amount == "23.90"))
        controller.nextSale()
        withTimeout(PATIENCE) { controller.openSales.list.first { it.isEmpty() } } // taken away, so canceled at the platform
        assertEquals("canceled", authed.intent(qr.intentId).status)

        // Without the platform (docs/05 §2.5): the phone makes the Pix code itself, the customer pays it at
        // their bank, and the phone finds the sale once it can ask. Cash goes in the journal; one sale is undone.
        val shop = authed.pixCode(null)!!
        assertEquals("Padaria Kotlin", shop.merchantName)
        var up = false
        val alone = CheckoutController({ if (up) authed else error("no session") }, { error("no reader") }, { error("no card") }, this, pixPollMillis = 200,
            journal = { journal }, connected = { up }, pixCode = { shop })
        fun sellAlone(centavos: Long, method: PayMethod) {
            alone.set(Money(centavos))
            alone.charge()
            assertEquals(listOf(PayMethod.PIX, PayMethod.CASH), alone.methods().sorted())
            alone.choose(method)
        }
        sellAlone(4_500, PayMethod.PIX)
        val static = withTimeout(PATIENCE) { alone.state.first { it is CheckoutState.StaticQr } } as CheckoutState.StaticQr
        fun customerPays(brCode: String) = http.newCall(Request.Builder().url("$base/v1/sandbox/pix/payments").header("Authorization", "Bearer $apiKey").header("Idempotency-Key", UUID.randomUUID().toString())
            .post("""{"br_code":"$brCode"}""".toRequestBody("application/json".toMediaType())).build()).execute().use { it.code to Json.parseToJsonElement(it.body.string()).jsonObject }
        val (status, sale) = customerPays(static.brCode)
        assertEquals("$sale", 200, status)
        alone.sawThePix()
        val before = authed.daySummary()
        sellAlone(1_250, PayMethod.CASH)
        alone.nextSale()
        sellAlone(9_900, PayMethod.CASH)
        alone.cancelSale()
        assertTrue((alone.state.value as CheckoutState.Cancelled).done)
        alone.nextSale()
        up = true
        alone.openSales.nudge()
        val found = withTimeout(PATIENCE) { alone.openSales.list.first { l -> l.any { it.end != null } } }.single()
        alone.see(found)
        val byCode = alone.state.value as CheckoutState.Approved
        assertEquals(sale["id"]!!.jsonPrimitive.content, byCode.intentId)
        assertTrue(byCode.amount == Money(4_500) && "#k=" in alone.receipt())
        val here = java.time.LocalDate.parse(before.date)
        assertEquals(1_250L, journal.cashNotCounted(here, here).gross)

        // The journal: signed with the key unwrapped for login, uploaded in order, linked from the sale.
        journal.signPending(device)
        val sent = journal.toUpload()
        val synced = authed.syncJournal(journal)!!
        assertEquals("consistent", synced.status)
        assertEquals(journal.lastSeq, synced.head!!.seq)
        assertEquals(sent.size, synced.accepted)
        assertEquals("consistent", authed.journalState().status)
        val tap = sent.first { it.content.contains("\"tap_started\"") }
        val saleId = Json.parseToJsonElement(tap.content).jsonObject["payment_intent_id"]!!.jsonPrimitive.content
        val evidence = http.newCall(Request.Builder().url("$base/v1/payment-intents/$saleId/journal").header("Authorization", "Bearer $apiKey").build())
            .execute().use { Json.parseToJsonElement(it.body.string()).jsonObject["data"]!!.jsonArray.size }
        assertEquals(2, evidence) // tap_started and auth_result: the device's own signed view of the sale
        assertEquals(before.cash.gross + 1_250, authed.daySummary().cash.gross) // the platform counts the cash now, and the phone adds nothing
        assertEquals(0L, journal.cashNotCounted(here, here).gross)
        alone.cancelSale() // a Pix by the phone's own code goes back as any other
        assertEquals(Wording.RETURNED_PIX, (withTimeout(PATIENCE) { alone.state.first { it is CheckoutState.Cancelled } } as CheckoutState.Cancelled).message)

        // The day at a glance counts the sale.
        val day = authed.daySummary()
        assertTrue(day.sales >= 1 && day.gross == day.hourly.sum() && day.recent.isNotEmpty())
        // The last 7 days by day, through a query string the DPoP proof leaves out (RFC 9449 §4.2).
        val week = authed.periodSummary(from = java.time.LocalDate.parse(day.date).minusDays(6).toString(), to = day.date)
        assertTrue(week.days == 7 && week.daily.size == 7 && week.daily.last().date == day.date)
        assertTrue(week.gross >= day.gross && week.daily.sumOf { it.gross } == week.gross && week.previous.to < week.from)

        // Balance and a payout to a Pix key.
        val balance = authed.balance()
        assertTrue(balance.available > 0)
        val quote = authed.quote(minOf(balance.available, 5_000), PixDestination(keyType = "cnpj", key = "12345678000195"))
        val payout = authed.payout(quote.id)
        assertEquals("paid", payout.status)
        assertEquals(payout, authed.payoutNow(payout.id))
        assertTrue(authed.entries(5).data.isNotEmpty())

        // The balance goes out by itself, to a key somebody mistyped first, until somebody stops it (docs/02 §7.3).
        assertNull(authed.standingPayout())
        fun monthly(key: String) = PayoutTerms.typed("monthly", 1, "31", 18, 0, "10", "phone", key)
        val typo = runCatching { authed.schedulePayouts(monthly("987654")) }.exceptionOrNull() as ApiException
        assertTrue(Wording.calm(typo.status, typo.problem?.detail).startsWith("A chave Pix não confere"))
        val standing = authed.schedulePayouts(monthly("(11) 98765-4321"))
        assertEquals(monthly("+5511987654321"), standing.terms)
        assertTrue(standing.active && Wording.standingNext(standing, java.time.ZoneId.of("America/Sao_Paulo")).endsWith(" às 18:00."))
        assertEquals(standing, authed.standingPayout())
        val ended = authed.stopStandingPayout(standing.id)
        assertTrue(!ended.active && ended == authed.standingPayout())

        // Statements: the session sees only its own merchant's (today's closes after 01:00 tomorrow).
        assertTrue(authed.settlements().data.all { it.merchantId == authed.session.merchantId })

        // The last days on the phone (docs/03 §7.2): of today, as many sales and as much as the platform's summary has.
        val records = Records(MemoryRecords())
        records.sync(authed, emptySet())
        val kept = records.sales(day.date)
        assertTrue("${kept.count} ${kept.gross}, and ${day.sales} ${day.gross}", kept.count.toLong() == day.sales && kept.gross.centavos == day.gross)
        assertTrue(kept.payments.any { it.id == saleId && it.receipt?.claimUrl != null })
        assertEquals(Records.DAYS.toInt(), records.days.value.size)

        // B3 from the owner's phone (docs/05 §2.9): the price, the questions, the order, and a sale of what it brought.
        val b3 = Investments(CoroutineScope(SupervisorJob()))
        suspend fun refusal(block: suspend () -> Unit) = (runCatching { block() }.exceptionOrNull() as ApiException).problem?.code
        b3.refresh(authed)
        assertTrue(b3.state.value.questions && b3.state.value.portfolio!!.available)
        assertEquals("unlisted_instrument", refusal { b3.quote(authed, "buy", "XXXX3", "2") })
        b3.quote(authed, "buy", " b3sa3", "2")
        val priced = b3.state.value.draft!!
        assertTrue("$priced", priced.quote.name.isNotEmpty() && priced.estimate.total > priced.estimate.gross && priced.estimate.setAside > priced.estimate.total)
        assertTrue(Wording.lastPrice(priced.quote, java.time.Instant.now()).contains(" às "))
        assertEquals("investor_profile_missing", refusal { b3.confirm(authed) {} })
        b3.answer(authed, SuitabilityAnswers(horizon = 2, tolerance = 1, experience = 1))
        assertTrue(b3.state.value.profile!!.buys)
        b3.confirm(authed) {}
        val bought = b3.state.value.result!!
        assertTrue("$bought", bought.status == "executed" && bought.total == priced.estimate.total && bought.side == "buy")
        assertEquals(listOf("B3SA3" to 2L), b3.state.value.portfolio!!.positions.map { it.ticker to it.quantity })
        b3.quote(authed, "sell", "B3SA3", "3")
        assertEquals("insufficient_funds", refusal { b3.confirm(authed) {} })
        b3.quote(authed, "sell", "B3SA3F", "2")
        b3.confirm(authed) {}
        assertEquals("executed", b3.state.value.result?.status)
        assertTrue(b3.state.value.portfolio!!.let { it.positions.isEmpty() && it.orders.size == 2 })

        // The owner's phone adds a cashier phone: the root key signs a newer list naming both.
        val cashier = NostrKeys.generate()
        val cashierDpop = SoftwareSigner()
        val ownerEntry = DeviceList.Entry(device.publicKeyHex, "android", "Caixa 1")
        val both = DeviceList.event(root, merchantId, listOf(ownerEntry, DeviceList.Entry(cashier.publicKeyHex, "ios", "Caixa 2")), System.currentTimeMillis() / 1000 + 1)
        authed.registerDevice(DeviceCreate(cashier.npub, "ios", authorizationEvent = both))
        val cashierAuthed = api.Authed({ NostrKeys(cashier.exportSecret()) }, cashierDpop, api.login(cashier, cashierDpop))
        assertTrue(cashierAuthed.session.terminalId != null && cashierAuthed.session.terminalId != authed.session.terminalId)
        assertEquals(merchantId, cashierAuthed.merchant().id)

        // Dropping it from the list ends its session at once, and it cannot log in again.
        val onlyOwner = DeviceList.event(root, merchantId, listOf(ownerEntry), System.currentTimeMillis() / 1000 + 2)
        authed.registerDevice(DeviceCreate(device.npub, "android", authorizationEvent = onlyOwner))
        val refused = runCatching { cashierAuthed.merchant() }.exceptionOrNull()
        assertEquals(401, (refused as ApiException).status)
        device.wipe()
        root.wipe()
        cashier.wipe()
    }

    /** The receipt's link on the screen of a sale: the platform signs it a moment after it says that the sale is paid. */
    private suspend fun CheckoutController.receipt(): String =
        (withTimeout(PATIENCE) { state.first { (it as? CheckoutState.Approved)?.claimUrl != null } } as CheckoutState.Approved).claimUrl!!
}
