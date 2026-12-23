package br.com.gooners.pay.core.invest

import br.com.gooners.pay.core.api.ApiException
import br.com.gooners.pay.core.api.Clock
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.InstrumentQuote
import br.com.gooners.pay.core.api.InvestmentOrder
import br.com.gooners.pay.core.api.InvestmentRequest
import br.com.gooners.pay.core.api.InvestorProfile
import br.com.gooners.pay.core.api.OrderEstimate
import br.com.gooners.pay.core.api.Portfolio
import br.com.gooners.pay.core.api.SuitabilityAnswers
import br.com.gooners.pay.core.api.SystemClock
import br.com.gooners.pay.core.wording.Wording
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import java.io.IOException
import java.util.UUID

/**
 * Buying and selling at B3 from the owner's phone (docs/05 §2.9): the price and what the order
 * comes to, then the owner's finger, then what became of it. An order whose answer is lost was
 * neither made nor refused as far as the phone knows. It looks for it among the merchant's orders,
 * where the platform writes every order before it asks the broker, and asking for it again is the
 * same request, which the platform carries out once.
 */
class Investments(private val scope: CoroutineScope, private val everyMillis: Long = 5_000, private val clock: Clock = SystemClock) {
    enum class Standing {
        PRICED,
        /** The price on the screen had grown old, and this is the new one. */
        RENEWED,
        /** It was asked for, and its answer was lost: it may have been made. */
        UNANSWERED,
        /** The same, and it never reached the platform: nothing was done. */
        NOT_RECEIVED,
    }

    /** An order as the platform priced it, waiting for the finger. */
    data class Draft(
        val quote: InstrumentQuote,
        val estimate: OrderEstimate,
        val standing: Standing = Standing.PRICED,
        /** The merchant's orders before this one. */
        internal val before: Set<String> = emptySet(),
        internal val key: String = UUID.randomUUID().toString(),
        /** When the price was seen, or the order last asked for. */
        internal val at: Long = 0,
    )

    data class State(
        /** Null until the platform has said what there is. */
        val portfolio: Portfolio? = null,
        val profile: InvestorProfile? = null,
        /** The suitability questions are to be answered: there is no profile, or the owner wants to change it. */
        val questions: Boolean = false,
        val draft: Draft? = null,
        /** The last order placed here, with what is known of it. */
        val result: InvestmentOrder? = null,
    ) {
        internal val waiting: Boolean
            get() = draft?.standing == Standing.UNANSWERED || portfolio?.orders.orEmpty().any { it.status == PROCESSING } || result?.status == PROCESSING
    }

    private val _state = MutableStateFlow(State())
    val state: StateFlow<State> = _state.asStateFlow()
    @Volatile private var watching: Job? = null

    /** What the merchant holds, and the profile. Each stands alone: what does not answer stays as it was. */
    suspend fun refresh(a: GoonersPayApi.Authed) {
        runCatching { a.portfolio() }.onSuccess(::seen)
        runCatching { a.investorProfile() }.onSuccess { p -> _state.update { it.copy(profile = p, questions = p == null || (it.questions && it.profile != null)) } }
        watch(a)
    }

    suspend fun answer(a: GoonersPayApi.Authed, answers: SuitabilityAnswers) {
        val p = a.answerSuitability(answers)
        _state.update { it.copy(profile = p, questions = false) }
    }

    /** Asks the questions again, or stops asking them. */
    fun review(on: Boolean) = _state.update { it.copy(questions = on || it.profile == null) }

    /** The price now, and what so many come to. The ticker and the quantity are as somebody typed them. */
    suspend fun quote(a: GoonersPayApi.Authed, side: String, ticker: String, quantity: String) {
        val code = requireNotNull(ticker(ticker)) { Wording.NOT_A_TICKER }
        price(a, side, code, requireNotNull(quantity(quantity)) { Wording.NOT_A_QUANTITY }, Standing.PRICED)
    }

    private suspend fun price(a: GoonersPayApi.Authed, side: String, ticker: String, quantity: Long, standing: Standing) {
        val q = a.instrument(ticker, side, quantity)
        val e = checkNotNull(q.estimate) { Wording.calm(500, null) }
        val now = a.portfolio().also(::seen) // to tell this order from those there are
        _state.update { it.copy(draft = Draft(q, e, standing, now.orders.map { o -> o.id }.toSet(), at = clock.now()), result = null) }
    }

    fun dismiss() = _state.update { it.copy(draft = null) }

    /**
     * Places the order after [unlock], the owner's finger. A price seen too long ago is asked for
     * again instead, for the owner to see it first. Throws what the platform refused, and an
     * [IOException] when nobody answered.
     */
    suspend fun confirm(a: GoonersPayApi.Authed, unlock: suspend () -> Unit) {
        val d = _state.value.draft ?: return
        val e = d.estimate
        if (d.standing != Standing.UNANSWERED && clock.now() - d.at > FRESH_SECONDS) return price(a, e.side, d.quote.ticker, e.quantity, Standing.RENEWED)
        unlock()
        val o = try {
            a.invest(InvestmentRequest(d.quote.ticker, e.side, e.quantity), d.key)
        } catch (x: ApiException) {
            when {
                x.refusal -> still(d) { it.copy(standing = Standing.PRICED, key = UUID.randomUUID().toString()) }
                x.inProgress || x.status >= 500 && x.problem?.code !in NOTHING_DONE -> lost(a, d)
            }
            throw x
        } catch (x: IOException) {
            lost(a, d)
            throw x
        }
        _state.update { it.copy(draft = null, result = o) }
        runCatching { a.portfolio() }.onSuccess(::seen)
        watch(a)
    }

    private fun lost(a: GoonersPayApi.Authed, d: Draft) {
        still(d) { it.copy(standing = Standing.UNANSWERED, at = clock.now()) }
        watch(a)
    }

    /** Changes the draft, if it is still this one: a second tap may have ended it. */
    private fun still(d: Draft, change: (Draft) -> Draft) =
        _state.update { s -> if (s.draft?.key == d.key) s.copy(draft = change(s.draft)) else s }

    /** The phone's keys are gone, and with them whose shares these were. */
    fun forget() {
        watching?.cancel()
        _state.value = State()
    }

    private fun seen(p: Portfolio) = _state.update { s ->
        val lost = s.draft?.takeIf { it.standing == Standing.UNANSWERED }
        val found = lost?.let { d ->
            p.orders.firstOrNull { it.id !in d.before && it.ticker == d.quote.ticker && it.side == d.estimate.side && (it.quantity == d.estimate.quantity || it.partial) }
        }
        val draft = when {
            found != null -> null
            lost != null && clock.now() - lost.at > ARRIVES_SECONDS -> lost.copy(standing = Standing.NOT_RECEIVED)
            else -> s.draft
        }
        s.copy(portfolio = p, draft = draft, result = found ?: s.result?.let { r -> p.orders.firstOrNull { it.id == r.id } ?: r })
    }

    /** Looks at the orders again until none is without an answer, less often as time goes by. Never asks for a finger. */
    private fun watch(a: GoonersPayApi.Authed) {
        watching?.cancel()
        if (!_state.value.waiting) return
        watching = scope.launch {
            var wait = everyMillis
            while (_state.value.waiting) {
                delay(wait)
                if (a.live) runCatching { a.portfolio() }.onSuccess(::seen)
                wait = minOf(wait * 3 / 2, everyMillis * 12)
            }
        }
    }

    companion object {
        private const val PROCESSING = "processing"
        /** How long a price on the screen may be ordered at. */
        const val FRESH_SECONDS = 120L
        /** A request that is not among the orders by then never reached the platform, which gives each one less time than this. */
        const val ARRIVES_SECONDS = 120L
        /** Errors of the platform's that say that nothing was asked of the broker. */
        private val NOTHING_DONE = setOf("upstream_unavailable", "not_configured")

        /** "petr4 " as B3 writes it, or null when it cannot be a share, a unit, a fund or a BDR. The platform knows which there are. */
        fun ticker(typed: String): String? = typed.trim().uppercase().takeIf { Regex("[A-Z0-9]{4}[0-9]{1,2}F?").matches(it) }?.removeSuffix("F")

        /** How many, as people type it ("150", "1.000"), or null: a whole number an order can take. */
        fun quantity(typed: String): Long? =
            typed.trim().takeIf { Regex("""\d+|\d{1,3}(\.\d{3})+""").matches(it) }?.replace(".", "")?.toLongOrNull()?.takeIf { it in 1..1_000_000 }
    }
}
