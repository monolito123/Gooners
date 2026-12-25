package br.com.gooners.pay.ui

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.Card
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.saveable.listSaver
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.runtime.toMutableStateList
import androidx.compose.ui.Modifier
import androidx.compose.ui.semantics.LiveRegionMode
import androidx.compose.ui.semantics.liveRegion
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardCapitalization
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import br.com.gooners.pay.MainViewModel
import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.api.InvestorProfile
import br.com.gooners.pay.core.api.SuitabilityAnswers
import br.com.gooners.pay.core.invest.Investments
import br.com.gooners.pay.core.wording.Wording
import java.time.Instant
import java.time.LocalDate

/** The order somebody is writing; a position's "Vender" fills it in. */
internal class OrderForm(side: String = "buy", ticker: String = "", quantity: String = "", private var last: String = "") {
    var side by mutableStateOf(side)
    var ticker by mutableStateOf(ticker)
    var quantity by mutableStateOf(quantity)

    /** Empties it, once: what it said became an order. */
    fun became(order: String) {
        if (order == last) return
        last = order
        ticker = ""
        quantity = ""
    }

    companion object {
        val Saver = listSaver<OrderForm, String>({ listOf(it.side, it.ticker, it.quantity, it.last) }, { OrderForm(it[0], it[1], it[2], it[3]) })
    }
}

/** Buying and selling at B3 (docs/05 §2.9): the questions first, then a price, then the owner's finger, then what became of it. */
@Composable
internal fun OrderCard(vm: MainViewModel, b3: Investments.State, form: OrderForm, busy: Boolean, today: LocalDate) {
    LaunchedEffect(b3.result?.id) { b3.result?.let { form.became(it.id) } }
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            val profile = b3.profile
            val draft = b3.draft
            when {
                draft != null -> Priced(vm, draft, busy, today)
                profile == null || b3.questions -> Questions(vm, profile, busy)
                else -> Order(vm, profile, form, busy)
            }
            b3.result?.let {
                Text(Wording.orderDone(it, today), color = if (it.status == "executed" || it.status == "settled") MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.onSurface,
                    modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite })
            }
        }
    }
}

/** The three suitability questions, which come before any order (Resolução CVM 30). */
@Composable
private fun Questions(vm: MainViewModel, profile: InvestorProfile?, busy: Boolean) {
    val answers = rememberSaveable(profile, saver = listSaver({ it.toList() }, { it.toMutableStateList() })) {
        (profile?.answers?.let { listOf(it.horizon, it.tolerance, it.experience) } ?: listOf(-1, -1, -1)).toMutableStateList()
    }
    Text("Seu perfil de investidor", style = MaterialTheme.typography.titleMedium)
    Hint("Três perguntas antes de investir, como manda a CVM. O perfil é da loja, e você pode mudar as respostas quando quiser.")
    Wording.suitability.forEachIndexed { n, (_, words) ->
        Text(words.first(), fontWeight = FontWeight.SemiBold)
        words.drop(1).forEachIndexed { value, answer -> ChoiceChip(answers[n] == value, { answers[n] = value }, label = { Text(answer) }) }
    }
    PrimaryButton("Salvar respostas", enabled = !busy && answers.none { it < 0 }) { vm.answerSuitability(SuitabilityAnswers(answers[0], answers[1], answers[2])) }
    if (profile != null) TextButton({ vm.reviewSuitability(false) }, Modifier.fillMaxWidth(), border = controlBorder) { Text("Voltar") }
}

@Composable
private fun Order(vm: MainViewModel, profile: InvestorProfile, form: OrderForm, busy: Boolean) {
    val side = if (profile.buys) form.side else "sell"
    Text("Comprar ou vender na B3", style = MaterialTheme.typography.titleMedium)
    if (!profile.buys) Hint(Wording.CONSERVATIVE)
    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        if (profile.buys) ChoiceChip(side == "buy", { form.side = "buy" }, label = { Text("Comprar") })
        ChoiceChip(side == "sell", { form.side = "sell" }, label = { Text("Vender") })
    }
    OutlinedTextField(form.ticker, { form.ticker = it }, singleLine = true, modifier = Modifier.fillMaxWidth(), label = { Text("Código (ex.: PETR4, BOVA11)") },
        keyboardOptions = KeyboardOptions(KeyboardCapitalization.Characters, autoCorrectEnabled = false))
    OutlinedTextField(form.quantity, { form.quantity = it }, singleLine = true, modifier = Modifier.fillMaxWidth(), label = { Text(if (side == "buy") "Quantas comprar" else "Quantas vender") },
        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number))
    PrimaryButton("Ver preço", enabled = !busy && form.ticker.isNotBlank() && form.quantity.isNotBlank()) { vm.quoteShares(side, form.ticker, form.quantity) }
    TextButton({ vm.reviewSuitability(true) }, Modifier.fillMaxWidth(), border = controlBorder) { Text("Seu perfil: ${profile.profile}. Rever respostas") }
}

/** What the order comes to, before anybody commits to it. */
@Composable
private fun Priced(vm: MainViewModel, d: Investments.Draft, busy: Boolean, today: LocalDate) {
    val (q, e) = d.quote to d.estimate
    val now = Instant.now()
    val verb = if (e.side == "buy") "Comprar" else "Vender"
    Text("$verb ${e.quantity} ${q.ticker}", style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
    if (q.name != q.ticker) Hint(q.name)
    Text("Preço: ${Wording.lastPrice(q, now)}")
    Text("Valor: ${Money(e.gross).format()}")
    Text("Taxas da B3: ${Money(e.fees).format()}")
    Text(Wording.orderCost(e, today), fontWeight = FontWeight.Bold)
    Hint(Wording.orderTerms(q, e, now))
    Wording.standing(d.standing)?.let { Text(it, fontWeight = FontWeight.SemiBold, modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite }) }
    if (q.marketOpen) PrimaryButton(if (d.standing == Investments.Standing.UNANSWERED) "Confirmar de novo" else verb, enabled = !busy, onClick = vm::confirmOrder)
    TextButton(vm::dismissOrder, Modifier.fillMaxWidth(), border = controlBorder) { Text(if (q.marketOpen) "Desistir" else "Voltar") }
}
