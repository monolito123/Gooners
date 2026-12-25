package br.com.gooners.pay.core.checkout

import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.api.ApiException
import br.com.gooners.pay.core.api.AppVersion
import br.com.gooners.pay.core.api.Attempt
import br.com.gooners.pay.core.api.Clock
import br.com.gooners.pay.core.api.DeviceRisk
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.Installments
import br.com.gooners.pay.core.api.IntentCreate
import br.com.gooners.pay.core.api.OnlinePin
import br.com.gooners.pay.core.api.PaymentIntent
import br.com.gooners.pay.core.api.PixCode
import br.com.gooners.pay.core.api.Sred
import br.com.gooners.pay.core.api.SystemClock
import br.com.gooners.pay.core.api.TerminalAuthorization
import br.com.gooners.pay.core.api.TerminalResult
import br.com.gooners.pay.core.base64
import br.com.gooners.pay.core.journal.Journal
import br.com.gooners.pay.core.pix.BrCode
import br.com.gooners.pay.core.remote.Answer
import br.com.gooners.pay.core.remote.Asked
import br.com.gooners.pay.core.remote.CardPhone
import br.com.gooners.pay.core.remote.ChargeMessage
import br.com.gooners.pay.core.remote.Colleagues
import br.com.gooners.pay.core.risk.RiskMonitor
import br.com.gooners.pay.core.sandbox.CardReadException
import br.com.gooners.pay.core.sandbox.CardReader
import br.com.gooners.pay.core.sandbox.EmvApplication
import br.com.gooners.pay.core.sandbox.base64Ciphertext
import br.com.gooners.pay.core.wording.Wording
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.Job
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.delay
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.mapLatest
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import java.io.IOException
import java.time.Instant
import java.time.ZoneOffset
import java.time.format.DateTimeFormatter

/** How the customer pays. */
enum class PayMethod(val label: String) { CREDIT("Crédito"), DEBIT("Débito"), PIX("Pix"), CASH("Dinheiro"), CRYPTO("Cripto") }

/** Remembers the last method, so the sheet puts it first and a long press repeats it (docs/06 §5). */
interface MethodMemory {
    var last: PayMethod?
    /** The shop's phone that took the last card handed over, by its device key: a phone that reads no card itself starts with it. */
    var phone: String?
}

class InMemoryMethods(override var last: PayMethod? = null, override var phone: String? = null) : MethodMemory

/** The stablecoin and network a crypto charge asks for. */
data class CryptoChoice(val asset: String = "USDT", val network: String = "tron") {
    val label: String get() = "$asset (${network.replaceFirstChar { it.uppercase() }})"
}

/** What the checkout screen shows (docs/05 §2.3). Every state is a value that tests can compare. */
sealed interface CheckoutState {
    /** The keypad. repeat is the method a long press on Cobrar starts. */
    data class Entering(val amount: Money = Money.zero(), val repeat: PayMethod? = null) : CheckoutState
    /**
     * The method sheet, the last method first. cardsOff: this version may not take cards
     * (AppVersion). offline: the phone has no session, so only what works without one is here.
     * phones: the shop's other phones that can take the card, and phone the one it goes to; null is
     * this one, when it is here: that it takes cards itself.
     */
    data class ChoosingMethod(
        val amount: Money, val methods: List<PayMethod>, val cardsOff: Boolean = false, val offline: Boolean = false,
        val phones: List<CardPhone> = emptyList(), val phone: CardPhone? = null, val here: Boolean = true,
    ) : CheckoutState
    /** The sale is being opened at the platform; a second tap on the sheet finds nothing to start. */
    data class Preparing(val amount: Money) : CheckoutState
    /** pin: the bank asked for the card's PIN, so the customer taps again and types it. */
    data class WaitingForCard(val amount: Money, val readerName: String, val pin: Boolean = false) : CheckoutState
    data class Authorizing(val amount: Money) : CheckoutState
    /**
     * Another phone of the shop takes the card (docs/05 §2.11) and says how it goes there. How the
     * sale ends is what the platform says of its payment.
     */
    data class Handed(val amount: Money, val phone: String, val answer: Answer = Answer()) : CheckoutState
    /**
     * The card was sent and no answer came: the app asks the platform what became of the sale.
     * unanswered: it has not said for a while, and the cashier may go on (Wording.UNANSWERED).
     */
    data class Checking(val amount: Money, val unanswered: Boolean = false) : CheckoutState
    /** offline: the platform does not answer; the customer may pay all the same. */
    data class PixQr(val amount: Money, val intentId: String, val brCode: String, val offline: Boolean = false) : CheckoutState
    /**
     * A static code the phone made because the platform did not answer: the customer pays it all the
     * same, and the cashier looks at the customer's phone (Wording.CODE_CHECK). offline: this phone
     * still cannot see the payment come; once it can, the screen changes by itself.
     */
    data class StaticQr(val amount: Money, val brCode: String, val offline: Boolean = true) : CheckoutState
    /** Send exactly units of asset on network to address before expiresAt. */
    data class CryptoQr(
        val amount: Money, val intentId: String, val asset: String, val network: String, val units: String,
        val address: String, val memo: String?, val uri: String, val expiresAt: String, val offline: Boolean = false,
    ) : CheckoutState
    /**
     * returnsInMillis: the keypad comes back by itself after this long (null: it waits, as
     * when the sale was held and the message needs reading). A sale in cash is one too: intentId
     * is its journal entry.
     */
    data class Approved(
        val amount: Money, val method: String, val claimUrl: String?, val netAvailable: Long?, val instant: Boolean, val held: Boolean = false,
        val intentId: String = "", val paidWith: PayMethod = PayMethod.CREDIT, val returnsInMillis: Long? = null,
        /** Why it pays less, or later, than usual (Wording.saleNote). */
        val note: String? = null,
    ) : CheckoutState
    /** "Cancelar venda" is on its way. */
    data class Undoing(val amount: Money) : CheckoutState
    /** The outcome of "Cancelar venda"; when it failed, sale is the sale to try again. */
    data class Cancelled(val amount: Money, val done: Boolean, val message: String, val sale: Approved? = null) : CheckoutState
    /** from: the phone of the shop whose sale this one took. To try again is up to that phone. */
    data class Declined(val amount: Money, val message: String, val from: String? = null) : CheckoutState
    /**
     * The customer has sent the crypto payment: the network confirms it, then the coins are sold
     * (step, docs/02 §11.1). The screen follows it, and the cashier may go on: the keypad does then.
     */
    data class Arriving(val amount: Money, val step: String, val offline: Boolean = false) : CheckoutState
    /**
     * A crypto payment arrived and the platform is checking who sent it (docs/09 §6.5): the
     * sale is neither done nor lost. The cashier goes on; the sale shows in Vendas once cleared.
     */
    data class Reviewing(val amount: Money, val message: String) : CheckoutState

    /** No sale is under way or just made: another screen may take this one's place. */
    val idle: Boolean get() = this is Entering || this is ChoosingMethod || this is Declined || this is Arriving || this is Reviewing

    /** It waits for a card, a payment or an answer: the screen stays on. */
    val waits: Boolean get() = !idle && this !is Approved && this !is Cancelled
}

/** Issues the terminal's trace numbers, 000001..999999; the app persists the counter. */
fun interface StanSource {
    fun next(): String
}

/**
 * Runs one sale at a time: the keypad, then a card through the reader and
 * POST /v1/terminal/authorizations, or a dynamic Pix QR or a crypto transfer polled until it
 * is paid. Two taps from amount to payment, one with a long press (docs/06 §5). A sale whose
 * answer is lost is never guessed at: the platform is asked (docs/05 §2.3). While it cannot be
 * reached, Pix goes on with codes the phone makes, and cash as ever (docs/05 §2.5).
 */
class CheckoutController(
    private val api: () -> GoonersPayApi.Authed,
    private val reader: () -> CardReader,
    private val stan: StanSource,
    private val scope: CoroutineScope,
    private val pixPollMillis: Long = 2_000,
    /** The device's journal: each sale writes tap_started and auth_result (docs/03 §7.1). */
    private val journal: () -> Journal? = { null },
    /** Scores each tap on the phone (docs/07 §3). */
    private val risk: RiskMonitor = RiskMonitor(),
    private val memory: MethodMemory = InMemoryMethods(),
    /** Null when the merchant does not take crypto. */
    private val cryptoOffer: () -> CryptoChoice? = { null },
    /** After an approval the keypad returns by itself (docs/06 §5). */
    private val autoReturnMillis: Long = 4_000,
    /** What the platform said about this version of the app: it can turn cards off. */
    private val version: AppVersion? = null,
    /** Where the sales without an end are written down. */
    sales: SaleMemory = InMemorySales(),
    /** How long a check goes on before the cashier is told that nobody knows yet. */
    private val unansweredMillis: Long = 20_000,
    private val clock: Clock = SystemClock,
    /** Whether the phone has a session: without one, only Pix by the shop's code and cash go on. */
    private val connected: () -> Boolean = { true },
    /** What the shop's static Pix codes are made of; null when this phone was never told. */
    private val pixCode: () -> PixCode? = { null },
    /** How long a Pix charge waits for each answer before the phone makes the code itself. */
    private val answerMillis: Long = GoonersPayApi.ANSWER_MILLIS,
    /** Told of each payment this phone took, when it is approved and again when it is undone (Records). */
    private val seen: (PaymentIntent) -> Unit = {},
    /** The shop's other phones: they take a card for this one, and it for them. */
    private val colleagues: Colleagues? = null,
    /** Whether this phone has a card reader. */
    private val readsCards: () -> Boolean = { true },
) {
    private val _state = MutableStateFlow<CheckoutState>(entering())
    val state: StateFlow<CheckoutState> = _state.asStateFlow()
    /** The sales that may have been paid without this phone knowing: the keypad shows them. */
    val openSales = OpenSales(api, sales, scope, pixPollMillis, clock, ::endedElsewhere)
    /** The open sale the screen follows. */
    private var onScreen: OpenSale? = null
    private var job: Job? = null
    private var autoReturn: Job? = null
    private var receipt: Job? = null
    /** The phone that takes the card of the sale on screen, and what it was asked. */
    private var handedTo: Pair<CardPhone, Asked>? = null
    /** The phone whose sale is on this screen, and what was being typed when it came: that is there again after it. */
    private var taken: Pair<String, Money>? = null

    private fun entering(amount: Money = Money.zero()) = CheckoutState.Entering(amount, memory.last?.takeIf { it in methods() })

    private val cardsOff: Boolean get() = version?.cardsOff?.value == true

    /** Whether this phone takes cards now, its own sales' and the other phones'. */
    val takesCards: Boolean get() = !cardsOff && version?.mustUpdate?.value != true && readsCards()

    /** The methods this phone offers, the last one used first. */
    fun methods(): List<PayMethod> {
        val online = connected()
        val all = PayMethod.entries.filter {
            when (it) {
                PayMethod.CREDIT, PayMethod.DEBIT -> online && (!cardsOff || cardPhones().isNotEmpty())
                PayMethod.PIX -> online || pixCode() != null
                PayMethod.CASH -> journal() != null
                PayMethod.CRYPTO -> online && cryptoOffer() != null
            }
        }
        val last = memory.last?.takeIf { it in all } ?: return all
        return listOf(last) + (all - last)
    }

    fun digit(d: Int) = edit { it.typed(d) }
    fun backspace() = edit { it.backspace() }

    /** A quick amount: replaces what was typed. */
    fun set(amount: Money) = edit { if (amount.centavos in 0..Money.MAX_KEYPAD) amount else it }

    private fun edit(f: (Money) -> Money) {
        val s = _state.value
        if (s is CheckoutState.Entering) {
            risk.typing()
            _state.value = s.copy(amount = f(s.amount))
        }
    }

    /** Tap 1: Cobrar opens the method sheet. Meanwhile the platform says which of the shop's phones are open now. */
    fun charge() {
        val s = _state.value
        if (s !is CheckoutState.Entering || s.amount.isZero) return
        _state.value = choosing(s.amount)
        scope.launch {
            if (colleagues?.refresh() == true) _state.update { if (it is CheckoutState.ChoosingMethod) choosing(it.amount, it.phone) else it }
        }
    }

    /** A long press on Cobrar: the last method straight away, one tap in all. */
    fun repeatLast() {
        val s = _state.value as? CheckoutState.Entering ?: return
        val last = s.repeat ?: return
        if (s.amount.isZero) return
        _state.value = choosing(s.amount)
        choose(last)
    }

    private fun cardPhones(): List<CardPhone> = if (connected()) colleagues?.cardPhones().orEmpty() else emptyList()

    private fun choosing(amount: Money, chosen: CardPhone? = null): CheckoutState.ChoosingMethod {
        val phones = cardPhones()
        val here = !cardsOff && readsCards()
        val phone = phones.find { it.device == chosen?.device } ?: if (here) null else phones.find { it.device == memory.phone } ?: phones.firstOrNull()
        return CheckoutState.ChoosingMethod(amount, methods(), cardsOff, offline = !connected(), phones, phone, here)
    }

    /** "Passar o cartão em": one of the shop's other phones, or this one when null. */
    fun cardOn(phone: CardPhone?) {
        val s = _state.value as? CheckoutState.ChoosingMethod ?: return
        if (phone == null && !s.here) return
        _state.value = s.copy(phone = phone)
    }

    /** Tap 2: the method. Credit in parcelas when installments > 1. */
    fun choose(method: PayMethod, installments: Int = 1) {
        val s = _state.value as? CheckoutState.ChoosingMethod ?: return
        if (method !in methods()) {
            _state.value = choosing(s.amount, s.phone) // cards went off since the sheet opened: it says so
            return
        }
        memory.last = method
        when (method) {
            PayMethod.CREDIT, PayMethod.DEBIT -> {
                val application = if (method == PayMethod.CREDIT) EmvApplication.CREDIT else EmvApplication.DEBIT
                if (s.phone == null) card(application, installments) else hand(s.phone, application, installments)
            }
            PayMethod.PIX -> pix()
            PayMethod.CASH -> cash()
            PayMethod.CRYPTO -> crypto()
        }
    }

    fun back() {
        job?.cancel()
        leave()
        _state.value = entering(takeTyped() ?: amountOf(_state.value))
    }

    private fun takeTyped(): Money? = taken?.second.also { taken = null }

    private fun log(type: String, amount: Money, vararg fields: Pair<String, String>) {
        val j = journal() ?: return
        runCatching { j.append(type, JsonObject(mapOf("amount" to Journal.amount(amount.centavos)) + fields.associate { (k, v) -> k to JsonPrimitive(v) })) }
    }

    fun nextSale() {
        job?.cancel()
        leave()
        autoReturn?.cancel()
        risk.cleared()
        _state.value = entering(takeTyped() ?: Money.zero())
    }

    /** Re-reads the methods on offer (the merchant changed a setting); a sale in progress is left alone. */
    fun refresh() {
        val s = _state.value
        if (s is CheckoutState.Entering) _state.value = entering(s.amount)
    }

    /** Keeps the result on screen: the cashier is reading it or about to cancel. */
    fun stay() {
        autoReturn?.cancel()
        val s = _state.value
        if (s is CheckoutState.Approved && s.returnsInMillis != null) _state.value = s.copy(returnsInMillis = null)
    }

    /** A sale's result. stays: it took a while, so it waits until the cashier has read it. */
    private fun show(end: CheckoutState, stays: Boolean = false) {
        val r = when {
            end is CheckoutState.Approved && !end.held && !stays -> end.copy(returnsInMillis = autoReturnMillis)
            end is CheckoutState.Declined -> end.copy(from = taken?.first)
            else -> end
        }
        _state.value = r
        if (r !is CheckoutState.Approved) return
        awaitReceipt(r)
        if (r.returnsInMillis == null) return
        autoReturn?.cancel()
        autoReturn = scope.launch {
            delay(autoReturnMillis)
            if ((_state.value as? CheckoutState.Approved)?.let { it.intentId == r.intentId && it.returnsInMillis != null } == true) nextSale()
        }
    }

    /**
     * The platform says that a sale is paid a moment before it has signed the receipt. The tick does not
     * wait for that: the customer's code comes onto the screen after it.
     */
    private fun awaitReceipt(sale: CheckoutState.Approved) {
        receipt?.cancel()
        if (sale.claimUrl != null || sale.paidWith == PayMethod.CASH) return
        receipt = scope.launch {
            var wait = pixPollMillis / 4
            while (true) {
                delay(wait)
                if ((_state.value as? CheckoutState.Approved)?.intentId != sale.intentId) return@launch
                val url = openSales.receipt(sale.intentId)
                if (url != null) return@launch _state.update { if (it is CheckoutState.Approved && it.intentId == sale.intentId) it.copy(claimUrl = url) else it }
                wait = (wait * 2).coerceAtMost(OpenSales.MAX_WAIT_MILLIS)
            }
        }
    }

    /**
     * "Cancelar venda" on the result screen, instead of a confirmation on every right sale
     * (docs/06 §5): a card sale is reversed on its day and refunded after it; a Pix sale, which
     * cannot be reversed, is refunded to the payer; a sale in cash is taken off the journal's count.
     */
    fun cancelSale() {
        val sale = when (val s = _state.value) {
            is CheckoutState.Approved -> s
            is CheckoutState.Cancelled -> s.sale ?: return
            else -> return
        }
        autoReturn?.cancel()
        if (sale.paidWith == PayMethod.CASH) {
            val undone = runCatching { checkNotNull(journal()).undoCashSale(sale.intentId) }.isSuccess
            _state.value = CheckoutState.Cancelled(sale.amount, undone, if (undone) Wording.CASH_UNDONE else Wording.CASH_KEPT, sale.takeIf { !undone })
            return
        }
        if (sale.paidWith == PayMethod.CRYPTO) {
            // Crypto goes back only to an address the customer gives, and its price has moved.
            _state.value = CheckoutState.Cancelled(sale.amount, false, CRYPTO_RETURN)
            return
        }
        _state.value = CheckoutState.Undoing(sale.amount)
        job = scope.launch {
            _state.value = try {
                CheckoutState.Cancelled(sale.amount, true, if (sale.paidWith == PayMethod.PIX) refund(sale.intentId, Wording.RETURNED_PIX) else cancelCard(sale.intentId))
            } catch (e: Exception) {
                ensureActive()
                val refused = e as? ApiException
                CheckoutState.Cancelled(sale.amount, false, Wording.notCancelled(refused?.status ?: 0, refused?.problem?.code), sale)
            }
        }
    }

    private suspend fun cancelCard(id: String): String {
        val undone = try {
            api().cancel(id)
        } catch (e: ApiException) {
            if (e.status != 409 || e.inProgress) throw e
            if (e.problem?.code == "cancel_window_closed") return refund(id, Wording.RETURNED_CARD)
            api().intent(id).also { if (it.status != "canceled") throw e } // an earlier try got through
        }
        seen(undone)
        return Wording.CANCELLED
    }

    private suspend fun refund(id: String, done: String): String {
        try {
            api().refund(id)
        } catch (e: ApiException) {
            // Refused because an earlier try gave everything back.
            if (e.status !in 400..499 || e.updateRequired || api().intent(id).status != "refunded") throw e
        }
        scope.launch { runCatching { seen(api().intent(id)) } }
        return done
    }

    fun card(application: EmvApplication, installments: Int = 1) {
        val s = _state.value as? CheckoutState.ChoosingMethod ?: return
        _state.value = CheckoutState.Preparing(s.amount)
        job = scope.launch { read(s.amount, application, parcelas(application, installments)) }
    }

    private fun parcelas(application: EmvApplication, count: Int): Installments? = count.takeIf { it > 1 && application == EmvApplication.CREDIT }?.let { Installments(it) }

    /** Reads a card and has it charged: for a new payment, or for the one that another phone of the shop made. */
    private suspend fun read(amount: Money, application: EmvApplication, parcelas: Installments?, given: PaymentIntent? = null, taking: Colleagues.Taking? = null) {
        val method = if (application == EmvApplication.DEBIT) PayMethod.DEBIT else PayMethod.CREDIT
        var unused: String? = given?.id // a payment no card was sent for
        var sent = false
        try {
            val authed = api()
            val terminal = authed.session.terminalId ?: throw CardReadException("Este aparelho não tem terminal de cartão. Nenhum valor foi cobrado. Use Pix.")
            val r = reader()
            // The bank may ask for the card's PIN (pin_required). That sale is over, so the
            // checkout starts one more on a new intent: the customer taps again and types the PIN.
            var pin = false
            while (true) {
                val intent = given.takeIf { !pin } ?: authed.createIntent(IntentCreate(amount = amount.centavos, channel = "card_present", description = given?.description, installments = parcelas))
                unused = intent.id
                _state.value = CheckoutState.WaitingForCard(amount, r.name, pin)
                taking?.says(ChargeMessage.State.CHARGING, goesOnAs = intent.id.takeIf { pin })
                val card = r.read(amount, application, pin)
                // Posture reads files (root, hooks): off the main thread.
                val report = withContext(Dispatchers.Default) { risk.tapped(amount) }
                _state.value = CheckoutState.Authorizing(amount)
                val stanValue = stan.next()
                val tap = journal()?.let { runCatching { it.append("tap_started", JsonObject(mapOf("payment_intent_id" to JsonPrimitive(intent.id),
                    "amount" to Journal.amount(amount.centavos), "terminal_id" to JsonPrimitive(terminal), "stan" to JsonPrimitive(stanValue)))) }.getOrNull() }
                val sale = open(OpenSale(intent.id, amount.centavos, method, clock.now(), label(parcelas), stanValue))
                sent = true
                taking?.says(ChargeMessage.State.AUTHORIZING)
                var asked: PaymentIntent? = null // what the platform said of it, when the answer was lost
                val result = try {
                    authed.authorize(TerminalAuthorization(intent.id, terminal, stanValue, application.wire,
                        localTime(Instant.now()), Sred(card.format, card.ksn, card.base64Ciphertext()), tap?.id,
                        DeviceRisk(report.milli / 1000.0, report.model, report.signals),
                        card.pin?.let { OnlinePin(it.format, it.ksn, base64(it.block)) }))
                } catch (e: Exception) {
                    currentCoroutineContext().ensureActive()
                    // No answer, or one that settles nothing: the customer may have been charged,
                    // so the platform says what became of the sale (docs/02 §4.5).
                    asked = check(sale)
                    answer(asked, (e as? ApiException)?.takeIf { it.status in 400..499 }?.let(::refusal))
                }
                risk.result(result.status)
                close(sale, journalResult(result.status), asked ?: paid(intent, result, method))
                // Once a PIN went with the card, asking again would only repeat the answer.
                if (result.status == "pin_required" && !pin && card.pin == null) {
                    pin = true
                    sent = false // that payment is over, and the next one has no card yet
                    unused = null
                    continue
                }
                show(cardEnd(sale, result), stays = asked != null)
                taking?.says(if (result.status == "approved") ChargeMessage.State.APPROVED else ChargeMessage.State.DECLINED)
                break
            }
        } catch (e: Exception) {
            if (!sent) {
                if (taking?.calledOff?.value != true) abandon(unused) // else the phone that made it ends it
                taking?.says(ChargeMessage.State.ENDED)
            }
            currentCoroutineContext().ensureActive() // the cashier left, and the screen is not this sale's any more
            fail(amount, notCharged(e))
        }
    }

    private fun label(parcelas: Installments?): String = parcelas?.let { "${it.count}×" }.orEmpty()

    /** Why a card sale ended before anything was charged. */
    private fun notCharged(e: Exception): String = when (e) {
        is CardReadException -> e.message ?: "Não deu para ler o cartão. Nenhum valor foi cobrado. Tente de novo."
        is ApiException -> refusal(e)
        else -> "Sem conexão com a goonersPAY. Nenhum valor foi cobrado. Confira a internet e tente de novo."
    }

    // ---- a card on another phone of the shop (docs/05 §2.11) ----

    /** Has [phone] take the card. This phone makes the payment, says who takes it, and follows it at the platform. */
    private fun hand(phone: CardPhone, application: EmvApplication, installments: Int) {
        val s = _state.value as? CheckoutState.ChoosingMethod ?: return
        val team = colleagues ?: return
        val amount = s.amount
        memory.phone = phone.device
        _state.value = CheckoutState.Preparing(amount)
        job = scope.launch {
            val parcelas = parcelas(application, installments)
            val method = if (application == EmvApplication.DEBIT) PayMethod.DEBIT else PayMethod.CREDIT
            val made = try {
                api().createIntent(IntentCreate(amount = amount.centavos, channel = "card_present", installments = parcelas))
            } catch (e: Exception) {
                ensureActive()
                return@launch fail(amount, notCharged(e))
            }
            val asked = Asked(made.id, amount, method, parcelas?.count ?: 1)
            val sale = open(OpenSale(made.id, amount.centavos, method, clock.now(), label(parcelas), handed = true))
            handedTo = phone to asked
            _state.value = CheckoutState.Handed(amount, phone.name)
            val followed = MutableStateFlow(sale.copy(onScreen = true))
            val talk = launch {
                team.hand(phone, asked).collect { a ->
                    a.goesOnAs?.takeIf { it != followed.value.intentId }?.let { next ->
                        openSales.goesOn(followed.value.intentId, next)
                        followed.update { it.copy(intentId = next) }
                        onScreen = followed.value
                    }
                    _state.update { if (it is CheckoutState.Handed) it.copy(answer = a) else it }
                    when (a.state) {
                        // Nothing was charged there, and nobody will charge it: the platform is told, and says whether it is so.
                        ChargeMessage.State.BUSY, ChargeMessage.State.UNABLE, ChargeMessage.State.REFUSED, ChargeMessage.State.DECLINED, ChargeMessage.State.ENDED -> followed.update { it.copy(givenUp = true) }
                        ChargeMessage.State.APPROVED -> openSales.nudge()
                        else -> {}
                    }
                }
            }
            val (last, pi) = handedEnd(made, followed)
            talk.cancel()
            val said = (_state.value as? CheckoutState.Handed)?.answer?.state
            close(last, "", pi)
            show(when {
                last.intentId != made.id && !continues(made, pi) -> CheckoutState.Declined(amount, Wording.NOT_THIS_SALE)
                pi.status == "canceled" -> CheckoutState.Declined(amount, Wording.notTaken(phone.name, said))
                else -> cardEnd(last, answer(pi))
            })
        }
    }

    /** The payment of a sale handed over, once it has ended; the one that goes on with a PIN, if the other phone made one. */
    @OptIn(ExperimentalCoroutinesApi::class)
    private suspend fun handedEnd(made: PaymentIntent, followed: StateFlow<OpenSale>): Pair<OpenSale, PaymentIntent> = followed.mapLatest { s ->
        val pi = openSales.follow(s) {}
        // The other phone names that payment in a moment, unless it gave up.
        if (s.intentId == made.id && !s.givenUp && answer(pi).status == "pin_required") delay(PIN_WAIT_MILLIS)
        s to pi
    }.first()

    /** Whether a payment the other phone named is the same sale once more: made after the first one, for the same amount. */
    private fun continues(made: PaymentIntent, pi: PaymentIntent): Boolean = pi.amount == made.amount && pi.channel == made.channel && pi.createdAt >= made.createdAt

    /**
     * Takes the card of a sale that another phone of the shop made, as somebody here accepted. The
     * platform's word on the payment counts, not that phone's: its amount, and that it waits for a card.
     */
    fun take(taking: Colleagues.Taking) {
        val s = _state.value
        if (!s.idle) return taking.says(ChargeMessage.State.BUSY)
        val asked = taking.asked
        job?.cancel()
        leave() // a crypto payment may still be arriving on the screen: the keypad says when it has
        taken = asked.from to ((s as? CheckoutState.Entering)?.amount ?: (s as? CheckoutState.ChoosingMethod)?.amount ?: Money.zero())
        risk.cleared()
        _state.value = CheckoutState.Preparing(asked.amount)
        job = scope.launch {
            val sale = launch {
                val pi = try {
                    api().intent(asked.payment)
                } catch (e: Exception) {
                    taking.says(ChargeMessage.State.ENDED)
                    ensureActive()
                    return@launch fail(asked.amount, if (e is ApiException && e.status == 404) Wording.NOT_THIS_CHARGE else notCharged(e))
                }
                if (pi.status != "requires_payment_method" || pi.channel != "card_present" || pi.amount != asked.amount.centavos) {
                    taking.says(ChargeMessage.State.ENDED)
                    return@launch fail(asked.amount, if (pi.status == "canceled") Wording.calledOff(asked.from) else Wording.NOT_THIS_CHARGE)
                }
                read(asked.amount, if (asked.method == PayMethod.DEBIT) EmvApplication.DEBIT else EmvApplication.CREDIT, pi.installments?.takeIf { it.count > 1 }, pi, taking)
            }
            val takenBack = launch {
                taking.calledOff.first { it }
                if (_state.value !is CheckoutState.Preparing && _state.value !is CheckoutState.WaitingForCard) return@launch // its card was read: the platform decides
                sale.cancelAndJoin()
                fail(asked.amount, Wording.calledOff(asked.from))
            }
            sale.join()
            if (!taking.calledOff.value) takenBack.cancel()
        }
    }

    /** Asks the platform what became of a card that was sent, for as long as it takes. */
    private suspend fun check(sale: OpenSale): PaymentIntent = coroutineScope {
        _state.value = CheckoutState.Checking(sale.amount)
        val patience = launch {
            delay(unansweredMillis)
            _state.update { if (it is CheckoutState.Checking) it.copy(unanswered = true) else it }
        }
        openSales.follow(sale) {}.also { patience.cancel() }
    }

    /** Cancels a card intent nothing was sent for (the reader failed, the cashier went back). */
    private fun abandon(intentId: String?) {
        if (intentId == null) return
        risk.cancelled()
        scope.launch { runCatching { api().cancel(intentId) } }
    }

    fun pix() {
        val s = _state.value as? CheckoutState.ChoosingMethod ?: return
        val amount = s.amount
        _state.value = CheckoutState.Preparing(amount)
        job = scope.launch {
            val (sale, code) = try {
                val authed = api()
                val created = authed.createIntent(IntentCreate(amount = amount.centavos, paymentMethodTypes = listOf("pix")), answerMillis)
                val sale = open(OpenSale(created.id, amount.centavos, PayMethod.PIX, clock.now()))
                val confirmed = authed.confirmPix(created.id, answerMillis)
                val code = confirmed.nextAction?.brCode ?: return@launch noCharge(amount, "O Pix não está disponível agora. Nenhum valor foi cobrado. Use o cartão.")
                val decoded = BrCode.decode(code) // a corrupt or foreign code is never shown to the customer
                if (decoded.amount != null && decoded.amount != amount.decimal()) return@launch noCharge(amount, "O QR Code não confere com o valor. Nenhum valor foi cobrado.")
                sale to code
            } catch (e: Exception) {
                ensureActive()
                leave() // a charge that was made after all: nobody will see its code
                if (!unanswered(e) || !pixByCode(amount)) fail(amount, stopped(e) ?: "Não foi possível gerar o Pix agora. Nenhum valor foi cobrado. Tente de novo.")
                return@launch
            }
            awaitPayment(sale, CheckoutState.PixQr(amount, sale.intentId, code))
        }
    }

    /** The platform did not answer, or the phone has no session to ask with; a refusal is an answer. */
    private fun unanswered(e: Exception): Boolean = !connected() || e is IOException || (e is ApiException && e.status >= 500)

    /**
     * Pix without the platform (docs/02 §4.4): a static code with an identifier no other sale has.
     * The customer pays it from their own phone; this one hears of it once there is a connection.
     * False when this phone cannot make one.
     */
    private suspend fun pixByCode(amount: Money): Boolean {
        val shop = pixCode()?.takeIf { amount.centavos <= it.maxAmount } ?: return false
        val txid = BrCode.saleTxid(shop)
        val code = runCatching { BrCode.static(shop, txid, amount.centavos) }.getOrNull() ?: return false
        val sale = open(OpenSale(txid, amount.centavos, PayMethod.PIX, clock.now(), byCode = true))
        log("pix_static_shown", amount, "txid" to txid)
        awaitPayment(sale, CheckoutState.StaticQr(amount, code))
        return true
    }

    /** "Vi o Pix feito": the cashier saw it on the customer's phone and goes on; the keypad says when it has come. */
    fun sawThePix() {
        val sale = onScreen?.takeIf { it.byCode } ?: return
        onScreen = null
        openSales.release(sale.intentId)
        nextSale()
    }

    /** A sale in cash: the phone's journal keeps it, and needs no connection for that (docs/03 §7.1). */
    fun cash() {
        val s = _state.value as? CheckoutState.ChoosingMethod ?: return
        val entry = runCatching { checkNotNull(journal()).cashSale(s.amount.centavos) }.getOrNull() ?: return fail(s.amount, Wording.CASH_NOT_KEPT)
        show(CheckoutState.Approved(s.amount, PayMethod.CASH.label, null, null, false, intentId = entry.id, paidWith = PayMethod.CASH))
    }

    /** A crypto charge: the customer sends a stablecoin; the merchant receives reais (docs/09). */
    fun crypto() {
        val s = _state.value as? CheckoutState.ChoosingMethod ?: return
        val choice = cryptoOffer() ?: return
        val amount = s.amount
        _state.value = CheckoutState.Preparing(amount)
        job = scope.launch {
            try {
                val authed = api()
                val created = authed.createIntent(IntentCreate(amount = amount.centavos, channel = "crypto"))
                val sale = open(OpenSale(created.id, amount.centavos, PayMethod.CRYPTO, clock.now(), choice.label))
                val a = authed.confirmCrypto(created.id, choice.asset, choice.network).nextAction
                if (a?.type != "crypto_transfer" || a.address == null || a.amount == null) {
                    return@launch noCharge(amount, "Cripto não está disponível agora. Nenhum valor foi cobrado. Use Pix ou cartão.")
                }
                awaitPayment(sale, CheckoutState.CryptoQr(amount, created.id, a.asset ?: choice.asset, a.network ?: choice.network, a.amount,
                    a.address, a.memo, a.uri ?: a.address, a.expiresAt.orEmpty()))
            } catch (e: Exception) {
                ensureActive()
                noCharge(amount, stopped(e) ?: "Não foi possível gerar a cobrança em cripto agora. Nenhum valor foi cobrado. Tente de novo.")
            }
        }
    }

    /**
     * Keeps a QR code on screen until it is paid or runs out. A lost connection ends nothing:
     * the customer pays with their own phone. Crypto the customer has sent takes the code away,
     * so that nobody pays it twice.
     */
    private suspend fun awaitPayment(sale: OpenSale, qr: CheckoutState) {
        _state.value = qr
        delay(pixPollMillis)
        val pi = openSales.follow(sale) { heard ->
            val step = openSales.step(sale.intentId)
            _state.update {
                when {
                    step != null -> CheckoutState.Arriving(sale.amount, step, offline = !heard)
                    it is CheckoutState.PixQr -> it.copy(offline = !heard)
                    it is CheckoutState.StaticQr -> it.copy(offline = !heard)
                    it is CheckoutState.CryptoQr -> it.copy(offline = !heard)
                    else -> it
                }
            }
        }
        val end = qrEnd(sale.copy(step = openSales.step(sale.intentId)), pi)
        close(sale, qrResult(end), pi)
        show(end)
    }

    /** The charge cannot be shown: nobody will pay it, and the platform is told. */
    private fun noCharge(amount: Money, message: String) {
        leave()
        fail(amount, message)
    }

    /** Writes the sale down before the customer can be charged for it. */
    private fun open(sale: OpenSale): OpenSale {
        openSales.add(sale)
        onScreen = sale
        return sale
    }

    /** The sale on screen has ended: its result goes to the journal. */
    private fun close(sale: OpenSale, result: String, pi: PaymentIntent) {
        logResult(sale, result, pi)
        openSales.done(sale.intentId)
        onScreen = null
        handedTo = null
    }

    /**
     * The screen goes on to something else. A QR code is given up, so that a payment that comes
     * later goes back to the customer; a card or crypto that was sent may be paid, and is followed.
     */
    private fun leave() {
        val sale = onScreen ?: return
        onScreen = null
        handedTo?.let { (phone, asked) ->
            handedTo = null
            if ((_state.value as? CheckoutState.Handed)?.answer?.sent != true) {
                colleagues?.callOff(phone, asked)
                return openSales.giveUp(sale.intentId)
            }
        }
        if (sale.isCard || openSales.step(sale.intentId) != null) openSales.release(sale.intentId) else openSales.giveUp(sale.intentId)
    }

    /** How a sale ended that the screen was not following. */
    private fun endedElsewhere(sale: OpenSale, pi: PaymentIntent): CheckoutState {
        if (sale.isCard) {
            val r = answer(pi)
            if (!sale.logged) logResult(sale, journalResult(r.status), pi)
            return cardEnd(sale, r)
        }
        return qrEnd(sale, pi).also { if (!sale.logged) logResult(sale, qrResult(it), pi) }
    }

    /** On the keypad: opens the result of a sale that ended meanwhile, or takes its card away when nothing was sold. */
    fun see(sale: OpenSale) {
        val end = openSales.list.value.firstOrNull { it.intentId == sale.intentId }?.end ?: return
        if (_state.value !is CheckoutState.Entering) return
        openSales.done(sale.intentId)
        if (end !is CheckoutState.Approved) return
        _state.value = end
        awaitReceipt(end)
    }

    /** A static code's entry names the payment it brought; a code nobody paid has none, and no result. */
    private fun logResult(sale: OpenSale, result: String, pi: PaymentIntent) {
        if (sale.handed) return // the phone that took the card writes it down
        when {
            !sale.byCode -> log("auth_result", sale.amount, "payment_intent_id" to sale.intentId, "result" to result, *listOfNotNull(sale.stan?.let { "stan" to it }).toTypedArray())
            pi.id.isNotEmpty() -> log("auth_result", Money(pi.amount), "payment_intent_id" to pi.id, "result" to result, "txid" to sale.intentId)
        }
        if (result == "approved") seen(pi)
    }

    /** The sentence for a sale refused because operations stopped this version; null for another failure. */
    private fun stopped(e: Exception): String? = when {
        e !is ApiException -> null
        e.updateRequired -> Wording.UPDATE_SALE
        e.cardsOff -> Wording.CARDS_OFF_SALE
        else -> null
    }

    /** Why the platform refused a card sale. */
    private fun refusal(e: ApiException): String = stopped(e) ?: Wording.saleRefused(e.problem?.code, e.problem?.detail)

    private fun fail(amount: Money, message: String) {
        _state.value = CheckoutState.Declined(amount, message, taken?.first)
    }

    companion object {
        /**
         * The terminal's time for an authorization, in RFC 3339 with its seconds always written
         * ("…T22:03:00Z"). OffsetDateTime.toString() drops seconds that are zero ("…T22:03Z"),
         * which the platform refuses: one sale a minute would fail.
         */
        fun localTime(at: Instant): String =
            DateTimeFormatter.ISO_OFFSET_DATE_TIME.format(at.atOffset(ZoneOffset.UTC).withNano(0))

        /** How long after the bank asked for the PIN the phone that has the card takes to say so. */
        private const val PIN_WAIT_MILLIS = 10_000L

        const val PIN_AGAIN = "O banco do cliente pediu a senha de novo. Nenhum valor foi cobrado. Tente outro cartão ou Pix."
        const val CRYPTO_REVIEW = "O pagamento chegou e passa por uma verificação de segurança. A venda entra no saldo assim que ela terminar; acompanhe em Vendas. Pode seguir atendendo."
        const val CRYPTO_RETURN = "Venda em cripto não se desfaz pelo app. A venda continua valendo: para devolver, peça o endereço da carteira do cliente e envie pelo console (Cripto › Enviar)."

        /** The journal's result values (nostr/schemas/kind-7714). */
        fun journalResult(status: String): String = when (status) {
            "approved", "timeout", "canceled" -> status
            else -> "declined"
        }

        /** The payment a card was sent for, as the terminal's answer left it. */
        private fun paid(pi: PaymentIntent, r: TerminalResult, method: PayMethod): PaymentIntent = pi.copy(status = "captured", amountCaptured = pi.amount,
            latestAttempt = Attempt(card = r.card?.copy(funding = r.card.funding.ifEmpty { if (method == PayMethod.DEBIT) "debit" else "credit" })),
            receipt = r.receipt?.let { it.copy(claimUrl = it.claimUrl ?: it.claimQr) })

        /**
         * The answer to a card sale that never came, read off the payment once it has ended.
         * refused is why the platform did not take the card, when it said so.
         */
        fun answer(pi: PaymentIntent, refused: String? = null): TerminalResult {
            val a = pi.latestAttempt
            return when (pi.status) {
                "failed" -> TerminalResult(if (a?.declineCode == "authentication_required") "pin_required" else "declined", pi.id,
                    declineCode = a?.declineCode, customerMessage = a?.customerMessage, card = a?.card)
                "canceled" -> TerminalResult("canceled", pi.id, customerMessage = refused ?: Wording.NOT_SENT)
                else -> TerminalResult("approved", pi.id, card = a?.card, receipt = pi.receipt?.let { it.copy(claimQr = it.claimQr ?: it.claimUrl) })
            }
        }

        /** What a card sale shows once it has ended. */
        private fun cardEnd(sale: OpenSale, r: TerminalResult): CheckoutState = when (val o = outcome(sale.amount, r)) {
            is CheckoutState.Approved -> o.copy(intentId = sale.intentId, paidWith = sale.method,
                method = listOf(o.method, sale.label).filter { it.isNotEmpty() }.joinToString(" · "))
            else -> o
        }

        /** What a Pix or crypto charge shows once it has ended. */
        private fun qrEnd(sale: OpenSale, pi: PaymentIntent): CheckoutState = when (pi.status) {
            "processing" -> CheckoutState.Reviewing(sale.amount, CRYPTO_REVIEW)
            "canceled", "failed" -> CheckoutState.Declined(sale.amount, when {
                sale.byCode -> Wording.CODE_UNPAID
                sale.method == PayMethod.PIX -> "O Pix expirou sem pagamento. Nenhum valor entrou. Gere um novo QR Code."
                pi.latestAttempt?.status == "blocked" -> Wording.BLOCKED
                sale.step != null -> Wording.UNCONFIRMED
                else -> "A cobrança em cripto expirou sem pagamento. Nenhum valor entrou. Gere outra."
            })
            else -> CheckoutState.Approved(if (sale.byCode) Money(pi.amount) else sale.amount, sale.label.ifEmpty { sale.method.label }, pi.receipt?.claimUrl, null, true,
                intentId = pi.id, paidWith = sale.method, note = if (sale.byCode && pi.amount != sale.centavos) Wording.otherAmount(sale.amount) else null)
        }

        private fun qrResult(end: CheckoutState): String = when (end) {
            is CheckoutState.Approved -> "approved"
            is CheckoutState.Reviewing -> "under_review"
            else -> "canceled"
        }

        fun outcome(amount: Money, r: TerminalResult): CheckoutState = when (r.status) {
            "approved" -> CheckoutState.Approved(amount, listOfNotNull(r.card?.brand?.replaceFirstChar { it.uppercase() }, r.card?.last4?.let { "•••• $it" }).joinToString(" "),
                r.receipt?.claimQr, r.settlement?.netAvailable, r.settlement?.mode == "instant", r.settlement?.held == true,
                note = r.settlement?.let { Wording.saleNote(it.reserve, it.limited) })
            "timeout" -> CheckoutState.Declined(amount, "Tempo esgotado. Nenhum valor foi cobrado. Aproxime o cartão de novo.")
            // Reached only after a PIN went with the card: the checkout asks for it once (card()).
            "pin_required" -> CheckoutState.Declined(amount, PIN_AGAIN)
            else -> CheckoutState.Declined(amount, r.customerMessage ?: "Pagamento recusado pelo banco do cliente. Nenhum valor foi cobrado. Tente outro cartão ou Pix.")
        }

        private fun amountOf(s: CheckoutState): Money = when (s) {
            is CheckoutState.Entering -> s.amount
            is CheckoutState.ChoosingMethod -> s.amount
            is CheckoutState.Preparing -> s.amount
            is CheckoutState.WaitingForCard -> s.amount
            is CheckoutState.Authorizing -> s.amount
            is CheckoutState.Handed -> s.amount
            is CheckoutState.Checking -> Money.zero() // it may have been charged: the next sale starts afresh
            is CheckoutState.PixQr -> s.amount
            is CheckoutState.StaticQr -> s.amount
            is CheckoutState.CryptoQr -> s.amount
            is CheckoutState.Approved -> Money.zero()
            is CheckoutState.Undoing -> Money.zero()
            is CheckoutState.Cancelled -> Money.zero()
            is CheckoutState.Declined -> s.amount
            is CheckoutState.Arriving -> Money.zero()
            is CheckoutState.Reviewing -> Money.zero()
        }
    }
}
