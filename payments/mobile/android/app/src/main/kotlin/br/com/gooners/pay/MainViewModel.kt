package br.com.gooners.pay

import android.app.Application
import android.os.Build
import android.security.keystore.KeyPermanentlyInvalidatedException
import androidx.lifecycle.AndroidViewModel
import androidx.lifecycle.viewModelScope
import br.com.gooners.pay.core.Money
import br.com.gooners.pay.core.statements.Statement
import br.com.gooners.pay.core.api.ApiException
import br.com.gooners.pay.core.api.Balance
import br.com.gooners.pay.core.api.CashTotal
import br.com.gooners.pay.core.api.DaySummary
import br.com.gooners.pay.core.api.PeriodSummary
import br.com.gooners.pay.core.api.DeviceCreate
import br.com.gooners.pay.core.api.Enrollment
import br.com.gooners.pay.core.api.Entry
import br.com.gooners.pay.core.api.GoonersPayApi
import br.com.gooners.pay.core.api.LinkCreate
import br.com.gooners.pay.core.api.PaymentIntent
import br.com.gooners.pay.core.api.PaymentLink
import br.com.gooners.pay.core.api.Payout
import br.com.gooners.pay.core.api.PayoutSchedule
import br.com.gooners.pay.core.api.PayoutTerms
import br.com.gooners.pay.core.api.PixDestination
import br.com.gooners.pay.core.api.ProfileContent
import br.com.gooners.pay.core.api.Quote
import br.com.gooners.pay.core.auth.DeviceList
import br.com.gooners.pay.core.auth.KeyAttestation
import br.com.gooners.pay.core.auth.KeyCopy
import br.com.gooners.pay.core.auth.ShopPhone
import br.com.gooners.pay.core.auth.WrittenRootKey
import br.com.gooners.pay.core.auth.leadsBack
import br.com.gooners.pay.core.api.Conversion
import br.com.gooners.pay.core.api.ConversionRequest
import br.com.gooners.pay.core.api.Holding
import br.com.gooners.pay.core.api.InternationalAccount
import br.com.gooners.pay.core.api.SuitabilityAnswers
import br.com.gooners.pay.core.checkout.CheckoutController
import br.com.gooners.pay.core.checkout.Connection
import br.com.gooners.pay.core.checkout.CryptoChoice
import br.com.gooners.pay.core.checkout.watchConnection
import br.com.gooners.pay.core.invest.Investments
import br.com.gooners.pay.core.journal.Journal
import br.com.gooners.pay.core.links.ShopLinks
import br.com.gooners.pay.core.nostr.Bech32
import br.com.gooners.pay.core.nostr.Event
import br.com.gooners.pay.core.nostr.NostrKeys
import br.com.gooners.pay.core.records.DaySales
import br.com.gooners.pay.core.records.RecordedDay
import br.com.gooners.pay.core.remote.Colleagues
import br.com.gooners.pay.core.risk.RiskMonitor
import br.com.gooners.pay.core.toHex
import br.com.gooners.pay.core.wording.Wording
import br.com.gooners.pay.security.KeyVault
import br.com.gooners.pay.security.UnlockCancelled
import br.com.gooners.pay.security.UnlockReason
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.SharingStarted
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.flow.stateIn
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.IOException
import java.security.GeneralSecurityException
import java.time.LocalDate
import java.time.ZoneId

/** Where the app is. */
sealed interface Screen {
    data object Loading : Screen
    data object Setup : Screen
    /** The owner writes down the merchant root key before anything else (docs/03 §4.1). */
    data class Backup(val nsec: String) : Screen
    /**
     * A cashier phone waits for the owner's phone to add it to the device list. While its
     * pairing code is good, an owner who lost that phone can type the root key instead.
     * [stopped] says who took a phone out of the shop that was in it; the owner's own, which still
     * holds the root key, [comesBack] with a code.
     */
    data class AwaitingApproval(val npub: String, val tradeName: String, val canTypeRoot: Boolean, val stopped: String? = null, val comesBack: Boolean = false) : Screen
    /** The owner's new phone, with the root key at hand: which of the merchant's phones stay (docs/03 §4.4). */
    data class KeepDevices(val tradeName: String, val devices: List<DeviceList.Entry>) : Screen
    data object Home : Screen
}

enum class Tab(val label: String) { CHARGE("Cobrar"), MONEY("Dinheiro"), ASSETS("Ativos"), DEVICES("Aparelhos"), SETTINGS("Ajustes") }

data class MoneyState(
    val balance: Balance? = null,
    val entries: List<Entry> = emptyList(),
    val quote: Quote? = null,
    val destination: PixDestination? = null,
    val lastPayout: Payout? = null,
    /** The standing payout, or the last one the shop had; [standingKnown] once the platform said, even that there was none. */
    val standing: PayoutSchedule? = null,
    val standingKnown: Boolean = false,
    /** The statement open on screen, checked on the phone. */
    val statement: StatementPage? = null,
    /** The day at a glance; null until loaded, or from a platform without the summary. */
    val today: DaySummary? = null,
    /** The sales card's period in days: 1 is today by hour, 7 and 30 are by day. */
    val period: Int = 1,
    /** The last 7 or 30 days, once loaded for the period chosen. */
    val range: PeriodSummary? = null,
    /** What this phone sold for cash today, by its own journal. */
    val cash: List<Journal.CashSale> = emptyList(),
    /** The part of this phone's cash that today and range lack, because the platform has not heard of it. */
    val cashToday: CashTotal = CashTotal(),
    val cashRange: CashTotal = CashTotal(),
)

/** A statement, and the sales it lists that the phone knows, by receipt. */
data class StatementPage(val statement: Statement, val sales: Map<String, PaymentIntent>)

/** The sales of a day on the screen, as far as this phone has them. */
data class DayPage(
    val date: LocalDate,
    val day: RecordedDay?,
    val sales: DaySales,
    /** What this phone sold for cash that day, by its own journal. */
    val cash: List<Journal.CashSale> = emptyList(),
    /** The platform listed them just now. */
    val fresh: Boolean = false,
    /** The one that is open, by its ID. */
    val open: String? = null,
)

/** Crypto and foreign currency (docs/09). */
data class AssetsState(
    val holdings: List<Holding> = emptyList(),
    val accounts: List<InternationalAccount> = emptyList(),
    /** A conversion quoted and waiting for confirmation; prices before commitment. */
    val quote: Conversion? = null,
    /** The last conversion confirmed, with what is known of it. */
    val result: Conversion? = null,
)

/** A payment link somebody is writing. [amount] comes from the keypad: the sale goes on at the link's address. */
data class LinkForm(val amount: Money? = null)

class MainViewModel(app: Application) : AndroidViewModel(app) {
    private val c = (app as GoonersPayApp).container
    val unlocker = c.unlocker
    val settings = c.settings

    private val _screen = MutableStateFlow<Screen>(Screen.Loading)
    val screen: StateFlow<Screen> = _screen.asStateFlow()
    private val _tab = MutableStateFlow(Tab.CHARGE)
    val tab: StateFlow<Tab> = _tab.asStateFlow()
    private val _sunlightAuto = MutableStateFlow(settings.sunlightAuto)
    /** The sunlight theme follows the light sensor (docs/06 §3). */
    val sunlightAuto: StateFlow<Boolean> = _sunlightAuto.asStateFlow()
    private val _busy = MutableStateFlow(false)
    val busy: StateFlow<Boolean> = _busy.asStateFlow()
    private val _message = MutableStateFlow<String?>(null)
    val message: StateFlow<String?> = _message.asStateFlow()
    private val _money = MutableStateFlow(MoneyState())
    val money: StateFlow<MoneyState> = _money.asStateFlow()
    private val _assets = MutableStateFlow(AssetsState())
    val assets: StateFlow<AssetsState> = _assets.asStateFlow()
    /** Shares, FIIs, ETFs and BDRs: what the merchant holds, and the order on the screen. */
    val investments = Investments(viewModelScope)
    /** The shop's payment links, and what it shows of itself (docs/05 §2.10). */
    val links = ShopLinks(viewModelScope)
    /** What the phone has of the last days' sales and statements (docs/03 §7.2). */
    val recorded: StateFlow<List<RecordedDay>> = c.records.days
    private val _day = MutableStateFlow<DayPage?>(null)
    val day: StateFlow<DayPage?> = _day.asStateFlow()
    private val _linkForm = MutableStateFlow<LinkForm?>(null)
    val linkForm: StateFlow<LinkForm?> = _linkForm.asStateFlow()
    private val _phones = MutableStateFlow(listedPhones())
    /** The shop's phones (docs/02 §8.10); until the platform answers, the ones on the owner's own list. */
    val phones: StateFlow<List<ShopPhone>> = _phones.asStateFlow()

    private val session = MutableStateFlow<GoonersPayApi.Authed?>(null)
    /** Null until the phone logs in: without a connection the app opens all the same (docs/05 §2.5). */
    private val authed: GoonersPayApi.Authed? get() = session.value
    private var journal: Journal? = null
    private var journalStarted = false

    /** The session, for what the merchant asked for and cannot do without one. */
    private fun authed(): GoonersPayApi.Authed = authed ?: error(Wording.NO_SESSION)

    /** The shop's other phones: a card sale made on one is paid on another (docs/05 §2.11). */
    val colleagues = Colleagues(
        me = c.me,
        line = c.line,
        scope = viewModelScope,
        root = { settings.merchantRootPub },
        phonesNow = { authed?.takeIf { it.live }?.devices() },
        busy = { !checkout.state.value.idle },
        takesCards = { checkout.takesCards },
    )

    val checkout: CheckoutController = CheckoutController(
        api = { authed() },
        reader = { c.reader() },
        stan = settings.stan,
        scope = viewModelScope,
        journal = { journal },
        risk = RiskMonitor(c.posture),
        memory = settings.methods,
        cryptoOffer = { if (settings.acceptsCrypto) CryptoChoice() else null },
        version = c.version,
        sales = settings.sales,
        connected = { authed != null },
        pixCode = { settings.pixCode },
        seen = { p -> viewModelScope.launch(Dispatchers.IO) { runCatching { c.records.seen(p) } } },
        colleagues = colleagues,
        readsCards = { runCatching { c.reader() }.isSuccess },
    )

    /** What the app says while the platform does not answer, or while it has no session. */
    val connection: StateFlow<Connection?> = combine(session, c.reached) { a, reached -> Connection.of(a != null, reached, settings.pixCode != null) }
        .stateIn(viewModelScope, SharingStarted.Eagerly, null)

    /** While the app is on screen and the platform does not answer, asks now and then whether it does again. */
    suspend fun lookForPlatform() = watchConnection(c.reached) { c.api() }

    /** While the app is on screen, the shop's other phones reach it, and it them. */
    suspend fun stayInTouch() = colleagues.stay(session.map { it?.session?.relays.orEmpty() })

    /** "Cobrar" on what another phone asks: the sale takes this phone's screen. */
    fun takeAsked() {
        val taking = colleagues.accept() ?: return // it was called off just now
        select(Tab.CHARGE)
        checkout.take(taking)
    }

    /** Operations stopped this version of the app: the update screen, once no sale is under way (docs/05 §2.4). */
    val stopped: StateFlow<Boolean> = combine(c.version.mustUpdate, checkout.state) { stop, sale -> stop && sale.idle }
        .stateIn(viewModelScope, SharingStarted.Eagerly, false)

    /** On the update screen: the app was updated, or the block lifted. */
    fun askAgain() {
        c.version.askAgain()
        _screen.value = Screen.Loading
        resume()
    }

    val feedback = c.feedback

    /** The journal, once the merchant's root key is known (it names it in every entry). */
    private fun journal(): Journal? {
        journal?.let { return it }
        val device = c.vault.publicKey(KeyVault.DEVICE) ?: return null
        val root = settings.merchantRootPub.ifEmpty { return null }
        return Journal(c.journalStore, device, root, BuildConfig.VERSION_NAME).also { journal = it }
    }

    val isOwner: Boolean get() = c.vault.has(KeyVault.ROOT)
    val ownNpub: String? get() = c.vault.publicKey(KeyVault.DEVICE)?.let(Bech32::npub)
    val needsScreenLock: Boolean get() = !c.vault.userAuthRequired && !BuildConfig.DEBUG

    /** The sandbox's test reader, when this phone is paired with the sandbox, to pick the test card. */
    val testCards get() = c.testCardsOrNull()

    init {
        resume()
    }

    fun select(t: Tab) {
        leaveLink()
        leaveDay()
        _tab.value = t
        if (t == Tab.MONEY) refreshMoney()
        if (t == Tab.ASSETS) refreshAssets()
        if (t == Tab.DEVICES) refreshPhones()
        if (t == Tab.SETTINGS && isOwner) viewModelScope.launch { runCatching { authed?.takeIf { it.live }?.let { links.loadProfile(it) } } }
    }

    fun dismissMessage() {
        _message.value = null
    }

    private fun run(block: suspend CoroutineScope.() -> Unit) = viewModelScope.launch {
        _busy.value = true
        try {
            block()
        } catch (e: UnlockCancelled) {
            _message.value = "Autenticação cancelada."
        } catch (e: KeyPermanentlyInvalidatedException) {
            // A new fingerprint or a removed screen lock destroys the wrapping key on purpose.
            forget()
            _message.value = "As chaves deste aparelho foram invalidadas por uma mudança no bloqueio de tela. Pareie novamente."
        } catch (e: ApiException) {
            when {
                e.updateRequired -> {} // a stopped version has its own screen
                e.deviceNotListed && _screen.value == Screen.Home -> _screen.value = stoppedPhone(e) // while the app was open
                else -> _message.value = Wording.calm(e.status, e.problem?.detail ?: e.problem?.title, code = e.problem?.code)
            }
        } catch (e: IOException) {
            _message.value = Wording.calm(0, null)
        } catch (e: Exception) {
            _message.value = e.message ?: e.toString()
        } finally {
            _busy.value = false
        }
    }

    /** Where to start when the app opens, and again when that failed. */
    fun resume() = run {
        _screen.value = when {
            !c.vault.has(KeyVault.DEVICE) -> Screen.Setup
            isOwner && !settings.rootBackedUp -> Screen.Backup(withKey(KeyVault.ROOT) { it.nsec() })
            settings.deviceId.isEmpty() -> awaitingApproval()
            else -> enter()
        }
    }

    /** The keypad, with a session or, while the platform does not answer, without one (docs/05 §2.5). */
    private suspend fun enter(): Screen = try {
        login()
        Screen.Home
    } catch (e: ApiException) {
        when {
            e.deviceNotListed -> stoppedPhone(e)
            e.status >= 500 -> Screen.Home
            else -> throw e
        }
    } catch (_: IOException) {
        Screen.Home
    }

    /** "Conectar": the finger is asked for only when the platform is there to answer. */
    fun connect() = run {
        if (c.api().reachable() && authed == null) _screen.value = enter()
        if (_screen.value == Screen.Home && authed == null) _message.value = Wording.STILL_OFFLINE
    }

    private fun awaitingApproval() = Screen.AwaitingApproval(ownNpub.orEmpty(), settings.tradeName, canTypeRoot = pairing?.enrollment?.rootNpub != null)

    /**
     * Stopped by the owner, another phone, the partner or operations, or left out when a stolen root
     * key was replaced: the owner can give it back, and the owner's own comes back with a code.
     */
    private fun stoppedPhone(e: ApiException): Screen {
        forgetRecords() // whoever holds it now reads nothing of the shop
        leaveTheOthers()
        return awaitingApproval().copy(stopped = Wording.removed(e.problem?.revokedAt, e.problem?.revokedBy, isOwner), comesBack = isOwner)
    }

    /** Unwraps a key for one use and wipes it after. */
    private suspend fun <T> withKey(name: String, f: suspend (NostrKeys) -> T): T {
        val key = unlocker.withKeys { c.vault.load(name) }
        return try {
            f(key)
        } finally {
            key.wipe()
        }
    }

    private suspend fun login() {
        val api = c.api()
        val dpop = c.vault.dpopSigner()
        startJournal()
        val within = GoonersPayApi.LOGIN_MILLIS
        val logged = withKey(KeyVault.DEVICE) { key ->
            runCatching { journal()?.signPending(key) } // before the login: without a connection the finger still signs what was sold
            val deviceId = settings.deviceId.ifEmpty { null }
            try {
                api.login(key, dpop, deviceId, within = within, me = c.me)
            } catch (e: ApiException) {
                // A phone the owner added (or a platform that turned strict attestation on)
                // proves itself at login: once, with its key attestation.
                if (e.status != 401 || e.problem?.detail?.contains("attestation_required") != true) throw e
                api.login(key, dpop, deviceId, c.integrity.evidence(key.publicKeyHex), within, c.me)
            }
        }
        val a = api.Authed({ unlocker.withKeys { c.vault.load(KeyVault.DEVICE) } }, dpop, logged,
            onKey = { journal()?.signPending(it) }, integrity = c.playIntegrity, terminal = { c.terminalCertificates.link() }, me = c.me)
        session.value = a
        // Play prepares its token provider in seconds; doing it now spares the first sale the wait.
        c.playIntegrity?.let { play -> viewModelScope.launch { runCatching { play.prepare() } } }
        keepUpToDate(api, a)
        keepRecords(a)
        settings.deviceId = logged.deviceId
        settings.merchantId = logged.merchantId
        learnRoot(logged.rootNpub)
        checkout.refresh() // cards are on the sheet again
        checkout.openSales.nudge() // what became of the sales that had no answer when the app closed
        viewModelScope.launch { runCatching { uploadJournal(a) } }
    }

    /** One entry each time the app starts, however often it logs in. */
    private fun startJournal() {
        if (journalStarted) return
        journalStarted = runCatching { journal()?.append("session_start") }.getOrNull() != null
    }

    /**
     * The merchant's root key as the platform has it. A cashier phone learns it at its first
     * login, and its journal starts then; a phone that outlived a replacement names the new key
     * from here on, and forgets the old one if it was the owner's: it authorizes nothing now.
     */
    private fun learnRoot(npub: String?) {
        val root = Bech32.decode("npub", npub ?: return).toHex()
        if (root == settings.merchantRootPub) return
        settings.merchantRootPub = root
        journal = null
        startJournal()
        if (isOwner) {
            c.vault.remove(KeyVault.ROOT)
            settings.deviceList = emptyList()
            _phones.value = emptyList()
            _message.value = "A chave da loja foi trocada. Este aparelho continua vendendo; quem gerencia os aparelhos agora é o celular novo do dono."
        }
    }

    private var keeper: Job? = null

    /**
     * What a sale needs beforehand, now and every few hours while the app runs. The shop's Pix code,
     * for when the platform does not answer (docs/05 §2.5). And the terminal's certificate (docs/05
     * §2.4): its first one, then a renewal over mutual TLS whenever a third of its 30 days is left;
     * a platform without a terminal CA (501) takes the sandbox's sales with the session. And the
     * shop's phones: one that another stopped waits for the owner's answer, and payouts with it.
     */
    private fun keepUpToDate(api: GoonersPayApi, a: GoonersPayApi.Authed) {
        keeper?.cancel()
        keeper = viewModelScope.launch {
            while (true) {
                runCatching { if (a.live) a.pixCode(settings.pixCode).let { if (authed === a) settings.pixCode = it } }
                runCatching { if (a.live) loadPhones(a) }
                runCatching { c.terminalCertificates.ensure(api, a) }
                delay(6 * 3600 * 1000L)
            }
        }
    }

    private var recorder: Job? = null

    /** The last days' sales and statements, now and every quarter of an hour while the app runs (docs/03 §7.2). */
    private fun keepRecords(a: GoonersPayApi.Authed) {
        recorder?.cancel()
        recorder = viewModelScope.launch(Dispatchers.IO) {
            while (true) {
                runCatching { c.records.sync(a, platformKeys) }
                delay(15 * 60 * 1000L)
            }
        }
    }

    private fun forgetRecords() {
        recorder?.cancel()
        c.records.forget()
        leaveDay()
    }

    /** Uploads signed journal entries; the platform's answer says what it still lacks. Refused, they wait. */
    private suspend fun uploadJournal(a: GoonersPayApi.Authed) {
        val st = try { a.syncJournal(journal() ?: return) } catch (_: ApiException) { return }
        if (st?.status == "fork_detected") _message.value = Wording.FORKED
    }

    /**
     * A pairing under way: its code, and the root key the owner typed, until the phone is enrolled.
     * The owner's own phone, stopped and found again, [holds] that key already.
     */
    private class Pairing(val code: String, val enrollment: Enrollment, var root: NostrKeys? = null, val holds: Boolean = false)

    private var pairing: Pairing? = null

    /**
     * Pairs this phone with the merchant the enrollment code names. On the merchant's first
     * phone it also creates the root key, which authorizes every later device; so it does when
     * operations replace a lost one, after the owner says which phones stay.
     */
    fun pair(apiUrl: String, code: String, sandboxCardKey: String) = run {
        check(!needsScreenLock) { "Configure um bloqueio de tela (PIN, padrão ou biometria) antes de parear." }
        val cardKey = sandboxCardKey.trim().lowercase()
        check(cardKey.isEmpty() || AppContainer.isSandboxCardKey(cardKey)) {
            "A chave de cartão do sandbox tem 64 dígitos hexadecimais (dev_card_key) ou 32 (card_bdk)."
        }
        val url = apiUrl.trim().trimEnd('/')
        check(BuildConfig.DEBUG || url.startsWith("https://", ignoreCase = true)) { "O endereço da plataforma precisa começar com https://." }
        val enrollment = c.api(url).lookupEnrollment(code.trim())
        forget()
        settings.apiUrl = url
        settings.sandboxCardKey = cardKey
        settings.merchantId = enrollment.merchantId
        settings.tradeName = enrollment.tradeName
        val device = NostrKeys.generate()
        try {
            unlocker.withKeys { c.vault.store(KeyVault.DEVICE, device) }
            // The DPoP key is born attested to this device key (forget() removed any older one).
            c.vault.dpopSigner(KeyAttestation.challenge(device.publicKeyHex))
            pairing = Pairing(code.trim(), enrollment)
            when {
                enrollment.rootNpub != null -> _screen.value = awaitingApproval()
                enrollment.devices.isNotEmpty() -> _screen.value = keepDevicesScreen(enrollment)
                else -> enrollOwner(emptyList())
            }
        } catch (e: Exception) {
            forget()
            throw e
        } finally {
            device.wipe()
        }
    }

    private fun keepDevicesScreen(e: Enrollment) = Screen.KeepDevices(e.tradeName, e.devices.map(DeviceList::entry))

    /** The owner lost their phone and typed the root key they wrote down, or a copy and its [password]: this phone takes its place. */
    fun typeRoot(typed: String, password: String) = run {
        val p = pairing ?: return@run
        val root = p.enrollment.rootNpub ?: return@run
        p.root?.wipe()
        p.root = withContext(Dispatchers.Default) { WrittenRootKey.read(typed, root, password) }
        if (p.enrollment.devices.isEmpty()) enrollOwner(emptyList()) else _screen.value = keepDevicesScreen(p.enrollment)
    }

    /**
     * The owner's phone was stopped and is back in the owner's hands: with a new code, the root key
     * it still holds signs a list that names it again, and leaves out whoever stopped it if need be.
     */
    fun comeBack(code: String) = run {
        val e = c.api().lookupEnrollment(code.trim())
        e.leadsBack(settings.merchantId, settings.merchantRootPub)
        pairing = Pairing(code.trim(), e, holds = true)
        if (e.devices.isEmpty()) enrollOwner(emptyList()) else _screen.value = keepDevicesScreen(e)
    }

    /** The owner said which phones stay; the others lose access as this one is enrolled. */
    fun keepDevices(stay: List<DeviceList.Entry>) = run { enrollOwner(stay) }

    /** Enrolls this phone as the owner's: the root key (typed, or born here) signs the list it heads. */
    private suspend fun enrollOwner(stay: List<DeviceList.Entry>) {
        val p = pairing ?: return
        val own = checkNotNull(c.vault.publicKey(KeyVault.DEVICE))
        val entries = DeviceList.first(DeviceList.Entry(own, "android", Build.MODEL), stay)
        val written = p.root
        val root = if (p.holds) unlocker.withKeys { c.vault.load(KeyVault.ROOT) } else written ?: NostrKeys.generate()
        val now = maxOf(System.currentTimeMillis() / 1000, settings.deviceListAt + 1)
        try {
            if (!p.holds) unlocker.withKeys { c.vault.store(KeyVault.ROOT, root) }
            val list = DeviceList.event(root, p.enrollment.merchantId, entries, now)
            settings.deviceId = c.api().enroll(p.code, DeviceCreate(Bech32.npub(own), "android", Build.MODEL, c.integrity.evidence(own), list)).id
        } catch (e: Exception) {
            if (p.holds) root.wipe() else c.vault.remove(KeyVault.ROOT) // it authorized nothing; the code is good for another try
            throw e
        }
        pairing = null
        settings.merchantRootPub = root.publicKeyHex
        settings.deviceList = entries
        settings.deviceListAt = now
        settings.rootBackedUp = written != null || p.holds
        _phones.value = listedPhones()
        val nsec = root.nsec()
        root.wipe()
        if (!settings.rootBackedUp) {
            _screen.value = Screen.Backup(nsec)
        } else {
            _screen.value = Screen.Loading // enrolled: a login that fails now is tried again from there
            login()
            _screen.value = Screen.Home
        }
    }

    private val _keyCopy = MutableStateFlow<String?>(null)
    /** The copy just made of the root key, which only the owner's password opens, until its card closes. */
    val keyCopy: StateFlow<String?> = _keyCopy.asStateFlow()

    /** Always after a fresh confirmation: whoever chooses the password could use the copy. */
    fun copyRootKey(password: String, again: String) = run {
        val chosen = KeyCopy.password(password, again)
        unlocker.confirm(UnlockReason.COPY)
        _keyCopy.value = withKey(KeyVault.ROOT) { root -> withContext(Dispatchers.Default) { KeyCopy.make(root, chosen) } }
    }

    fun closeKeyCopy() {
        _keyCopy.value = null
    }

    /** The owner wrote the root key down, or has the copy. */
    fun backedUp() = run {
        closeKeyCopy()
        settings.rootBackedUp = true
        login()
        _screen.value = Screen.Home
    }

    /** A cashier phone tries to log in once the owner says it was added. */
    fun checkApproval() = run {
        try {
            login()
            _screen.value = Screen.Home
        } catch (e: ApiException) {
            if (!e.deviceNotListed) throw e
            _message.value = "Este aparelho ainda não foi autorizado. Peça ao dono para adicioná-lo em Aparelhos."
        }
    }

    // ---- money ----

    /** What this phone's journal says of its cash, beside what the platform said of the rest. */
    private fun withCash(m: MoneyState): MoneyState {
        val j = journal() ?: return m
        val today = LocalDate.now(Brasilia)
        fun missing(from: String, to: String) = j.cashNotCounted(LocalDate.parse(from), LocalDate.parse(to))
        return m.copy(cash = j.cashSales(today, today), cashToday = m.today?.let { missing(it.date, it.date) } ?: CashTotal(),
            cashRange = m.range?.let { missing(it.from, it.to) } ?: CashTotal())
    }

    /** Takes back a sale this phone noted down as paid in cash. */
    fun undoCash(id: String) {
        val undone = runCatching { checkNotNull(journal()).undoCashSale(id) }.isSuccess
        _message.value = if (undone) Wording.CASH_UNDONE else Wording.CASH_KEPT
        _money.update(::withCash)
    }

    fun refreshMoney() = run {
        _money.update(::withCash)
        val a = authed ?: return@run
        uploadJournal(a) // so that the platform's totals have this phone's cash
        val balance = a.balance()
        // An older platform has no day summary: the screen simply shows no "Hoje" card.
        val today = try { a.daySummary() } catch (e: ApiException) { if (e.status == 404) null else throw e }
        val entries = a.entries(20).data
        _money.update { withCash(it.copy(balance = balance, today = today, entries = entries)) }
        viewModelScope.launch(Dispatchers.IO) { runCatching { c.records.sync(a, platformKeys) } }
        refreshStanding(a)
        runCatching { links.refresh(a) } // so do its links
        if (_money.value.period > 1) loadRange(a, _money.value.period)
    }

    /** Shows today by hour, or the last 7 or 30 days by day. */
    fun selectPeriod(days: Int) = run {
        _money.update { it.copy(period = days) }
        val a = authed ?: return@run
        if (days > 1) loadRange(a, days)
    }

    private suspend fun loadRange(a: GoonersPayApi.Authed, days: Int) {
        val today = LocalDate.now(Brasilia)
        val range = a.periodSummary(from = today.minusDays(days - 1L).toString(), to = today.toString())
        _money.update { if (it.period == days) withCash(it.copy(range = range)) else it }
    }

    /** The sales of a day: as the phone has them, then as the platform does if it answers. Only [ask] may ask for a finger. */
    fun openDay(date: LocalDate, ask: Boolean = false) = run {
        showDay(date, fresh = false)
        val a = authed?.takeIf { ask || it.live } ?: return@run
        try {
            withContext(Dispatchers.IO) { c.records.ask(a, date) }
        } catch (e: ApiException) {
            if (ask || e.status < 500) throw e else return@run // the page says from when its copy is
        } catch (e: IOException) {
            if (ask) throw e else return@run
        }
        if (_day.value?.date == date) showDay(date, fresh = true)
    }

    private suspend fun showDay(date: LocalDate, fresh: Boolean) {
        val sales = withContext(Dispatchers.IO) { c.records.sales(date.toString()) }
        val cash = journal()?.cashSales(date, date).orEmpty()
        _day.update { DayPage(date, c.records.days.value.find { d -> d.date == date.toString() }, sales, cash, fresh, it?.open?.takeIf { _ -> it.date == date }) }
    }

    fun openSale(id: String?) = _day.update { it?.copy(open = id) }

    fun leaveDay() {
        _day.value = null
    }

    /** A day's statement as the phone has it, checked again against the day's public root. */
    fun openStatement(date: String) = run {
        val page = withContext(Dispatchers.IO) { c.records.statement(date, settings.merchantId, platformKeys)?.let { StatementPage(it, c.records.byReceipt(date)) } }
        if (page == null) _message.value = Wording.failedStatements(listOf(date), LocalDate.now(Brasilia))
        _money.update { it.copy(statement = page) }
    }

    /** The keys the platform signs receipts, statements and roots with, as this build knows them. */
    private val platformKeys = BuildConfig.PLATFORM_KEYS.split(',').map { it.trim() }.filter { it.length == 64 }.toSet()

    fun closeStatement() = _money.update { it.copy(statement = null) }

    fun quotePayout(amount: Money, keyType: String, key: String) = run {
        val a = authed()
        val destination = PixDestination.typed(keyType, key)
        val quote = a.quote(amount.centavos, destination)
        _money.update { it.copy(quote = quote, destination = destination, lastPayout = null) }
    }

    fun cancelQuote() = _money.update { it.copy(quote = null) }

    /** Sends the quoted payout after a fresh biometric confirmation. */
    fun confirmPayout() = run {
        val a = authed()
        val q = _money.value.quote ?: return@run
        unlocker.confirm(UnlockReason.PAYOUT)
        var p = a.payout(q.id)
        _money.update { it.copy(quote = null, lastPayout = p) }
        refreshMoney()
        if (p.status == "processing") viewModelScope.launch { // the bank has not answered: asked about until it has
            while (p.status == "processing") {
                delay(5_000)
                if (a.live) p = runCatching { a.payoutNow(p.id) }.getOrDefault(p)
            }
            _money.update { if (it.lastPayout?.id == p.id) it.copy(lastPayout = p) else it }
            refreshMoney()
        }
    }

    private fun stands(p: PayoutSchedule?) = _money.update { it.copy(standing = p, standingKnown = true) }

    /** It stands alone, as what a shop has in assets: a platform without it still shows the money. */
    private suspend fun refreshStanding(a: GoonersPayApi.Authed) = runCatching { a.standingPayout() }.onSuccess(::stands)

    /** Has the balance go out by itself from now on, after a fresh biometric confirmation. */
    fun schedulePayouts(terms: PayoutTerms) = run {
        val a = authed()
        unlocker.confirm(UnlockReason.SCHEDULE)
        stands(a.schedulePayouts(terms))
    }

    fun stopStandingPayout() = run {
        val p = _money.value.standing ?: return@run
        val a = authed()
        try {
            stands(a.stopStandingPayout(p.id))
        } catch (e: ApiException) {
            if (e.status == 409) refreshStanding(a) // it had ended, or another took its place
            throw e
        }
    }

    // ---- payment links ----

    fun writeLink(amount: Money? = null) {
        _linkForm.value = LinkForm(amount)
    }

    fun openLink(l: PaymentLink) = run { links.show(authed(), l) }

    fun moreLinks() = run { links.more(authed()) }

    /** Makes the link and signs it with this phone's key, which a finger unlocks before anything is sent. */
    fun createLink(title: String, amount: String, singleUse: Boolean, days: Int?) = run {
        links.create(authed(), LinkCreate.typed(title, amount, singleUse, days, LocalDate.now(Brasilia)), settings.merchantRootPub) { unlocker.withKeys { c.vault.load(KeyVault.DEVICE) } }
        if (_linkForm.value?.amount != null) checkout.nextSale()
        _linkForm.value = null
    }

    fun closeLink() = run { links.close(authed()) }

    /** Back from a link to the tab it was opened from. */
    fun leaveLink() {
        _linkForm.value = null
        links.hide()
    }

    fun renameShop(name: String) = run {
        links.rename(authed(), name)
        _message.value = Wording.NAME_CHANGED
    }

    /** Publishes the profile the owner has read, signed with the root key after a fresh confirmation. */
    fun publishProfile(p: ProfileContent) = run {
        links.publish(authed(), p, platformKeys) {
            unlocker.confirm(UnlockReason.PROFILE)
            unlocker.withKeys { c.vault.load(KeyVault.ROOT) }
        }
    }

    fun withdrawProfile() = run { links.withdraw(authed()) }

    // ---- crypto and foreign currency ----

    fun refreshAssets() = run {
        val a = authed ?: return@run
        // Each part stands alone: a platform without B3 still shows the crypto and the accounts.
        val holdings = runCatching { a.holdings().data }.getOrDefault(_assets.value.holdings)
        val accounts = runCatching { a.internationalAccounts().data }.getOrDefault(_assets.value.accounts)
        _assets.update { it.copy(holdings = holdings, accounts = accounts) }
        investments.refresh(a)
    }

    /** Buy spends reais (amount in reais); sell spends the asset (amount in the asset). */
    fun quoteConversion(side: String, asset: String, amount: String) = run {
        val a = authed()
        val req = if (side == "buy") {
            val brl = Money.parseReais(amount) ?: error(Wording.NOT_REAIS)
            ConversionRequest(side, asset, brlAmount = brl.centavos)
        } else {
            ConversionRequest(side, asset, amount = Money.parseUnits(amount) ?: error(Wording.NOT_UNITS))
        }
        _assets.update { it.copy(quote = a.quoteConversion(req), result = null) }
    }

    /** The sandbox's stand-in for the customer's wallet. */
    fun simulateCrypto(intentId: String) = run {
        authed().simulateCryptoPayment(intentId)
    }

    fun cancelConversion() = _assets.update { it.copy(quote = null) }

    /** Executes the quoted conversion after a fresh biometric confirmation, as a payout. */
    fun confirmConversion() = run {
        val a = authed()
        val q = _assets.value.quote ?: return@run
        unlocker.confirm(UnlockReason.CONVERSION)
        var x = a.executeConversion(q.id)
        _assets.update { it.copy(quote = null, result = x) }
        refreshAssets()
        if (x.status == "processing") viewModelScope.launch { // the exchange has not answered: asked about until it has
            while (x.status == "processing") {
                delay(5_000)
                if (a.live) x = runCatching { a.conversion(x.id) }.getOrDefault(x)
            }
            _assets.update { if (it.result?.id == x.id) it.copy(result = x) else it }
            refreshAssets()
        }
    }

    // ---- B3, on the owner's phone ----

    fun answerSuitability(answers: SuitabilityAnswers) = run { investments.answer(authed(), answers) }

    fun reviewSuitability(on: Boolean) = investments.review(on)

    fun quoteShares(side: String, ticker: String, quantity: String) = run { investments.quote(authed(), side, ticker, quantity) }

    /** Places the order on the screen after a fresh biometric confirmation, as a payout. */
    fun confirmOrder() = run { investments.confirm(authed()) { unlocker.confirm(UnlockReason.ORDER) } }

    fun dismissOrder() {
        val open = investments.state.value.draft?.standing == Investments.Standing.UNANSWERED
        investments.dismiss()
        if (open) {
            _message.value = Wording.ORDER_LEFT
            refreshAssets()
        }
    }

    // ---- settings ----

    fun setApprovalTone(on: Boolean) {
        settings.approvalTone = on
    }

    fun setSunlightAuto(on: Boolean) {
        settings.sunlightAuto = on
        _sunlightAuto.value = on
    }

    fun setAcceptsCrypto(on: Boolean) {
        settings.acceptsCrypto = on
        checkout.refresh() // the keypad's long press sees the change at once
    }

    // ---- the shop's phones ----

    /** The phones on the owner's own list, which is all this phone knows before the platform answers. */
    private fun listedPhones(): List<ShopPhone> = ShopPhone.of(settings.deviceList, c.vault.publicKey(KeyVault.DEVICE).orEmpty())

    fun refreshPhones() = run { loadPhones(authed ?: return@run) }

    private suspend fun loadPhones(a: GoonersPayApi.Authed) {
        val devices = a.devices()
        if (authed !== a) return
        colleagues.know(devices)
        _phones.value = ShopPhone.of(devices, c.vault.publicKey(KeyVault.DEVICE).orEmpty())
    }

    /**
     * Stops another phone, once somebody confirms it on this one. The owner's phone takes it off
     * the list, as its root key signs; from any other phone, payouts then wait for the owner.
     */
    fun stopPhone(p: ShopPhone, reason: String) = run {
        val a = authed()
        val owner = isOwner
        unlocker.confirm(UnlockReason.STOP)
        if (owner) takeOff(a, p) else a.stopDevice(checkNotNull(p.id), reason)
        _message.value = Wording.phoneStopped(p.name, owner)
        runCatching { loadPhones(a) } // it is done, listed anew or not
    }

    /** The owner's answer to a phone that another one, the partner or support stopped: it stays out. */
    fun confirmStop(p: ShopPhone) = run {
        val a = authed()
        takeOff(a, p)
        runCatching { loadPhones(a) }
    }

    /** The other answer: it was found, or stopped by mistake, and sells again. */
    fun giveBack(p: ShopPhone) = run {
        val a = authed()
        val entries = settings.deviceList.filter { it.pubkeyHex != p.pubkeyHex } + DeviceList.Entry(p.pubkeyHex, p.platform, p.name)
        a.registerDevice(DeviceCreate(Bech32.npub(p.pubkeyHex), p.platform, authorizationEvent = signList(entries)))
        saveList(entries)
        runCatching { loadPhones(a) }
    }

    /** Signs a list without the phone: its sessions and its terminal end with it. */
    private suspend fun takeOff(a: GoonersPayApi.Authed, p: ShopPhone) {
        val own = checkNotNull(ownNpub)
        check(!p.own) { "Para remover este aparelho, use Ajustes › Desparear." }
        val entries = settings.deviceList.filter { it.pubkeyHex != p.pubkeyHex }
        a.registerDevice(DeviceCreate(own, "android", authorizationEvent = signList(entries)))
        saveList(entries)
    }

    /** Adds a phone by its npub: the root key signs a new device list naming it. */
    fun addDevice(npub: String, platform: String, label: String) = run {
        val a = authed()
        val pub = Bech32.decode("npub", npub.trim()).toHex()
        val current = settings.deviceList
        check(current.none { it.pubkeyHex == pub }) { "Este aparelho já está autorizado." }
        val entries = current + DeviceList.Entry(pub, platform, label.trim().ifEmpty { "Caixa" })
        a.registerDevice(DeviceCreate(npub.trim(), platform, authorizationEvent = signList(entries)))
        saveList(entries)
        runCatching { loadPhones(a) }
    }

    private suspend fun signList(entries: List<DeviceList.Entry>): Event {
        val at = maxOf(System.currentTimeMillis() / 1000, settings.deviceListAt + 1)
        settings.deviceListAt = at
        return withKey(KeyVault.ROOT) { DeviceList.event(it, settings.merchantId, entries, at) }
    }

    private fun saveList(entries: List<DeviceList.Entry>) {
        settings.deviceList = entries
        _phones.value = listedPhones()
        _message.value = "Lista de aparelhos atualizada."
    }

    fun newEnrollmentCode() = run {
        val a = authed()
        _message.value = "Código para o novo aparelho: ${a.createEnrollmentCode().code}. Vale 15 minutos e uma única vez."
    }

    // ---- settings ----

    /** What unpairing would lose, in words. */
    fun unpairWarning(): String = Wording.unpair(isOwner, journal()?.cashNotCounted(LocalDate.MIN, LocalDate.MAX) ?: CashTotal())

    /** Erases the keys; before, the phone tells the platform that it leaves, while it still can. */
    fun unpair() = run {
        val sells = _screen.value == Screen.Home
        val told = sells && try {
            authed?.leave() != null
        } catch (e: ApiException) {
            e.deviceNotListed // it was out already
        } catch (_: IOException) {
            false
        } catch (_: GeneralSecurityException) {
            false // its keys are gone; only a finger that was asked for and not given keeps it paired
        }
        forget()
        _screen.value = Screen.Setup
        if (sells && !told) _message.value = Wording.LEFT_UNTOLD
    }

    /** Leaves a pairing halfway. The owner's own phone, on its way back, keeps its keys. */
    fun cancelPairing() {
        if (pairing?.holds == true) {
            pairing = null
            resume()
        } else {
            unpair()
        }
    }

    /** The shop's other phones neither reach this one any more, nor it them. */
    private fun leaveTheOthers() {
        colleagues.forget()
        c.me.forget()
    }

    private fun forget() {
        pairing?.root?.wipe()
        pairing = null
        closeKeyCopy()
        keeper?.cancel()
        forgetRecords()
        c.terminalCertificates.forget()
        session.value = null
        leaveTheOthers()
        journal = null
        journalStarted = false
        c.journalStore.delete()
        c.vault.wipe()
        checkout.nextSale()
        checkout.openSales.clear()
        settings.clear()
        _phones.value = emptyList()
        _money.value = MoneyState()
        _assets.value = AssetsState()
        investments.forget()
        links.forget()
        _linkForm.value = null
    }

    private companion object {
        val Brasilia: ZoneId = ZoneId.of("America/Sao_Paulo")
    }
}
