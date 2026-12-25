package br.com.gooners.pay.ui

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Intent
import androidx.compose.animation.core.Animatable
import androidx.compose.animation.core.LinearEasing
import androidx.compose.animation.core.tween
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.combinedClickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.text.BasicText
import androidx.compose.foundation.text.TextAutoSize
import androidx.compose.material3.NavigationBar
import androidx.compose.material3.NavigationBarItem
import androidx.compose.material3.NavigationBarItemDefaults
import androidx.compose.material3.Icon
import androidx.compose.material3.SuggestionChip
import androidx.compose.material3.SuggestionChipDefaults
import androidx.compose.material3.Surface
import androidx.compose.material3.Switch
import androidx.compose.material3.TimeInput
import androidx.compose.material3.rememberTimePickerState
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableLongStateOf
import androidx.compose.ui.graphics.Path
import androidx.compose.ui.graphics.PathMeasure
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.StrokeJoin
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.platform.LocalContext
import androidx.core.net.toUri
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.unit.IntOffset
import br.com.gooners.pay.AssetsState
import br.com.gooners.pay.MoneyState
import br.com.gooners.pay.core.api.PayoutTerms
import br.com.gooners.pay.core.api.PixCode
import br.com.gooners.pay.core.api.PixDestination
import br.com.gooners.pay.core.checkout.CheckoutController
import br.com.gooners.pay.core.checkout.Connection
import br.com.gooners.pay.core.checkout.KeypadSales
import br.com.gooners.pay.core.checkout.PayMethod
import br.com.gooners.pay.core.journal.Journal
import br.com.gooners.pay.core.today.Today
import br.com.gooners.pay.core.wording.Wording
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import java.math.BigDecimal
import java.math.RoundingMode
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneId
import java.time.format.DateTimeFormatter
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.ColumnScope
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Badge
import androidx.compose.material3.BadgedBox
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.Card
import androidx.compose.material3.Checkbox
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.SnackbarHost
import androidx.compose.material3.SnackbarHostState
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.semantics.LiveRegionMode
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.liveRegion
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardCapitalization
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import br.com.gooners.pay.BuildConfig
import br.com.gooners.pay.MainViewModel
import br.com.gooners.pay.Screen
import br.com.gooners.pay.StatementPage
import br.com.gooners.pay.Tab as AppTab
import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.auth.DeviceList
import br.com.gooners.pay.core.auth.ShopPhone
import br.com.gooners.pay.core.checkout.CheckoutState
import br.com.gooners.pay.core.checkout.OpenSale
import br.com.gooners.pay.core.nostr.Bech32
import br.com.gooners.pay.core.remote.Asked
import br.com.gooners.pay.core.remote.CardPhone
import br.com.gooners.pay.core.sandbox.SandboxCardReader
import br.com.gooners.pay.core.sandbox.TestCardChoice
import com.journeyapps.barcodescanner.ScanContract
import com.journeyapps.barcodescanner.ScanOptions

/** The app; [bright] is the light sensor's verdict, for the sunlight offer (docs/06 §3). */
@Composable
fun AppRoot(vm: MainViewModel, bright: Boolean = false) {
    val screen by vm.screen.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    val message by vm.message.collectAsStateWithLifecycle()
    val stopped by vm.stopped.collectAsStateWithLifecycle()
    val sunlightAuto by vm.sunlightAuto.collectAsStateWithLifecycle()
    // "Agora não" holds until the light drops; the next bright spell offers again.
    var offerDismissed by rememberSaveable { mutableStateOf(false) }
    LaunchedEffect(bright) { if (!bright) offerDismissed = false }
    val snackbar = remember { SnackbarHostState() }
    LaunchedEffect(message) {
        message?.let {
            snackbar.showSnackbar(it)
            vm.dismissMessage()
        }
    }
    Scaffold(snackbarHost = { SnackbarHost(snackbar) }) { pad ->
        Column(Modifier.fillMaxSize().padding(pad)) {
            if (busy) LinearProgressIndicator(Modifier.fillMaxWidth()) else Spacer(Modifier.height(4.dp))
            if (screen == Screen.Home && bright && !sunlightAuto && !offerDismissed) {
                SunlightOffer(accept = { vm.setSunlightAuto(true) }, dismiss = { offerDismissed = true })
            }
            if (stopped) UpdateScreen(busy, vm::askAgain) else when (val s = screen) {
                Screen.Loading -> Box(Modifier.fillMaxSize().padding(16.dp), contentAlignment = Alignment.Center) {
                    if (busy) CircularProgressIndicator() else PrimaryButton("Tentar de novo") { vm.resume() }
                }
                Screen.Setup -> SetupScreen(vm, busy)
                is Screen.Backup -> BackupScreen(s.nsec, busy, vm::backedUp)
                is Screen.AwaitingApproval -> AwaitingApprovalScreen(s, busy, vm)
                is Screen.KeepDevices -> KeepDevicesScreen(s, busy, vm::keepDevices, vm::cancelPairing)
                Screen.Home -> HomeScreen(vm)
            }
        }
    }
    val asked by vm.colleagues.request.collectAsStateWithLifecycle()
    asked?.takeIf { screen == Screen.Home && !stopped }?.let { AskedDialog(it, vm.feedback, vm::takeAsked, vm.colleagues::refuse) }
    val sale by vm.checkout.state.collectAsStateWithLifecycle()
    val view = LocalView.current
    val awake = sale.waits || asked != null
    DisposableEffect(awake) {
        view.keepScreenOn = awake
        onDispose { view.keepScreenOn = false }
    }
}

/** Another phone of the shop asks this one to take a card (docs/05 §2.11). Only its two buttons answer. */
@Composable
private fun AskedDialog(a: Asked, feedback: Feedback, take: () -> Unit, refuse: () -> Unit) {
    val view = LocalView.current
    LaunchedEffect(a.payment) { feedback.asked(view) }
    AlertDialog(
        onDismissRequest = {},
        title = { Text(Wording.asks(a.from)) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Amount(a.amount)
                Text(if (a.installments > 1) "Crédito em ${a.installments}×" else a.method.label, textAlign = TextAlign.Center, modifier = Modifier.fillMaxWidth())
                a.display?.let { Hint(it) }
            }
        },
        confirmButton = { PrimaryButton("Cobrar", onClick = take) },
        dismissButton = { TextButton(refuse, Modifier.fillMaxWidth(), border = controlBorder) { Text("Agora não") } },
    )
}

/**
 * Offered when the light sensor reads bright sun; once accepted the theme follows the light by
 * itself. Drawn in the theme's own text colour as background, the strongest contrast it has.
 */
@Composable
private fun SunlightOffer(accept: () -> Unit, dismiss: () -> Unit) {
    Column(
        Modifier.fillMaxWidth().background(semantic.textPrimary).padding(horizontal = 16.dp, vertical = 8.dp)
            .semantics { liveRegion = LiveRegionMode.Polite },
    ) {
        Text("Sol forte? O tema para sol deixa a tela branca, com letras pretas e maiores.", color = semantic.canvas)
        Row(Modifier.align(Alignment.End), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            TextButton(dismiss, colors = ButtonDefaults.textButtonColors(contentColor = semantic.canvas)) { Text("Agora não") }
            Button(accept, colors = ButtonDefaults.buttonColors(containerColor = semantic.canvas, contentColor = semantic.textPrimary)) { Text("Usar sempre") }
        }
    }
}

@Composable
internal fun Page(content: @Composable () -> Unit) {
    Column(
        Modifier.fillMaxSize().verticalScroll(rememberScrollState()).padding(horizontal = 16.dp, vertical = 12.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) { content() }
}

@Composable
internal fun Title(text: String) = Text(text, style = MaterialTheme.typography.headlineSmall, fontWeight = FontWeight.SemiBold)

@Composable
internal fun Hint(text: String) = Text(text, style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)

@Composable
internal fun PrimaryButton(text: String, enabled: Boolean = true, onClick: () -> Unit) =
    Button(onClick, enabled = enabled, modifier = Modifier.fillMaxWidth().heightIn(min = Tokens.TouchMin), colors = filledColors(),
        elevation = filledElevation(), border = controlBorder) { Text(text) }

/** A filled button's colours: in sunlight, mint with a black label (docs/06 §3). */
@Composable
private fun filledColors() =
    if (LocalSunlight.current) ButtonDefaults.buttonColors(containerColor = semantic.actionFill, contentColor = semantic.onAction) else ButtonDefaults.buttonColors()

/** No shadow under a pressed button in sunlight. */
@Composable
private fun filledElevation() = if (LocalSunlight.current) null else ButtonDefaults.buttonElevation()

/** Operations stopped this version of the app: nothing goes on here until it is updated (docs/05 §2.4). */
@Composable
private fun UpdateScreen(busy: Boolean, retry: () -> Unit) = Page {
    Title("Atualize o app")
    Text(Wording.UPDATE)
    UpdateButton { label, open -> PrimaryButton(label, onClick = open) }
    TextButton(retry, Modifier.fillMaxWidth(), enabled = !busy, border = controlBorder) { Text("Tentar de novo") }
}

/** Opens the app's page in the store; a phone without one gets the store's site. */
@Composable
private fun UpdateButton(button: @Composable (label: String, open: () -> Unit) -> Unit) {
    val context = LocalContext.current
    button("Atualizar o app") {
        val id = BuildConfig.APPLICATION_ID
        listOf("market://details?id=$id", "https://play.google.com/store/apps/details?id=$id").firstOrNull {
            runCatching { context.startActivity(Intent(Intent.ACTION_VIEW, it.toUri()).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)) }.isSuccess
        }
    }
}

// ---- pairing ----

@Composable
private fun SetupScreen(vm: MainViewModel, busy: Boolean) = Page {
    var url by rememberSaveable { mutableStateOf(BuildConfig.DEFAULT_API_URL) }
    var code by rememberSaveable { mutableStateOf("") }
    var cardKey by rememberSaveable { mutableStateOf("") }
    Title("Parear este aparelho")
    Hint("Peça ao seu parceiro (ou ao dono da loja, no app dele) um código de pareamento. Ele vale 15 minutos e só pode ser usado uma vez.")
    if (vm.needsScreenLock) {
        Text("Este aparelho não tem bloqueio de tela. Configure um PIN, padrão ou biometria para proteger as chaves.", color = MaterialTheme.colorScheme.error)
    }
    OutlinedTextField(code, { code = it.uppercase() }, label = { Text("Código de pareamento") }, singleLine = true, modifier = Modifier.fillMaxWidth())
    OutlinedTextField(url, { url = it }, label = { Text("Endereço da plataforma") }, singleLine = true,
        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Uri), modifier = Modifier.fillMaxWidth())
    if (BuildConfig.DEBUG) {
        OutlinedTextField(cardKey, { cardKey = it }, label = { Text("Chave de cartão do sandbox (opcional)") }, singleLine = true, modifier = Modifier.fillMaxWidth())
        Hint("Com a dev_card_key do sandbox, o app simula a leitura de cartões de teste; com a card_bdk, simula um leitor MPoC certificado, que cifra o cartão em DUKPT.")
    }
    PrimaryButton("Parear", enabled = !busy && code.isNotBlank() && !vm.needsScreenLock) { vm.pair(url, code, cardKey) }
}

@Composable
private fun BackupScreen(nsec: String, busy: Boolean, done: () -> Unit) = Page {
    var confirmed by rememberSaveable { mutableStateOf(false) }
    Title("Guarde a chave da sua loja")
    Hint("Esta é a chave raiz da loja. Só ela autoriza novos aparelhos. Anote no papel e guarde em lugar seguro: quem tiver esta chave controla os aparelhos da loja. Ninguém da goonersPAY vai pedi-la.")
    Card(Modifier.fillMaxWidth()) {
        Text(nsec.chunked(4).joinToString(" "), fontFamily = FontFamily.Monospace, fontSize = 18.sp, lineHeight = 28.sp,
            modifier = Modifier.padding(16.dp).semantics { contentDescription = "Chave raiz: " + nsec.toList().joinToString(" ") })
    }
    Row(verticalAlignment = Alignment.CenterVertically) {
        Checkbox(confirmed, { confirmed = it })
        Text("Anotei a chave em lugar seguro")
    }
    PrimaryButton("Continuar", enabled = confirmed && !busy, onClick = done)
}

@Composable
private fun AwaitingApprovalScreen(s: Screen.AwaitingApproval, busy: Boolean, vm: MainViewModel) = Page {
    var typing by rememberSaveable { mutableStateOf(false) }
    when {
        typing -> TypeRootKey(s.tradeName, busy, vm::typeRoot) { typing = false }
        s.comesBack -> ComeBack(s, busy, vm)
        else -> AwaitOwner(s, busy, vm) { typing = true }
    }
}

/** The owner's phone was stopped and found again: it still holds the root key, and a new code lets it use it. */
@Composable
private fun ComeBack(s: Screen.AwaitingApproval, busy: Boolean, vm: MainViewModel) {
    var code by rememberSaveable { mutableStateOf("") }
    Title("Este aparelho parou")
    Text(s.stopped.orEmpty())
    OutlinedTextField(code, { code = it.uppercase() }, label = { Text("Código de pareamento") }, singleLine = true, modifier = Modifier.fillMaxWidth())
    PrimaryButton("Voltar à loja", enabled = !busy && code.isNotBlank()) { vm.comeBack(code) }
    Unpair(vm)
}

/** Erasing the phone's keys: asked twice, with what goes with them. */
@Composable
private fun Unpair(vm: MainViewModel) {
    var confirm by remember { mutableStateOf(false) }
    if (!confirm) {
        OutlinedButton({ confirm = true }, Modifier.fillMaxWidth(), border = outlinedBorder()) { Text("Desparear este aparelho") }
    } else {
        Text(remember { vm.unpairWarning() }, color = MaterialTheme.colorScheme.error)
        Button(vm::unpair, Modifier.fillMaxWidth(), colors = filledColors(), elevation = filledElevation(), border = controlBorder) { Text("Apagar chaves e desparear") }
        TextButton({ confirm = false }, Modifier.fillMaxWidth(), border = controlBorder) { Text("Cancelar") }
    }
}

/** The root key the owner wrote down, on the phone that replaces the one they lost. */
@Composable
private fun TypeRootKey(tradeName: String, busy: Boolean, use: (String) -> Unit, back: () -> Unit) {
    var key by remember { mutableStateOf("") } // never saved: it lives only while this screen is open
    Title("Digite a chave da loja")
    Hint("É a chave que você anotou no papel quando pareou o primeiro celular da $tradeName. Ela começa com nsec1. Este aparelho passa a ser o do dono.")
    OutlinedTextField(key, { key = it }, label = { Text("Chave da loja") }, textStyle = MaterialTheme.typography.bodyLarge.copy(fontFamily = FontFamily.Monospace),
        keyboardOptions = KeyboardOptions(KeyboardCapitalization.None, autoCorrectEnabled = false, keyboardType = KeyboardType.Password), modifier = Modifier.fillMaxWidth())
    PrimaryButton("Usar esta chave", enabled = !busy && key.isNotBlank()) { use(key) }
    TextButton(back, Modifier.fillMaxWidth(), border = controlBorder) { Text("Voltar") }
}

@Composable
private fun AwaitOwner(s: Screen.AwaitingApproval, busy: Boolean, vm: MainViewModel, typeRoot: () -> Unit) {
    Title(if (s.stopped == null) "Autorize este aparelho" else "Este aparelho parou")
    s.stopped?.let { Text(it) }
    Hint("No celular do dono da ${s.tradeName}, abra Aparelhos › Adicionar e leia este código. Depois toque em Continuar.")
    Box(Modifier.fillMaxWidth(), contentAlignment = Alignment.Center) { QrCode(s.npub, "Código deste aparelho") }
    Text(s.npub, fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall)
    PrimaryButton("Continuar", enabled = !busy, onClick = vm::checkApproval)
    if (s.canTypeRoot) TextButton(typeRoot, Modifier.fillMaxWidth(), border = controlBorder) { Text("Sou o dono e perdi o outro celular") }
    if (s.stopped == null) TextButton(vm::unpair, Modifier.fillMaxWidth(), border = controlBorder) { Text("Cancelar pareamento") } else Unpair(vm)
}

/** The owner's new phone: which of the merchant's phones stay on its list (docs/03 §4.4). */
@Composable
private fun KeepDevicesScreen(s: Screen.KeepDevices, busy: Boolean, keep: (List<DeviceList.Entry>) -> Unit, cancel: () -> Unit) = Page {
    var out by rememberSaveable { mutableStateOf(emptyList<String>()) }
    Title("Quais aparelhos continuam?")
    Hint("Estes celulares vendem hoje pela ${s.tradeName}. Desmarque o que você perdeu ou não reconhece: ele para na hora.")
    s.devices.forEach { d ->
        val stays = d.pubkeyHex !in out
        Row(Modifier.fillMaxWidth().heightIn(min = Tokens.TouchMin).toggleable(stays, role = Role.Checkbox) { out = if (it) out - d.pubkeyHex else out + d.pubkeyHex },
            verticalAlignment = Alignment.CenterVertically) {
            Checkbox(stays, onCheckedChange = null)
            Column(Modifier.padding(start = 12.dp)) {
                Text(d.label.ifEmpty { if (d.platform == "ios") "iPhone" else "Android" })
                Text(Bech32.npub(d.pubkeyHex).take(16) + "…", fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
        }
    }
    PrimaryButton("Continuar", enabled = !busy) { keep(s.devices.filter { it.pubkeyHex !in out }) }
    TextButton(cancel, Modifier.fillMaxWidth(), border = controlBorder) { Text("Cancelar pareamento") }
}

// ---- home ----

private val TabIcons = mapOf(AppTab.CHARGE to AppIcons.Charge, AppTab.MONEY to AppIcons.Money, AppTab.ASSETS to AppIcons.Assets,
    AppTab.DEVICES to AppIcons.Devices, AppTab.SETTINGS to AppIcons.Settings)

@Composable
private fun HomeScreen(vm: MainViewModel) {
    val tab by vm.tab.collectAsStateWithLifecycle()
    val connection by vm.connection.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    val phones by vm.phones.collectAsStateWithLifecycle()
    val waiting = if (vm.isOwner) phones.count { it.holdsPayouts } else 0
    Column(Modifier.fillMaxSize()) {
        // On the keypad it stands among the open sales, and a sale under way is left alone.
        if (tab != AppTab.CHARGE) connection?.let { Box(Modifier.padding(horizontal = 16.dp, vertical = 8.dp)) { ConnectionCard(it, busy, vm::connect) } }
        Box(Modifier.weight(1f)) {
            if (!linkPage(vm, busy) && !dayPage(vm, busy)) when (tab) {
                AppTab.CHARGE -> ChargeTab(vm)
                AppTab.MONEY -> MoneyTab(vm)
                AppTab.ASSETS -> AssetsTab(vm)
                AppTab.DEVICES -> DevicesTab(vm)
                AppTab.SETTINGS -> SettingsTab(vm)
            }
        }
        // At the bottom, in thumb reach (docs/06 §4).
        NavigationBar(containerColor = semantic.surface, tonalElevation = 0.dp) {
            AppTab.entries.forEach { t ->
                NavigationBarItem(t == tab, { vm.select(t) }, icon = {
                    BadgedBox({ if (t == AppTab.DEVICES && waiting > 0) Badge(Modifier.semantics { contentDescription = "Espera sua resposta" }) { Text("$waiting") } }) {
                        Icon(TabIcons.getValue(t), contentDescription = null)
                    }
                }, label = { Text(t.label) },
                    colors = NavigationBarItemDefaults.colors(selectedIconColor = semantic.textPrimary, selectedTextColor = semantic.textPrimary,
                        indicatorColor = if (LocalSunlight.current) semantic.actionFill else semantic.surfaceRaised, unselectedIconColor = semantic.textSecondary, unselectedTextColor = semantic.textSecondary))
            }
        }
    }
}

/** The platform does not answer, or the phone has no session: what goes on, and the way back (docs/05 §2.5). */
@Composable
private fun ConnectionCard(c: Connection, busy: Boolean, connect: () -> Unit) = SectionCard {
    Text(c.words, modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite })
    if (c.canConnect) SecondaryButton("Conectar", enabled = !busy, onClick = connect)
}

/**
 * The amount: tabular figures so digits do not jump while typing, shrinking to a 32 sp floor
 * instead of truncating, and spoken as words to screen readers (docs/06 §4).
 */
@Composable
internal fun Amount(m: Money, modifier: Modifier = Modifier, scale: Float = 1f) = BasicText(
    m.format(),
    style = MaterialTheme.typography.displayMedium.copy(fontWeight = FontWeight.Bold, fontFeatureSettings = "tnum", textAlign = TextAlign.Center,
        color = MaterialTheme.colorScheme.onBackground),
    maxLines = 1,
    autoSize = TextAutoSize.StepBased(minFontSize = 32.sp, maxFontSize = 56.sp),
    modifier = modifier.fillMaxWidth().graphicsLayer { scaleX = scale; scaleY = scale }
        .semantics { contentDescription = m.spoken(); liveRegion = LiveRegionMode.Polite },
)

@Composable
internal fun SecondaryButton(text: String, enabled: Boolean = true, onClick: () -> Unit) =
    OutlinedButton(onClick, enabled = enabled, modifier = Modifier.fillMaxWidth().heightIn(min = Tokens.CtaHeight), border = outlinedBorder(enabled)) { Text(text) }

@Composable
private fun ChargeTab(vm: MainViewModel) {
    val state by vm.checkout.state.collectAsStateWithLifecycle()
    val co = vm.checkout
    // One call for both, so that nothing on the screen moves when the card has been read.
    val waiting = state as? CheckoutState.WaitingForCard
    val card = waiting?.amount ?: (state as? CheckoutState.Authorizing)?.amount
    if (card != null) return CardScreen(card, waiting, vm.feedback, co::back)
    FillColumn {
        when (val s = state) {
            is CheckoutState.Entering -> {
                val open by co.openSales.list.collectAsStateWithLifecycle()
                val connection by vm.connection.collectAsStateWithLifecycle()
                val busy by vm.busy.collectAsStateWithLifecycle()
                connection?.let { ConnectionCard(it, busy, vm::connect) }
                OpenSaleCards(open, co, canAsk = connection?.canConnect != true)
                Amount(s.amount)
                if (s.amount.isZero) QuickAmounts(co::set)
                Spacer(Modifier.weight(1f))
                Keypad(onDigit = co::digit, onBackspace = co::backspace)
                ChargeButton(!s.amount.isZero, s.repeat, onClick = co::charge, onLongClick = co::repeatLast)
            }
            is CheckoutState.ChoosingMethod -> {
                Amount(s.amount)
                Hint("Como o cliente vai pagar?")
                vm.testCards?.let { TestCardPicker(it) }
                Spacer(Modifier.weight(1f))
                var parcelas by remember(s.amount) { mutableIntStateOf(1) }
                if (PayMethod.CREDIT in s.methods) {
                    if (s.phones.isNotEmpty()) PhonePicker(s, co::cardOn)
                    InstallmentPicker(s.amount, parcelas) { parcelas = it }
                }
                // The last method first, under the thumb, and the only filled button (docs/06 §5).
                s.methods.forEachIndexed { i, m ->
                    val label = when (m) {
                        PayMethod.CREDIT -> if (parcelas > 1) "Crédito em ${parcelas}×" else "Crédito"
                        PayMethod.CRYPTO -> "Cripto (USDT)"
                        else -> m.label
                    }
                    if (i == 0) PrimaryButton(label) { co.choose(m, parcelas) } else SecondaryButton(label) { co.choose(m, parcelas) }
                }
                if (s.offline) Hint(Wording.OFFLINE_SHEET)
                if (s.cardsOff) {
                    Hint(if (s.phones.isEmpty()) Wording.CARDS_OFF else Wording.CARDS_OFF_HERE)
                    UpdateButton { label, open -> SecondaryButton(label, onClick = open) }
                }
                if (!s.offline) TextButton({ vm.writeLink(s.amount) }, Modifier.fillMaxWidth(), border = controlBorder) { Text("Mandar um link de pagamento") }
                TextButton(co::back, Modifier.fillMaxWidth(), border = controlBorder) { Text("Voltar") }
            }
            is CheckoutState.Preparing -> {
                Waiting(s.amount, "Preparando a venda…", null)
                Spacer(Modifier.weight(1f))
                TextButton(co::back, Modifier.fillMaxWidth(), border = controlBorder) { Text("Cancelar") }
            }
            is CheckoutState.WaitingForCard, is CheckoutState.Authorizing -> Unit // CardScreen
            is CheckoutState.Handed -> {
                Amount(s.amount)
                Spacer(Modifier.height(32.dp))
                CircularProgressIndicator(Modifier.size(64.dp))
                Text(s.phone, style = MaterialTheme.typography.headlineMedium, textAlign = TextAlign.Center)
                Text(Wording.handed(s.answer), textAlign = TextAlign.Center, modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite })
                Spacer(Modifier.weight(1f))
                // Once the card was read there the sale cannot be called off, and nobody has to wait here for its end.
                if (s.answer.sent) SecondaryButton("Nova venda", onClick = co::nextSale) else TextButton(co::back, Modifier.fillMaxWidth(), border = controlBorder) { Text("Cancelar") }
            }
            is CheckoutState.Checking -> {
                Waiting(s.amount, "Conferindo a venda…", if (s.unanswered) Wording.UNANSWERED else Wording.CHECKING)
                Spacer(Modifier.weight(1f))
                if (s.unanswered) {
                    PrimaryButton("Conferir agora", onClick = co.openSales::checkNow)
                    TextButton(co::nextSale, Modifier.fillMaxWidth(), border = controlBorder) { Text("Nova venda") }
                }
            }
            is CheckoutState.PixQr -> {
                Amount(s.amount)
                Hint("Peça ao cliente para ler o QR com o app do banco.")
                QrCode(s.brCode, "QR Code Pix de ${s.amount.spoken()}")
                Awaiting("Aguardando o pagamento. A tela muda sozinha quando cair.", s.offline, co)
                Spacer(Modifier.weight(1f))
                TextButton(co::back, Modifier.fillMaxWidth(), border = controlBorder) { Text("Cancelar") }
            }
            is CheckoutState.StaticQr -> {
                Amount(s.amount)
                Hint("Peça ao cliente para ler o QR com o app do banco.")
                QrCode(s.brCode, "QR Code Pix de ${s.amount.spoken()}")
                Text(if (s.offline) Wording.CODE_CHECK else Wording.CODE_WATCHED, textAlign = TextAlign.Center, modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite })
                Spacer(Modifier.weight(1f))
                PrimaryButton("Vi o Pix feito", onClick = co::sawThePix)
                TextButton(co::back, Modifier.fillMaxWidth(), border = controlBorder) { Text("Não pagou") }
            }
            is CheckoutState.CryptoQr -> {
                Amount(s.amount)
                Hint("Peça ao cliente para ler com a carteira dele e enviar exatamente:")
                Text("${s.units.replace('.', ',')} ${s.asset}", style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold, fontFamily = FontFamily.Monospace)
                Hint("Na rede ${s.network.replaceFirstChar { it.uppercase() }}. Outra rede ou outro valor não é reconhecido.")
                QrCode(s.uri, "QR Code da cobrança em ${s.asset}")
                s.memo?.let { Text("Memo: $it", fontFamily = FontFamily.Monospace) }
                Countdown(s.expiresAt)
                Awaiting("Aguardando a transferência. Você recebe em reais.", s.offline, co)
                Spacer(Modifier.weight(1f))
                if (BuildConfig.DEBUG) SecondaryButton("Simular pagamento (sandbox)") { vm.simulateCrypto(s.intentId) }
                TextButton(co::back, Modifier.fillMaxWidth(), border = controlBorder) { Text("Cancelar") }
            }
            is CheckoutState.Approved -> ApprovedView(s, co, vm.feedback)
            is CheckoutState.Undoing -> Waiting(s.amount, "Cancelando a venda…", null)
            is CheckoutState.Cancelled -> {
                Text(when { s.done -> "Venda cancelada"; s.sale == null -> "Venda mantida"; else -> "Não foi possível cancelar" }, style = MaterialTheme.typography.headlineMedium,
                    color = if (s.done || s.sale == null) MaterialTheme.colorScheme.onBackground else MaterialTheme.colorScheme.error,
                    modifier = Modifier.semantics { liveRegion = LiveRegionMode.Assertive })
                Amount(s.amount)
                Text(s.message, textAlign = TextAlign.Center)
                Spacer(Modifier.weight(1f))
                if (!s.done && s.sale != null) PrimaryButton("Tentar de novo", onClick = co::cancelSale)
                if (s.done) PrimaryButton("Nova venda", onClick = co::nextSale) else TextButton(co::nextSale, Modifier.fillMaxWidth(), border = controlBorder) { Text("Voltar ao teclado") }
            }
            is CheckoutState.Declined -> DeclinedView(s, co, vm.feedback)
            is CheckoutState.Arriving -> {
                // Paid by the customer, not yet a sale: no code to pay twice, no tone, and the cashier may go on.
                Text(Wording.arrivingTitle(s.step), style = MaterialTheme.typography.headlineMedium, color = MaterialTheme.colorScheme.onBackground,
                    modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite })
                Amount(s.amount)
                Awaiting(Wording.arriving(s.step), s.offline, co, Wording.ARRIVING_OFFLINE)
                Spacer(Modifier.weight(1f))
                PrimaryButton("Nova venda", onClick = co::nextSale)
                Hint("O teclado avisa quando este pagamento terminar.")
            }
            is CheckoutState.Reviewing -> {
                // Neither approved nor declined: no tone, no red, one calm next step.
                Text("Pagamento em verificação", style = MaterialTheme.typography.headlineMedium, color = MaterialTheme.colorScheme.onBackground,
                    modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite })
                Amount(s.amount)
                Text(s.message, textAlign = TextAlign.Center)
                Spacer(Modifier.weight(1f))
                PrimaryButton("Nova venda", onClick = co::nextSale)
            }
        }
    }
}

/** The sales that went on without the cashier. Without a session (canAsk false) nobody can be asked about them. */
@Composable
private fun OpenSaleCards(sales: List<OpenSale>, co: CheckoutController, canAsk: Boolean) {
    val k = KeypadSales.of(sales)
    if (k.waiting.isNotEmpty()) SectionCard {
        var each by rememberSaveable { mutableStateOf(false) }
        Text(Wording.codesWaiting(k.waiting.size, KeypadSales.total(k.waiting)), modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite })
        if (each) k.waiting.forEach { s ->
            Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                Text(s.title(Brasilia), Modifier.weight(1f))
                TextButton({ co.openSales.giveUp(s.intentId) }, border = controlBorder) { Text("Não pagou") }
            }
        }
        Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            if (canAsk) TextButton(co.openSales::checkNow, border = controlBorder) { Text("Conferir agora") }
            TextButton({ each = !each }, border = controlBorder) { Text(if (each) "Ocultar" else "Ver cada um") }
        }
    }
    if (k.paid.isNotEmpty()) SectionCard {
        Text(Wording.codesPaid(k.paid.size, KeypadSales.total(k.paid)), modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite })
        TextButton({ co.openSales.done(k.paid.map { it.intentId }.toSet()) }, Modifier.fillMaxWidth(), border = controlBorder) { Text("OK") }
    }
    k.others.forEach { OpenSaleCard(it, co, canAsk) }
}

/** One of them: nobody knows yet how it ended, or it ended while they were selling (docs/05 §2.3). */
@Composable
private fun OpenSaleCard(s: OpenSale, co: CheckoutController, canAsk: Boolean) = SectionCard {
    Text(s.title(Brasilia), style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold)
    Text(s.words, modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite })
    when {
        s.end is CheckoutState.Approved -> SecondaryButton("Ver venda") { co.see(s) }
        s.end != null -> TextButton({ co.see(s) }, Modifier.fillMaxWidth(), border = controlBorder) { Text("OK") }
        s.byCode -> {
            if (canAsk) TextButton(co.openSales::checkNow, Modifier.fillMaxWidth(), border = controlBorder) { Text("Conferir agora") }
            TextButton({ co.openSales.giveUp(s.intentId) }, Modifier.fillMaxWidth(), border = controlBorder) { Text("Não pagou") }
        }
        s.isCard || s.step != null -> if (canAsk) TextButton(co.openSales::checkNow, Modifier.fillMaxWidth(), border = controlBorder) { Text("Conferir agora") }
        else -> TextButton({ co.openSales.giveUp(s.intentId) }, Modifier.fillMaxWidth(), border = controlBorder) { Text("Cancelar cobrança") }
    }
}

/** Under a charge: waiting for the customer or, without a connection, what that means. */
@Composable
private fun Awaiting(text: String, offline: Boolean, co: CheckoutController, unheard: String = Wording.QR_OFFLINE) {
    Text(if (offline) unheard else text, textAlign = TextAlign.Center, modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite })
    if (offline) SecondaryButton("Conferir agora", onClick = co.openSales::checkNow)
}

/** Cobrar: a tap opens the method sheet; a long press repeats the last method, one tap in all. */
@Composable
private fun ChargeButton(enabled: Boolean, repeat: PayMethod?, onClick: () -> Unit, onLongClick: () -> Unit) {
    val colors = MaterialTheme.colorScheme
    val sunlight = LocalSunlight.current
    Surface(
        color = if (!enabled) colors.surfaceVariant else if (sunlight) semantic.actionFill else colors.primary,
        contentColor = if (!enabled) colors.onSurfaceVariant else if (sunlight) semantic.onAction else colors.onPrimary,
        shape = MaterialTheme.shapes.extraLarge,
        border = controlBorder,
        modifier = Modifier.fillMaxWidth().heightIn(min = Tokens.CtaHeight).combinedClickable(
            enabled = enabled, role = Role.Button, onClickLabel = "Escolher a forma de pagamento",
            onLongClickLabel = repeat?.let { "Cobrar direto no ${it.label}" }, onLongClick = repeat?.let { { onLongClick() } }, onClick = onClick,
        ),
    ) {
        Box(Modifier.padding(16.dp), contentAlignment = Alignment.Center) {
            Text("Cobrar", style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
        }
    }
    if (repeat != null && enabled) Hint("Segure Cobrar para ir direto ao ${repeat.label}")
}

/** The amounts a counter types most, one tap each. */
@Composable
private fun QuickAmounts(set: (Money) -> Unit) = Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
    listOf(1_000L, 2_000L, 5_000L, 10_000L).forEach { c ->
        SuggestionChip({ set(Money(c)) }, label = { Text(Money(c).format().removeSuffix(",00")) },
            border = controlBorder ?: SuggestionChipDefaults.suggestionChipBorder(enabled = true))
    }
}

/** Which phone of the shop takes the card (docs/05 §2.11). */
@Composable
private fun PhonePicker(s: CheckoutState.ChoosingMethod, onSelect: (CardPhone?) -> Unit) {
    Text(Wording.CARD_ON, style = MaterialTheme.typography.labelLarge, modifier = Modifier.fillMaxWidth())
    Row(Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        if (s.here) ChoiceChip(s.phone == null, { onSelect(null) }, label = { Text(Wording.THIS_PHONE) })
        s.phones.forEach { p -> ChoiceChip(s.phone == p, { onSelect(p) }, label = { Text(p.name) }) }
    }
}

/** Parcelas: 1× unless the cashier taps another, and only for credit (docs/06 §5). */
@Composable
private fun InstallmentPicker(amount: Money, selected: Int, onSelect: (Int) -> Unit) {
    Text("Parcelas no crédito", style = MaterialTheme.typography.labelLarge, modifier = Modifier.fillMaxWidth())
    Row(Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        listOf(1, 2, 3, 4, 6, 10, 12).forEach { n ->
            val each = Money(amount.centavos / n)
            ChoiceChip(selected == n, { onSelect(n) }, label = { Text(if (n == 1) "À vista" else "${n}× ${each.format()}") })
        }
    }
}

/** The check draws in 400 ms and the amount scales 1.0 → 1.04 → 1.0 (motion.approve, docs/06 §7). */
@Composable
private fun ColumnScope.ApprovedView(s: CheckoutState.Approved, co: CheckoutController, feedback: Feedback) {
    val view = LocalView.current
    val reduce = remember { feedback.reduceMotion() }
    val draw = remember(s.intentId) { Animatable(if (reduce) 1f else 0f) }
    val bounce = remember(s.intentId) { Animatable(1f) }
    val drawMillis = motion(400)
    val upMillis = motion(120)
    val downMillis = motion(160)
    LaunchedEffect(s.intentId) {
        feedback.approved(view)
        if (!reduce) {
            draw.animateTo(1f, tween(drawMillis))
            bounce.animateTo(1.04f, tween(upMillis))
            bounce.animateTo(1f, tween(downMillis))
        }
    }
    val cash = s.paidWith == PayMethod.CASH
    CheckMark(draw.value)
    Text(if (cash) "Venda anotada" else "Aprovado", style = MaterialTheme.typography.headlineMedium, color = MaterialTheme.colorScheme.primary,
        modifier = Modifier.semantics { liveRegion = LiveRegionMode.Assertive })
    Amount(s.amount, scale = bounce.value)
    Hint(s.method)
    if (s.held) {
        Text("Valor retido para análise de segurança. Seu dinheiro está seguro; você é avisado quando for liberado.", textAlign = TextAlign.Center,
            color = MaterialTheme.colorScheme.tertiary)
    } else {
        s.netAvailable?.let { Text((if (s.instant) "Disponível agora: " else "Você recebe: ") + Money(it).format(), fontWeight = FontWeight.SemiBold) }
        s.note?.let { Hint(it) }
    }
    s.claimUrl?.let {
        Hint("Recibo para o cliente. Toque no código para mantê-lo na tela.")
        QrCode(it, "QR Code do recibo", Modifier.clickable(onClickLabel = "Manter na tela") { co.stay() }, 180.dp)
    }
    Spacer(Modifier.weight(1f))
    s.returnsInMillis?.let { ReturnBar(s.intentId, it) }
    PrimaryButton("Nova venda", onClick = co::nextSale)
    TextButton(co::cancelSale, Modifier.fillMaxWidth().heightIn(min = Tokens.TouchMin), border = controlBorder) { Text(if (cash) "Desfazer" else "Cancelar venda", color = MaterialTheme.colorScheme.error) }
}

@Composable
private fun CheckMark(progress: Float) {
    val color = MaterialTheme.colorScheme.primary
    Canvas(Modifier.size(80.dp).semantics { contentDescription = "Aprovado" }) {
        drawCircle(color, style = Stroke(width = 6.dp.toPx()))
        val path = Path().apply {
            moveTo(size.width * 0.28f, size.height * 0.52f)
            lineTo(size.width * 0.44f, size.height * 0.68f)
            lineTo(size.width * 0.74f, size.height * 0.36f)
        }
        val measure = PathMeasure().apply { setPath(path, false) }
        val part = Path()
        measure.getSegment(0f, measure.length * progress, part, true)
        drawPath(part, color, style = Stroke(width = 8.dp.toPx(), cap = StrokeCap.Round, join = StrokeJoin.Round))
    }
}

/** The 4 s before the keypad comes back, drawn so it is never a surprise. */
@Composable
private fun ReturnBar(key: String, millis: Long) {
    val left = remember(key) { Animatable(1f) }
    LaunchedEffect(key, millis) { left.animateTo(0f, tween(millis.toInt(), easing = LinearEasing)) }
    LinearProgressIndicator(progress = { left.value }, modifier = Modifier.fillMaxWidth())
    Hint("Volta para o teclado sozinho")
}

/** Declined: the amount shakes 2 dp once, a double pulse, one low note (docs/06 §7). */
@Composable
private fun ColumnScope.DeclinedView(s: CheckoutState.Declined, co: CheckoutController, feedback: Feedback) {
    val view = LocalView.current
    val shake = remember(s) { Animatable(0f) }
    val shakeMillis = motion(50)
    LaunchedEffect(s) {
        feedback.declined(view)
        if (!feedback.reduceMotion()) listOf(2f, -2f, 2f, 0f).forEach { shake.animateTo(it, tween(shakeMillis)) }
    }
    Text("Não aprovado", style = MaterialTheme.typography.headlineMedium, color = MaterialTheme.colorScheme.error,
        modifier = Modifier.semantics { liveRegion = LiveRegionMode.Assertive })
    Amount(s.amount, modifier = Modifier.offset { IntOffset(shake.value.dp.roundToPx(), 0) })
    Text(s.message, textAlign = TextAlign.Center)
    s.from?.let { Hint(Wording.tryThere(it)) }
    Spacer(Modifier.weight(1f))
    if (s.from != null) return PrimaryButton("Voltar ao teclado", onClick = co::nextSale)
    PrimaryButton("Tentar de novo", onClick = co::back)
    TextButton(co::nextSale, Modifier.fillMaxWidth(), border = controlBorder) { Text("Nova venda") }
}

@Composable
private fun Countdown(expiresAt: String) {
    val end = remember(expiresAt) { runCatching { Instant.parse(expiresAt).toEpochMilli() }.getOrNull() } ?: return
    var left by remember(end) { mutableLongStateOf(end - System.currentTimeMillis()) }
    LaunchedEffect(end) {
        while (left > 0) {
            delay(1_000)
            left = end - System.currentTimeMillis()
        }
    }
    val sec = (left / 1000).coerceAtLeast(0)
    Hint(if (sec > 0) "Vale por %d:%02d".format(sec / 60, sec % 60) else "Expirou: peça outra")
}

/** A column that fills the screen (weights push buttons down) and scrolls when the screen is short. */
@Composable
internal fun FillColumn(content: @Composable ColumnScope.() -> Unit) = BoxWithConstraints(Modifier.fillMaxSize()) {
    Column(
        Modifier.verticalScroll(rememberScrollState()).heightIn(min = maxHeight).fillMaxWidth().padding(16.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
        content = content,
    )
}

@Composable
private fun Waiting(amount: Money, title: String, detail: String?) {
    Amount(amount)
    Spacer(Modifier.height(32.dp))
    CircularProgressIndicator(Modifier.size(64.dp))
    Text(title, style = MaterialTheme.typography.titleLarge, modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite })
    detail?.let { Hint(it) }
}

@Composable
private fun TestCardPicker(reader: TestCardChoice) {
    var card by remember { mutableStateOf(reader.card) }
    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        SandboxCardReader.TestCard.entries.forEach { c ->
            ChoiceChip(card == c, { reader.card = c; card = c }, label = { Text(c.label) })
        }
    }
}

@Composable
private fun Keypad(onDigit: (Int) -> Unit, onBackspace: () -> Unit) {
    val rows = listOf(listOf("1", "2", "3"), listOf("4", "5", "6"), listOf("7", "8", "9"), listOf("00", "0", "⌫"))
    Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
        rows.forEach { row ->
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                row.forEach { k ->
                    OutlinedButton(
                        onClick = {
                            when (k) {
                                "⌫" -> onBackspace()
                                "00" -> { onDigit(0); onDigit(0) }
                                else -> onDigit(k.toInt())
                            }
                        },
                        modifier = Modifier.size(width = 96.dp, height = Tokens.KeypadKey)
                            .semantics { contentDescription = if (k == "⌫") "Apagar" else k },
                        border = outlinedBorder(),
                    ) { Text(k, fontSize = 26.sp) }
                }
            }
        }
    }
}

// ---- money ----

private val Brasilia = ZoneId.of("America/Sao_Paulo")
private val HourMinute = DateTimeFormatter.ofPattern("HH:mm")

@Composable
internal fun SectionTitle(text: String) = Text(text, style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold,
    modifier = Modifier.padding(top = 8.dp).semantics { heading() })

@Composable
private fun MoneyTab(vm: MainViewModel) {
    val m by vm.money.collectAsStateWithLifecycle()
    val days by vm.recorded.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    var payout by rememberSaveable { mutableStateOf(false) }
    val today = LocalDate.now(Brasilia)
    m.statement?.let { StatementDialog(it, today, vm::closeStatement) }
    LazyColumn(Modifier.fillMaxSize().padding(horizontal = 16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
        item {
            Spacer(Modifier.height(8.dp))
            val b = m.balance
            // One number first (docs/06 §6).
            SectionCard {
                Kpi("Disponível agora", b?.let { Money(it.available).format() } ?: "—", lead = true, color = semantic.successText,
                    spoken = b?.let { Money(it.available).spoken() })
                if (b != null && b.owed > 0) Text(Wording.owes(b.owed), color = MaterialTheme.colorScheme.tertiary, style = MaterialTheme.typography.bodyMedium)
                if (!payout && m.quote == null) PrimaryButton("Sacar por Pix", enabled = (b?.available ?: 0) > 0) { payout = true }
            }
        }
        if (payout || m.quote != null) item { PayoutCard(vm, m, busy) { payout = false } }
        if (days.any { it.wrong }) item { RecordWarnings(days, today) { vm.openDay(it) } }
        m.today?.let { d ->
            item { PeriodPicker(m.period, vm::selectPeriod) }
            item {
                // While the next period loads, the card stays as it was, dimmed.
                val range = m.range
                val isToday = d.date == today.toString()
                val view = if (m.period > 1 && range != null && range.days == m.period) Today.periodView(range, today, m.cashRange) else Today.dayView(d, isToday, m.cashToday)
                SalesCard(view, refreshing = m.period > 1 && (range == null || range.days != m.period))
            }
            if (d.recent.isNotEmpty()) item { RecentSales(d.recent) }
        }
        item { PastSalesCard { vm.openDay(today) } }
        if (m.cash.isNotEmpty()) item { CashSales(m.cash, vm::undoCash) }
        item { LinksCard(vm, busy) }
        item {
            val b = m.balance ?: return@item
            SectionCard {
                Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                    Kpi("A receber", Money(b.pending).format(), spoken = Money(b.pending).spoken())
                    // Time, not jargon: "amanhã", "28/11", never "D+30".
                    b.pendingByDate.take(6).forEach {
                        Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
                            Text(Wording.day(it.date, today).replaceFirstChar { c -> c.uppercase() })
                            Text(Money(it.amount).format())
                        }
                    }
                    if (b.pendingByDate.isEmpty()) Hint("Nada a receber por enquanto.")
                    if (b.held > 0) Text("Retido para análise: ${Money(b.held).format()}. Seu dinheiro está seguro; avisamos quando for liberado.",
                        color = MaterialTheme.colorScheme.tertiary, style = MaterialTheme.typography.bodyMedium)
                    if (b.reserved > 0) {
                        Row(Modifier.fillMaxWidth().padding(top = 8.dp), horizontalArrangement = Arrangement.SpaceBetween) {
                            Text("Reserva de garantia", fontWeight = FontWeight.SemiBold)
                            Text(Money(b.reserved).format(), fontWeight = FontWeight.SemiBold)
                        }
                        Hint(Wording.RESERVE)
                        b.reservedByDate.take(3).forEach {
                            Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
                                Text(Wording.day(it.date, today).replaceFirstChar { c -> c.uppercase() })
                                Text(Money(it.amount).format())
                            }
                        }
                    }
                }
            }
            TextButton(vm::refreshMoney, border = controlBorder) { Text("Atualizar") }
        }
        // Only the owner's phone sets one up; any phone sees it and stops it.
        if (m.standing?.active == true || vm.isOwner && m.standingKnown) item { StandingCard(vm, m, busy) }
        item { Statements(days, today, vm::openStatement) }
        item { SectionTitle("Movimentações") }
        items(m.entries) { e ->
            Row(Modifier.fillMaxWidth().padding(vertical = 4.dp), horizontalArrangement = Arrangement.SpaceBetween) {
                Column(Modifier.weight(1f)) {
                    Text(Wording.entry(e.type))
                    Hint(Wording.moment(e.postedAt, Instant.now(), Brasilia) ?: e.postedAt)
                }
                val credit = e.direction == "credit"
                Text((if (credit) "+" else "−") + Money(e.amount).format(), color = if (credit) MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.onSurface)
            }
        }
        item { Spacer(Modifier.height(16.dp)) }
    }
}

/** The day's sales in cash on this phone, by its own journal: they need no connection, and one written down by mistake is taken back here. */
@Composable
private fun CashSales(sales: List<Journal.CashSale>, undo: (String) -> Unit) = SectionCard {
    var asked by remember { mutableStateOf<Journal.CashSale?>(null) }
    val time = { s: Journal.CashSale -> s.at.atZone(Brasilia).format(HourMinute) }
    CardHeader("Em dinheiro, neste celular", "Hoje")
    sales.forEach { s ->
        Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            Text(time(s), Modifier.weight(1f))
            Text(s.amount.format(), style = MaterialTheme.typography.bodyMedium.copy(fontFeatureSettings = "tnum"))
            TextButton({ asked = s }, border = controlBorder) { Text("Desfazer") }
        }
    }
    asked?.let { s ->
        AlertDialog(onDismissRequest = { asked = null }, text = { Text(Wording.undoCash(s.amount, time(s))) },
            confirmButton = { TextButton({ asked = null; undo(s.id) }, border = controlBorder) { Text("Desfazer") } },
            dismissButton = { TextButton({ asked = null }, border = controlBorder) { Text("Manter") } })
    }
}

/** The shop's standing payout (docs/02 §7.3): what it does and what became of its last date. */
@Composable
private fun StandingCard(vm: MainViewModel, m: MoneyState, busy: Boolean) = SectionCard {
    val p = m.standing
    var editing by rememberSaveable(p?.id) { mutableStateOf(false) } // one that was set up closes its form
    var asking by rememberSaveable(p?.id) { mutableStateOf(false) }
    CardHeader("Saque programado")
    if (p?.active == true) {
        Text(sentence(Wording.standing(p.terms)))
        Text(Wording.standingNext(p))
    } else {
        Wording.standingEnd(p)?.let { Text(it, color = MaterialTheme.colorScheme.error) }
        Hint(Wording.STANDING)
    }
    p?.takeIf { it.active || Wording.standingEnd(it) != null }?.lastRun?.let { Hint(Wording.standingRun(it)) }
    when {
        editing -> StandingForm(vm, p?.takeIf { it.active }?.terms, m.destination, busy) { editing = false }
        asking -> {
            Text(Wording.STANDING_STOP)
            PrimaryButton("Parar", enabled = !busy) {
                asking = false
                vm.stopStandingPayout()
            }
            TextButton({ asking = false }, Modifier.fillMaxWidth(), border = controlBorder) { Text("Manter") }
        }
        p?.active == true -> Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            if (vm.isOwner) Box(Modifier.weight(1f)) { SecondaryButton("Mudar", enabled = !busy) { editing = true } }
            Box(Modifier.weight(1f)) { SecondaryButton("Parar", enabled = !busy) { asking = true } }
        }
        else -> SecondaryButton("Programar", enabled = !busy) { editing = true }
    }
}

private fun sentence(words: String) = words.replaceFirstChar { it.uppercase() } + "."

/** When, how much stays and where it goes; then the whole in one sentence, and the owner's finger. */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun StandingForm(vm: MainViewModel, now: PayoutTerms?, last: PixDestination?, busy: Boolean, close: () -> Unit) {
    val to = now?.destination ?: last
    var frequency by rememberSaveable { mutableStateOf(now?.frequency ?: "daily") }
    var weekday by rememberSaveable { mutableIntStateOf(now?.weekday ?: 5) }
    var day by rememberSaveable { mutableStateOf((now?.day ?: 1).toString()) }
    val (hour, minute) = (now?.time ?: "18:00").split(':').map(String::toInt)
    val time = rememberTimePickerState(hour, minute, is24Hour = true)
    var keep by rememberSaveable { mutableStateOf(now?.keep?.takeIf { it > 0 }?.let { Money(it).decimal().replace('.', ',') }.orEmpty()) }
    var keyType by rememberSaveable { mutableStateOf(to?.keyType ?: "cpf") }
    var key by rememberSaveable { mutableStateOf(to?.key.orEmpty()) }
    var problem by remember { mutableStateOf<String?>(null) }
    var terms by remember { mutableStateOf<PayoutTerms?>(null) }
    terms?.let { t ->
        Text(sentence(Wording.standing(t)), fontWeight = FontWeight.SemiBold)
        Hint(Wording.STANDING_LASTS)
        PrimaryButton("Confirmar", enabled = !busy) { vm.schedulePayouts(t) }
        TextButton({ terms = null }, Modifier.fillMaxWidth(), border = controlBorder) { Text("Voltar") }
        return
    }
    Choices(listOf("daily" to "Todo dia", "weekly" to "Toda semana", "monthly" to "Todo mês"), frequency) { frequency = it }
    if (frequency == "weekly") {
        Choices(listOf("Segunda", "Terça", "Quarta", "Quinta", "Sexta", "Sábado", "Domingo").mapIndexed { i, d -> i + 1 to d }, weekday) { weekday = it }
    }
    if (frequency == "monthly") {
        OutlinedTextField(day, { day = it }, label = { Text("Dia do mês") }, singleLine = true,
            keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number), modifier = Modifier.fillMaxWidth())
    }
    Hint("Hora de Brasília")
    TimeInput(time)
    OutlinedTextField(keep, { keep = it }, label = { Text("Deixar no saldo (ex.: 200,00)") }, singleLine = true,
        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Decimal), modifier = Modifier.fillMaxWidth())
    PixKeyFields(keyType, { keyType = it }, key) { key = it }
    problem?.let { Text(it, color = MaterialTheme.colorScheme.error) }
    PrimaryButton("Conferir", enabled = !busy) {
        runCatching { PayoutTerms.typed(frequency, weekday, day, time.hour, time.minute, keep, keyType, key, now?.minimum ?: PayoutTerms.LEAST) }
            .onSuccess { terms = it }.also { problem = it.exceptionOrNull()?.message }
    }
    TextButton(close, Modifier.fillMaxWidth(), border = controlBorder) { Text("Fechar") }
}

/** One of a few, in a row that scrolls when it is wider than the phone. */
@Composable
internal fun <T> Choices(all: List<Pair<T, String>>, chosen: T, choose: (T) -> Unit) =
    Row(Modifier.horizontalScroll(rememberScrollState()), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        all.forEach { (v, l) -> ChoiceChip(chosen == v, { choose(v) }, label = { Text(l) }) }
    }

/** Where a payout goes. */
@Composable
private fun PixKeyFields(type: String, choose: (String) -> Unit, key: String, typed: (String) -> Unit) {
    Choices(listOf("cpf" to "CPF", "cnpj" to "CNPJ", "email" to "E-mail", "phone" to "Telefone", "evp" to "Aleatória"), type, choose)
    OutlinedTextField(key, typed, label = { Text("Chave Pix") }, singleLine = true, modifier = Modifier.fillMaxWidth())
}

/** Prices before commitment: the fee and what arrives, then a biometric confirmation. */
@Composable
private fun PayoutCard(vm: MainViewModel, m: MoneyState, busy: Boolean, close: () -> Unit) {
    var amount by rememberSaveable { mutableStateOf("") }
    var keyType by rememberSaveable { mutableStateOf("cpf") }
    var key by rememberSaveable { mutableStateOf("") }
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Text("Sacar por Pix", style = MaterialTheme.typography.titleMedium)
            val q = m.quote
            if (q == null) {
                OutlinedTextField(amount, { amount = it }, label = { Text("Valor (ex.: 150,00)") }, singleLine = true,
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Decimal), modifier = Modifier.fillMaxWidth())
                PixKeyFields(keyType, { keyType = it }, key) { key = it }
                val parsed = Money.parseReais(amount)
                PrimaryButton("Ver tarifa e valor final", enabled = !busy && parsed != null && parsed.centavos > 0 && key.isNotBlank()) {
                    vm.quotePayout(parsed!!, keyType, key)
                }
                TextButton(close, Modifier.fillMaxWidth(), border = controlBorder) { Text("Fechar") }
            } else {
                Text("Saque de ${Money(q.amount).format()}")
                Text("Tarifa: ${Money(q.feeTotal).format()}")
                if (q.funding.reserved > 0) Text("Fica na reserva de garantia: ${Money(q.funding.reserved).format()}")
                Text("Chega na conta: ${Money(q.netToDestination).format()}", fontWeight = FontWeight.SemiBold, style = MaterialTheme.typography.titleMedium)
                Hint("Para ${m.destination?.key.orEmpty()}.")
                Countdown(q.expiresAt)
                PrimaryButton("Confirmar saque", enabled = !busy, onClick = vm::confirmPayout)
                TextButton(vm::cancelQuote, Modifier.fillMaxWidth(), border = controlBorder) { Text("Desistir") }
            }
            m.lastPayout?.let {
                Text(Wording.payout(it), color = if (it.status == "paid") MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.onSurface)
            }
        }
    }
}

// ---- crypto, foreign currency and B3 ----

/** "352453.50" as "R$ 352.453,50"; small prices keep four decimals ("R$ 5,4123"). */
private fun priceText(price: String): String = runCatching {
    val p = BigDecimal(price)
    if (p >= BigDecimal(100)) Money(p.movePointRight(2).setScale(0, RoundingMode.HALF_EVEN).toLong()).format()
    else "R$ " + p.setScale(4, RoundingMode.HALF_EVEN).toPlainString().replace('.', ',')
}.getOrDefault(price)

private fun units(amount: String) = amount.replace('.', ',')

@Composable
private fun AssetsTab(vm: MainViewModel) {
    val a by vm.assets.collectAsStateWithLifecycle()
    val b3 by vm.investments.state.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    val order = rememberSaveable(saver = OrderForm.Saver) { OrderForm() }
    val list = rememberLazyListState()
    val scope = rememberCoroutineScope()
    val context = LocalContext.current
    val today = LocalDate.now(Brasilia)
    val copy = { label: String, text: String ->
        context.getSystemService(ClipboardManager::class.java)?.setPrimaryClip(ClipData.newPlainText(label, text))
        Unit
    }
    LazyColumn(Modifier.fillMaxSize().padding(horizontal = 16.dp), list, verticalArrangement = Arrangement.spacedBy(8.dp)) {
        item {
            Spacer(Modifier.height(8.dp))
            SectionTitle("Cripto")
            val crypto = a.holdings.filter { it.kind == "crypto" }
            if (crypto.isEmpty()) Hint("Sem cripto. Ative \"Aceitar cripto\" em Ajustes para receber em USDT, ou compre abaixo.")
            crypto.forEach { h ->
                Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
                    Text("${units(h.amount)} ${h.asset}", fontWeight = FontWeight.SemiBold)
                    Hint(h.valueBrl?.let { "≈ " + Money(it).format() } ?: "sem cotação")
                }
            }
        }
        item { ConvertCard(vm, a, busy) }
        item {
            SectionTitle("Contas internacionais")
            Hint("Receba de clientes no exterior em dólar, euro ou libra. Converter para reais tem IOF de 0,38%.")
        }
        items(a.accounts) { acc ->
            var open by rememberSaveable(acc.currency) { mutableStateOf(false) }
            Card(Modifier.fillMaxWidth()) {
                Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween, verticalAlignment = Alignment.CenterVertically) {
                        Text("Conta em ${acc.currency}", style = MaterialTheme.typography.titleSmall)
                        Text("${units(acc.amount)} ${acc.currency}", style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.Bold)
                    }
                    // Progressive disclosure: the bank details one tap down.
                    TextButton({ open = !open }, border = controlBorder) { Text(if (open) "Ocultar dados para receber" else "Dados para receber do exterior") }
                    if (open) {
                        val r = acc.receive
                        listOfNotNull("Titular" to r.holder, "Banco" to r.bank, r.iban?.let { "IBAN" to it }, r.bic?.let { "BIC/SWIFT" to it },
                            r.routingNumber?.let { "Routing (ABA)" to it }, r.accountNumber?.let { "Conta" to it }, r.sortCode?.let { "Sort code" to it },
                            "Referência (obrigatória)" to r.reference).forEach { (k, v) ->
                            Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) { Hint(k); Text(v, fontFamily = FontFamily.Monospace) }
                        }
                        SecondaryButton("Copiar referência") { copy("Referência", r.reference) }
                    }
                }
            }
        }
        val held = b3.portfolio
        val orders = vm.isOwner && held?.available == true && (b3.questions || b3.profile != null)
        val card = 3 + a.accounts.size // after the crypto, the conversion and the accounts abroad
        item {
            SectionTitle("Investimentos B3")
            held?.let { Wording.shares(it, vm.isOwner) }?.let { Hint(it) }
            if (orders) {
                Spacer(Modifier.height(8.dp))
                OrderCard(vm, b3, order, busy, today)
            }
        }
        items(held?.positions.orEmpty()) { p ->
            Row(Modifier.fillMaxWidth().padding(vertical = 4.dp), horizontalArrangement = Arrangement.spacedBy(8.dp), verticalAlignment = Alignment.CenterVertically) {
                Column(Modifier.weight(1f)) {
                    Text("${p.ticker} · ${p.quantity}", fontWeight = FontWeight.SemiBold)
                    Hint(p.name)
                }
                Column(horizontalAlignment = Alignment.End) {
                    Text(p.value?.let { Money(it).format() } ?: "—")
                    p.result?.let {
                        Text((if (it >= 0) "+" else "") + Money(it).format(), style = MaterialTheme.typography.bodySmall,
                            color = if (it >= 0) MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.error)
                    }
                }
                if (orders && b3.draft == null && !b3.questions) TextButton({
                    order.side = "sell"
                    order.ticker = p.ticker
                    order.quantity = p.quantity.toString()
                    scope.launch { list.animateScrollToItem(card) }
                }, border = controlBorder) { Text("Vender", Modifier.semantics { contentDescription = "Vender ${p.ticker}" }) }
            }
        }
        // Orders under way, and for a few days those that were not executed.
        val shown = held?.orders.orEmpty().filter { it.status != "settled" && (it.status != "failed" || it.settlesOn >= today.toString()) }
        if (shown.isNotEmpty()) item { SectionTitle("Ordens") }
        items(shown) { o -> Hint(Wording.order(o, today)) }
        item {
            TextButton(vm::refreshAssets, border = controlBorder) { Text("Atualizar") }
            Spacer(Modifier.height(16.dp))
        }
    }
}

/** Buy or sell: the price, fee and IOF before any commitment, valid for the countdown. */
@Composable
private fun ConvertCard(vm: MainViewModel, a: AssetsState, busy: Boolean) {
    var side by rememberSaveable { mutableStateOf("buy") }
    var asset by rememberSaveable { mutableStateOf("USDT") }
    var amount by rememberSaveable { mutableStateOf("") }
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Text("Comprar ou vender", style = MaterialTheme.typography.titleMedium)
            val q = a.quote
            if (q == null) {
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    ChoiceChip(side == "buy", { side = "buy" }, label = { Text("Comprar com reais") })
                    ChoiceChip(side == "sell", { side = "sell" }, label = { Text("Vender por reais") })
                }
                Row(Modifier.horizontalScroll(rememberScrollState()), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    listOf("USDT", "USDC", "BTC", "ETH", "USD", "EUR", "GBP").forEach { x -> ChoiceChip(asset == x, { asset = x }, label = { Text(x) }) }
                }
                OutlinedTextField(amount, { amount = it }, singleLine = true, modifier = Modifier.fillMaxWidth(),
                    label = { Text(if (side == "buy") "Quanto em reais (ex.: 150,00)" else "Quanto em $asset") },
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Decimal))
                PrimaryButton("Ver cotação", enabled = !busy && amount.isNotBlank()) { vm.quoteConversion(side, asset, amount) }
            } else {
                Text((if (q.side == "buy") "Você recebe " else "Você vende ") + "${units(q.amount)} ${q.asset}", style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
                Text("Preço: ${priceText(q.price)} por ${q.asset}")
                Text("Valor: ${Money(q.brlUnits).format()}")
                Text("Tarifa: ${Money(q.fee).format()}")
                if (q.tax > 0) Text("IOF: ${Money(q.tax).format()}")
                Text((if (q.side == "buy") "Sai da conta: " else "Entra na conta: ") + Money(q.total).format(), fontWeight = FontWeight.Bold)
                Countdown(q.expiresAt)
                PrimaryButton("Confirmar", enabled = !busy, onClick = vm::confirmConversion)
                TextButton(vm::cancelConversion, Modifier.fillMaxWidth(), border = controlBorder) { Text("Desistir") }
            }
            a.result?.let {
                Text(Wording.conversion(it), color = if (it.status == "executed") MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.onSurface,
                    modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite })
            }
        }
    }
}

/** A day's statement and what the phone checked about it (docs/03 §6.5). */
@Composable
private fun StatementDialog(page: StatementPage, today: LocalDate, onClose: () -> Unit) {
    val s = page.statement
    val c = s.check
    AlertDialog(
        onDismissRequest = onClose,
        confirmButton = { TextButton(onClose, border = controlBorder) { Text("Fechar") } },
        title = { Text("Extrato de ${Wording.day(s.date, today)}") },
        text = {
            LazyColumn(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                item {
                    Text(if (c.ok) "Conferido: este extrato está na raiz pública do dia." else "Não conferiu. Não use este extrato e fale com o suporte.",
                        color = if (c.ok) MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.error, fontWeight = FontWeight.SemiBold)
                    listOf(
                        "Assinado pela goonersPAY" to c.statementSigned,
                        "É desta loja" to c.forThisMerchant,
                        "Totais batem com as vendas e as devoluções" to c.totalsAddUp,
                        "Resumo (hash) confere" to c.commitmentMatches,
                        "Raiz pública do dia assinada" to c.rootSigned,
                        "Incluído na raiz pública" to c.inPublicRoot,
                    ).forEach { (label, ok) -> Text((if (ok) "✓ " else "✗ ") + label, color = if (ok) MaterialTheme.colorScheme.onSurface else MaterialTheme.colorScheme.error) }
                    HorizontalDivider()
                    Text("Bruto: ${Money(s.gross).format()}")
                    Text("Tarifas: ${Money(-s.fees).signed()}")
                    if (s.refunds != 0L) Text("Devolvido a clientes: ${Money(-s.refunds).signed()}")
                    if (s.chargebacks != 0L) Text("Contestações: ${Money(-s.chargebacks).signed()}")
                    Text("Líquido: ${Money(s.net).format()}", fontWeight = FontWeight.SemiBold)
                    HorizontalDivider()
                }
                items(s.lines) { l ->
                    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
                        Column(Modifier.weight(1f)) {
                            Text(Money(l.amount).format())
                            // The statement names a sale by its receipt; the phone knows the rest.
                            page.sales[l.receiptEventId]?.let { Hint("${timeOfDay(it.createdAt)} · ${Wording.paidBy(it)}") }
                        }
                        Hint(if (l.canceled) "cancelada" else "tarifa ${Money(l.fee).format()}")
                    }
                }
                if (s.adjustments.isNotEmpty()) item {
                    HorizontalDivider()
                    Text("Devoluções e contestações", fontWeight = FontWeight.SemiBold)
                }
                items(s.adjustments) { x ->
                    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
                        Text("${Wording.adjustment(x.type)}, ${Wording.day(x.date, today)}")
                        Text(Money(x.effect).signed())
                    }
                }
            }
        },
    )
}

// ---- devices (owner) ----

/** The shop's phones: any of them stops one that was lost, and the owner's root key has the last word (docs/02 §8.10). */
@Composable
private fun DevicesTab(vm: MainViewModel) = Page {
    val phones by vm.phones.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    val owner = vm.isOwner
    Title("Aparelhos da loja")
    Hint(if (owner) "A chave raiz da loja, neste aparelho, assina a lista de quem vende." else "Perdeu um celular da loja? Pare-o aqui, na hora.")
    if (phones.isEmpty()) Hint("A lista aparece quando a goonersPAY responder.")
    if (owner && phones.any { it.stopped }) Text(Wording.OWNER_ANSWERS)
    phones.forEach { p -> key(p.pubkeyHex) { PhoneCard(p, owner, busy, vm) } }
    HorizontalDivider()
    Text("Adicionar aparelho", style = MaterialTheme.typography.titleMedium)
    Hint(if (owner) "No novo aparelho, use um código de pareamento. Ele mostra um código npub: leia-o com a câmera ou cole-o aqui."
        else "O código entra no aparelho novo; quem o autoriza é o dono, no celular dele.")
    OutlinedButton(vm::newEnrollmentCode, enabled = !busy, modifier = Modifier.fillMaxWidth(), border = outlinedBorder(!busy)) { Text("Gerar código de pareamento") }
    if (owner) AddPhone(vm, busy)
}

@Composable
private fun PhoneCard(p: ShopPhone, owner: Boolean, busy: Boolean, vm: MainViewModel) = SectionCard {
    var asking by rememberSaveable { mutableStateOf(false) }
    var reason by rememberSaveable { mutableStateOf(Wording.STOP_REASONS.first()) }
    Text(p.name + if (p.own) " (este aparelho)" else "", style = MaterialTheme.typography.titleMedium)
    Hint(p.line)
    when {
        p.own || p.id == null -> {}
        p.stopped && !owner -> Hint("Espera o dono confirmar, no celular dele.")
        p.stopped -> Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            Box(Modifier.weight(1f)) { SecondaryButton("Confirmar", enabled = !busy) { vm.confirmStop(p) } }
            Box(Modifier.weight(1f)) { SecondaryButton("Devolver", enabled = !busy) { vm.giveBack(p) } }
        }
        !asking -> SecondaryButton("Parar", enabled = !busy) { asking = true }
        else -> {
            Text(Wording.stopPhone(owner))
            if (!owner) FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Wording.STOP_REASONS.forEach { r -> ChoiceChip(reason == r, { reason = r }, label = { Text(r.replaceFirstChar(Char::uppercase)) }, modifier = Modifier.heightIn(min = Tokens.TouchMin)) }
            }
            PrimaryButton("Parar ${p.name}", enabled = !busy) {
                asking = false
                vm.stopPhone(p, reason)
            }
            TextButton({ asking = false }, Modifier.fillMaxWidth(), border = controlBorder) { Text("Cancelar") }
        }
    }
}

/** The owner takes a new phone in by the code it shows, its npub. */
@Composable
private fun AddPhone(vm: MainViewModel, busy: Boolean) {
    var npub by rememberSaveable { mutableStateOf("") }
    var label by rememberSaveable { mutableStateOf("") }
    var platform by rememberSaveable { mutableStateOf("android") }
    val scan = rememberLauncherForActivityResult(ScanContract()) { result ->
        result.contents?.trim()?.takeIf { it.startsWith("npub1") }?.let { npub = it }
    }
    OutlinedButton({
        scan.launch(ScanOptions().setDesiredBarcodeFormats(ScanOptions.QR_CODE).setPrompt("Leia o código do novo aparelho")
            .setBeepEnabled(false).setOrientationLocked(false))
    }, enabled = !busy, modifier = Modifier.fillMaxWidth(), border = outlinedBorder(!busy)) { Text("Ler o código do novo aparelho") }
    OutlinedTextField(npub, { npub = it }, label = { Text("Código do aparelho (npub…)") }, singleLine = true, modifier = Modifier.fillMaxWidth())
    OutlinedTextField(label, { label = it }, label = { Text("Nome (ex.: Caixa 2)") }, singleLine = true, modifier = Modifier.fillMaxWidth())
    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        listOf("android" to "Android", "ios" to "iPhone").forEach { (v, l) -> ChoiceChip(platform == v, { platform = v }, label = { Text(l) }) }
    }
    PrimaryButton("Autorizar aparelho", enabled = !busy && npub.startsWith("npub1")) {
        vm.addDevice(npub, platform, label)
        npub = ""
        label = ""
    }
}

// ---- settings ----

@Composable
private fun SettingsTab(vm: MainViewModel) = Page {
    Title(vm.settings.tradeName.ifEmpty { "goonersPAY" })
    Hint("Loja ${vm.settings.merchantId}")
    Hint("Aparelho ${vm.settings.deviceId}")
    Hint("Plataforma ${vm.settings.apiUrl}")
    vm.ownNpub?.let { Text(it, fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall) }
    HorizontalDivider()
    var tone by remember { mutableStateOf(vm.settings.approvalTone) }
    var crypto by remember { mutableStateOf(vm.settings.acceptsCrypto) }
    SwitchRow("Som de aprovação sempre ligado", "Toca mesmo no silencioso: útil num balcão movimentado.", tone) { tone = it; vm.setApprovalTone(it) }
    SwitchRow("Aceitar cripto", "O cliente paga em USDT na rede Tron; você recebe em reais, com tarifa de 1,5%.", crypto) { crypto = it; vm.setAcceptsCrypto(it) }
    if (hasLightSensor()) {
        val sunlight by vm.sunlightAuto.collectAsStateWithLifecycle()
        SwitchRow("Tema para sol forte", "Tela branca, letras pretas e maiores e botões contornados quando o sensor de luz detecta sol forte.",
            sunlight, vm::setSunlightAuto)
    }
    vm.settings.pixCode?.let { CounterCode(it, vm.settings.tradeName) }
    if (vm.isOwner) {
        val busy by vm.busy.collectAsStateWithLifecycle()
        PublicCard(vm, busy)
    }
    HorizontalDivider()
    Unpair(vm)
    Hint("goonersPAY ${BuildConfig.VERSION_NAME}")
}

/** The code for the shop's counter, to print: any customer pays it, and types the amount. */
@Composable
private fun CounterCode(shop: PixCode, name: String) {
    val context = LocalContext.current
    HorizontalDivider()
    SectionTitle("Código Pix do balcão")
    Hint(Wording.COUNTER_CODE)
    Box(Modifier.fillMaxWidth(), contentAlignment = Alignment.Center) { QrCode(shop.brCode, "QR Code Pix da loja, sem valor", size = 200.dp) }
    SecondaryButton("Compartilhar para imprimir") {
        sharePoster(context, name.ifEmpty { shop.merchantName }, shop.brCode, listOf("Pague com Pix"), listOf("Leia o código no app do seu banco e digite o valor."), "pix-do-balcao.png")
    }
    TextButton({ context.getSystemService(ClipboardManager::class.java)?.setPrimaryClip(ClipData.newPlainText("Pix copia e cola", shop.brCode)) },
        Modifier.fillMaxWidth(), border = controlBorder) { Text("Copiar Pix copia e cola") }
}

@Composable
private fun SwitchRow(title: String, detail: String, checked: Boolean, onChange: (Boolean) -> Unit) {
    Row(Modifier.fillMaxWidth().heightIn(min = Tokens.TouchMin).toggleable(checked, role = Role.Switch, onValueChange = onChange),
        verticalAlignment = Alignment.CenterVertically) {
        Column(Modifier.weight(1f)) {
            Text(title)
            Hint(detail)
        }
        Switch(checked, onCheckedChange = null)
    }
}
