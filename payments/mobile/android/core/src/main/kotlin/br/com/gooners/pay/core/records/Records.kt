package br.com.gooners.pay.core.records

import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.api.ApiException
import br.com.gooners.pay.core.api.Clock
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.PaymentIntent
import br.com.gooners.pay.core.api.SystemClock
import br.com.gooners.pay.core.nostr.Event
import br.com.gooners.pay.core.statements.Statement
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.sync.Mutex
import kotlinx.serialization.KSerializer
import kotlinx.serialization.Serializable
import kotlinx.serialization.builtins.ListSerializer
import kotlinx.serialization.json.Json
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneId
import kotlin.math.abs

/** Where the records are: files only this app reads, out of backups. */
interface RecordStore {
    fun names(): List<String>
    /** Null when there is none of that name. */
    fun read(name: String): String?
    fun write(name: String, text: String)
    fun delete(name: String)
}

/** What is here of one Brasília day. */
@Serializable
data class RecordedDay(
    /** YYYY-MM-DD. */
    val date: String,
    /** When the platform listed its sales, in seconds since the epoch; 0 until it has. */
    val asked: Long = 0,
    /** It did so after the day had ended: every sale is here. */
    val whole: Boolean = false,
    /** Its signed statement, once it is out. */
    val statement: RecordedStatement? = null,
    /** This phone sold something that no statement had when the phone last looked. */
    val open: Boolean = false,
    /** Those sales, by payment, once a statement should have had them. */
    val unlisted: Map<String, OwnSale> = emptyMap(),
) {
    /** Something about it needs the merchant's eyes. */
    val wrong: Boolean get() = unlisted.isNotEmpty() || statement?.ok == false
}

/** A statement in the list of days: its text is in a file of its own. */
@Serializable
data class RecordedStatement(
    val sales: Int = 0,
    val net: Long = 0,
    /** It passed every check on this phone (docs/03 §6.5). */
    val ok: Boolean = false,
)

/** What a customer was charged on this phone, and when the phone saw it approved. */
@Serializable
data class OwnSale(val centavos: Long, val at: Long)

/** The payments of a day, the newest first, and which of them this phone made. */
@Serializable
data class DaySales(val payments: List<PaymentIntent> = emptyList(), val own: Map<String, OwnSale> = emptyMap()) {
    /** What there is to show: not the charges that nobody paid or tried to. */
    val shown: List<PaymentIntent> get() = payments.filterNot { it.status == "requires_payment_method" || (it.status == "canceled" && it.amountCaptured == 0L) }
    val count: Int get() = payments.count { it.sold }
    val gross: Money get() = Money(payments.filter { it.sold }.sumOf { it.amountCaptured })
    val returned: Money get() = Money(payments.filter { it.sold }.sumOf { it.amountRefunded })
}

/**
 * The shop's sales and signed statements of the last [DAYS] days, kept on the phone to be read
 * without a connection (docs/03 §7.2). They come from the platform; what this phone sells is added
 * the moment a sale ends, and is looked for in the statements afterwards: the platform cannot leave
 * one of these sales out, or change its amount, without this phone noticing.
 */
class Records(private val store: RecordStore, private val clock: Clock = SystemClock) {
    @Serializable
    private data class Signed(val statement: Event, val root: Event)

    private val json = Json { ignoreUnknownKeys = true; explicitNulls = false }
    private val index = ListSerializer(RecordedDay.serializer())
    private val _days = MutableStateFlow(read(INDEX, index).orEmpty())
    /** The days there is something of, the newest first. */
    val days: StateFlow<List<RecordedDay>> = _days.asStateFlow()
    private val syncing = Mutex()
    /** Counts what was forgotten: an answer that comes after that writes nothing. */
    private var pairing = 0

    private fun <T> read(name: String, s: KSerializer<T>): T? = store.read(name)?.let { runCatching { json.decodeFromString(s, it) }.getOrNull() }

    private fun day(date: String): RecordedDay? = _days.value.find { it.date == date }

    @Synchronized
    private fun update(date: String, of: Int, f: (RecordedDay) -> RecordedDay) {
        if (of != pairing) throw CancellationException("this shop was forgotten")
        val next = f(day(date) ?: RecordedDay(date))
        save((_days.value.filter { it.date != date } + next).sortedByDescending { it.date })
    }

    private fun save(days: List<RecordedDay>) {
        store.write(INDEX, json.encodeToString(index, days))
        _days.value = days
    }

    /** A day's payments, as far as they are here. */
    fun sales(date: String): DaySales = read("$SALES$date", DaySales.serializer()) ?: DaySales()

    @Synchronized
    private fun keep(date: String, of: Int, f: (DaySales) -> DaySales) {
        if (of != pairing) throw CancellationException("this shop was forgotten")
        val had = sales(date)
        val next = f(had).let { s -> s.copy(payments = s.payments.map { it.copy(nextAction = null) }.sortedWith(NEWEST_FIRST)) }
        if (next != had) store.write("$SALES$date", json.encodeToString(DaySales.serializer(), next))
    }

    /** A payment this phone took, as the platform has it: when it is approved, and again when it is undone. */
    @Synchronized
    fun seen(p: PaymentIntent) {
        val date = brasiliaDay(runCatching { Instant.parse(p.createdAt).epochSecond }.getOrDefault(clock.now())).toString()
        keep(date, pairing) { s -> DaySales(s.payments.filter { it.id != p.id } + p, if (p.id in s.own) s.own else s.own + (p.id to OwnSale(p.amountCaptured.takeIf { it > 0 } ?: p.amount, clock.now()))) }
        update(date, pairing) { it.copy(open = true) }
    }

    /** Asks the platform for all the sales of a day. */
    suspend fun ask(a: GoonersPayApi.Authed, date: LocalDate) {
        val (of, now) = pairing to clock.now()
        val all = ArrayList<PaymentIntent>()
        do {
            val page = a.payments(date.toString(), all.lastOrNull()?.id)
            all += page.data
        } while (page.hasMore && page.data.isNotEmpty())
        val ids = all.mapTo(HashSet()) { it.id }
        keep(date.toString(), of) { s -> s.copy(payments = all + s.payments.filter { it.id in s.own && it.id !in ids }) } // its own sales stay, whatever the answer lacks
        update(date.toString(), of) { it.copy(asked = now, whole = now >= closes(date)) }
    }

    /**
     * Brings the last days up to date: today's sales, the statements that came out, and each past
     * day once. One request after another, the newest day first; after a failure the next time goes
     * on from there. It never asks for a finger. [keys] are the platform's, which signed the statements.
     */
    suspend fun sync(a: GoonersPayApi.Authed, keys: Set<String>) {
        if (!syncing.tryLock()) return
        try {
            val today = brasiliaDay(clock.now())
            trim(today)
            if (a.live && abs(clock.now() - (day(today.toString())?.asked ?: 0)) >= FRESH_SECONDS) ask(a, today)
            statements(a, today, keys)
            for (back in 1L until DAYS) {
                if (!a.live) return
                val date = today.minusDays(back)
                if (day(date.toString())?.whole != true) ask(a, date)
            }
            compare(a, today)
        } finally {
            syncing.unlock()
        }
    }

    @Synchronized
    private fun trim(today: LocalDate) {
        val first = today.minusDays(DAYS - 1).toString()
        if (_days.value.any { it.date < first }) save(_days.value.filter { it.date >= first })
        store.names().filter { it != INDEX && it.takeLast(first.length) < first }.forEach(store::delete)
    }

    /** Each statement is checked when it arrives; one that failed is fetched and checked again. */
    private suspend fun statements(a: GoonersPayApi.Authed, today: LocalDate, keys: Set<String>) {
        val of = pairing
        if (!a.live) return
        for (s in a.settlements(DAYS.toInt()).data) {
            if (s.date < today.minusDays(DAYS - 1).toString() || day(s.date)?.statement?.ok == true) continue
            if (!a.live) return
            val signed = Signed(a.statement(s.id), a.transparencyRoot(s.date).event)
            synchronized(this) {
                update(s.date, of) {
                    store.write("$STATEMENT${s.date}", json.encodeToString(Signed.serializer(), signed))
                    val checked = statement(s.date, a.session.merchantId, keys)
                    it.copy(statement = RecordedStatement(checked?.lines?.size ?: s.transactionCount, checked?.net ?: s.net, checked?.check?.ok == true))
                }
            }
        }
    }

    /** A day's statement, checked again each time it is read; null when it is not here, or cannot be read. */
    fun statement(date: String, merchantId: String, keys: Set<String>): Statement? = read("$STATEMENT$date", Signed.serializer())?.let { s ->
        runCatching { Statement.verify(s.statement, s.root, merchantId, keys) }.getOrNull()?.let { if (it.date == date) it else it.copy(check = it.check.copy(rootSigned = false)) }
    }

    /**
     * Looks for this phone's sales in the statements. A sale is in its day's, or in the next one
     * when its receipt was not ready by then: once that one is out too, a sale in none was left
     * out, or has another amount there.
     */
    private suspend fun compare(a: GoonersPayApi.Authed, today: LocalDate) {
        val of = pairing
        val open = _days.value.filter { it.open && it.date < today.toString() }
        if (open.isEmpty()) return
        val listed = _days.value.filter { it.statement != null && it.date >= open.last().date }
            .flatMap { statement(it.date, a.session.merchantId, emptySet())?.lines.orEmpty() }.mapTo(HashSet()) { it.receiptEventId to it.amount }
        var closed: LocalDate? = null
        for (d in open) {
            var s = sales(d.date)
            if (a.live && s.payments.any { it.id in s.own && it.receipt?.nostrEventId == null }) { // signed after the day was asked for
                ask(a, LocalDate.parse(d.date))
                s = sales(d.date)
            }
            val receipts = s.payments.associate { it.id to it.receipt?.nostrEventId }
            val lost = s.own.filter { (id, sale) -> receipts[id]?.let { it to sale.centavos } !in listed }
            if (lost.isNotEmpty() && closed == null) closed = lastClosed(a, today) ?: return
            update(d.date, of) { it.copy(open = lost.isNotEmpty(), unlisted = lost.filterValues { sale -> brasiliaDay(sale.at) < closed }) }
        }
    }

    /** The last day whose statements are out: they come out in order. */
    private suspend fun lastClosed(a: GoonersPayApi.Authed, today: LocalDate): LocalDate? {
        for (back in 1L..3L) {
            if (!a.live) return null
            try {
                a.transparencyRoot(today.minusDays(back).toString())
                return today.minusDays(back)
            } catch (e: ApiException) {
                if (e.status != 404) throw e
            }
        }
        return null
    }

    /** The sales a day's statement may list, by receipt: the day's, and those of the day before. */
    fun byReceipt(date: String): Map<String, PaymentIntent> =
        listOf(LocalDate.parse(date).minusDays(1).toString(), date).flatMap { sales(it).payments }.filter { it.receipt?.nostrEventId != null }.associateBy { it.receipt!!.nostrEventId!! }

    /** The phone leaves the shop: nothing of it stays here. */
    @Synchronized
    fun forget() {
        pairing++
        _days.value = emptyList()
        store.names().forEach(store::delete)
    }

    companion object {
        /** How many days are kept, today among them. */
        const val DAYS = 31L
        /** Today's sales are not asked for again before this. */
        const val FRESH_SECONDS = 60L
        private const val INDEX = "index"
        private const val SALES = "sales-"
        private const val STATEMENT = "statement-"
        private val BRASILIA = ZoneId.of("America/Sao_Paulo")
        private val NEWEST_FIRST = compareByDescending<PaymentIntent> { it.createdAt }.thenByDescending { it.id }

        fun brasiliaDay(epoch: Long): LocalDate = Instant.ofEpochSecond(epoch).atZone(BRASILIA).toLocalDate()

        /** An hour after a day's end the last of its sales have ended too, and its statement is made. */
        private fun closes(date: LocalDate): Long = date.plusDays(1).atTime(1, 0).atZone(BRASILIA).toEpochSecond()
    }
}
