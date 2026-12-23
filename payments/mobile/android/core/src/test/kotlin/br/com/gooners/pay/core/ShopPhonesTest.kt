package br.com.gooners.pay.core

import br.com.gooners.pay.core.api.ApiException
import br.com.gooners.pay.core.api.Clock
import br.com.gooners.pay.core.api.Device
import br.com.gooners.pay.core.api.Enrollment
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.Session
import br.com.gooners.pay.core.auth.DeviceList
import br.com.gooners.pay.core.auth.ShopPhone
import br.com.gooners.pay.core.auth.leadsBack
import br.com.gooners.pay.core.nostr.Event
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.wording.Wording
import kotlinx.coroutines.runBlocking
import kotlinx.serialization.json.Json
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import mockwebserver3.SocketEffect
import okhttp3.OkHttpClient
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test
import java.io.IOException
import java.time.ZoneId
import java.util.Base64
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.atomic.AtomicLong

/** The shop's phones: stopping a lost one, and what only somebody at the phone can ask for (docs/02 §3.2, §8.10). */
class ShopPhonesTest {
    private val server = MockWebServer()
    private val seen = CopyOnWriteArrayList<RecordedRequest>()
    private val answers = ConcurrentHashMap<String, () -> MockResponse>()
    private val time = AtomicLong(1_793_295_000)
    private val device = NostrKeys.generate()
    /** Every key the app unwrapped: each is wiped once it signed. */
    private val unwrapped = CopyOnWriteArrayList<NostrKeys>()
    private lateinit var a: GoonersPayApi.Authed

    private fun ok(body: String) = MockResponse.Builder().code(200).body(body).build()
    private fun refused(status: Int, code: String) = MockResponse.Builder().code(status).body("""{"title":"x","status":$status,"code":"$code"}""").build()
    private val session = """{"session_token":"tok2","token_type":"DPoP","expires_in":900,"merchant_id":"mer_1","device_id":"dev_1","account_id":"acc_1"}"""
    private fun phone(id: String, more: String = "") = """{"id":"$id","merchant_id":"mer_1","device_npub":"${device.npub}","platform":"android","status":"active","listed":true$more}"""
    private val payout = """{"id":"po_1","status":"paid","amount":1000}"""

    @Before
    fun start() {
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                seen += request
                return answers["${request.method} ${request.url.encodedPath}"]?.invoke() ?: refused(404, "not_found")
            }
        }
        server.start()
        val api = GoonersPayApi(server.url("/").toString(), OkHttpClient(), clock = Clock { time.get() })
        a = api.Authed({ NostrKeys(device.exportSecret()).also { unwrapped += it } }, SoftwareSigner(), Session("tok", "DPoP", 900, "mer_1", "dev_1", "T0000001", "acc_1"))
        answers["POST /v1/auth/nostr"] = { ok(session) }
    }

    @After
    fun stop() = server.close()

    private fun asked(path: String) = seen.filter { it.url.encodedPath == path }
    private fun RecordedRequest.key() = headers["Idempotency-Key"]!!

    /** The request's Step-Up, checked as the platform does: the phone's key signed this method, address, body and key, now. */
    private fun RecordedRequest.confirmed(): Event {
        val ev = Json.decodeFromString(Event.serializer(), String(Base64.getDecoder().decode(headers["Step-Up"]!!.removePrefix("Nostr "))))
        assertTrue(ev.verify())
        assertEquals(device.publicKeyHex, ev.pubkey)
        assertEquals(listOf(listOf("u", server.url(url.encodedPath).toString()), listOf("method", "POST"),
            listOf("payload", sha256(body!!.utf8()).toHex()), listOf("idempotency-key", key())), ev.tags)
        assertTrue(ev.kind == 27235 && ev.content.isEmpty() && ev.createdAt == time.get())
        return ev
    }

    @Test fun moneyOutIsSignedByThePhoneSomebodyIsAt() = runBlocking {
        answers["POST /v1/payouts"] = { ok(payout) }
        assertEquals("paid", a.payout("pq_1").status)
        asked("/v1/payouts").single().confirmed()
        // Nothing else asks for the phone's own key while the session lasts.
        answers["GET /v1/accounts/acc_1/balance"] = { ok("""{"available":1}""") }
        runCatching { a.balance() }
        assertNull(seen.last().headers["Step-Up"])
        assertTrue(unwrapped.single().exportSecret().all { it == 0.toByte() }) // wiped once it signed
    }

    /** The answer is lost: asked again, it is the same request under the same key, and somebody confirmed it anew. */
    @Test fun anUnansweredPayoutIsConfirmedAnew() = runBlocking {
        answers["POST /v1/payouts"] = { MockResponse.Builder().onResponseStart(SocketEffect.CloseSocket()).build() }
        assertTrue(runCatching { a.payout("pq_1") }.exceptionOrNull() is IOException)
        val first = asked("/v1/payouts").last().confirmed()
        time.addAndGet(300)
        answers["POST /v1/payouts"] = { ok(payout) }
        a.payout("pq_1")
        val second = asked("/v1/payouts").last()
        assertNotEquals(first.id, second.confirmed().id)
        assertEquals(1, asked("/v1/payouts").map { it.key() }.distinct().size)
        a.payout("pq_1") // answered: the next one is another request
        assertNotEquals(second.key(), asked("/v1/payouts").last().key())
        Unit
    }

    /** The session ended meanwhile: the phone logs in and signs the same request again. */
    @Test fun aRenewedSessionConfirmsAgain() = runBlocking {
        answers["POST /v1/payouts"] = { if (asked("/v1/payouts").size == 1) refused(401, "unauthorized") else ok(payout) }
        a.payout("pq_1")
        val (one, two) = asked("/v1/payouts")
        assertEquals(one.key(), two.key())
        one.confirmed()
        two.confirmed()
        assertEquals("DPoP tok2", two.headers["Authorization"])
        // Refused for want of a confirmation, it is still the same request when it is asked for again.
        answers["POST /v1/payouts"] = { refused(403, "step_up_required") }
        repeat(2) { assertTrue((runCatching { a.payout("pq_2") }.exceptionOrNull() as ApiException).status == 403) }
        assertEquals(1, asked("/v1/payouts").drop(2).map { it.key() }.distinct().size)
        Unit
    }

    @Test fun stoppingAnotherPhoneIsConfirmedAndLeavingIsNot() = runBlocking {
        answers["GET /v1/merchants/mer_1/devices"] = { ok("""{"data":[${phone("dev_1")},${phone("dev_2", ",\"last_seen_at\":\"2026-12-23T17:32:00Z\"")}],"has_more":false,"next_cursor":null}""") }
        assertEquals(listOf(null, "2026-12-23T17:32:00Z"), a.devices().map { it.lastSeenAt })
        answers["POST /v1/merchants/mer_1/devices/dev_2/revoke"] = { ok(phone("dev_2").replace("active", "revoked")) }
        assertEquals("revoked", a.stopDevice("dev_2", "perdido ou roubado").status)
        val stop = asked("/v1/merchants/mer_1/devices/dev_2/revoke").single()
        stop.confirmed()
        assertEquals("""{"reason":"perdido ou roubado"}""", stop.body!!.utf8())
        answers["POST /v1/merchants/mer_1/devices/dev_1/revoke"] = { ok(phone("dev_1").replace("active", "revoked")) }
        a.leave()
        assertNull(asked("/v1/merchants/mer_1/devices/dev_1/revoke").single().headers["Step-Up"])
    }

    private val brt = ZoneId.of("America/Sao_Paulo")
    private val keys = List(6) { NostrKeys.generate() }
    private fun d(i: Int, label: String? = null, status: String = "active", by: String? = null, byDevice: String? = null, listed: Boolean = true, seen: String? = null, model: String? = null, platform: String = "android") =
        Device("dev_$i", "mer_1", keys[i].npub, platform, label, model, status, lastSeenAt = seen, listed = listed,
            revokedAt = if (status == "active") null else "2026-12-24T01:05:00Z", revokedBy = by, revokedByDevice = byDevice)

    @Test fun theOwnersAnswerComesFirstOnTheScreen() {
        val shop = listOf(
            d(0, "Caixa 1", seen = "2026-12-23T17:32:00Z"), d(1, "Dono", platform = "ios"),
            d(2, "Caixa 2", "revoked", "device", "dev_0"), // the owner has not answered for it yet
            d(3, null, "revoked", "operator", model = "Pixel 9"),
            d(4, "Caixa 4", "revoked", "root_key", listed = false), // taken off by the owner: no longer the shop's
            d(5, "Caixa 5", "revoked", "device", "dev_5"),
        )
        val rows = ShopPhone.of(shop, keys[1].publicKeyHex, brt)
        assertEquals(listOf("Caixa 2", "Pixel 9", "Caixa 5", "Dono", "Caixa 1"), rows.map { it.name })
        assertEquals(listOf("Parado em 23/12 às 22:05 por Caixa 1", "Parado pelo atendimento em 23/12 às 22:05", "Saiu da loja em 23/12 às 22:05",
            "iPhone · ainda não abriu o app", "Android · usado em 23/12 às 14:32"), rows.map { it.line })
        assertEquals(listOf(true, true, true, false, false), rows.map { it.stopped })
        assertEquals(listOf(true, false, false, false, false), rows.map { it.holdsPayouts }) // only what another phone did makes the money wait
        assertEquals(listOf("Dono"), rows.filter { it.own }.map { it.name })
        assertEquals("Parado em 23/12 às 22:05 por outro aparelho da loja", Wording.phoneLine(d(2, status = "revoked", by = "device", byDevice = "dev_9"), shop, brt))
        assertEquals("Tirado pelo dono em 23/12 às 22:05", Wording.phoneLine(shop[4], shop, brt))

        val kept = listOf(DeviceList.Entry(keys[1].publicKeyHex, "ios", "Dono"), DeviceList.Entry(keys[0].publicKeyHex, "android", " "))
        assertEquals(listOf("Dono" to "iPhone", "Android" to "Android"), ShopPhone.of(kept, keys[1].publicKeyHex).map { it.name to it.line })
    }

    @Test fun whatAStoppedPhoneSaysWhenItOpens() {
        fun said(by: String?, owner: Boolean = false, at: String? = "2026-12-24T01:05:00Z") = Wording.removed(at, by, owner, brt)
        assertEquals("Outro aparelho da loja parou este em 23/12 às 22:05. Para voltar a vender, peça ao dono para devolvê-lo ou adicioná-lo em Aparelhos.", said("device"))
        assertTrue(said("root_key").startsWith("O dono tirou este aparelho da loja em 23/12 às 22:05."))
        assertTrue(said("partner").startsWith("O atendimento parou este aparelho em") && said("operator") == said("partner"))
        assertTrue(said(null).startsWith("Este aparelho foi parado em") && said(null, at = null).startsWith("Este aparelho não está na lista da loja. Para voltar"))
        assertTrue(said("device", owner = true).endsWith("digite um código de pareamento, feito em outro aparelho da loja ou pelo atendimento."))
    }

    @Test fun whyTheMoneyWaitsAndWhoCanEndIt() {
        assertEquals("Um aparelho da loja foi parado por outro, e os saques esperam o dono confirmar em Aparelhos, no celular dele. Sem resposta, voltam em 24/12 às 00:26. As vendas continuam.",
            Wording.calm(409, "payouts are frozen until 2026-12-24T03:26:18Z, or until the owner's phone confirms that another one was stopped", brt, "payouts_frozen"))
        assertTrue(Wording.calm(403, "x", code = "step_up_required").contains("Nada foi feito."))
        assertEquals(Wording.FORKED, Wording.calm(403, "x", code = "device_in_doubt"))
        assertEquals("Este aparelho já estava parado.", Wording.calm(409, "conflict: the device is already revoked"))
        assertEquals("Este aparelho não pode fazer isso. Peça ao dono da loja.", Wording.calm(403, "x"))
        assertTrue(Wording.stopPhone(owner = false).contains("saques") && !Wording.stopPhone(owner = true).contains("saques"))
    }

    /** The owner's own phone was stopped and found: a code leads it back only to its shop, with the root key it holds. */
    @Test fun aCodeLeadsTheOwnersPhoneBack() {
        val root = keys[0]
        fun code(merchant: String = "mer_1", npub: String? = root.npub) = Enrollment(merchant, "Loja", npub, "2026-12-24T03:26:18Z")
        code().leadsBack("mer_1", root.publicKeyHex)
        fun why(e: Enrollment) = assertThrows(IllegalArgumentException::class.java) { e.leadsBack("mer_1", root.publicKeyHex) }.message
        assertEquals(Wording.OTHER_SHOP, why(code(merchant = "mer_2")))
        assertEquals(Wording.OTHER_ROOT, why(code(npub = keys[1].npub)))
        assertEquals(Wording.OTHER_ROOT, why(code(npub = null))) // the root key is being replaced
    }
}
