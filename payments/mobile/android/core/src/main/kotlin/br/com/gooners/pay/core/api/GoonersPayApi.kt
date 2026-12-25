package br.com.gooners.pay.core.api

import br.com.gooners.pay.core.auth.Dpop
import br.com.gooners.pay.core.auth.Nip98
import br.com.gooners.pay.core.auth.P256Signer
import br.com.gooners.pay.core.journal.Journal
import br.com.gooners.pay.core.journal.JournalStatus
import br.com.gooners.pay.core.nostr.Event
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.remote.MessageIdentity
import br.com.gooners.pay.core.sha256
import br.com.gooners.pay.core.toHex
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import kotlinx.serialization.KSerializer
import kotlinx.serialization.builtins.serializer
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import okhttp3.CertificatePinner
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import java.io.IOException
import java.util.UUID
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.TimeUnit

/** An error answer from the platform (RFC 9457 Problem Details). */
class ApiException(val status: Int, val problem: Problem?) :
    Exception("HTTP $status ${problem?.code.orEmpty()}: ${problem?.detail ?: problem?.title.orEmpty()}") {
    /** This phone is not on the merchant's device list: not added yet, or removed from it. */
    val deviceNotListed: Boolean get() = status == 401 && "not an active device" in problem?.detail.orEmpty()

    /** Operations stopped this version of the app: it has to be updated ([AppVersion]). */
    val updateRequired: Boolean get() = status == 403 && problem?.code == "app_update_required"

    /** Operations turned card sales off in this version of the app or of its reader ([AppVersion]). */
    val cardsOff: Boolean get() = status == 403 && problem?.code == "card_version_blocked"

    /** The platform is still working on this same request, sent before. */
    val inProgress: Boolean get() = status == 409 && problem?.code == "idempotency_in_progress"

    /** The platform says no to the request itself: nothing was done, and the next one is another request. */
    val refusal: Boolean get() = status in 400..499 && status !in NO_ANSWER && !inProgress

    companion object {
        /** Refusals that say nothing of an earlier attempt: a session to renew, a version stopped, a wait. */
        internal val NO_ANSWER = setOf(401, 403, 408, 429)
    }
}

/** Seconds since the epoch; replaced in tests. */
fun interface Clock {
    fun now(): Long
}

val SystemClock = Clock { System.currentTimeMillis() / 1000 }

/**
 * Google Play Integrity (docs/05 §2.4): a standard integrity token requested over one request's
 * exact body. The platform has Google decode it and refuses a card sale from an app Play did
 * not distribute, signed with another key, or on a phone that fails Google's checks. Null when
 * Play cannot give one (no Play services, a build Play did not install): the platform decides
 * whether that sale goes on.
 */
fun interface IntegrityTokens {
    suspend fun token(requestHash: String): String?
}

/** The requestHash of a body: its SHA-256 in lowercase hex, as the platform recomputes it. */
fun requestHash(body: String): String = sha256(body).toHex()

/**
 * The terminal host (docs/05 §2.4): where card sales go over mutual TLS, and the client that
 * presents the terminal's certificate (TerminalCertificate.client). In production a card sale
 * needs it; the sandbox also takes one sent with the session.
 */
class TerminalLink(url: String, val http: OkHttpClient) {
    val url: String = url.trimEnd('/')
}

private val JSON = "application/json".toMediaType()

/**
 * The platform's merchant-app API (docs/02 §3.2, §8.2). Enrollment uses a single-use code,
 * login a NIP-98 event signed by the device key, and every later call a session token bound
 * to the hardware DPoP key. The app never holds an API key.
 */
class GoonersPayApi(
    baseUrl: String,
    private val http: OkHttpClient = defaultClient(),
    private val clock: Clock = SystemClock,
    /** What this phone runs, for the platform's kill switch. */
    private val version: AppVersion? = null,
    /** Whether the platform answered the last request at all: the keypad says so while it does not. */
    private val reached: MutableStateFlow<Boolean> = MutableStateFlow(true),
) {
    val baseUrl: String = baseUrl.trimEnd('/')
    private val json = Json { ignoreUnknownKeys = true; explicitNulls = false; encodeDefaults = true }

    private suspend fun <T> send(
        method: String, path: String, body: String?, headers: Map<String, String>, out: KSerializer<T>,
        base: String = baseUrl, client: OkHttpClient = http, within: Long? = null,
    ): T = withContext(Dispatchers.IO) {
        // OkHttp refuses a POST without a body: a bodiless call (cancel, enrollment code) sends an empty one.
        val payload = body?.toRequestBody(JSON) ?: if (method == "POST" || method == "PUT") ByteArray(0).toRequestBody(null) else null
        val rb = Request.Builder().url(base + path).method(method, payload)
        headers.forEach { (k, v) -> rb.header(k, v) }
        version?.let { rb.header(AppVersion.HEADER, it.header) }
        if (method == "POST" && IDEMPOTENCY_KEY !in headers) rb.header(IDEMPOTENCY_KEY, UUID.randomUUID().toString())
        val call = client.newCall(rb.build())
        within?.let { call.timeout().timeout(it, TimeUnit.MILLISECONDS) }
        val (status, text) = try {
            call.execute().use { it.code to it.body.string() }
        } catch (e: IOException) {
            reached.value = false
            throw e
        }
        val problem = if (status in 200..299) null else runCatching { json.decodeFromString(Problem.serializer(), text) }.getOrNull()
        reached.value = status < 500 || problem != null // an error of the platform's own says that it is there; a gateway's does not
        if (status !in 200..299) throw ApiException(status, problem).also { version?.refused(it) }
        try {
            json.decodeFromString(out, text.ifEmpty { "{}" }) // 204: done, and nothing to say about it
        } catch (e: IllegalArgumentException) {
            throw IOException("an answer this app cannot read", e) // it says as little as none: what was done is to be asked again
        }
    }

    /** Asks whether the platform is there at all: without a session, and so without anybody's finger. */
    suspend fun reachable(): Boolean {
        try {
            send("GET", "/healthz", null, emptyMap(), JsonElement.serializer(), within = ANSWER_MILLIS)
        } catch (e: Exception) { // any answer will do
            currentCoroutineContext().ensureActive()
        }
        return reached.value
    }

    // ---- enrollment and login (no session yet) ----

    suspend fun lookupEnrollment(code: String): Enrollment =
        send("GET", "/v1/enrollment", null, mapOf("Authorization" to "Enrollment $code"), Enrollment.serializer())

    suspend fun enroll(code: String, body: DeviceCreate): Device =
        send("POST", "/v1/enrollment", json.encodeToString(DeviceCreate.serializer(), body), mapOf("Authorization" to "Enrollment $code"), Device.serializer())

    /**
     * POST /v1/auth/nostr: the body is sent exactly as its hash was signed. While it is unlocked the
     * device key also vouches for [me], this app among the shop's phones (docs/03 §4.6).
     */
    suspend fun login(
        device: NostrKeys, dpop: P256Signer, deviceId: String? = null, attestation: JsonObject? = null, within: Long? = null, me: MessageIdentity? = null,
    ): Session {
        val vouched = me?.vouch(device, clock.now())
        val body = json.encodeToString(LoginBody.serializer(), LoginBody(dpop.publicJwk, deviceId, attestation, vouched?.key))
        val event = Nip98.event(device, "POST", "$baseUrl/v1/auth/nostr", body.toByteArray(Charsets.UTF_8), clock.now())
        return send("POST", "/v1/auth/nostr", body, mapOf("Authorization" to Nip98.header(event)), Session.serializer(), within = within).also {
            version?.loggedIn(it)
            if (vouched != null) me.accepted(vouched)
        }
    }

    /**
     * Renews a terminal's certificate over its mutual-TLS connection (docs/02 §8): the
     * certificate it holds keeps working until it first presents the new one.
     */
    suspend fun renewTerminal(link: TerminalLink, terminalId: String, req: CertificateRequest): Terminal =
        send("POST", "/v1/terminals/$terminalId/certificate", json.encodeToString(CertificateRequest.serializer(), req), emptyMap(),
            Terminal.serializer(), link.url, link.http)

    // ---- calls with a session ----

    /**
     * A logged-in device: renews its session by logging in again when it expires. The device
     * key is asked for only to sign that login and wiped right after, so between logins it can
     * stay wrapped behind the user's biometrics (docs/05 §2.6).
     */
    inner class Authed(
        private val deviceKey: suspend () -> NostrKeys,
        private val dpop: P256Signer,
        initial: Session,
        /** Runs while the device key is unwrapped for a login, whatever comes of that: signs pending journal entries. */
        private val onKey: (NostrKeys) -> Unit = {},
        /** Play Integrity tokens for card sales; null where the phone has none to give. */
        private val integrity: IntegrityTokens? = null,
        /** The terminal host, once the terminal holds its certificate: card sales go there. */
        private val terminal: () -> TerminalLink? = { null },
        /** This app among the shop's phones; each login vouches for it anew. */
        private val me: MessageIdentity? = null,
    ) {
        private val mutex = Mutex()
        @Volatile var session: Session = initial
            private set
        @Volatile private var expiresAt = clock.now() + initial.expiresIn

        /** The session is good: a call now does not ask for the device key, nor for the finger that unlocks it. */
        val live: Boolean get() = clock.now() < expiresAt - 30

        private suspend fun current(within: Long?): Session = mutex.withLock {
            if (!live) {
                val key = deviceKey()
                try {
                    runCatching { onKey(key) }
                    session = login(key, dpop, session.deviceId, within = within, me = me)
                } finally {
                    key.wipe()
                }
                expiresAt = clock.now() + session.expiresIn
            }
            session
        }

        private suspend fun <T> call(
            method: String, path: String, body: String?, out: KSerializer<T>, extra: Map<String, String> = emptyMap(), within: Long? = null, present: Boolean = false,
        ): T {
            suspend fun attempt(s: Session): T {
                val signed = if (present) mapOf(STEP_UP to stepUp(method, path, body, extra.getValue(IDEMPOTENCY_KEY))) else emptyMap()
                val proof = Dpop.proof(dpop, method, baseUrl + path, s.token, clock.now())
                return send(method, path, body, extra + signed + mapOf("Authorization" to "DPoP ${s.token}", "DPoP" to proof), out, within = within)
            }
            return try {
                attempt(current(within))
            } catch (e: ApiException) {
                if (e.status != 401) throw e
                mutex.withLock { expiresAt = 0 } // the session was revoked or expired early: log in again once
                attempt(current(within))
            }
        }

        /**
         * Shows the platform that somebody is at the phone: the device key, which a finger has just
         * unlocked, signs this very request (docs/02 §3.2). Good for a minute, so signed anew each time.
         */
        private suspend fun stepUp(method: String, path: String, body: String?, idempotencyKey: String): String {
            val key = deviceKey()
            return try {
                Nip98.header(Nip98.event(key, method, baseUrl + path, body.orEmpty().toByteArray(Charsets.UTF_8), clock.now(), idempotencyKey = idempotencyKey))
            } finally {
                key.wipe()
            }
        }

        /** The key of each [once] that has no answer yet, by its path and body. */
        private val unanswered = ConcurrentHashMap<String, String>()

        /**
         * A POST that moves money. While its answer is missing, asking again is the same request
         * to the platform, under the same Idempotency-Key: it is done once (docs/02 §1.4). With
         * [present], somebody has just confirmed it and the phone says so ([stepUp]).
         */
        private suspend fun <T> once(path: String, body: String?, out: KSerializer<T>, within: Long? = null, present: Boolean = false): T {
            val request = path + "\n" + body.orEmpty()
            val key = unanswered.computeIfAbsent(request) { UUID.randomUUID().toString() }
            return try {
                call("POST", path, body, out, mapOf(IDEMPOTENCY_KEY to key), within, present)
            } catch (e: ApiException) {
                // A refusal is an answer, unless it is about the phone or the moment and not the request.
                if (e.refusal) unanswered.remove(request, key)
                throw e
            }.also { unanswered.remove(request, key) }
        }

        suspend fun merchant(): Merchant = call("GET", "/v1/merchants/${session.merchantId}", null, Merchant.serializer())

        /** With [within], a request that has no answer after so many milliseconds fails as one without a connection does. */
        suspend fun createIntent(req: IntentCreate, within: Long? = null): PaymentIntent =
            call("POST", "/v1/payment-intents", json.encodeToString(IntentCreate.serializer(), req), PaymentIntent.serializer(), within = within)

        suspend fun intent(id: String): PaymentIntent = call("GET", "/v1/payment-intents/$id", null, PaymentIntent.serializer())

        /**
         * What the shop's static Pix codes are made of (docs/02 §8.9), for sales while the platform
         * cannot be reached: its answer, or [kept] without one. Null once it says that there are none.
         */
        suspend fun pixCode(kept: PixCode?): PixCode? = try {
            call("GET", "/v1/merchants/${session.merchantId}/pix-code", null, PixCode.serializer())
        } catch (e: ApiException) {
            if (e.status in ApiException.NO_ANSWER || (e.status >= 500 && e.problem?.code != "not_configured")) kept else null
        } catch (e: IOException) {
            kept
        }

        /** The payments a static code brought, the newest first. */
        suspend fun paidWith(txid: String): List<PaymentIntent> = call("GET", "/v1/payment-intents?txid=$txid", null, PaymentIntents.serializer()).data

        /** A page of a Brasília day's payments, the newest first; [after] is the last one of the page before. */
        suspend fun payments(date: String, after: String? = null): PaymentIntents =
            call("GET", "/v1/payment-intents?from=$date&to=$date&limit=100" + after?.let { "&starting_after=$it" }.orEmpty(), null, PaymentIntents.serializer())

        suspend fun confirmPix(id: String, within: Long? = null): PaymentIntent =
            once("/v1/payment-intents/$id/confirm", """{"payment_method_type":"pix"}""", PaymentIntent.serializer(), within)

        suspend fun cancel(id: String): PaymentIntent = once("/v1/payment-intents/$id/cancel", null, PaymentIntent.serializer())

        suspend fun confirmCrypto(id: String, asset: String, network: String): PaymentIntent =
            once("/v1/payment-intents/$id/confirm", json.encodeToString(CryptoConfirm.serializer(), CryptoConfirm(asset, network)), PaymentIntent.serializer())

        /** Gives a captured sale back to the payer, all that is left of it ("Cancelar venda"). */
        suspend fun refund(intentId: String): Refund =
            once("/v1/refunds", json.encodeToString(RefundCreate.serializer(), RefundCreate(intentId)), Refund.serializer())

        /** The sandbox only: the customer's transfer arrives. */
        suspend fun simulateCryptoPayment(id: String): PaymentIntent = call("POST", "/v1/sandbox/crypto/payments/$id", null, PaymentIntent.serializer())

        suspend fun holdings(): Holdings = call("GET", "/v1/holdings", null, Holdings.serializer())

        suspend fun internationalAccounts(): InternationalAccounts = call("GET", "/v1/international/accounts", null, InternationalAccounts.serializer())

        suspend fun portfolio(): Portfolio = call("GET", "/v1/investments/positions", null, Portfolio.serializer())

        /** A ticker's last price, and what buying or selling so many would come to. */
        suspend fun instrument(ticker: String, side: String, quantity: Long): InstrumentQuote =
            call("GET", "/v1/investments/quotes/$ticker?side=$side&quantity=$quantity", null, InstrumentQuote.serializer())

        /** The merchant's investor profile; null while nobody has answered the questions. */
        suspend fun investorProfile(): InvestorProfile? = try {
            call("GET", "/v1/investments/profile", null, InvestorProfile.serializer())
        } catch (e: ApiException) {
            if (e.status == 404) null else throw e
        }

        suspend fun answerSuitability(answers: SuitabilityAnswers): InvestorProfile =
            call("PUT", "/v1/investments/profile", json.encodeToString(ProfileUpdate.serializer(), ProfileUpdate(answers)), InvestorProfile.serializer())

        /** An order at B3. Asked for again with the same [key], it is the same order (docs/02 §1.4). */
        suspend fun invest(order: InvestmentRequest, key: String): InvestmentOrder =
            call("POST", "/v1/investments/orders", json.encodeToString(InvestmentRequest.serializer(), order), InvestmentOrder.serializer(), mapOf(IDEMPOTENCY_KEY to key))

        suspend fun quoteConversion(req: ConversionRequest): Conversion =
            call("POST", "/v1/conversions", json.encodeToString(ConversionRequest.serializer(), req), Conversion.serializer())

        suspend fun executeConversion(id: String): Conversion = once("/v1/conversions/$id/execute", null, Conversion.serializer())

        suspend fun conversion(id: String): Conversion = call("GET", "/v1/conversions/$id", null, Conversion.serializer())

        /**
         * A card sale. With Play Integrity, the token is requested over this exact body and
         * travels in Play-Integrity-Token; the platform checks it was asked for this sale.
         */
        suspend fun authorize(req: TerminalAuthorization): TerminalResult {
            val body = json.encodeToString(TerminalAuthorization.serializer(), req)
            val token = integrity?.token(requestHash(body))
            val extra = token?.let { mapOf("Play-Integrity-Token" to it) } ?: emptyMap()
            // With its certificate, the terminal speaks for itself: no session on the terminal host.
            terminal()?.let { link -> return send("POST", "/v1/terminal/authorizations", body, extra, TerminalResult.serializer(), link.url, link.http) }
            return call("POST", "/v1/terminal/authorizations", body, TerminalResult.serializer(), extra)
        }

        /**
         * The first certificate of this device's terminal (docs/02 §8), asked with the session;
         * later ones are renewals over mutual TLS (GoonersPayApi.renewTerminal).
         */
        suspend fun certifyTerminal(req: CertificateRequest): Terminal {
            val id = session.terminalId ?: error("this device has no terminal")
            return call("POST", "/v1/terminals/$id/certificate", json.encodeToString(CertificateRequest.serializer(), req), Terminal.serializer())
        }

        suspend fun balance(): Balance = call("GET", "/v1/accounts/${session.accountId}/balance", null, Balance.serializer())

        /** The day at a glance (docs/02 §8.5): today in Brasília, or [date] as YYYY-MM-DD. */
        suspend fun daySummary(date: String? = null): DaySummary =
            call("GET", "/v1/merchants/${session.merchantId}/summary" + (date?.let { "?date=$it" } ?: ""), null, DaySummary.serializer())

        /** Sales by day from one Brasília day to another (docs/02 §8.6); the last 30 days by default. */
        suspend fun periodSummary(from: String? = null, to: String? = null): PeriodSummary {
            val q = listOfNotNull(from?.let { "from=$it" }, to?.let { "to=$it" }).joinToString("&")
            return call("GET", "/v1/merchants/${session.merchantId}/summary/period" + (if (q.isEmpty()) "" else "?$q"), null, PeriodSummary.serializer())
        }

        suspend fun entries(limit: Int = 20): Entries = call("GET", "/v1/accounts/${session.accountId}/entries?limit=$limit", null, Entries.serializer())

        suspend fun quote(amount: Long, destination: PixDestination): Quote =
            call("POST", "/v1/payouts/quotes", json.encodeToString(QuoteRequest.serializer(), QuoteRequest(session.accountId, amount, destination = destination)), Quote.serializer())

        /** Sends the quoted payout, once somebody confirmed it on the phone. */
        suspend fun payout(quoteId: String): Payout =
            once("/v1/payouts", json.encodeToString(PayoutRequest.serializer(), PayoutRequest(quoteId)), Payout.serializer(), present = true)

        /** What became of a payout. */
        suspend fun payoutNow(id: String): Payout = call("GET", "/v1/payouts/$id", null, Payout.serializer())

        /** The merchant's standing payout, or the last one it had; null when it never had one. */
        suspend fun standingPayout(): PayoutSchedule? = call("GET", "/v1/payout-schedules?limit=1", null, PayoutSchedules.serializer()).data.firstOrNull()

        /** Has the balance paid out by itself from now on, once somebody confirmed it on the phone. It takes the place of the one before. */
        suspend fun schedulePayouts(terms: PayoutTerms): PayoutSchedule =
            once("/v1/payout-schedules", json.encodeToString(PayoutTerms.serializer(), terms.copy(accountId = session.accountId)), PayoutSchedule.serializer(), present = true)

        /** Ends a standing payout. The money stays in the balance, so nobody has to confirm it. */
        suspend fun stopStandingPayout(id: String): PayoutSchedule = once("/v1/payout-schedules/$id/cancel", null, PayoutSchedule.serializer())

        /** The shop's payment links, the newest first, and those after [cursor] (docs/02 §4.8). */
        suspend fun paymentLinks(cursor: String? = null): PaymentLinks =
            call("GET", "/v1/payment-links?limit=5" + cursor?.let { "&starting_after=$it" }.orEmpty(), null, PaymentLinks.serializer())

        suspend fun paymentLink(id: String): PaymentLink = call("GET", "/v1/payment-links/$id", null, PaymentLink.serializer())

        suspend fun createLink(link: LinkCreate): PaymentLink = once("/v1/payment-links", json.encodeToString(LinkCreate.serializer(), link), PaymentLink.serializer())

        suspend fun closeLink(id: String): PaymentLink = once("/v1/payment-links/$id/close", null, PaymentLink.serializer())

        /** Hands in a link as this phone's key signed it. The same again changes nothing. */
        suspend fun signLink(id: String, signed: Event): PaymentLink =
            call("PUT", "/v1/payment-links/$id/event", json.encodeToString(Event.serializer(), signed), PaymentLink.serializer())

        /** What the shop shows of itself (docs/02 §8.11). */
        suspend fun publicProfile(): PublicProfile = call("GET", "/v1/merchants/${session.merchantId}/public-profile", null, PublicProfile.serializer())

        suspend fun choosePublicName(name: String): PublicProfile = changeProfile(PublicProfileUpdate(name = name))

        /** Publishes the profile as the root key signed it. */
        suspend fun publishProfile(signed: Event): PublicProfile = changeProfile(PublicProfileUpdate(event = signed))

        private suspend fun changeProfile(to: PublicProfileUpdate): PublicProfile =
            call("PUT", "/v1/merchants/${session.merchantId}/public-profile", json.encodeToString(PublicProfileUpdate.serializer(), to), PublicProfile.serializer())

        /** The platform stops answering for the shop's address in Nostr apps. The name and the links stay. */
        suspend fun withdrawProfile() = call("DELETE", "/v1/merchants/${session.merchantId}/public-profile", null, Unit.serializer())

        suspend fun uploadJournal(entries: List<Event>): JournalStatus =
            call("POST", "/v1/terminal/journal", json.encodeToString(JournalUpload.serializer(), JournalUpload(entries)), JournalStatus.serializer())

        suspend fun journalState(): JournalStatus = call("GET", "/v1/terminal/journal", null, JournalStatus.serializer())

        /** The merchant's daily statements, newest day first (docs/03 §6). */
        suspend fun settlements(limit: Int = 30): Settlements = call("GET", "/v1/settlements?limit=$limit", null, Settlements.serializer())

        /** The signed kind 7713 statement of a settlement. */
        suspend fun statement(settlementId: String): Event = call("GET", "/v1/settlements/$settlementId/statement", null, Event.serializer())

        /** A receipt's inclusion proof in its statement and the statement's in the public root. */
        suspend fun proof(settlementId: String, receiptEventId: String): InclusionProof =
            call("GET", "/v1/settlements/$settlementId/proofs/$receiptEventId", null, InclusionProof.serializer())

        /** The day's public transparency root (kind 7715). Public: anyone can fetch it. */
        suspend fun transparencyRoot(date: String): TransparencyRoot = call("GET", "/v1/transparency/$date", null, TransparencyRoot.serializer())

        /** Uploads the journal's signed entries; null when there was nothing to send. */
        suspend fun syncJournal(journal: Journal): JournalStatus? {
            val entries = journal.toUpload()
            if (entries.isEmpty()) return null
            return uploadJournal(entries).also { runCatching { journal.record(entries, it) } } // unrecorded, they are sent again
        }

        suspend fun createEnrollmentCode(): EnrollmentCode = call("POST", "/v1/merchants/${session.merchantId}/enrollment-codes", null, EnrollmentCode.serializer())

        suspend fun registerDevice(body: DeviceCreate): Device =
            call("POST", "/v1/merchants/${session.merchantId}/devices", json.encodeToString(DeviceCreate.serializer(), body), Device.serializer())

        /** The shop's phones: the ones that sell, then the last ones stopped (docs/02 §8.10). */
        suspend fun devices(): List<Device> = call("GET", "/v1/merchants/${session.merchantId}/devices", null, Devices.serializer()).data

        /** Stops another phone of the shop at once, as somebody confirmed on this one. Payouts then wait for the owner. */
        suspend fun stopDevice(id: String, reason: String): Device = stop(id, reason, present = true)

        /** This phone leaves the shop, before its keys are erased. */
        suspend fun leave(): Device = stop(session.deviceId, "desparear", within = ANSWER_MILLIS)

        private suspend fun stop(id: String, reason: String, within: Long? = null, present: Boolean = false): Device =
            once("/v1/merchants/${session.merchantId}/devices/$id/revoke", json.encodeToString(StopRequest.serializer(), StopRequest(reason)), Device.serializer(), within, present)
    }

    companion object {
        private const val IDEMPOTENCY_KEY = "Idempotency-Key"
        private const val STEP_UP = "Step-Up"

        /** How long somebody at the counter waits for an answer the sale can do without. */
        const val ANSWER_MILLIS = 8_000L

        /** How long the app waits for its login before it opens without one (docs/05 §2.5). */
        const val LOGIN_MILLIS = 15_000L

        /**
         * The app's HTTP client. [pins] are "sha256/<base64 SPKI hash>" values for [host]: the
         * platform's current key and a backup, so a user-installed or mis-issued certificate
         * authority cannot read the app's traffic. No pins, no pinning (the sandbox).
         */
        fun defaultClient(host: String? = null, pins: List<String> = emptyList()): OkHttpClient = OkHttpClient.Builder()
            .connectTimeout(10, TimeUnit.SECONDS)
            .readTimeout(30, TimeUnit.SECONDS) // a card authorization may take the host's full timeout
            .followRedirects(false)
            .followSslRedirects(false)
            .apply {
                if (host != null && pins.isNotEmpty()) {
                    certificatePinner(CertificatePinner.Builder().apply { pins.forEach { add(host, it) } }.build())
                }
            }
            .build()
    }
}
