package br.com.gooners.pay.ui

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import androidx.activity.compose.BackHandler
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.semantics.LiveRegionMode
import androidx.compose.ui.semantics.liveRegion
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardCapitalization
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import br.com.gooners.pay.LinkForm
import br.com.gooners.pay.MainViewModel
import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.api.PaymentLink
import br.com.gooners.pay.core.api.ProfileContent
import br.com.gooners.pay.core.today.Today
import br.com.gooners.pay.core.wording.Wording

/** The link somebody is writing, or the one that is open, over the tab it was opened from (docs/05 §2.10); false when there is none. */
@Composable
internal fun linkPage(vm: MainViewModel, busy: Boolean): Boolean {
    val form by vm.linkForm.collectAsStateWithLifecycle()
    val s by vm.links.state.collectAsStateWithLifecycle()
    val writing = form
    val shown = s.shown
    if (writing == null && shown == null) return false
    BackHandler(onBack = vm::leaveLink)
    if (writing != null) NewLink(vm, writing, busy) else if (shown != null) Link(vm, shown, busy)
    return true
}

/** A new link. From the keypad it comes with its amount, and one customer pays it. */
@Composable
private fun NewLink(vm: MainViewModel, form: LinkForm, busy: Boolean) = Page {
    var title by rememberSaveable { mutableStateOf(if (form.amount != null) "Compra" else "") }
    var amount by rememberSaveable { mutableStateOf(form.amount?.decimal()?.replace('.', ',').orEmpty()) }
    var once by rememberSaveable { mutableStateOf(form.amount != null) }
    var days by rememberSaveable { mutableStateOf(if (form.amount != null) 7 else null) }
    Title("Novo link")
    Hint(Wording.LINK_ABOUT)
    OutlinedTextField(title, { title = it }, label = { Text("O que está sendo pago") }, singleLine = true,
        keyboardOptions = KeyboardOptions(capitalization = KeyboardCapitalization.Sentences), modifier = Modifier.fillMaxWidth())
    OutlinedTextField(amount, { amount = it }, label = { Text("Valor (ex.: 45,00)") }, singleLine = true,
        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Decimal), modifier = Modifier.fillMaxWidth())
    SectionTitle("Quem paga")
    Choices(listOf(false to "Qualquer cliente", true to "Um cliente só, uma vez"), once) {
        once = it
        if (it && days == null) days = 7 // what one customer owes always has an end
    }
    SectionTitle("Vale por quanto tempo")
    Choices(listOfNotNull((null to "Sem prazo").takeUnless { once }, 0 to "Só hoje", 7 to "7 dias", 30 to "30 dias"), days) { days = it }
    PrimaryButton("Criar link", enabled = !busy) { vm.createLink(title, amount, once, days) }
    TextButton(vm::leaveLink, Modifier.fillMaxWidth(), border = controlBorder) { Text("Voltar") }
}

/** One link: the code and the address to give to customers, and how to end it. */
@Composable
private fun Link(vm: MainViewModel, l: PaymentLink, busy: Boolean) = Page {
    val context = LocalContext.current
    val shop = vm.settings.tradeName
    val price = Money(l.amount).format()
    var asking by rememberSaveable(l.id) { mutableStateOf(false) }
    Title(l.title)
    Text(price, style = MaterialTheme.typography.headlineMedium, fontWeight = FontWeight.Bold)
    if (l.status == "paid") { // it may have been waited for with this page open
        Text(Wording.link(l), style = MaterialTheme.typography.headlineMedium, color = semantic.successText, modifier = Modifier.semantics { liveRegion = LiveRegionMode.Assertive })
    } else {
        Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp), modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite }) {
            LinkChip(l)
            Wording.linkPaid(l)?.let { Hint(it) }
        }
    }
    if (l.open) {
        Wording.linkUntil(l)?.let { Hint(it) }
        Box(Modifier.fillMaxWidth(), contentAlignment = Alignment.Center) { QrCode(l.url, "QR Code do link, ${Money(l.amount).spoken()}") }
        Hint(Wording.LINK_SCAN)
        Text(l.url, fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall)
        if (l.singleUse) Hint(Wording.LINK_SECRET)
        PrimaryButton("Mandar ao cliente") { shareText(context, Wording.linkMessage(shop, l)) }
        SecondaryButton("Compartilhar para imprimir") { sharePoster(context, shop, l.url, listOf(l.title, price), listOf(Wording.LINK_SCAN, l.url), "link.png") }
        TextButton({ context.getSystemService(ClipboardManager::class.java)?.setPrimaryClip(ClipData.newPlainText("Link de pagamento", l.url)) },
            Modifier.fillMaxWidth(), border = controlBorder) { Text("Copiar endereço") }
        if (asking) {
            Text(Wording.closeLink(l))
            SecondaryButton("Encerrar", enabled = !busy) {
                asking = false
                vm.closeLink()
            }
            TextButton({ asking = false }, Modifier.fillMaxWidth(), border = controlBorder) { Text("Manter") }
        } else {
            TextButton({ asking = true }, Modifier.fillMaxWidth(), border = controlBorder) { Text("Encerrar", color = MaterialTheme.colorScheme.error) }
        }
    } else if (l.status == "closed") {
        Hint(Wording.LINK_CLOSED)
    }
    TextButton(vm::leaveLink, Modifier.fillMaxWidth(), border = controlBorder) { Text("Voltar") }
}

@Composable
private fun LinkChip(l: PaymentLink) = WordChip(Wording.link(l), when {
    l.open && l.singleUse -> Today.Tone.ATTENTION
    l.open || l.status == "paid" -> Today.Tone.POSITIVE
    else -> Today.Tone.NEUTRAL
})

internal fun shareText(context: Context, text: String) =
    context.startActivity(Intent.createChooser(Intent(Intent.ACTION_SEND).setType("text/plain").putExtra(Intent.EXTRA_TEXT, text), null))

/** The shop's links, the newest first, with what came in through them. */
@Composable
internal fun LinksCard(vm: MainViewModel, busy: Boolean) = SectionCard {
    val s by vm.links.state.collectAsStateWithLifecycle()
    CardHeader("Links de pagamento")
    if (s.links.isNullOrEmpty()) Hint(Wording.LINK_ABOUT)
    s.links.orEmpty().forEach { l ->
        Row(Modifier.fillMaxWidth().heightIn(min = Tokens.TouchMin).clickable(onClickLabel = "Abrir o link") { vm.openLink(l) }.padding(vertical = 4.dp),
            verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            Column(Modifier.weight(1f)) {
                Text(l.title)
                Hint(listOfNotNull(Money(l.amount).format(), Wording.linkPaid(l)).joinToString(" · "))
            }
            LinkChip(l)
        }
    }
    if (s.next != null) TextButton(vm::moreLinks, Modifier.fillMaxWidth(), enabled = !busy, border = controlBorder) { Text("Mostrar mais") }
    SecondaryButton("Novo link", enabled = !busy) { vm.writeLink() }
}

/** The shop's public name, and the profile its root key signs: on the owner's phone (docs/02 §8.11). */
@Composable
internal fun PublicCard(vm: MainViewModel, busy: Boolean) {
    val s by vm.links.state.collectAsStateWithLifecycle()
    val p = s.profile ?: return
    HorizontalDivider()
    SectionTitle("Nome público")
    Hint(Wording.publicName(p))
    var name by rememberSaveable(p.name) { mutableStateOf(p.name.orEmpty()) }
    OutlinedTextField(name, { name = it }, label = { Text("Nome") }, placeholder = { Text("minha-loja") }, singleLine = true,
        keyboardOptions = KeyboardOptions(capitalization = KeyboardCapitalization.None, autoCorrectEnabled = false, keyboardType = KeyboardType.Ascii), modifier = Modifier.fillMaxWidth())
    SecondaryButton(if (p.name == null) "Escolher nome" else "Mudar nome", enabled = !busy && name.isNotBlank() && name.trim() != p.name) { vm.renameShop(name) }
    val out = p.published
    if (p.profile == null && out == null) return
    SectionTitle("Perfil no Nostr")
    p.profile?.let { Text(it.nip05, fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall) }
    Hint(if (out == null) Wording.PROFILE_ABOUT else if (out.current) Wording.PROFILE_OUT else Wording.PROFILE_OLD)
    var asking by rememberSaveable(out?.eventId) { mutableStateOf("") }
    val propose = p.profile?.takeIf { out?.current != true }
    when {
        asking == "sign" && propose != null -> Proposed(propose, busy, sign = { vm.publishProfile(propose) }) { asking = "" }
        asking == "withdraw" && out != null -> {
            Text(Wording.PROFILE_WITHDRAW)
            SecondaryButton("Tirar do ar", enabled = !busy, onClick = vm::withdrawProfile)
            TextButton({ asking = "" }, Modifier.fillMaxWidth(), border = controlBorder) { Text("Manter") }
        }
        else -> {
            if (propose != null) SecondaryButton("Conferir e assinar", enabled = !busy) { asking = "sign" }
            if (out != null) TextButton({ asking = "withdraw" }, Modifier.fillMaxWidth(), border = controlBorder) { Text("Tirar do ar") }
        }
    }
}

/** Everything the root key is about to say in public. */
@Composable
private fun Proposed(p: ProfileContent, busy: Boolean, sign: () -> Unit, back: () -> Unit) {
    Wording.profile(p).forEach { (what, says) ->
        Column {
            Hint(what)
            Text(says)
        }
    }
    PrimaryButton("Assinar e publicar", enabled = !busy, onClick = sign)
    TextButton(back, Modifier.fillMaxWidth(), border = controlBorder) { Text("Voltar") }
}
