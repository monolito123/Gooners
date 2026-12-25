import Foundation
import GoonersPayKit
import Observation

/// Where the app is.
enum Screen: Equatable {
    case loading
    case setup
    /// The owner writes down the merchant root key before anything else (docs/03 §4.1).
    case backup(nsec: String)
    /// A cashier phone waits for the owner's phone to add it to the device list. While its
    /// pairing code is good, an owner who lost that phone can type the root key instead. `stopped`
    /// says who took a phone out of the shop that was in it; the owner's own, which still holds the
    /// root key, comes back with a code.
    case awaitingApproval(npub: String, tradeName: String, canTypeRoot: Bool, stopped: String? = nil, comesBack: Bool = false)
    /// The owner's new phone, with the root key at hand: which of the merchant's phones stay (docs/03 §4.4).
    case keepDevices(tradeName: String, devices: [DeviceList.Entry])
    case home
}

enum HomeTab: Hashable {
    case charge, money, assets, devices, settings
}

/// A payment link somebody is writing. `amount` comes from the keypad: the sale goes on at the link's address.
struct LinkForm: Equatable {
    var amount: Money?
}

/// The sales of a day on the screen, as far as this phone has them.
struct DayPage {
    var date: String
    var day: RecordedDay?
    var sales: DaySales
    /// What this phone sold for cash that day, by its own journal.
    var cash: [Journal.CashSale]
    /// The platform listed them just now.
    var fresh: Bool
}

/// A statement, and the sales it lists that the phone knows, by receipt.
struct StatementPage {
    var statement: Statement
    var sales: [String: PaymentIntent]
}

enum AppError: LocalizedError {
    case noSession, noScreenLock, notHTTPS, alreadyListed, removeSelf, notAnAmount, notUnits

    var errorDescription: String? {
        switch self {
        case .noSession: Wording.noSession
        case .noScreenLock: "Configure um código no iPhone antes de parear: ele protege as chaves da loja."
        case .notHTTPS: "O endereço da plataforma precisa começar com https://."
        case .alreadyListed: "Este aparelho já está autorizado."
        case .removeSelf: "Para remover este aparelho, use Ajustes › Desparear."
        case .notAnAmount: Wording.notReais
        case .notUnits: Wording.notUnits
        }
    }
}

/// The journal, readable from the login hook (which runs off the main actor) once it exists:
/// a cashier phone's journal starts only after its first login.
private final class JournalRef: @unchecked Sendable {
    private let lock = NSLock()
    private var j: Journal?
    var journal: Journal? {
        get { lock.withLock { j } }
        set { lock.withLock { j = newValue } }
    }
}

/// What the checkout needs from the logged-in session, kept apart so the controller can be
/// created before the first login.
@MainActor @Observable
private final class SessionBox {
    /// Nil until the phone logs in: without a connection the app opens all the same (docs/05 §2.5).
    var authed: GoonersPayAPI.Authed?
    @ObservationIgnored var reader: SandboxCardReader?
    @ObservationIgnored let journal = JournalRef()
    @ObservationIgnored weak var checkout: CheckoutController?
    @ObservationIgnored private var readerKey = ""

    /// The session, for what the merchant asked for and cannot do without one.
    func session() throws -> GoonersPayAPI.Authed {
        guard let authed else { throw AppError.noSession }
        return authed
    }

    /// The sandbox reader for the configured development key; nil outside the sandbox.
    func sandboxReader(key: String) -> SandboxCardReader? {
        if let reader, readerKey == key { return reader }
        guard key.count == 64, let raw = Data(hex: key) else { return nil }
        let r = SandboxCardReader(devKey: raw, tapAfter: .milliseconds(1_500)) // as a customer does: the waiting screen can be seen
        reader = r
        readerKey = key
        return r
    }
}

@MainActor @Observable
final class AppModel {
    var screen: Screen = .loading
    var tab: HomeTab = .charge
    /// Work is under way; from the first frame, because the app opens on resume().
    var busy = true
    var message: String?

    var balance: Balance?
    var entries: [GoonersPayKit.Entry] = []
    var quote: Quote?
    var destination: PixDestination?
    var lastPayout: Payout?
    /// The standing payout, or the last one the shop had; `standingKnown` once the platform said, even that there was none.
    var standing: PayoutSchedule?
    var standingKnown = false
    /// What the phone has of the last days' sales and statements (docs/03 §7.2).
    var recorded: [RecordedDay] = []
    /// The sales of a day, on the screen.
    var day: DayPage?
    /// The day at a glance; nil until loaded, or from a platform without the summary.
    var today: DaySummary?
    /// The sales card's period in days: 1 is today by hour, 7 and 30 are by day.
    var period = 1
    /// The last 7 or 30 days, once loaded for the period chosen.
    var range: PeriodSummary?
    /// What this phone sold for cash today, by its own journal.
    var cash: [Journal.CashSale] = []
    /// The part of this phone's cash that today and range lack, because the platform has not heard of it.
    var cashToday = CashTotal()
    var cashRange = CashTotal()
    /// The statement open on screen, checked on the phone.
    var statement: StatementPage?
    /// The copy just made of the root key, which only the owner's password opens, until its screen closes.
    var keyCopy: String?
    /// The shop's phones (docs/02 §8.10); until the platform answers, the ones on the owner's own list.
    var phones: [ShopPhone]

    // Crypto and foreign currency (docs/09).
    var holdings: [Holding] = []
    var accounts: [InternationalAccount] = []
    /// A conversion quoted and waiting for confirmation; prices before commitment.
    var conversion: Conversion?
    /// The last conversion confirmed, with what is known of it.
    var conversionResult: Conversion?
    /// Shares, FIIs, ETFs and BDRs: what the merchant holds, and the order on the screen.
    @ObservationIgnored let investments = Investments()
    /// The shop's payment links, and what it shows of itself (docs/05 §2.10).
    @ObservationIgnored let links = ShopLinks()
    /// The payment link somebody is writing.
    var linkForm: LinkForm?

    @ObservationIgnored let settings: AppSettings
    @ObservationIgnored let vault = KeyVault()
    @ObservationIgnored private let terminalCertificates = TerminalCertificates()
    @ObservationIgnored private var keeper: Task<Void, Never>?
    @ObservationIgnored private let records = Records(store: FileRecordStore())
    @ObservationIgnored private var recorder: Task<Void, Never>?
    @ObservationIgnored private var journalStarted = false
    @ObservationIgnored private let integrity: IntegrityProvider = AppAttestIntegrity()
    @ObservationIgnored private let box: SessionBox
    @ObservationIgnored let checkout: CheckoutController
    /// The shop's other phones: a card sale made on one is paid on another (docs/05 §2.11).
    @ObservationIgnored let colleagues: Colleagues
    /// The key they write to: a new one each time the app starts, vouched for at each login (docs/03 §4.6).
    @ObservationIgnored private let me = MessageIdentity()
    @ObservationIgnored let sounds: Sounds
    /// What this phone runs, for the platform's kill switch (docs/05 §2.4).
    @ObservationIgnored private let version: AppVersion
    /// Whether the platform answers.
    @ObservationIgnored private let reach = Reach()

    init(settings: AppSettings = AppSettings()) {
        self.settings = settings
        sounds = Sounds()
        phones = ShopPhone.of(settings.deviceList, own: settings.devicePubkey)
        let box = SessionBox()
        self.box = box
        let build = Bundle.main.object(forInfoDictionaryKey: "CFBundleVersion") as? String ?? "0"
        let version = AppVersion {
            ["ios/\(build)", box.sandboxReader(key: settings.sandboxCardKey)?.product].compactMap { $0 }.joined(separator: " ")
        }
        self.version = version
        let colleagues = Colleagues(
            me: me,
            line: RelayLine(me: me.keys),
            root: { settings.merchantRootPub },
            phonesNow: { if let a = box.authed, await a.live { try await a.devices() } else { nil } },
            busy: { box.checkout?.state.idle != true },
            takesCards: { box.checkout?.takesCards == true }
        )
        self.colleagues = colleagues
        checkout = CheckoutController(
            api: { try box.session() },
            reader: {
                // Tap to Pay on iPhone plugs in here once it is offered (Reader/TapToPayReader.swift).
                guard let r = box.sandboxReader(key: settings.sandboxCardKey) else {
                    throw CardReadError("Nenhum leitor de cartão disponível neste aparelho. Use Pix.")
                }
                return r
            },
            stan: settings.stan,
            journal: { box.journal.journal },
            risk: RiskMonitor(posture: IOSPosture()),
            memory: StoredMethods(settings),
            cryptoOffer: { settings.acceptsCrypto ? CryptoChoice() : nil },
            version: version,
            sales: StoredSales(),
            connected: { box.authed != nil },
            pixCode: { settings.pixCode },
            seen: { [records] p in Task { try? await records.seen(p) } },
            colleagues: colleagues,
            readsCards: { box.sandboxReader(key: settings.sandboxCardKey) != nil }
        )
        box.checkout = checkout
        Task { [weak self, records] in
            for await days in records.changes { self?.recorded = days }
        }
    }

    /// What the app says while the platform does not answer, or while it has no session.
    var connection: Connection? { Connection.of(session: box.authed != nil, reached: reach.answered, pix: settings.pixCode != nil) }

    /// While the app is on screen and the platform does not answer, asks now and then whether it does again.
    func lookForPlatform() async { await Connection.watch(reach) { api(settings.apiURL) } }

    /// "Cobrar" on what another phone asks: the sale takes this phone's screen.
    func takeAsked() {
        guard let taking = colleagues.accept() else { return } // it was called off just now
        tab = .charge
        leaveLink()
        checkout.take(taking)
    }

    /// Somebody waits for a card, a payment or an answer: the screen stays on.
    var staysOn: Bool { checkout.state.waits || colleagues.request != nil }

    /// Operations stopped this version of the app: the update screen, once no sale is under way (docs/05 §2.4).
    var stopped: Bool { version.mustUpdate && checkout.state.idle }

    /// On the update screen: the app was updated, or the block lifted.
    func askAgain() {
        version.askAgain()
        screen = .loading
        resume()
    }

    /// The app's page in the App Store; nil until the app is published (GoonersPayAppStoreID).
    static let storeURL: URL? = {
        guard let id = Bundle.main.object(forInfoDictionaryKey: "GoonersPayAppStoreID") as? String, !id.isEmpty else { return nil }
        return URL(string: "https://apps.apple.com/app/id\(id)")
    }()

    @ObservationIgnored private let journalStore = FileJournalStore()

    /// The journal, once the merchant's root key is known (it names it in every entry).
    private func journal() -> Journal? {
        if let j = box.journal.journal { return j }
        guard !settings.devicePubkey.isEmpty, !settings.merchantRootPub.isEmpty else { return nil }
        let version = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "0"
        let j = Journal(store: journalStore, devicePubkeyHex: settings.devicePubkey, merchantRootPubHex: settings.merchantRootPub, appVersion: version)
        box.journal.journal = j
        return j
    }

    /// One entry each time the app starts, however often it logs in.
    private func startJournal() {
        if !journalStarted { journalStarted = (try? journal()?.append("session_start")) != nil }
    }

    /// Uploads signed journal entries; the platform's answer says what it still lacks. Refused, they wait.
    private func uploadJournal(_ a: GoonersPayAPI.Authed) async throws {
        guard let j = journal() else { return }
        do {
            if try await a.syncJournal(j)?.status == "fork_detected" { message = Wording.forked }
        } catch is APIError {}
    }

    var isOwner: Bool { vault.has(.root) }
    var ownNpub: String? { settings.devicePubkey.isEmpty ? nil : try? Bech32.npub(settings.devicePubkey) }

    /// The sandbox reader, when this phone is paired with the sandbox, to pick the test card.
    /// Production plugs in Tap to Pay on iPhone (TapToPayReader) or a PCI PTS reader instead.
    var sandboxReader: SandboxCardReader? { box.sandboxReader(key: settings.sandboxCardKey) }

    /// The API client, pinned to the platform's keys when the build carries pins.
    private func api(_ url: String) -> GoonersPayAPI {
        let info = Bundle.main.infoDictionary ?? [:]
        let pins = Set(((info["GoonersPayPins"] as? String) ?? "").split(separator: ",").map { $0.trimmingCharacters(in: .whitespaces) }
            .filter { $0.hasPrefix("sha256/") })
        let host = (info["GoonersPayPinnedHost"] as? String) ?? ""
        guard !pins.isEmpty, URL(string: url)?.host == host else { return GoonersPayAPI(baseURL: url, version: version, reach: reach) }
        return GoonersPayAPI(baseURL: url, pins: CertificatePins(host: host, pins: pins), version: version, reach: reach)
    }

    nonisolated static var defaultAPIURL: String { Bundle.main.object(forInfoDictionaryKey: "GoonersPayAPIURL") as? String ?? "http://localhost:8080" }

    /// Drives the alert that shows `message`.
    var showingMessage: Bool {
        get { message != nil }
        set { if !newValue { message = nil } }
    }

    private func run(_ work: @escaping @MainActor () async throws -> Void) {
        busy = true
        Task {
            defer { busy = false }
            do {
                try await work()
            } catch VaultError.invalidated {
                startOver()
                message = VaultError.invalidated.errorDescription
            } catch where screen == .home && turnedAway(error) != nil {
                screen = stoppedPhone(error, turnedAway(error)) // while the app was open
            } catch let e as APIError {
                if !e.updateRequired { message = Wording.calm(status: e.status, detail: e.problem?.detail ?? e.problem?.title, code: e.problem?.code) } // stopped has its own screen
            } catch is URLError {
                message = Wording.calm(status: 0, detail: nil)
            } catch {
                message = error.localizedDescription
            }
        }
    }

    /// Unwraps a key off the main thread (Face ID may run) for one use.
    private func withKey<T: Sendable>(_ name: KeyName, _ f: (NostrKeys) async throws -> T) async throws -> T {
        let vault = vault
        let key = try await Task.detached { try vault.load(name) }.value
        defer { key.wipe() }
        return try await f(key)
    }

    // MARK: start, pairing, login

    /// Where to start when the app opens.
    func resume() {
        run { [self] in
            if !vault.has(.device) {
                screen = .setup
            } else if settings.apiURL.isEmpty {
                // iOS keeps the keychain when the app is deleted, not its settings or its App Attest
                // key: this phone pairs again. An owner sees the root key once more before it goes.
                message = isOwner ? Wording.reinstalledOwner : Wording.reinstalled
                if isOwner { screen = .backup(nsec: try await withKey(.root) { $0.nsec() }) } else { startOver() }
            } else if isOwner && !settings.rootBackedUp {
                screen = .backup(nsec: try await withKey(.root) { $0.nsec() })
            } else if settings.deviceID.isEmpty {
                screen = awaitingApproval()
            } else {
                screen = try await enter()
            }
        }
    }

    /// The keypad, with a session or, while the platform does not answer, without one (docs/05 §2.5).
    private func enter() async throws -> Screen {
        do {
            try await login()
        } catch {
            if let why = turnedAway(error) { return stoppedPhone(error, why) }
            guard error is URLError || ((error as? APIError)?.status ?? 0) >= 500 else { throw error }
        }
        return .home
    }

    /// "Conectar": a face is asked for only when the platform is there to answer.
    func connect() {
        run { [self] in
            if await api(settings.apiURL).reachable(), box.authed == nil { screen = try await enter() }
            if screen == .home, box.authed == nil { message = Wording.stillOffline }
        }
    }

    /// Why the platform takes no login from this phone, and the way back; nil for any other failure.
    /// It was stopped by the owner, another phone, the partner or operations, or left out when a
    /// stolen root key was replaced; or its App Attest key is gone.
    private func turnedAway(_ error: Error) -> String? {
        switch error {
        case let e as APIError where e.deviceNotListed: Wording.removed(at: e.problem?.revokedAt, by: e.problem?.revokedBy, owner: isOwner)
        case let e as APIError where e.attestationLost: Wording.attestationLost(owner: isOwner)
        case is AppAttest.KeyLost: Wording.attestationLost(owner: isOwner)
        default: nil
        }
    }

    private func stoppedPhone(_ error: Error, _ why: String?) -> Screen {
        if (error as? APIError)?.deviceNotListed == true { // whoever holds it now reads nothing of the shop
            forgetRecords()
            leaveTheOthers()
        }
        return awaitingApproval(stopped: why)
    }

    private func awaitingApproval(stopped: String? = nil) -> Screen {
        .awaitingApproval(npub: ownNpub ?? "", tradeName: settings.tradeName, canTypeRoot: pairing?.enrollment.rootNpub != nil,
                          stopped: stopped, comesBack: stopped != nil && isOwner)
    }

    private func login() async throws {
        let api = api(settings.apiURL)
        let dpop = try vault.dpopSigner()
        let deviceID = settings.deviceID.isEmpty ? nil : settings.deviceID
        startJournal()
        let ref = box.journal
        let integrity = integrity
        let me = me
        let session: Session = try await withKey(.device) { key in
            _ = try? ref.journal?.signPending(key) // before the login: without a connection the face still signs what was sold
            do {
                return try await api.login(device: key, dpop: dpop, deviceID: deviceID, signer: integrity.signer(), within: GoonersPayAPI.loginTime, me: me)
            } catch let e as APIError where e.attestationRequired {
                // A phone the owner added proves itself at its first login, once, with App Attest.
                let evidence = await integrity.evidence(devicePubkeyHex: key.publicKeyHex, challenge: e.problem?.attestationChallenge ?? "")
                return try await api.login(device: key, dpop: dpop, deviceID: deviceID, attestation: evidence, within: GoonersPayAPI.loginTime, me: me)
            }
        }
        let vault = vault
        let certificates = terminalCertificates
        let a = api.authed(deviceKey: { try await Task.detached { try vault.load(.device) }.value }, dpop: dpop, session: session,
                           signer: integrity.signer(), onKey: { _ = try? ref.journal?.signPending($0) }, terminal: { certificates.link() }, me: me)
        box.authed = a
        colleagues.relays = session.relays ?? []
        keepUpToDate(api, a)
        keepRecords(a)
        settings.deviceID = session.deviceId
        settings.merchantID = session.merchantId
        try learnRoot(session.rootNpub)
        checkout.refresh() // cards are on the sheet again
        checkout.openSales.nudge() // what became of the sales that had no answer when the app closed
        Task { try? await uploadJournal(a) }
    }

    /// The merchant's root key as the platform has it. A cashier phone learns it at its first
    /// login, and its journal starts then; a phone that outlived a replacement names the new key
    /// from here on, and forgets the old one if it was the owner's: it authorizes nothing now.
    private func learnRoot(_ npub: String?) throws {
        guard let npub else { return }
        let root = try Bech32.decode(hrp: "npub", npub).hex
        if root == settings.merchantRootPub { return }
        settings.merchantRootPub = root
        box.journal.journal = nil
        startJournal()
        if isOwner {
            vault.remove(.root)
            settings.deviceList = []
            phones = []
            message = "A chave da loja foi trocada. Este aparelho continua vendendo; quem gerencia os aparelhos agora é o celular novo do dono."
        }
    }

    /// What a sale needs beforehand, now and every few hours while the app runs. The shop's Pix code,
    /// for when the platform does not answer (docs/05 §2.5). And the terminal's certificate (docs/05
    /// §2.4): its first one, then a renewal over mutual TLS whenever a third of its 30 days is left;
    /// a platform without a terminal CA (501) takes the sandbox's sales with the session. And the
    /// shop's phones: one that another stopped waits for the owner's answer, and payouts with it.
    private func keepUpToDate(_ api: GoonersPayAPI, _ a: GoonersPayAPI.Authed) {
        keeper?.cancel()
        let certificates = terminalCertificates, settings = settings
        keeper = Task.detached { [weak self] in
            while !Task.isCancelled {
                if await a.live {
                    let code = await a.pixCode(kept: settings.pixCode)
                    await MainActor.run { if !Task.isCancelled { settings.pixCode = code } } // unpaired meanwhile, it is another shop's
                    try? await self?.loadPhones(a)
                }
                try? await certificates.ensure(api: api, authed: a)
                try? await Task.sleep(for: .seconds(6 * 3600))
            }
        }
    }

    /// A pairing under way: its code, and the root key the owner typed, until the phone is enrolled.
    /// The owner's own phone, stopped and found again, `holds` that key already.
    private final class Pairing {
        let code: String
        let enrollment: Enrollment
        let holds: Bool
        var root: NostrKeys?

        init(code: String, enrollment: Enrollment, holds: Bool = false) {
            self.code = code
            self.enrollment = enrollment
            self.holds = holds
        }
    }

    @ObservationIgnored private var pairing: Pairing?

    /// Pairs this phone with the merchant the enrollment code names. On the merchant's first
    /// phone it also creates the root key, which authorizes every later device; so it does when
    /// operations replace a lost one, after the owner says which phones stay.
    func pair(apiURL: String, code rawCode: String, sandboxCardKey: String) {
        run { [self] in
            guard vault.deviceIsSecure else { throw AppError.noScreenLock }
            var url = apiURL.trimmingCharacters(in: .whitespacesAndNewlines)
            while url.hasSuffix("/") { url.removeLast() }
            #if !DEBUG
            guard url.lowercased().hasPrefix("https://") else { throw AppError.notHTTPS } // only the sandbox on a Mac is plain HTTP
            #endif
            let code = rawCode.trimmingCharacters(in: .whitespacesAndNewlines).uppercased()
            let enrollment = try await api(url).lookupEnrollment(code: code)
            forget()
            settings.apiURL = url
            settings.sandboxCardKey = sandboxCardKey.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
            settings.merchantID = enrollment.merchantId
            settings.tradeName = enrollment.tradeName
            let device = NostrKeys.generate()
            defer { device.wipe() }
            do {
                try vault.store(.device, device)
                settings.devicePubkey = device.publicKeyHex
                pairing = Pairing(code: code, enrollment: enrollment)
                if enrollment.rootNpub != nil {
                    screen = awaitingApproval()
                } else if enrollment.devices?.isEmpty == false {
                    screen = try keepDevicesScreen(enrollment)
                } else {
                    try await enrollOwner(stay: [])
                }
            } catch {
                forget()
                throw error
            }
        }
    }

    private func keepDevicesScreen(_ e: Enrollment) throws -> Screen {
        .keepDevices(tradeName: e.tradeName, devices: try (e.devices ?? []).map(DeviceList.entry))
    }

    /// The owner lost their phone and typed the root key they wrote down, or a copy and its password: this phone takes its place.
    func typeRoot(_ typed: String, password: String) {
        run { [self] in
            guard let p = pairing, let npub = p.enrollment.rootNpub else { return }
            p.root?.wipe()
            p.root = try await Task.detached { try WrittenRootKey.read(typed, rootNpub: npub, password: password) }.value
            if p.enrollment.devices?.isEmpty == false {
                screen = try keepDevicesScreen(p.enrollment)
            } else {
                try await enrollOwner(stay: [])
            }
        }
    }

    /// The owner's phone was stopped and is back in the owner's hands: with a new code, the root key
    /// it still holds signs a list that names it again, and leaves out whoever stopped it if need be.
    func comeBack(_ rawCode: String) {
        run { [self] in
            let code = rawCode.trimmingCharacters(in: .whitespacesAndNewlines).uppercased()
            let e = try await api(settings.apiURL).lookupEnrollment(code: code)
            try e.leadsBack(merchantID: settings.merchantID, root: settings.merchantRootPub)
            pairing = Pairing(code: code, enrollment: e, holds: true)
            if e.devices?.isEmpty == false {
                screen = try keepDevicesScreen(e)
            } else {
                try await enrollOwner(stay: [])
            }
        }
    }

    /// The owner said which phones stay; the others lose access as this one is enrolled.
    func keepDevices(_ stay: [DeviceList.Entry]) {
        run { [self] in try await enrollOwner(stay: stay) }
    }

    /// Enrolls this phone as the owner's: the root key (typed, or born here) signs the list it heads.
    private func enrollOwner(stay: [DeviceList.Entry]) async throws {
        guard let p = pairing else { return }
        let own = settings.devicePubkey
        let entries = try DeviceList.first(own: DeviceList.Entry(pubkeyHex: own, platform: "ios", label: Self.model), stay: stay)
        let vault = vault
        let root = p.holds ? try await Task.detached { try vault.load(.root) }.value : p.root ?? NostrKeys.generate()
        let now = max(Int64(Date().timeIntervalSince1970), settings.deviceListAt + 1)
        do {
            if !p.holds { try vault.store(.root, root) }
            let list = try DeviceList.event(root: root, merchantID: p.enrollment.merchantId, devices: entries, createdAt: now)
            let evidence = await integrity.evidence(devicePubkeyHex: own, challenge: p.enrollment.attestationChallenge ?? "")
            settings.deviceID = try await api(settings.apiURL).enroll(code: p.code, DeviceCreate(
                deviceNpub: Bech32.npub(own), platform: "ios", model: Self.model, attestation: evidence, authorizationEvent: list)).id
        } catch {
            if p.holds { root.wipe() } else { vault.remove(.root) } // it authorized nothing; the code is good for another try
            throw error
        }
        pairing = nil
        settings.merchantRootPub = root.publicKeyHex
        settings.deviceList = entries
        settings.deviceListAt = now
        settings.rootBackedUp = p.root != nil || p.holds
        phones = listedPhones()
        let nsec = root.nsec()
        root.wipe()
        if !settings.rootBackedUp {
            screen = .backup(nsec: nsec)
        } else {
            screen = .loading // enrolled: a login that fails now is tried again from there
            try await login()
            screen = .home
        }
    }

    /// Makes a copy of the root key that only the owner's password opens. Always after a fresh
    /// confirmation: whoever chooses the password could use the copy.
    func copyRootKey(password: String, again: String) {
        run { [self] in
            let chosen = try KeyCopy.password(password, again: again)
            try await vault.confirm("Copiar a chave da loja")
            keyCopy = try await withKey(.root) { root in try await Task.detached { try KeyCopy.make(root, password: chosen) }.value }
        }
    }

    /// The owner wrote the root key down, or has the copy.
    func backedUp() {
        if settings.apiURL.isEmpty { return startOver() } // the app was reinstalled (resume)
        run { [self] in
            settings.rootBackedUp = true
            try await login()
            screen = .home
        }
    }

    /// A cashier phone tries to log in once the owner says it was added.
    func checkApproval() {
        run { [self] in
            do {
                try await login()
                screen = .home
            } catch let e as APIError where e.deviceNotListed {
                message = "Este aparelho ainda não foi autorizado. Peça ao dono para adicioná-lo em Aparelhos."
            } catch {
                guard let why = turnedAway(error) else { throw error }
                message = why
            }
        }
    }

    // MARK: receivables and payouts

    func refreshMoney() {
        countCash()
        run { [self] in
            guard let a = box.authed else { return }
            try await uploadJournal(a) // so that the platform's totals have this phone's cash
            balance = try await a.balance()
            // An older platform has no day summary: the screen simply shows no "Hoje" section.
            do { today = try await a.daySummary() } catch let e as APIError where e.status == 404 { today = nil }
            entries = try await a.entries(limit: 20).data
            Task { [records] in try? await records.sync(a, keys: Self.platformKeys) }
            countCash()
            await refreshStanding(a)
            try? await links.refresh(a) // so do its links
            if period > 1 { try await loadRange(a, days: period) }
        }
    }

    /// What this phone's journal says of its cash, beside what the platform said of the rest.
    private func countCash() {
        guard let j = journal() else { return }
        let day = Wording.isoDay()
        cash = j.cashSales(from: day, to: day)
        cashToday = today.map { j.cashNotCounted(from: $0.date, to: $0.date) } ?? CashTotal()
        cashRange = range.map { j.cashNotCounted(from: $0.from, to: $0.to) } ?? CashTotal()
    }

    /// Takes back a sale this phone noted down as paid in cash.
    func undoCash(_ id: String) {
        message = (try? journal()?.undoCashSale(id)) != nil ? Wording.cashUndone : Wording.cashKept
        countCash()
    }

    /// Shows today by hour, or the last 7 or 30 days by day.
    func selectPeriod(_ days: Int) {
        period = days
        guard days > 1 else { return }
        run { [self] in
            guard let a = box.authed else { return }
            try await loadRange(a, days: days)
        }
    }

    private func loadRange(_ a: GoonersPayAPI.Authed, days: Int) async throws {
        let r = try await a.periodSummary(from: Self.brasiliaDay(daysAgo: days - 1), to: Self.brasiliaDay(daysAgo: 0))
        guard period == days else { return }
        range = r
        countCash()
    }

    /// A Brasília day as YYYY-MM-DD, some days before today.
    static func brasiliaDay(daysAgo: Int) -> String {
        var cal = Calendar(identifier: .gregorian)
        cal.timeZone = TimeZone(identifier: "America/Sao_Paulo")!
        return Wording.isoDay(cal.date(byAdding: .day, value: -daysAgo, to: Date()) ?? Date())
    }

    // MARK: past sales and statements (docs/03 §7.2)

    /// The last days' sales and statements, now and every quarter of an hour while the app runs.
    private func keepRecords(_ a: GoonersPayAPI.Authed) {
        recorder?.cancel()
        recorder = Task.detached { [records] in
            while !Task.isCancelled {
                try? await records.sync(a, keys: Self.platformKeys)
                try? await Task.sleep(for: .seconds(15 * 60))
            }
        }
    }

    private func forgetRecords() {
        recorder?.cancel()
        recorder = nil
        day = nil
        statement = nil
        Task { [records] in await records.forget() }
    }

    /// The sales of a day: as the phone has them, then as the platform does if it answers. Only `ask` may ask for a face.
    func openDay(_ date: String, ask: Bool = false) {
        run { [self] in
            await showDay(date, fresh: false)
            guard let a = box.authed else { return }
            let live = await a.live
            guard ask || live else { return }
            do {
                try await records.ask(a, date)
            } catch where !ask && (error is URLError || ((error as? APIError)?.status ?? 0) >= 500) {
                return // the page says from when its copy is
            }
            if day?.date == date { await showDay(date, fresh: true) }
        }
    }

    private func showDay(_ date: String, fresh: Bool) async {
        let (sales, days) = await (records.sales(date), records.days)
        day = DayPage(date: date, day: days.first { $0.date == date }, sales: sales, cash: journal()?.cashSales(from: date, to: date) ?? [], fresh: fresh)
    }

    func leaveDay() { day = nil }

    /// A day's statement as the phone has it, checked again against the day's public root.
    func openStatement(_ date: String) {
        run { [self] in
            guard let s = await records.statement(date, merchantId: settings.merchantID, keys: Self.platformKeys) else {
                message = Wording.failedStatements([date], today: Wording.today())
                return
            }
            statement = StatementPage(statement: s, sales: await records.byReceipt(date))
        }
    }

    /// The keys the platform signs receipts, statements and roots with, as this build knows them.
    nonisolated private static let platformKeys = Set(((Bundle.main.infoDictionary?["GoonersPayPlatformKeys"] as? String) ?? "").split(separator: ",")
        .map { $0.trimmingCharacters(in: .whitespaces) }.filter { $0.count == 64 })

    func quotePayout(_ amount: Money, keyType: String, key: String) {
        run { [self] in
            let a = try box.session()
            let d = PixDestination.typed(keyType, key)
            quote = try await a.quote(amount: amount.centavos, destination: d)
            destination = d
            lastPayout = nil
        }
    }

    func cancelQuote() { quote = nil }

    /// Sends the quoted payout after a fresh Face ID confirmation.
    func confirmPayout() {
        run { [self] in
            guard let q = quote else { return }
            let a = try box.session()
            try await vault.confirm("Confirmar o saque de \(Money(q.amount).format())")
            let p = try await a.payout(quoteID: q.id)
            quote = nil
            lastPayout = p
            if p.status == "processing" { follow(p, a) }
            balance = try await a.balance()
            entries = try await a.entries(limit: 20).data
        }
    }

    /// Asks about a payout the bank has not answered for, until it has.
    private func follow(_ p: Payout, _ a: GoonersPayAPI.Authed) {
        Task { [weak self] in
            var p = p
            while p.status == "processing" {
                try await Task.sleep(for: .seconds(5))
                guard let self, self.lastPayout?.id == p.id else { return }
                if await a.live, let now = try? await a.payoutNow(p.id) { p = now }
            }
            self?.lastPayout = p
            self?.refreshMoney()
        }
    }

    /// It stands alone, as what a shop has in assets: a platform without it still shows the money.
    private func refreshStanding(_ a: GoonersPayAPI.Authed) async {
        do { (standing, standingKnown) = (try await a.standingPayout(), true) } catch {}
    }

    /// Has the balance go out by itself from now on, after a fresh Face ID confirmation.
    func schedulePayouts(_ terms: PayoutTerms) {
        run { [self] in
            let a = try box.session()
            try await vault.confirm("Programar o saque")
            standing = try await a.schedulePayouts(terms)
        }
    }

    func stopStandingPayout() {
        run { [self] in
            guard let p = standing else { return }
            let a = try box.session()
            do {
                standing = try await a.stopStandingPayout(p.id)
            } catch let e as APIError where e.status == 409 { // it had ended, or another took its place
                await refreshStanding(a)
                throw e
            }
        }
    }

    // MARK: payment links

    /// A link is being written or is open, over the tab it was opened from.
    var linkOpen: Bool { linkForm != nil || links.shown != nil }

    func writeLink(_ amount: Money? = nil) { linkForm = LinkForm(amount: amount) }

    func openLink(_ l: PaymentLink) { run { [self] in links.show(try box.session(), l) } }

    func moreLinks() { run { [self] in try await links.more(box.session()) } }

    /// Makes the link and signs it with this phone's key, which a face unlocks before anything is sent.
    func createLink(title: String, amount: String, singleUse: Bool, days: Int?) {
        run { [self] in
            let a = try box.session(), vault = vault
            let typed = try LinkCreate.typed(title: title, amount: amount, singleUse: singleUse, days: days)
            try await links.create(a, typed, root: settings.merchantRootPub) { try await Task.detached { try vault.load(.device) }.value }
            if linkForm?.amount != nil { checkout.nextSale() }
            linkForm = nil
        }
    }

    func closeLink() { run { [self] in try await links.close(box.session()) } }

    /// Back from a link to the tab it was opened from.
    func leaveLink() {
        linkForm = nil
        links.hide()
    }

    /// What the shop shows of itself, on the owner's phone. Without an answer it stays as it was.
    func refreshProfile() {
        guard isOwner, let a = box.authed else { return }
        Task { if await a.live { try? await links.loadProfile(a) } }
    }

    func renameShop(_ name: String) {
        run { [self] in
            try await links.rename(box.session(), name)
            message = Wording.nameChanged
        }
    }

    /// Publishes the profile the owner has read, signed with the root key after a fresh Face ID confirmation.
    func publishProfile(_ p: ProfileContent) {
        run { [self] in
            let a = try box.session(), vault = vault
            try await links.publish(a, p, platformKeys: Self.platformKeys) {
                try await vault.confirm("Assinar o perfil da loja")
                return try await Task.detached { try vault.load(.root) }.value
            }
        }
    }

    func withdrawProfile() { run { [self] in try await links.withdraw(box.session()) } }

    // MARK: crypto and foreign currency

    func refreshAssets() {
        run { [self] in
            guard let a = box.authed else { return }
            // Each part stands alone: a platform without B3 still shows the crypto and the accounts.
            if let h = try? await a.holdings().data { holdings = h }
            if let x = try? await a.internationalAccounts().data { accounts = x }
            await investments.refresh(a)
        }
    }

    /// Buy spends reais (amount in reais); sell spends the asset (amount in the asset).
    func quoteConversion(side: String, asset: String, amount: String) {
        run { [self] in
            let a = try box.session()
            let req: ConversionRequest
            if side == "buy" {
                guard let brl = Money.parseReais(amount) else { throw AppError.notAnAmount }
                req = ConversionRequest(side: side, asset: asset, brlAmount: brl.centavos)
            } else {
                guard let units = Money.parseUnits(amount) else { throw AppError.notUnits }
                req = ConversionRequest(side: side, asset: asset, amount: units)
            }
            conversion = try await a.quoteConversion(req)
            conversionResult = nil
        }
    }

    func cancelConversion() { conversion = nil }

    /// Executes the quoted conversion after a fresh Face ID confirmation, as a payout.
    func confirmConversion() {
        run { [self] in
            guard let q = conversion else { return }
            let a = try box.session()
            try await vault.confirm("Confirmar: \(q.side == "buy" ? "comprar" : "vender") \(q.amount) \(q.asset)")
            let x = try await a.executeConversion(q.id)
            conversion = nil
            conversionResult = x
            refreshAssets()
            if x.status == "processing" { follow(x, a) }
        }
    }

    /// Asks about a conversion the exchange has not answered for, until it has.
    private func follow(_ x: Conversion, _ a: GoonersPayAPI.Authed) {
        Task { [weak self] in
            var x = x
            while x.status == "processing" {
                try await Task.sleep(for: .seconds(5))
                guard let self, self.conversionResult?.id == x.id else { return }
                if await a.live, let now = try? await a.conversion(x.id) { x = now }
            }
            self?.conversionResult = x
            self?.refreshAssets()
        }
    }

    // MARK: B3, on the owner's phone

    func answerSuitability(_ answers: SuitabilityAnswers) {
        run { [self] in try await investments.answer(box.session(), answers) }
    }

    func reviewSuitability(_ on: Bool) { investments.review(on) }

    func quoteShares(side: String, ticker: String, quantity: String) {
        run { [self] in try await investments.quote(box.session(), side: side, ticker: ticker, quantity: quantity) }
    }

    /// Places the order on the screen after a fresh Face ID confirmation, as a payout.
    func confirmOrder() {
        run { [self] in
            guard let d = investments.draft else { return }
            let what = "\(d.estimate.side == "buy" ? "comprar" : "vender") \(d.estimate.quantity) \(d.quote.ticker)"
            try await investments.confirm(box.session()) { try await vault.confirm("Confirmar: \(what)") }
        }
    }

    func dismissOrder() {
        let open = investments.draft?.standing == .unanswered
        investments.dismiss()
        if open {
            message = Wording.orderLeft
            refreshAssets()
        }
    }

    /// The sandbox's stand-in for the customer's wallet.
    func simulateCrypto(_ intentID: String) {
        run { [self] in _ = try await box.session().simulateCryptoPayment(intentID) }
    }

    var isSandbox: Bool { !settings.sandboxCardKey.isEmpty }

    func setAcceptsCrypto(_ on: Bool) {
        settings.acceptsCrypto = on
        checkout.refresh() // the keypad's long press sees the change at once
    }

    // MARK: the shop's phones

    /// The phones on the owner's own list, which is all this phone knows before the platform answers.
    private func listedPhones() -> [ShopPhone] { ShopPhone.of(settings.deviceList, own: settings.devicePubkey) }

    /// How many phones wait for the owner's answer, and payouts with them; on the owner's phone only.
    var waitingPhones: Int { isOwner ? phones.count(where: \.holdsPayouts) : 0 }

    func refreshPhones() {
        run { [self] in
            if let a = box.authed { try await loadPhones(a) }
        }
    }

    private func loadPhones(_ a: GoonersPayAPI.Authed) async throws {
        let devices = try await a.devices()
        guard box.authed === a else { return }
        colleagues.know(devices)
        phones = try ShopPhone.of(devices, own: settings.devicePubkey)
    }

    /// Stops another phone, once somebody confirms it on this one. The owner's phone takes it off
    /// the list, as its root key signs; from any other phone, payouts then wait for the owner.
    func stopPhone(_ p: ShopPhone, reason: String) {
        run { [self] in
            let a = try box.session()
            let owner = isOwner
            try await vault.confirm("Parar o aparelho \(p.name)")
            if owner {
                try await takeOff(a, p)
            } else if let id = p.deviceID {
                _ = try await a.stopDevice(id, reason: reason)
            }
            message = Wording.phoneStopped(p.name, owner: owner)
            try? await loadPhones(a) // it is done, listed anew or not
        }
    }

    /// The owner's answer to a phone that another one, the partner or support stopped: it stays out.
    func confirmStop(_ p: ShopPhone) {
        run { [self] in
            let a = try box.session()
            try await takeOff(a, p)
            try? await loadPhones(a)
        }
    }

    /// The other answer: it was found, or stopped by mistake, and sells again.
    func giveBack(_ p: ShopPhone) {
        run { [self] in
            let a = try box.session()
            let next = settings.deviceList.filter { $0.pubkeyHex != p.pubkeyHex } + [DeviceList.Entry(pubkeyHex: p.pubkeyHex, platform: p.platform, label: p.name)]
            _ = try await a.registerDevice(DeviceCreate(deviceNpub: Bech32.npub(p.pubkeyHex), platform: p.platform, authorizationEvent: signList(next)))
            save(next)
            try? await loadPhones(a)
        }
    }

    /// Signs a list without the phone: its sessions and its terminal end with it.
    private func takeOff(_ a: GoonersPayAPI.Authed, _ p: ShopPhone) async throws {
        guard let own = ownNpub else { return }
        guard !p.own else { throw AppError.removeSelf }
        let next = settings.deviceList.filter { $0.pubkeyHex != p.pubkeyHex }
        _ = try await a.registerDevice(DeviceCreate(deviceNpub: own, platform: "ios", authorizationEvent: signList(next)))
        save(next)
    }

    /// Adds a phone by its npub: the root key signs a new device list naming it.
    func addDevice(npub raw: String, platform: String, label: String) {
        run { [self] in
            let a = try box.session()
            let npub = raw.trimmingCharacters(in: .whitespacesAndNewlines)
            let pub = try Bech32.decode(hrp: "npub", npub).hex
            let current = settings.deviceList
            guard !current.contains(where: { $0.pubkeyHex == pub }) else { throw AppError.alreadyListed }
            let name = label.trimmingCharacters(in: .whitespacesAndNewlines)
            let next = current + [DeviceList.Entry(pubkeyHex: pub, platform: platform, label: name.isEmpty ? "Caixa" : name)]
            _ = try await a.registerDevice(DeviceCreate(deviceNpub: npub, platform: platform, authorizationEvent: signList(next)))
            save(next)
            try? await loadPhones(a)
        }
    }

    private func signList(_ entries: [DeviceList.Entry]) async throws -> NostrEvent {
        let at = max(Int64(Date().timeIntervalSince1970), settings.deviceListAt + 1)
        settings.deviceListAt = at
        let merchant = settings.merchantID
        return try await withKey(.root) { try DeviceList.event(root: $0, merchantID: merchant, devices: entries, createdAt: at) }
    }

    private func save(_ entries: [DeviceList.Entry]) {
        settings.deviceList = entries
        phones = listedPhones()
        message = "Lista de aparelhos atualizada."
    }

    func newEnrollmentCode() {
        run { [self] in
            let a = try box.session()
            message = "Código para o novo aparelho: \(try await a.createEnrollmentCode().code). Vale 15 minutos e uma única vez."
        }
    }

    // MARK: settings

    /// What unpairing would lose, in words.
    var unpairWarning: String { Wording.unpair(owner: isOwner, unsent: journal()?.cashNotCounted() ?? CashTotal()) }

    /// Erases the keys; before, the phone tells the platform that it leaves, while it still can.
    func unpair() {
        run { [self] in
            let told = screen == .home ? try await leave() : true // elsewhere it sells no longer, or not yet
            startOver()
            if !told { message = Wording.leftUntold }
        }
    }

    /// Whether the platform knows that this phone is out. Only a face that was asked for and not given keeps it paired.
    private func leave() async throws -> Bool {
        guard let a = box.authed else { return false }
        do {
            try await a.leave()
            return true
        } catch VaultError.cancelled {
            throw VaultError.cancelled
        } catch {
            return (error as? APIError)?.deviceNotListed == true
        }
    }

    private func startOver() {
        forget()
        screen = .setup
    }

    /// Leaves a pairing halfway. The owner's own phone, on its way back, keeps its keys.
    func cancelPairing() {
        if pairing?.holds == true {
            pairing = nil
            resume()
        } else {
            unpair()
        }
    }

    /// The shop's other phones neither reach this one any more, nor it them.
    private func leaveTheOthers() {
        colleagues.forget()
        me.forget()
    }

    private func forget() {
        pairing?.root?.wipe()
        pairing = nil
        keyCopy = nil
        keeper?.cancel()
        keeper = nil
        forgetRecords()
        terminalCertificates.forget()
        journalStarted = false
        box.authed = nil
        leaveTheOthers()
        box.reader = nil
        box.journal.journal = nil
        journalStore.delete()
        checkout.nextSale()
        checkout.openSales.clear()
        vault.wipe()
        settings.clear()
        phones = []
        balance = nil
        today = nil
        range = nil
        period = 1
        entries = []
        cash = []
        cashToday = CashTotal()
        cashRange = CashTotal()
        quote = nil
        lastPayout = nil
        standing = nil
        standingKnown = false
        holdings = []
        accounts = []
        investments.forget()
        links.forget()
        linkForm = nil
        conversion = nil
        conversionResult = nil
    }

    /// The hardware model ("iPhone16,1"): what the device list and the platform record.
    static let model: String = {
        var info = utsname()
        uname(&info)
        return withUnsafeBytes(of: &info.machine) { String(decoding: $0.prefix { $0 != 0 }, as: UTF8.self) }
    }()
}
