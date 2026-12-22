package br.com.gooners.pay.core.checkout

import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.api.ApiException
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.PaymentIntent
import br.com.gooners.pay.core.wording.Wording
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Job
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.delay
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull
import kotlinx.serialization.Serializable
import kotlinx.serialization.Transient
import kotlinx.serialization.json.Json
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneId
import java.time.format.DateTimeFormatter
import java.util.concurrent.atomic.AtomicBoolean

/**
 * A sale the customer may have paid while this phone does not know it yet. It is written down
 * before its card is sent or its QR code is asked for, and forgotten once the cashier has seen
 * how it ended.
 */
@Serializable
data class OpenSale(
    val intentId: String,
    val centavos: Long,
    val method: PayMethod,
    /** When it was charged, in seconds since the epoch. */
    val at: Long,
    /** What its result adds to the method: "3×", or the coin and its network. */
    val label: String = "",
    /** A card sale's trace number, for the journal. */
    val stan: String? = null,
    /** The cashier took its QR code away: nobody should pay it any more. */
    val givenUp: Boolean = false,
    /** Its result is in the journal. */
    val logged: Boolean = false,
    /** Where a crypto payment the customer has sent stands: confirming or selling (docs/02 §11.1). */
    val step: String? = null,
    /** The checkout screen follows it. */
    @Transient val onScreen: Boolean = false,
    /** How it ended while the cashier was doing something else. */
    @Transient val end: CheckoutState? = null,
) {
    val amount: Money get() = Money(centavos)
    val isCard: Boolean get() = method == PayMethod.CREDIT || method == PayMethod.DEBIT

    /** The keypad shows it: not while the checkout does, nor a QR code taken away that nobody paid. */
    val showsOnKeypad: Boolean get() = !onScreen && (end != null || !givenUp || step != null)

    /** "R$ 45,00 · Crédito · 14:32", with the day once it is over. */
    fun title(zone: ZoneId = ZoneId.systemDefault(), today: LocalDate = LocalDate.now(zone)): String {
        val t = Instant.ofEpochSecond(at).atZone(zone)
        val time = t.format(DateTimeFormatter.ofPattern(if (t.toLocalDate() == today) "HH:mm" else "dd/MM HH:mm"))
        return listOf(amount.format(), method.label, time).joinToString(" · ")
    }

    /** What the keypad says of it. */
    val words: String get() = Wording.openSale(isCard, givenUp, end is CheckoutState.Approved,
        (end as? CheckoutState.Declined)?.message ?: (end as? CheckoutState.Reviewing)?.message, step)
}

/** Keeps the open sales, as text, while the app is closed. A set text is on disk when set returns. */
interface SaleMemory {
    var text: String
}

class InMemorySales(@Volatile override var text: String = "") : SaleMemory

/**
 * The open sales of this phone (docs/05 §2.3). The checkout follows the one on its screen; the
 * others are asked about until each has ended: a card whose answer was lost, a QR code taken
 * away without a connection, whatever was under way when the app was closed.
 */
class OpenSales(
    private val api: () -> GoonersPayApi.Authed,
    private val memory: SaleMemory,
    private val scope: CoroutineScope,
    private val pollMillis: Long,
    /** What the result screen shows of a sale that ended. */
    private val ended: (OpenSale, PaymentIntent) -> CheckoutState,
) {
    private val _list = MutableStateFlow(runCatching { json.decodeFromString<List<OpenSale>>(memory.text) }.getOrDefault(emptyList()))
    val list: StateFlow<List<OpenSale>> = _list.asStateFlow()
    private val nudges = MutableStateFlow(0)
    private val tapped = AtomicBoolean()
    private var watched = emptyList<OpenSale>()
    private var watching: Job? = null

    init {
        watchOthers()
    }

    /** Asks now rather than at the next turn: the phone has just logged in. */
    fun nudge() {
        nudges.update { it + 1 }
        watchOthers(now = true)
    }

    /** "Conferir agora": the cashier wants to know, so an expired session may ask for their finger. */
    fun checkNow() {
        tapped.set(true)
        nudge()
    }

    @Synchronized
    private fun edit(f: (List<OpenSale>) -> List<OpenSale>) {
        val now = f(_list.value)
        memory.text = json.encodeToString(now)
        _list.value = now
        watchOthers()
    }

    private fun change(id: String, f: (OpenSale) -> OpenSale) = edit { l -> l.map { if (it.intentId == id) f(it) else it } }

    /** Writes the checkout's sale down; it can be paid from here on. */
    fun add(s: OpenSale) = edit { it + s.copy(onScreen = true) }

    /** The cashier has seen how it ended. */
    fun done(id: String) = edit { l -> l.filter { it.intentId != id } }

    /** The cashier took the QR code away; the platform hears of it now, or once there is a connection. */
    fun giveUp(id: String) = change(id) { it.copy(givenUp = true, onScreen = false) }

    /** The cashier went on to another sale while this one had no answer. */
    fun release(id: String) = change(id) { it.copy(onScreen = false) }

    /** Where the crypto payment of a sale stands; null while none was seen. */
    fun step(id: String): String? = _list.value.firstOrNull { it.intentId == id }?.step

    /** The phone was unpaired. */
    fun clear() = edit { emptyList() }

    /**
     * The payment, once it has ended; null until then. [mayAsk] lets an expired session be
     * renewed, for which the phone may ask for a finger.
     */
    private suspend fun look(s: OpenSale, mayAsk: Boolean): PaymentIntent? {
        val a = api()
        check(mayAsk || a.live) { "the session expired" }
        var pi = a.intent(s.intentId)
        if (pi.status == "requires_payment_method" || (s.givenUp && pi.status == "requires_action")) {
            // The card never reached the platform, or nobody wants this QR code paid. It ends
            // here, so that nothing still on its way charges anybody.
            pi = try {
                a.cancel(s.intentId)
            } catch (e: ApiException) {
                if (e.status != 409) throw e
                a.intent(s.intentId) // the card, or the money, arrived meanwhile
            }
        }
        if (pi.status !in UNDECIDED) return pi
        if (s.method != PayMethod.CRYPTO || pi.status != "processing") return null
        // The customer has paid. The network confirms it and the coins are sold while the phone
        // waits; compliance may take days, so the phone leaves that to Vendas.
        val step = pi.latestAttempt?.status?.takeIf { it in ARRIVING } ?: return pi
        if (step(s.intentId) != step) change(s.intentId) { it.copy(step = step) }
        return null
    }

    /**
     * Asks about the sale on screen until it has ended; [heard] says whether the platform
     * answered. An expired session is renewed once; after that, only when the cashier taps.
     */
    suspend fun follow(s: OpenSale, heard: (Boolean) -> Unit): PaymentIntent {
        var mayAsk = true
        var nudge = nudges.value
        while (true) {
            try {
                look(s, mayAsk)?.let { return it }
                heard(true)
            } catch (e: Exception) { // no connection, a server error, a prompt dismissed: the sale goes on without us
                currentCoroutineContext().ensureActive()
                if (runCatching { !api().live }.getOrDefault(true)) mayAsk = false
                heard(false)
            }
            withTimeoutOrNull(pollMillis) { nudges.first { it != nudge } }
            if (nudges.value != nudge) { // also one that came while the platform was being asked
                nudge = nudges.value
                mayAsk = tapped.getAndSet(false) || mayAsk
            }
        }
    }

    /** Keeps asking about the sales that are not on screen and have not ended; with none, nothing runs. */
    @Synchronized
    private fun watchOthers(now: Boolean = false) {
        val sales = _list.value.filter { !it.onScreen && it.end == null }
        if (!now && sales == watched) return
        watched = sales
        watching?.cancel()
        watching = if (sales.isEmpty()) null else scope.launch { watch(sales) }
    }

    private suspend fun watch(sales: List<OpenSale>) {
        var mayAsk = tapped.getAndSet(false)
        var wait = pollMillis
        while (true) {
            for (s in sales) {
                currentCoroutineContext().ensureActive() // one of them ended: the others are watched anew
                val pi = try {
                    look(s, mayAsk) ?: continue
                } catch (e: Exception) {
                    currentCoroutineContext().ensureActive()
                    if (e is ApiException && e.status == 404) done(s.intentId) // this merchant has no such payment
                    continue
                } finally {
                    mayAsk = false // the session is good now, or the finger was not given
                }
                val end = ended(s, pi)
                if (s.givenUp && end is CheckoutState.Declined) done(s.intentId) // nobody paid it, as the cashier wanted
                else change(s.intentId) { it.copy(end = end, logged = true) }
            }
            delay(wait)
            wait = (wait * 2).coerceAtMost(maxOf(MAX_WAIT_MILLIS, pollMillis))
        }
    }

    private companion object {
        val json = Json { ignoreUnknownKeys = true }
        val ARRIVING = setOf("confirming", "selling")
        val UNDECIDED = setOf("requires_payment_method", "requires_confirmation", "requires_action", "processing", "authorized")
        const val MAX_WAIT_MILLIS = 15_000L
    }
}
