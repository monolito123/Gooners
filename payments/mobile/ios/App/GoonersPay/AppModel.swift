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
    /// pairing code is good, an owner who lost that phone can type the root key instead.
    case awaitingApproval(npub: String, tradeName: String, canTypeRoot: Bool)
    /// The owner's new phone, with the root key at hand: which of the merchant's phones stay (docs/03 §4.4).
    case keepDevices(tradeName: String, devices: [DeviceList.Entry])
    case home
}

enum HomeTab: Hashable {
    case charge, money, assets, devices, settings
}

enum AppError: LocalizedError {
    case loggedOut, noScreenLock, notHTTPS, alreadyListed, removeSelf, notAnAmount

    var errorDescription: String? {
        switch self {
        case .loggedOut: "Sessão encerrada. Abra o app novamente."
        case .noScreenLock: "Configure um código no iPhone antes de parear: ele protege as chaves da loja."
        case .notHTTPS: "O endereço da plataforma precisa começar com https://."
        case .alreadyListed: "Este aparelho já está autorizado."
        case .removeSelf: "Para remover este aparelho, use Ajustes › Desparear."
        case .notAnAmount: "Digite o valor em reais, por exemplo 150,00."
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
@MainActor
private final class SessionBox {
    var authed: GoonersPayAPI.Authed?
    var reader: SandboxCardReader?
    let journal = JournalRef()
    private var readerKey = ""

    /// The sandbox reader for the configured development key; nil outside the sandbox.
    func sandboxReader(key: String) -> SandboxCardReader? {
        if let reader, readerKey == key { return reader }
        guard key.count == 64, let raw = Data(hex: key) else { return nil }
        let r = SandboxCardReader(devKey: raw)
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
    var settlements: [Settlement] = []
    /// The day at a glance; nil until loaded, or from a platform without the summary.
    var today: DaySummary?
    /// The sales card's period in days: 1 is today by hour, 7 and 30 are by day.
    var period = 1
    /// The last 7 or 30 days, once loaded for the period chosen.
    var range: PeriodSummary?
    /// The statement open on screen, checked on the phone.
    var statement: Statement?
    var devices: [DeviceList.Entry]

    // Crypto, foreign currency and B3 (docs/09).
    var holdings: [Holding] = []
    var accounts: [InternationalAccount] = []
    var portfolio = Portfolio()
    /// A conversion quoted and waiting for confirmation; prices before commitment.
    var conversion: Conversion?
    /// The last conversion confirmed, with what is known of it.
    var conversionResult: Conversion?

    @ObservationIgnored let settings: AppSettings
    @ObservationIgnored let vault = KeyVault()
    @ObservationIgnored private let terminalCertificates = TerminalCertificates()
    @ObservationIgnored private var certificateKeeper: Task<Void, Never>?
    @ObservationIgnored private let integrity: IntegrityProvider = AppAttestIntegrity()
    @ObservationIgnored private let box: SessionBox
    @ObservationIgnored let checkout: CheckoutController
    @ObservationIgnored let sounds: Sounds
    /// What this phone runs, for the platform's kill switch (docs/05 §2.4).
    @ObservationIgnored private let version: AppVersion

    init(settings: AppSettings = AppSettings()) {
        self.settings = settings
        sounds = Sounds()
        devices = settings.deviceList
        let box = SessionBox()
        self.box = box
        let build = Bundle.main.object(forInfoDictionaryKey: "CFBundleVersion") as? String ?? "0"
        let version = AppVersion {
            ["ios/\(build)", box.sandboxReader(key: settings.sandboxCardKey)?.product].compactMap { $0 }.joined(separator: " ")
        }
        self.version = version
        checkout = CheckoutController(
            api: {
                guard let a = box.authed else { throw AppError.loggedOut }
                return a
            },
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
            sales: StoredSales()
        )
    }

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

    /// Uploads signed journal entries; the platform's answer says what it still lacks.
    private func syncJournal() {
        guard let a = box.authed, let j = journal() else { return }
        Task {
            if let st = try? await a.syncJournal(j), st.status == "fork_detected" {
                message = "A goonersPAY bloqueou este terminal: o diário do aparelho foi duplicado. Fale com o suporte."
            }
        }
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
        guard !pins.isEmpty, URL(string: url)?.host == host else { return GoonersPayAPI(baseURL: url, version: version) }
        return GoonersPayAPI(baseURL: url, pins: CertificatePins(host: host, pins: pins), version: version)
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
                forget()
                screen = .setup
                message = VaultError.invalidated.errorDescription
            } catch let e as APIError {
                if !e.updateRequired { message = Wording.calm(status: e.status, detail: e.problem?.detail ?? e.problem?.title) } // stopped has its own screen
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
                if isOwner { screen = .backup(nsec: try await withKey(.root) { $0.nsec() }) } else { unpair() }
            } else if isOwner && !settings.rootBackedUp {
                screen = .backup(nsec: try await withKey(.root) { $0.nsec() })
            } else if settings.deviceID.isEmpty {
                screen = awaitingApproval()
            } else {
                do {
                    try await login()
                    screen = .home
                } catch {
                    guard let why = Self.turnedAway(error) else { throw error }
                    message = why
                    screen = awaitingApproval()
                }
            }
        }
    }

    /// Why the platform takes no login from this phone until the owner adds it (again); nil for
    /// any other failure. Unpairing leads to a new code.
    private static func turnedAway(_ error: Error) -> String? {
        switch error {
        case let e as APIError where e.deviceNotListed: Wording.removed // by the owner, or by operations when a stolen root key was replaced
        case let e as APIError where e.attestationLost: Wording.attestationLost
        case is AppAttest.KeyLost: Wording.attestationLost
        default: nil
        }
    }

    private func awaitingApproval() -> Screen {
        .awaitingApproval(npub: ownNpub ?? "", tradeName: settings.tradeName, canTypeRoot: pairing?.enrollment.rootNpub != nil)
    }

    private func login() async throws {
        let api = api(settings.apiURL)
        let dpop = try vault.dpopSigner()
        let deviceID = settings.deviceID.isEmpty ? nil : settings.deviceID
        journal()?.append("session_start")
        let ref = box.journal
        let integrity = integrity
        let session = try await withKey(.device) { key in
            let s: Session
            do {
                s = try await api.login(device: key, dpop: dpop, deviceID: deviceID, signer: integrity.signer())
            } catch let e as APIError where e.attestationRequired {
                // A phone the owner added proves itself at its first login, once, with App Attest.
                let evidence = await integrity.evidence(devicePubkeyHex: key.publicKeyHex, challenge: e.problem?.attestationChallenge ?? "")
                s = try await api.login(device: key, dpop: dpop, deviceID: deviceID, attestation: evidence)
            }
            _ = try? ref.journal?.signPending(key)
            return s
        }
        let vault = vault
        let certificates = terminalCertificates
        let a = api.authed(deviceKey: { try await Task.detached { try vault.load(.device) }.value }, dpop: dpop, session: session,
                           signer: integrity.signer(), onKey: { _ = try? ref.journal?.signPending($0) }, terminal: { certificates.link() })
        box.authed = a
        keepTerminalCertificate(api, a)
        settings.deviceID = session.deviceId
        settings.merchantID = session.merchantId
        try learnRoot(session.rootNpub)
        checkout.openSales.nudge() // what became of the sales that had no answer when the app closed
        syncJournal()
    }

    /// The merchant's root key as the platform has it. A cashier phone learns it at its first
    /// login, and its journal starts then; a phone that outlived a replacement names the new key
    /// from here on, and forgets the old one if it was the owner's: it authorizes nothing now.
    private func learnRoot(_ npub: String?) throws {
        guard let npub else { return }
        let root = try Bech32.decode(hrp: "npub", npub).hex
        if root == settings.merchantRootPub { return }
        let first = settings.merchantRootPub.isEmpty
        settings.merchantRootPub = root
        box.journal.journal = nil
        let j = journal()
        if first { j?.append("session_start") }
        if isOwner {
            vault.remove(.root)
            settings.deviceList = []
            devices = []
            message = "A chave da loja foi trocada. Este aparelho continua vendendo; quem gerencia os aparelhos agora é o celular novo do dono."
        }
    }

    /// The terminal's certificate (docs/05 §2.4): its first one now, then a renewal over mutual
    /// TLS whenever a third of its 30 days is left, checked every few hours while the app runs. A
    /// platform without a terminal CA (501) takes the sandbox's sales with the session.
    private func keepTerminalCertificate(_ api: GoonersPayAPI, _ a: GoonersPayAPI.Authed) {
        certificateKeeper?.cancel()
        let certificates = terminalCertificates
        certificateKeeper = Task.detached {
            while !Task.isCancelled {
                try? await certificates.ensure(api: api, authed: a)
                try? await Task.sleep(for: .seconds(6 * 3600))
            }
        }
    }

    /// A pairing under way: its code, and the root key the owner typed, until the phone is enrolled.
    private final class Pairing {
        let code: String
        let enrollment: Enrollment
        var root: NostrKeys?

        init(code: String, enrollment: Enrollment) {
            self.code = code
            self.enrollment = enrollment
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

    /// The owner lost their phone and typed the root key they wrote down: this phone takes its place.
    func typeRoot(_ nsec: String) {
        run { [self] in
            guard let p = pairing, let npub = p.enrollment.rootNpub else { return }
            p.root?.wipe()
            p.root = try WrittenRootKey.read(nsec, rootNpub: npub)
            if p.enrollment.devices?.isEmpty == false {
                screen = try keepDevicesScreen(p.enrollment)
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
        let root = p.root ?? NostrKeys.generate()
        let now = Int64(Date().timeIntervalSince1970)
        do {
            try vault.store(.root, root)
            let list = try DeviceList.event(root: root, merchantID: p.enrollment.merchantId, devices: entries, createdAt: now)
            let evidence = await integrity.evidence(devicePubkeyHex: own, challenge: p.enrollment.attestationChallenge ?? "")
            settings.deviceID = try await api(settings.apiURL).enroll(code: p.code, DeviceCreate(
                deviceNpub: Bech32.npub(own), platform: "ios", model: Self.model, attestation: evidence, authorizationEvent: list)).id
        } catch {
            vault.remove(.root) // it authorized nothing; the code is good for another try
            throw error
        }
        pairing = nil
        settings.merchantRootPub = root.publicKeyHex
        settings.deviceList = entries
        settings.deviceListAt = now
        settings.rootBackedUp = p.root != nil
        devices = entries
        let nsec = root.nsec()
        root.wipe()
        if p.root == nil {
            screen = .backup(nsec: nsec)
        } else {
            screen = .loading // enrolled: a login that fails now is tried again from there
            try await login()
            screen = .home
        }
    }

    /// The owner wrote the root key down.
    func backedUp() {
        if settings.apiURL.isEmpty { return unpair() } // the app was reinstalled (resume)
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
                guard let why = Self.turnedAway(error) else { throw error }
                message = why
            }
        }
    }

    // MARK: receivables and payouts

    func refreshMoney() {
        run { [self] in
            guard let a = box.authed else { return }
            balance = try await a.balance()
            // An older platform has no day summary: the screen simply shows no "Hoje" section.
            do { today = try await a.daySummary() } catch let e as APIError where e.status == 404 { today = nil }
            entries = try await a.entries(limit: 20).data
            settlements = try await a.settlements().data
            if period > 1 { try await loadRange(a, days: period) }
        }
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
        if period == days { range = r }
    }

    /// A Brasília day as YYYY-MM-DD, some days before today.
    static func brasiliaDay(daysAgo: Int) -> String {
        var cal = Calendar(identifier: .gregorian)
        cal.timeZone = TimeZone(identifier: "America/Sao_Paulo")!
        let d = cal.date(byAdding: .day, value: -daysAgo, to: Date()) ?? Date()
        let c = cal.dateComponents([.year, .month, .day], from: d)
        return String(format: "%04d-%02d-%02d", c.year ?? 0, c.month ?? 0, c.day ?? 0)
    }

    /// Opens a day's statement: fetched, then checked against the public root on the phone.
    func openStatement(_ s: Settlement) {
        run { [self] in
            guard let a = box.authed else { return }
            let keys = Set(((Bundle.main.infoDictionary?["GoonersPayPlatformKeys"] as? String) ?? "").split(separator: ",")
                .map { $0.trimmingCharacters(in: .whitespaces) }.filter { $0.count == 64 })
            statement = try await a.verifiedStatement(s, platformKeys: keys)
        }
    }

    func quotePayout(_ amount: Money, keyType: String, key: String) {
        run { [self] in
            guard let a = box.authed else { return }
            let d = PixDestination(keyType: keyType, key: key.trimmingCharacters(in: .whitespacesAndNewlines))
            quote = try await a.quote(amount: amount.centavos, destination: d)
            destination = d
            lastPayout = nil
        }
    }

    func cancelQuote() { quote = nil }

    /// Sends the quoted payout after a fresh Face ID confirmation.
    func confirmPayout() {
        run { [self] in
            guard let a = box.authed, let q = quote else { return }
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

    // MARK: crypto, foreign currency and B3

    func refreshAssets() {
        run { [self] in
            guard let a = box.authed else { return }
            // Each part stands alone: a platform without B3 still shows the crypto and the accounts.
            if let h = try? await a.holdings().data { holdings = h }
            if let x = try? await a.internationalAccounts().data { accounts = x }
            if let p = try? await a.portfolio() { portfolio = p }
        }
    }

    /// Buy spends reais (amount in reais); sell spends the asset (amount in the asset).
    func quoteConversion(side: String, asset: String, amount: String) {
        run { [self] in
            guard let a = box.authed else { return }
            let req: ConversionRequest
            if side == "buy" {
                guard let brl = Money.parseReais(amount) else { throw AppError.notAnAmount }
                req = ConversionRequest(side: side, asset: asset, brlAmount: brl.centavos)
            } else {
                req = ConversionRequest(side: side, asset: asset, amount: amount.trimmingCharacters(in: .whitespaces).replacingOccurrences(of: ",", with: "."))
            }
            conversion = try await a.quoteConversion(req)
            conversionResult = nil
        }
    }

    func cancelConversion() { conversion = nil }

    /// Executes the quoted conversion after a fresh Face ID confirmation, as a payout.
    func confirmConversion() {
        run { [self] in
            guard let a = box.authed, let q = conversion else { return }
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

    /// The sandbox's stand-in for the customer's wallet.
    func simulateCrypto(_ intentID: String) {
        run { [self] in _ = try await box.authed?.simulateCryptoPayment(intentID) }
    }

    var isSandbox: Bool { !settings.sandboxCardKey.isEmpty }

    func setAcceptsCrypto(_ on: Bool) {
        settings.acceptsCrypto = on
        checkout.refresh() // the keypad's long press sees the change at once
    }

    // MARK: devices (owner)

    /// Adds a phone by its npub: the root key signs a new device list naming it.
    func addDevice(npub raw: String, platform: String, label: String) {
        run { [self] in
            guard let a = box.authed else { return }
            let npub = raw.trimmingCharacters(in: .whitespacesAndNewlines)
            let pub = try Bech32.decode(hrp: "npub", npub).hex
            let current = settings.deviceList
            guard !current.contains(where: { $0.pubkeyHex == pub }) else { throw AppError.alreadyListed }
            let name = label.trimmingCharacters(in: .whitespacesAndNewlines)
            let next = current + [DeviceList.Entry(pubkeyHex: pub, platform: platform, label: name.isEmpty ? "Caixa" : name)]
            _ = try await a.registerDevice(DeviceCreate(deviceNpub: npub, platform: platform, authorizationEvent: signList(next)))
            save(next)
        }
    }

    /// Removes a phone: a new list without it ends its sessions and revokes its terminal.
    func removeDevice(_ pubkeyHex: String) {
        run { [self] in
            guard let a = box.authed, let own = ownNpub else { return }
            guard pubkeyHex != settings.devicePubkey else { throw AppError.removeSelf }
            let next = settings.deviceList.filter { $0.pubkeyHex != pubkeyHex }
            _ = try await a.registerDevice(DeviceCreate(deviceNpub: own, platform: "ios", authorizationEvent: signList(next)))
            save(next)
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
        devices = entries
        message = "Lista de aparelhos atualizada."
    }

    func newEnrollmentCode() {
        run { [self] in
            guard let a = box.authed else { return }
            message = "Código para o novo aparelho: \(try await a.createEnrollmentCode().code). Vale 15 minutos e uma única vez."
        }
    }

    // MARK: settings

    func unpair() {
        forget()
        screen = .setup
    }

    private func forget() {
        pairing?.root?.wipe()
        pairing = nil
        certificateKeeper?.cancel()
        certificateKeeper = nil
        terminalCertificates.forget()
        box.authed = nil
        box.reader = nil
        box.journal.journal = nil
        journalStore.delete()
        checkout.nextSale()
        checkout.openSales.clear()
        vault.wipe()
        settings.clear()
        devices = []
        balance = nil
        today = nil
        range = nil
        period = 1
        entries = []
        settlements = []
        quote = nil
        lastPayout = nil
        holdings = []
        accounts = []
        portfolio = Portfolio()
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
