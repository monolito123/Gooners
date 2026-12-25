package br.com.gooners.pay.core.remote

import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.api.Clock
import br.com.gooners.pay.core.api.Device
import br.com.gooners.pay.core.api.SystemClock
import br.com.gooners.pay.core.checkout.PayMethod
import br.com.gooners.pay.core.nostr.Event
import br.com.gooners.pay.core.nostr.GiftWrap
import br.com.gooners.pay.core.remote.ChargeMessage.Action
import br.com.gooners.pay.core.remote.ChargeMessage.State
import br.com.gooners.pay.core.wording.Wording
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.delay
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.channelFlow
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.onEach
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch

/** Another phone of the shop that can take a card now. */
data class CardPhone(
    /** Its device key, which stays the same. */
    val device: String,
    val name: String,
)

/** A card sale that one phone of the shop asks another to take. */
data class Asked(
    val payment: String,
    val amount: Money,
    /** Credit or debit. */
    val method: PayMethod,
    val installments: Int = 1,
    /** What it is for, when the phone that asks says so. */
    val display: String? = null,
    /** The name of the phone that asks. */
    val from: String = "",
)

/** What the phone that was asked says of the sale. */
data class Answer(
    /** Null while it has said nothing. */
    val state: State? = null,
    /** The payment that goes on with the card's PIN ([ChargeMessage.goesOnAs]). */
    val goesOnAs: String? = null,
    /** Nothing was heard from it for a while. It is asked all the same. */
    val silent: Boolean = false,
    /** Because this phone itself does not reach the others now. */
    val apart: Boolean = false,
) {
    /** The card was read there: the sale cannot be called off any more. */
    val sent: Boolean get() = state == State.AUTHORIZING || state == State.APPROVED || state == State.DECLINED
}

/**
 * The shop's phones among themselves (docs/03 §4.6): a card sale made on one of them is paid on another,
 * which has the reader, or the customer. They only say to each other what to do and how it goes. The
 * payment is made, charged and ended at the platform, and what it says of the payment is what counts.
 *
 * The phone that asks asks again every few seconds, and the other says each time how the sale stands: so
 * nothing depends on one message arriving, and a phone nobody asks any more takes the sale off its screen.
 */
class Colleagues(
    private val me: MessageIdentity,
    private val line: Line,
    private val scope: CoroutineScope,
    /** The shop's root key; empty while this phone does not know it. */
    private val root: () -> String,
    /** The shop's phones, from the platform; null when it cannot be asked without somebody's finger. */
    private val phonesNow: suspend () -> List<Device>?,
    /** This phone is in the middle of a sale. */
    private val busy: () -> Boolean,
    /** This phone takes cards now. */
    private val takesCards: () -> Boolean = { true },
    private val clock: Clock = SystemClock,
    private val againMillis: Long = 3_000,
    /** After so many seconds without an answer, the one who waits is told. */
    private val silentAfter: Long = 10,
) {
    private val _phones = MutableStateFlow<List<Device>>(emptyList())
    /** The shop's phones as the platform last said. */
    val phones: StateFlow<List<Device>> = _phones.asStateFlow()
    private var askedAt = 0L
    /** The relays the session names. A platform without any has no phones that reach each other. */
    @Volatile private var relays: List<String> = emptyList()

    private val _request = MutableStateFlow<Asked?>(null)
    /** What another phone asks for: on the screen until somebody here answers, or that phone gives up. */
    val request: StateFlow<Asked?> = _request.asStateFlow()

    /** A sale this phone was asked to take. It is remembered for a while: its messages may come late. */
    private class Job(val asked: Asked, val device: String, var key: String, val ttl: Long, var heardAt: Long, var state: State) {
        var goesOnAs: String? = null
        val calledOff = MutableStateFlow(false)
    }

    private val jobs = LinkedHashMap<String, Job>()

    /** A sale this phone handed over, for as long as the checkout follows it. */
    private class Waiting(val device: String, var heardAt: Long) {
        val answer = MutableStateFlow(Answer())
    }

    private val waiting = HashMap<String, Waiting>()

    init {
        scope.launch {
            line.heard.collect {
                try {
                    hear(it)
                } catch (_: IllegalArgumentException) { // whoever sent it, it is not what a phone of the shop says
                }
            }
        }
    }

    // ---- the shop's phones ----

    fun know(devices: List<Device>) {
        _phones.value = devices
    }

    /** This phone leaves the shop. */
    fun forget() = synchronized(this) {
        _phones.value = emptyList()
        _request.value = null
        jobs.clear()
        askedAt = 0
    }

    /** Asks the platform which phones the shop has, unless it has just been asked; false without an answer. */
    suspend fun refresh(): Boolean {
        synchronized(this) {
            if (clock.now() - askedAt < 10) return false
            askedAt = clock.now()
        }
        val now = try {
            phonesNow()
        } catch (_: Exception) {
            currentCoroutineContext().ensureActive()
            return false
        }
        if (now == null) synchronized(this) { askedAt = 0 } else know(now) // nobody was asked: the next one may be
        return now != null
    }

    /** Keeps the line up over the relays [named] by the session until cancelled, for as long as the shop has another phone. */
    suspend fun stay(named: Flow<List<String>>) = combine(named.onEach { relays = it }, _phones) { r, phones -> r.takeIf { phones.count { it.status == "active" } > 1 }.orEmpty() }
        .distinctUntilChanged().collectLatest(line::stay)

    /** The others that can take a card now, the one used last first: each has a terminal, and its app has been open today. */
    fun cardPhones(): List<CardPhone> = _phones.value
        .filter { relays.isNotEmpty() && it.status == "active" && it.terminalId != null && it.pubkey != me.vouched?.device && messageKey(it) != null }
        .sortedByDescending { it.lastSeenAt.orEmpty() }
        .map { CardPhone(it.pubkey, Wording.phone(it)) }

    private fun messageKey(d: Device): String? = d.messageKey?.takeIf { it.vouchedBy(d.pubkey, clock.now()) }?.pubkey

    private fun phone(device: String): Device? = _phones.value.find { it.status == "active" && it.pubkey == device }

    // ---- what comes ----

    private suspend fun hear(wrap: Event) {
        val inner = GiftWrap.open(wrap, me.keys) ?: return
        val heard = ChargeMessage.read(inner, root(), clock.now()) ?: return
        // The device key it names is one of the shop's: the platform is asked about one this phone has not heard of.
        val from = phone(heard.device) ?: refresh().let { phone(heard.device) } ?: return
        when (heard.message.action) {
            Action.CHARGE -> asked(heard, from)
            Action.CANCEL -> calledOff(heard, from)
            Action.STATUS -> answered(heard)
        }
    }

    private fun say(to: String, m: ChargeMessage) {
        val vouched = me.vouched ?: return
        val shop = root().ifEmpty { return }
        line.send(GiftWrap.wrap(m.event(to, shop, me.keys, vouched, clock.now()), me.keys, to))
    }

    // ---- the phone that is asked ----

    private fun job(h: ChargeMessage.Heard, from: Device, state: State): Job? {
        val m = h.message
        if (m.amount.currency != "BRL" || m.amount.exponent != 2 || m.amount.value !in 1..Money.MAX_KEYPAD) return null
        val method = if (m.method == ChargeMessage.Method.DEBIT) PayMethod.DEBIT else PayMethod.CREDIT
        val asked = Asked(m.payment, Money(m.amount.value), method, (m.installments ?: 1).coerceIn(1, 21), m.display?.take(40)?.ifBlank { null }, Wording.phone(from))
        return Job(asked, h.device, h.key, m.ttl, clock.now(), state).also { jobs[m.payment] = it }
    }

    private fun asked(h: ChargeMessage.Heard, from: Device) {
        val j = synchronized(this) {
            jobs.values.removeAll { clock.now() - it.heardAt > REMEMBERED && it.state != State.CHARGING && it.state != State.AUTHORIZING }
            val known = jobs[h.message.payment]
            if (known != null && known.device != h.device) return // only the phone that asked goes on asking
            known?.apply { key = h.key; heardAt = clock.now() } ?: run {
                if (h.message.method == null) return
                val state = if (!takesCards()) State.UNABLE else if (busy() || _request.value != null) State.BUSY else State.SHOWN
                val new = job(h, from, state) ?: return
                if (state == State.SHOWN) {
                    _request.value = new.asked
                    watch(new)
                }
                new
            }
        }
        answer(j)
    }

    /** Takes a sale nobody asks for any more off the screen. Asked for again, it comes back. */
    private fun watch(j: Job) = scope.launch {
        while (true) {
            delay(againMillis / 3)
            synchronized(this@Colleagues) {
                if (_request.value?.payment != j.asked.payment) return@launch
                if (clock.now() - j.heardAt > j.ttl) {
                    _request.value = null
                    jobs.remove(j.asked.payment)
                    return@launch
                }
            }
        }
    }

    private fun calledOff(h: ChargeMessage.Heard, from: Device) {
        val j = synchronized(this) {
            val j = jobs[h.message.payment] ?: job(h, from, State.ENDED) ?: return // what it takes back may come after it
            if (j.device != h.device) return
            if (j.state == State.SHOWN || j.state == State.CHARGING) {
                j.state = State.ENDED
                if (_request.value?.payment == j.asked.payment) _request.value = null
                j.calledOff.value = true
            }
            j
        }
        answer(j)
    }

    private fun answer(j: Job) {
        val m = synchronized(this) { ChargeMessage(Action.STATUS, j.asked.payment, ChargeMessage.Amount(j.asked.amount.centavos), state = j.state, goesOnAs = j.goesOnAs) }
        say(j.key, m)
    }

    /** A sale of another phone that this one takes: the checkout says how it goes. */
    inner class Taking internal constructor(private val payment: String) {
        private val job = checkNotNull(jobs[payment])
        val asked: Asked get() = job.asked
        /** True once the phone that asked took it back, before the card was read. */
        val calledOff: StateFlow<Boolean> = job.calledOff.asStateFlow()

        fun says(state: State, goesOnAs: String? = null) {
            synchronized(this@Colleagues) {
                job.state = state
                job.heardAt = clock.now()
                goesOnAs?.let { job.goesOnAs = it }
            }
            answer(job)
        }
    }

    /** "Cobrar": somebody here takes the sale on the screen. Null when it has just gone. */
    fun accept(): Taking? {
        val taken = synchronized(this) {
            val a = _request.value ?: return null
            _request.value = null
            Taking(a.payment)
        }
        return taken.also { it.says(State.CHARGING) }
    }

    /** "Agora não". */
    fun refuse() {
        val refused = synchronized(this) {
            val a = _request.value ?: return
            _request.value = null
            Taking(a.payment)
        }
        refused.says(State.REFUSED)
    }

    // ---- the phone that asks ----

    /**
     * Asks [phone] to take [sale], again and again for as long as somebody listens, and passes on each
     * change in what it answers. It never ends by itself: how the sale ends is what the platform says.
     */
    fun hand(phone: CardPhone, sale: Asked): Flow<Answer> = channelFlow {
        val w = Waiting(phone.device, clock.now())
        synchronized(this@Colleagues) { waiting[sale.payment] = w }
        launch { w.answer.combine(line.up) { a, up -> a.copy(apart = a.silent && !up) }.distinctUntilChanged().collect { send(it) } }
        try {
            line.wake()
            // Its app may have been closed and opened since the list was loaded: it has another message key then.
            launch { if (refresh()) ask(phone, sale) }
            while (true) {
                ask(phone, sale)
                delay(againMillis)
                if (clock.now() - synchronized(this@Colleagues) { w.heardAt } < silentAfter) continue
                w.answer.update { it.copy(silent = true) }
                line.wake()
                refresh()
            }
        } finally {
            synchronized(this@Colleagues) { waiting.remove(sale.payment, w) }
        }
    }

    /** Takes back what [phone] was asked. When this is lost, it hears nothing more, and the platform refuses its card. */
    fun callOff(phone: CardPhone, sale: Asked) {
        keyOf(phone)?.let { say(it, ChargeMessage(Action.CANCEL, sale.payment, ChargeMessage.Amount(sale.amount.centavos))) }
    }

    private fun keyOf(p: CardPhone): String? = phone(p.device)?.messageKey?.pubkey

    private fun ask(p: CardPhone, s: Asked) = keyOf(p)?.let {
        say(it, ChargeMessage(Action.CHARGE, s.payment, ChargeMessage.Amount(s.amount.centavos),
            if (s.method == PayMethod.DEBIT) ChargeMessage.Method.DEBIT else ChargeMessage.Method.CREDIT, s.installments.takeIf { n -> n > 1 }, s.display))
    }

    private fun answered(h: ChargeMessage.Heard) {
        val state = h.message.state ?: return
        synchronized(this) {
            val w = waiting[h.message.payment]?.takeIf { it.device == h.device } ?: return
            w.heardAt = clock.now()
            w.answer.value = Answer(state, h.message.goesOnAs)
        }
    }

    private companion object {
        /** For how many seconds a sale that ended here is remembered: longer than a message about it can take. */
        const val REMEMBERED = 600L
    }
}
