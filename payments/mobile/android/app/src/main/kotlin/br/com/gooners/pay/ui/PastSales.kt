package br.com.gooners.pay.ui

import androidx.activity.compose.BackHandler
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.semantics.LiveRegionMode
import androidx.compose.ui.semantics.liveRegion
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import br.com.gooners.pay.DayPage
import br.com.gooners.pay.MainViewModel
import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.api.PaymentIntent
import br.com.gooners.pay.core.records.RecordedDay
import br.com.gooners.pay.core.records.Records
import br.com.gooners.pay.core.today.Today
import br.com.gooners.pay.core.wording.Wording
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneId
import java.time.format.DateTimeFormatter

private val Brasilia = ZoneId.of("America/Sao_Paulo")
private val HourMinute = DateTimeFormatter.ofPattern("HH:mm")

/** "14:32", of a moment as the API sends it. */
internal fun timeOfDay(iso: String): String = runCatching { Instant.parse(iso).atZone(Brasilia).format(HourMinute) }.getOrDefault("")

/** The sales of a day over the tab it was opened from (docs/03 §7.2), or one of them; false when no day is open. */
@Composable
internal fun dayPage(vm: MainViewModel, busy: Boolean): Boolean {
    val page by vm.day.collectAsStateWithLifecycle()
    val p = page ?: return false
    val sale = p.sales.payments.find { it.id == p.open }
    BackHandler(onBack = if (sale != null) ({ vm.openSale(null) }) else vm::leaveDay)
    if (sale != null) Sale(sale, p.day?.unlisted?.containsKey(sale.id) == true) { vm.openSale(null) } else Day(vm, p, busy)
    return true
}

/** A day's sales, the newest first, and the way to the days beside it. */
@Composable
private fun Day(vm: MainViewModel, p: DayPage, busy: Boolean) {
    val today = LocalDate.now(Brasilia)
    val missing = p.day?.unlisted.orEmpty()
    val shown = p.sales.shown
    LazyColumn(Modifier.fillMaxSize().padding(horizontal = 16.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
        item {
            Column(Modifier.padding(top = 12.dp, bottom = 8.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Title("Vendas de ${Wording.day(p.date, today)}")
                Text(Wording.sold(p.sales.count, p.sales.gross), style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
                if (!p.sales.returned.isZero) Text("Devolvido a clientes: ${p.sales.returned.format()}")
                if (missing.isNotEmpty()) Text(Wording.unlisted(missing.values, today), color = MaterialTheme.colorScheme.error)
                if (!p.fresh && !busy) {
                    Hint(Wording.kept(p.day, Instant.now(), Brasilia))
                    TextButton({ vm.openDay(p.date, ask = true) }, border = controlBorder) { Text("Atualizar") }
                }
                Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    TextButton({ vm.openDay(p.date.minusDays(1)) }, Modifier.weight(1f), enabled = p.date > today.minusDays(Records.DAYS - 1), border = controlBorder) { Text("‹ Dia anterior") }
                    TextButton({ vm.openDay(p.date.plusDays(1)) }, Modifier.weight(1f), enabled = p.date < today, border = controlBorder) { Text("Dia seguinte ›") }
                }
            }
        }
        items(shown, key = { it.id }) { s ->
            HorizontalDivider(color = semantic.border)
            Row(Modifier.fillMaxWidth().heightIn(min = Tokens.TouchMin).clickable(onClickLabel = "Ver a venda") { vm.openSale(s.id) }.padding(vertical = 6.dp),
                verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                Text(timeOfDay(s.createdAt), style = MaterialTheme.typography.bodyMedium.copy(fontFeatureSettings = "tnum"))
                Column(Modifier.weight(1f)) {
                    Text(Wording.paidBy(s))
                    s.description?.let { Hint(it) }
                    if (s.id in missing) Text(Wording.UNLISTED, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
                }
                Column(horizontalAlignment = Alignment.End, verticalArrangement = Arrangement.spacedBy(2.dp)) {
                    Text(Money(s.amount).format(), style = MaterialTheme.typography.bodyLarge.copy(fontFeatureSettings = "tnum"))
                    StatusChip(s.status)
                }
            }
        }
        item {
            Column(Modifier.padding(vertical = 12.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                if (shown.isEmpty() && !busy) Text("Nenhuma venda aqui.")
                Hint(Wording.cashApart(p.cash.size, Money(p.cash.sumOf { it.amount.centavos })))
                TextButton(vm::leaveDay, Modifier.fillMaxWidth(), border = controlBorder) { Text("Voltar") }
            }
        }
    }
}

/** One sale: what became of it, and its receipt again for a customer who comes back. */
@Composable
private fun Sale(s: PaymentIntent, missing: Boolean, back: () -> Unit) = Page {
    Title(Money(s.amount).format())
    StatusChip(s.status)
    if (missing) Text(Wording.UNLISTED, color = MaterialTheme.colorScheme.error)
    Text(Wording.paidBy(s))
    s.description?.let { Text(it) }
    Hint(Wording.moment(s.createdAt, Instant.now(), Brasilia).orEmpty())
    if (s.amountRefunded > 0) Text("Devolvido ao cliente: ${Money(s.amountRefunded).format()}")
    if (s.status == "failed") s.latestAttempt?.customerMessage?.let { Text(it) }
    s.receipt?.claimUrl?.let {
        Hint("Recibo para o cliente: ele aponta a câmera para o código.")
        Box(Modifier.fillMaxWidth(), contentAlignment = Alignment.Center) { QrCode(it, "QR Code do recibo") }
    }
    Hint("Número da venda, para o suporte")
    SelectionContainer { Text(s.id, fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall) }
    TextButton(back, Modifier.fillMaxWidth(), border = controlBorder) { Text("Voltar") }
}

/** What the phone found wrong in the statements, right under the balance. */
@Composable
internal fun RecordWarnings(days: List<RecordedDay>, today: LocalDate, open: (LocalDate) -> Unit) {
    val failed = days.filter { it.statement?.ok == false }.map { it.date }
    val missing = days.filter { it.unlisted.isNotEmpty() }
    SectionCard(Modifier.semantics { liveRegion = LiveRegionMode.Polite }) {
        WordChip("Confira", Today.Tone.ALERT)
        if (failed.isNotEmpty()) Text(Wording.failedStatements(failed, today))
        if (missing.isNotEmpty()) {
            Text(Wording.unlisted(missing.flatMap { it.unlisted.values }, today))
            SecondaryButton("Ver essas vendas") { open(LocalDate.parse(missing.last().date)) }
        }
    }
}

/** The way to the sales of today and of the days before. */
@Composable
internal fun PastSalesCard(open: () -> Unit) = SectionCard {
    CardHeader("Vendas por dia")
    Hint(Wording.RECORDS_ABOUT)
    SecondaryButton("Ver vendas de hoje", onClick = open)
}

/** The daily statements that are here, the newest first. */
@Composable
internal fun Statements(days: List<RecordedDay>, today: LocalDate, open: (String) -> Unit) = Column {
    SectionTitle("Extratos diários")
    Hint("Assinados pela goonersPAY e conferidos neste aparelho contra a raiz pública do dia.")
    val out = days.filter { it.statement != null }
    if (out.isEmpty()) Hint("O extrato de um dia sai depois da 1h do dia seguinte.")
    out.forEach { d ->
        val s = d.statement ?: return@forEach
        Row(Modifier.fillMaxWidth().heightIn(min = Tokens.TouchMin).clickable(onClickLabel = "Conferir o extrato") { open(d.date) }.padding(vertical = 6.dp),
            horizontalArrangement = Arrangement.SpaceBetween, verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                Text(Wording.day(d.date, today).replaceFirstChar { it.uppercase() })
                if (s.ok) Hint((if (s.sales == 1) "1 venda" else "${s.sales} vendas") + " · conferido ›")
                else Text("Não conferiu ›", style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.error)
            }
            Text(Money(s.net).format(), fontWeight = FontWeight.SemiBold)
        }
    }
    Spacer(Modifier.height(4.dp))
}
