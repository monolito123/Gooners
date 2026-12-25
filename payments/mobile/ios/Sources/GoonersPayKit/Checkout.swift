import Foundation
import Observation

/// How the customer pays.
public enum PayMethod: String, Sendable, CaseIterable, Codable {
    case credit, debit, pix, cash, crypto

    public var label: String {
        switch self {
        case .credit: "Crédito"
        case .debit: "Débito"
        case .pix: "Pix"
        case .cash: "Dinheiro"
        case .crypto: "Cripto"
        }
    }
}

/// Remembers the last method, so the sheet puts it first and a long press repeats it (docs/06 §5).
@MainActor public protocol MethodMemory: AnyObject {
    var last: PayMethod? { get set }
    /// The shop's phone that took the last card handed over, by its device key: a phone that reads no card itself starts with it.
    var phone: String? { get set }
}

@MainActor public final class InMemoryMethods: MethodMemory {
    public var last: PayMethod?
    public var phone: String?
    public init(_ last: PayMethod? = nil) { self.last = last }
}

/// The stablecoin and network a crypto charge asks for.
public struct CryptoChoice: Sendable, Equatable {
    public var asset: String
    public var network: String
    public init(asset: String = "USDT", network: String = "tron") {
        self.asset = asset
        self.network = network
    }
    public var label: String { "\(asset) (\(network.prefix(1).uppercased() + network.dropFirst()))" }
}

/// A crypto charge on screen: send exactly units of asset on network to address before expiresAt.
public struct CryptoCharge: Sendable, Equatable {
    public var intentID: String
    public var asset: String
    public var network: String
    public var units: String
    public var address: String
    public var memo: String?
    public var uri: String
    public var expiresAt: String
}

/// An approved sale. returnsIn: the keypad comes back by itself after this long (nil: it
/// waits, as when the sale was held and the message needs reading). A sale in cash is one too:
/// intentID is its journal entry.
public struct Sale: Sendable, Equatable {
    public var amount: Money
    public var method: String
    public var claimURL: String?
    public var netAvailable: Int64?
    public var instant: Bool
    public var held = false
    public var intentID = ""
    public var paidWith: PayMethod = .credit
    public var returnsIn: Duration?
    /// Why it pays less, or later, than usual (Wording.saleNote).
    public var note: String?
}

/// What the method sheet offers.
public struct MethodSheet: Sendable, Equatable {
    public var amount: Money
    /// The last method first.
    public var methods: [PayMethod]
    /// This version may not take cards (AppVersion).
    public var cardsOff: Bool
    /// The phone has no session, so only what works without one is here.
    public var offline: Bool
    /// The shop's other phones that can take the card, and the one it goes to: nil is this one, when it
    /// is `here`, that is, takes cards itself.
    public var phones: [CardPhone]
    public var phone: CardPhone?
    public var here: Bool

    public init(_ amount: Money, methods: [PayMethod], cardsOff: Bool = false, offline: Bool = false, phones: [CardPhone] = [], phone: CardPhone? = nil, here: Bool = true) {
        self.amount = amount
        self.methods = methods
        self.cardsOff = cardsOff
        self.offline = offline
        self.phones = phones
        self.phone = phone
        self.here = here
    }
}

/// What the checkout screen shows (docs/05 §3.3). Every state is a value tests can compare.
public enum CheckoutState: Sendable, Equatable {
    /// The keypad. repeat is the method a long press on Cobrar starts.
    case entering(Money, repeat: PayMethod? = nil)
    case choosingMethod(MethodSheet)
    /// The sale is being opened at the platform; a second tap on the sheet finds nothing to start.
    case preparing(Money)
    /// pin: the bank asked for the card's PIN, so the customer taps again and types it.
    case waitingForCard(Money, readerName: String, pin: Bool = false)
    case authorizing(Money)
    /// Another phone of the shop takes the card (docs/05 §2.11) and says how it goes there. How the
    /// sale ends is what the platform says of its payment.
    case handed(Money, phone: String, answer: Answer = Answer())
    /// The card was sent and no answer came: the app asks the platform what became of the sale.
    /// unanswered: it has not said for a while, and the cashier may go on (Wording.unanswered).
    case checking(Money, unanswered: Bool = false)
    /// offline: the platform does not answer; the customer may pay all the same.
    case pixQR(Money, intentID: String, brCode: String, offline: Bool = false)
    /// A static code the phone made because the platform did not answer: the customer pays it all the
    /// same, and the cashier looks at the customer's phone (Wording.codeCheck). offline: this phone
    /// still cannot see the payment come; once it can, the screen changes by itself.
    case staticQR(Money, brCode: String, offline: Bool = true)
    case cryptoQR(Money, CryptoCharge, offline: Bool = false)
    case approved(Sale)
    /// "Cancelar venda" is on its way.
    case undoing(Money)
    /// The outcome of "Cancelar venda"; when it failed, sale is the sale to try again.
    case cancelled(Money, done: Bool, message: String, sale: Sale?)
    /// from: the phone of the shop whose sale this one took. To try again is up to that phone.
    case declined(Money, message: String, from: String? = nil)
    /// The customer has sent the crypto payment: the network confirms it, then the coins are sold
    /// (step, docs/02 §11.1). The screen follows it, and the cashier may go on: the keypad does then.
    case arriving(Money, step: String, offline: Bool = false)
    /// A crypto payment arrived and the platform is checking who sent it (docs/09 §6.5): the
    /// sale is neither done nor lost. The cashier goes on; it shows in Vendas once cleared.
    case reviewing(Money, message: String)

    public var amount: Money {
        switch self {
        case let .entering(m, _), let .preparing(m), let .waitingForCard(m, _, _), let .authorizing(m), let .handed(m, _, _),
             let .checking(m, _), let .pixQR(m, _, _, _), let .staticQR(m, _, _), let .cryptoQR(m, _, _), let .undoing(m), let .cancelled(m, _, _, _),
             let .declined(m, _, _), let .arriving(m, _, _), let .reviewing(m, _): m
        case let .choosingMethod(s): s.amount
        case let .approved(s): s.amount
        }
    }

    /// No sale is under way or just made: another screen may take this one's place.
    public var idle: Bool {
        switch self {
        case .entering, .choosingMethod, .declined, .arriving, .reviewing: true
        default: false
        }
    }

    /// It waits for a card, a payment or an answer: the screen stays on.
    public var waits: Bool {
        switch self {
        case .approved, .cancelled: false
        default: !idle
        }
    }

    public var isFinal: Bool {
        switch self {
        case .approved, .declined, .cancelled, .reviewing: true
        default: false
        }
    }
}

/// Issues the terminal's trace numbers, 000001..999999; the app persists the counter.
public protocol StanSource: Sendable {
    func next() -> String
}

/// Runs one sale at a time: the keypad, then a card through the reader and
/// POST /v1/terminal/authorizations, or a dynamic Pix QR or a crypto transfer polled until it
/// is paid. Two taps from amount to payment, one with a long press (docs/06 §5). A sale whose
/// answer is lost is never guessed at: the platform is asked (docs/05 §3.3). While it cannot be
/// reached, Pix goes on with codes the phone makes, and cash as ever (docs/05 §2.5).
@MainActor @Observable
public final class CheckoutController {
    public private(set) var state: CheckoutState = .entering(.zero)

    private let api: @MainActor () throws -> GoonersPayAPI.Authed
    private let reader: @MainActor () throws -> CardReader
    private let stan: StanSource
    private let pixPoll: Duration
    /// The device's journal: each sale writes tap_started and auth_result (docs/03 §7.1).
    private let journal: @MainActor () -> Journal?
    /// Scores each tap on the phone (docs/07 §3).
    private let risk: RiskMonitor
    @ObservationIgnored private let memory: MethodMemory
    /// Nil when the merchant does not take crypto.
    @ObservationIgnored private let cryptoOffer: @MainActor () -> CryptoChoice?
    /// After an approval the keypad returns by itself (docs/06 §5).
    private let autoReturn: Duration
    /// What the platform said about this version of the app: it can turn cards off.
    private let version: AppVersion?
    /// How long a check goes on before the cashier is told that nobody knows yet.
    private let patience: Duration
    private let clock: @Sendable () -> Int64
    /// Whether the phone has a session: without one, only Pix by the shop's code and cash go on.
    @ObservationIgnored private let connected: @MainActor () -> Bool
    /// What the shop's static Pix codes are made of; nil when this phone was never told.
    @ObservationIgnored private let pixCode: @MainActor () -> PixCode?
    /// How long a Pix charge waits for each answer before the phone makes the code itself.
    private let answer: Duration
    /// Told of each payment this phone took, when it is approved and again when it is undone (Records).
    @ObservationIgnored private let seen: @MainActor (PaymentIntent) -> Void
    /// The shop's other phones: they take a card for this one, and it for them.
    @ObservationIgnored private let colleagues: Colleagues?
    /// Whether this phone has a card reader.
    @ObservationIgnored private let readsCards: @MainActor () -> Bool
    /// The sales that may have been paid without this phone knowing: the keypad shows them.
    public let openSales: OpenSales
    /// The open sale the screen follows.
    @ObservationIgnored private var onScreen: OpenSale?
    @ObservationIgnored private var task: Task<Void, Never>?
    @ObservationIgnored private var autoTask: Task<Void, Never>?
    @ObservationIgnored private var receiptTask: Task<Void, Never>?
    /// The phone that takes the card of the sale on screen, and what it was asked.
    @ObservationIgnored private var handedTo: (phone: CardPhone, asked: Asked)?
    /// That sale as the other phone last said it stands, and the question to the platform about it.
    @ObservationIgnored private var handedSale: OpenSale?
    @ObservationIgnored private var asking: Task<PaymentIntent, Error>?
    /// The sale of another phone that is on this screen, and what was being typed when it came: that is there again after it.
    @ObservationIgnored private var taken: (sale: Colleagues.Taking, typed: Money)?

    /// sales keeps the sales without an end while the app is closed.
    public init(api: @escaping @MainActor () throws -> GoonersPayAPI.Authed, reader: @escaping @MainActor () throws -> CardReader,
                stan: StanSource, pixPoll: Duration = .seconds(2), journal: @escaping @MainActor () -> Journal? = { nil },
                risk: RiskMonitor = RiskMonitor(), memory: MethodMemory = InMemoryMethods(),
                cryptoOffer: @escaping @MainActor () -> CryptoChoice? = { nil }, autoReturn: Duration = .seconds(4), version: AppVersion? = nil,
                sales: SaleMemory = InMemorySales(), patience: Duration = .seconds(20),
                clock: @escaping @Sendable () -> Int64 = { Int64(Date().timeIntervalSince1970) },
                connected: @escaping @MainActor () -> Bool = { true }, pixCode: @escaping @MainActor () -> PixCode? = { nil },
                answer: Duration = GoonersPayAPI.answerTime, seen: @escaping @MainActor (PaymentIntent) -> Void = { _ in },
                colleagues: Colleagues? = nil, readsCards: @escaping @MainActor () -> Bool = { true }) {
        self.api = api
        self.reader = reader
        self.stan = stan
        self.pixPoll = pixPoll
        self.journal = journal
        self.risk = risk
        self.memory = memory
        self.cryptoOffer = cryptoOffer
        self.autoReturn = autoReturn
        self.version = version
        self.patience = patience
        self.clock = clock
        self.connected = connected
        self.pixCode = pixCode
        self.answer = answer
        self.seen = seen
        self.colleagues = colleagues
        self.readsCards = readsCards
        openSales = OpenSales(api: api, memory: sales, poll: pixPoll, clock: clock)
        state = entering()
        openSales.start { [weak self] sale, pi in self?.endedElsewhere(sale, pi) }
    }

    private func entering(_ amount: Money = .zero) -> CheckoutState {
        let last = memory.last.flatMap { methods().contains($0) ? $0 : nil }
        return .entering(amount, repeat: last)
    }

    private var cardsOff: Bool { version?.cardsOff == true }

    /// Whether this phone takes cards now, its own sales' and the other phones'.
    public var takesCards: Bool { !cardsOff && version?.mustUpdate != true && readsCards() }

    private var cardPhones: [CardPhone] { connected() ? colleagues?.cardPhones ?? [] : [] }

    /// The methods this phone offers, the last one used first.
    public func methods() -> [PayMethod] {
        let online = connected()
        let all = PayMethod.allCases.filter {
            switch $0 {
            case .credit, .debit: online && (!cardsOff || !cardPhones.isEmpty)
            case .pix: online || pixCode() != nil
            case .cash: journal() != nil
            case .crypto: online && cryptoOffer() != nil
            }
        }
        guard let last = memory.last, all.contains(last) else { return all }
        return [last] + all.filter { $0 != last }
    }

    private func log(_ type: String, _ amount: Money, _ fields: [String: String]) {
        _ = try? journal()?.append(type, fields: fields.mapValues { .string($0) }.merging(["amount": Journal.amount(amount)]) { $1 })
    }

    /// A static code's entry names the payment it brought; a code nobody paid has none, and no result.
    private func logResult(_ sale: OpenSale, _ result: String, _ pi: PaymentIntent) {
        if sale.handed { return } // the phone that took the card writes it down
        if !sale.byCode {
            var fields = ["payment_intent_id": sale.intentID, "result": result]
            fields["stan"] = sale.stan
            log("auth_result", sale.amount, fields)
        } else if !pi.id.isEmpty {
            log("auth_result", Money(pi.amount), ["payment_intent_id": pi.id, "result": result, "txid": sale.intentID])
        }
        if result == "approved" { seen(pi) }
    }

    /// Cancels a card intent nothing was sent for (the reader failed, the cashier went back).
    private func abandon(_ intentID: String?) {
        guard let intentID else { return }
        risk.cancelled()
        guard let authed = try? api() else { return }
        Task { _ = try? await authed.cancel(intentID) }
    }

    // MARK: open sales

    /// Writes the sale down before the customer can be charged for it.
    private func open(_ sale: OpenSale) -> OpenSale {
        openSales.add(sale)
        onScreen = sale
        return sale
    }

    /// The sale on screen has ended: its result goes to the journal.
    private func close(_ sale: OpenSale, _ result: String, _ pi: PaymentIntent) {
        logResult(sale, result, pi)
        openSales.done(sale.intentID)
        onScreen = nil
        handedTo = nil
    }

    /// The screen goes on to something else. A QR code is given up, so that a payment that comes
    /// later goes back to the customer; a card or crypto that was sent may be paid, and is followed.
    private func leave() {
        guard let sale = onScreen else { return }
        onScreen = nil
        if let (phone, asked) = handedTo {
            handedTo = nil
            let sent = if case let .handed(_, _, answer) = state { answer.sent } else { false }
            if !sent {
                colleagues?.callOff(phone, asked)
                return openSales.giveUp(sale.intentID)
            }
        }
        if sale.isCard || openSales.step(sale.intentID) != nil { openSales.release(sale.intentID) } else { openSales.giveUp(sale.intentID) }
    }

    /// How a sale ended that the screen was not following.
    private func endedElsewhere(_ sale: OpenSale, _ pi: PaymentIntent) -> CheckoutState {
        if sale.isCard {
            let r = Self.answer(pi)
            if !sale.logged { logResult(sale, Self.journalResult(r.status), pi) }
            return Self.cardEnd(sale, r)
        }
        let end = Self.qrEnd(sale, pi)
        if !sale.logged { logResult(sale, Self.qrResult(end), pi) }
        return end
    }

    /// On the keypad: opens the result of a sale that ended meanwhile, or takes its card away when
    /// nothing was sold.
    public func see(_ sale: OpenSale) {
        guard case .entering = state, let end = openSales.list.first(where: { $0.intentID == sale.intentID })?.end else { return }
        openSales.done(sale.intentID)
        guard case let .approved(paid) = end else { return }
        state = end
        awaitReceipt(paid)
    }

    // MARK: the screen

    public func digit(_ d: Int) { edit { $0.typed(d) } }
    public func backspace() { edit { $0.backspace() } }
    /// A quick amount: replaces what was typed.
    public func set(_ amount: Money) { edit { (0...Money.maxKeypad).contains(amount.centavos) ? amount : $0 } }

    private func edit(_ f: (Money) -> Money) {
        if case let .entering(m, last) = state {
            risk.typing()
            state = .entering(f(m), repeat: last)
        }
    }

    /// Tap 1: Cobrar opens the method sheet. Meanwhile the platform says which of the shop's phones are open now.
    public func charge() {
        guard case let .entering(m, _) = state, !m.isZero else { return }
        state = choosing(m)
        guard let colleagues else { return }
        Task {
            if await colleagues.refresh(), case let .choosingMethod(s) = state { state = choosing(s.amount, s.phone) }
        }
    }

    /// A long press on Cobrar: the last method straight away, one tap in all.
    public func repeatLast() {
        guard case let .entering(m, last?) = state, !m.isZero else { return }
        state = choosing(m)
        choose(last)
    }

    private func choosing(_ amount: Money, _ chosen: CardPhone? = nil) -> CheckoutState {
        let phones = cardPhones
        let here = !cardsOff && readsCards()
        let phone = phones.first { $0.device == chosen?.device } ?? (here ? nil : phones.first { $0.device == memory.phone } ?? phones.first)
        return .choosingMethod(MethodSheet(amount, methods: methods(), cardsOff: cardsOff, offline: !connected(), phones: phones, phone: phone, here: here))
    }

    /// "Passar o cartão em": one of the shop's other phones, or this one when nil.
    public func cardOn(_ phone: CardPhone?) {
        guard case var .choosingMethod(s) = state, phone != nil || s.here else { return }
        s.phone = phone
        state = .choosingMethod(s)
    }

    /// Tap 2: the method. Credit in parcelas when installments > 1.
    public func choose(_ method: PayMethod, installments: Int = 1) {
        guard case let .choosingMethod(s) = state else { return }
        guard methods().contains(method) else {
            state = choosing(s.amount, s.phone) // cards went off since the sheet opened: it says so
            return
        }
        memory.last = method
        switch method {
        case .credit, .debit:
            let application: EmvApplication = method == .credit ? .credit : .debit
            if let phone = s.phone { hand(phone, application, installments) } else { card(application, installments: installments) }
        case .pix: pix()
        case .cash: cash()
        case .crypto: crypto()
        }
    }

    /// What was being typed when another phone's sale took the screen.
    private func takeTyped() -> Money? {
        defer { taken = nil }
        return taken?.typed
    }

    public func back() {
        task?.cancel()
        leave()
        if let typed = takeTyped() { return state = entering(typed) }
        switch state {
        // After .checking too: that sale may have been charged, so the next one starts afresh.
        case .checking, .approved, .undoing, .cancelled, .arriving, .reviewing: state = entering()
        default: state = entering(state.amount)
        }
    }

    public func nextSale() {
        task?.cancel()
        leave()
        autoTask?.cancel()
        risk.cleared()
        state = entering(takeTyped() ?? .zero)
    }

    /// Re-reads the methods on offer (the merchant changed a setting); a sale in progress is left alone.
    public func refresh() {
        if case let .entering(m, _) = state { state = entering(m) }
    }

    /// Keeps the result on screen: the cashier is reading it or about to cancel.
    public func stay() {
        autoTask?.cancel()
        if case var .approved(s) = state, s.returnsIn != nil {
            s.returnsIn = nil
            state = .approved(s)
        }
    }

    /// A sale's result. stays: it took a while, so it waits until the cashier has read it.
    private func show(_ end: CheckoutState, stays: Bool = false) {
        guard case var .approved(shown) = end else {
            state = if case let .declined(m, message, _) = end { .declined(m, message: message, from: taken?.sale.asked.from) } else { end }
            return
        }
        defer { awaitReceipt(shown) }
        guard !shown.held, !stays else { return state = end }
        shown.returnsIn = autoReturn
        state = .approved(shown)
        autoTask?.cancel()
        autoTask = Task { [weak self, autoReturn, id = shown.intentID] in
            try? await Task.sleep(for: autoReturn)
            guard let self, !Task.isCancelled, case let .approved(s) = state, s.intentID == id, s.returnsIn != nil else { return }
            nextSale()
        }
    }

    /// The platform says that a sale is paid a moment before it has signed the receipt. The tick does not
    /// wait for that: the customer's code comes onto the screen after it.
    private func awaitReceipt(_ sale: Sale) {
        receiptTask?.cancel()
        guard sale.claimURL == nil, sale.paidWith != .cash else { return }
        receiptTask = Task { [weak self, pixPoll, id = sale.intentID] in
            var wait = pixPoll / 4
            while true {
                try? await Task.sleep(for: wait)
                guard let self, !Task.isCancelled, case let .approved(s) = state, s.intentID == id else { return }
                let url = await openSales.receipt(id)
                if let url, case var .approved(s) = state, s.intentID == id {
                    s.claimURL = url
                    return state = .approved(s)
                }
                wait = min(wait * 2, OpenSales.maxWait)
            }
        }
    }

    /// "Cancelar venda" on the result screen, instead of a confirmation on every right sale
    /// (docs/06 §5): a card sale is reversed on its day and refunded after it; a Pix sale, which
    /// cannot be reversed, is refunded to the payer; a sale in cash is taken off the journal's count.
    public func cancelSale() {
        let sale: Sale
        switch state {
        case let .approved(s): sale = s
        case let .cancelled(_, _, _, s?): sale = s
        default: return
        }
        autoTask?.cancel()
        if sale.paidWith == .cash {
            let undone = (try? journal()?.undoCashSale(sale.intentID)) != nil
            state = .cancelled(sale.amount, done: undone, message: undone ? Wording.cashUndone : Wording.cashKept, sale: undone ? nil : sale)
            return
        }
        if sale.paidWith == .crypto {
            // Crypto goes back only to an address the customer gives, and its price has moved.
            state = .cancelled(sale.amount, done: false, message: Self.cryptoReturn, sale: nil)
            return
        }
        state = .undoing(sale.amount)
        task = Task {
            let outcome: CheckoutState
            do {
                let message = try await sale.paidWith == .pix ? refund(sale.intentID, Wording.returnedPix) : cancelCard(sale.intentID)
                outcome = .cancelled(sale.amount, done: true, message: message, sale: nil)
            } catch {
                let refused = error as? APIError
                outcome = .cancelled(sale.amount, done: false, message: Wording.notCancelled(status: refused?.status ?? 0, code: refused?.problem?.code), sale: sale)
            }
            if !Task.isCancelled { state = outcome }
        }
    }

    private func cancelCard(_ id: String) async throws -> String {
        let a = try api()
        do {
            seen(try await a.cancel(id))
        } catch let e as APIError where e.status == 409 && !e.inProgress {
            if e.problem?.code == "cancel_window_closed" { return try await refund(id, Wording.returnedCard) }
            let now = try await a.intent(id)
            guard now.status == "canceled" else { throw e } // an earlier try got through
            seen(now)
        }
        return Wording.cancelled
    }

    private func refund(_ id: String, _ done: String) async throws -> String {
        let a = try api()
        do {
            _ = try await a.refund(id)
        } catch let e as APIError where (400..<500).contains(e.status) && !e.updateRequired {
            guard try await a.intent(id).status == "refunded" else { throw e } // an earlier try gave everything back
        }
        Task { if let now = try? await a.intent(id) { seen(now) } }
        return done
    }

    public func card(_ application: EmvApplication, installments: Int = 1) {
        guard case let .choosingMethod(s) = state else { return }
        state = .preparing(s.amount)
        task = Task { await read(s.amount, application, Self.parcelas(application, installments)) }
    }

    private nonisolated static func parcelas(_ application: EmvApplication, _ count: Int) -> Installments? {
        count > 1 && application == .credit ? Installments(count: count) : nil
    }

    private nonisolated static func label(_ parcelas: Installments?) -> String { parcelas.map { "\($0.count)×" } ?? "" }

    /// Reads a card and has it charged: for a new payment, or for the one that another phone of the shop made.
    private func read(_ amount: Money, _ application: EmvApplication, _ parcelas: Installments?, for given: PaymentIntent? = nil, _ taking: Colleagues.Taking? = nil) async {
        var unused = given?.id // a payment no card was sent for
        var sent = false
        do {
            let authed = try api()
            guard let terminal = await authed.session.terminalId else { throw CardReadError("Este aparelho não tem terminal de cartão. Nenhum valor foi cobrado. Use Pix.") }
            let r = try reader()
            // The bank may ask for the card's PIN (pin_required). That sale is over, so the
            // checkout starts one more on a new intent: the customer taps again and types the PIN.
            var pin = false
            while true {
                let intent: PaymentIntent
                if let given, !pin {
                    intent = given
                } else {
                    intent = try await authed.createIntent(IntentCreate(amount: amount.centavos, channel: "card_present", description: given?.description, installments: parcelas))
                }
                unused = intent.id
                try Task.checkCancellation()
                state = .waitingForCard(amount, readerName: r.name, pin: pin)
                taking?.says(.charging, goesOnAs: pin ? intent.id : nil)
                let card = try await r.read(amount: amount, application: application, pin: pin)
                try Task.checkCancellation()
                let report = risk.tapped(amount)
                state = .authorizing(amount)
                let stanValue = stan.next()
                let tap = try? journal()?.append("tap_started", fields: ["payment_intent_id": .string(intent.id), "amount": Journal.amount(amount),
                                                                        "terminal_id": .string(terminal), "stan": .string(stanValue)])
                let sale = open(OpenSale(intentID: intent.id, centavos: amount.centavos, method: application == .debit ? .debit : .credit,
                                         at: clock(), label: Self.label(parcelas), stan: stanValue))
                sent = true
                taking?.says(.authorizing)
                var asked: PaymentIntent? // what the platform said of it, when the answer was lost
                let result: TerminalResult
                do {
                    result = try await authed.authorize(TerminalAuthorization(
                        paymentIntentId: intent.id, terminalId: terminal, stan: stanValue, emvApplication: application.rawValue,
                        localTime: Self.utcNow(), sred: Sred(format: card.format, ksn: card.ksn.isEmpty ? nil : card.ksn,
                                                             ciphertext: card.ciphertext.base64EncodedString()),
                        journalEventId: tap?.id, deviceRisk: DeviceRisk(score: Double(report.milli) / 1000, model: report.model, signals: report.signals),
                        pin: card.pin.map { OnlinePIN(format: $0.format, ksn: $0.ksn, ciphertext: $0.block.base64EncodedString()) }))
                } catch {
                    try Task.checkCancellation()
                    // No answer, or one that settles nothing: the customer may have been charged,
                    // so the platform says what became of the sale (docs/02 §4.5).
                    let refused = (error as? APIError).flatMap { (400..<500).contains($0.status) ? Self.refusal($0) : nil }
                    let now = try await check(sale)
                    asked = now
                    result = Self.answer(now, refused: refused)
                }
                try Task.checkCancellation()
                risk.result(result.status)
                close(sale, Self.journalResult(result.status), asked ?? Self.paid(intent, result, debit: application == .debit))
                // Once a PIN went with the card, asking again would only repeat the answer.
                if result.status == "pin_required" && !pin && card.pin == nil {
                    (pin, sent, unused) = (true, false, nil) // that payment is over, and the next one has no card yet
                    continue
                }
                show(Self.cardEnd(sale, result), stays: asked != nil)
                taking?.says(result.status == "approved" ? .approved : .declined)
                return
            }
        } catch {
            if !sent {
                if taking?.calledOff != true { abandon(unused) } // else the phone that made it ends it
                taking?.says(.ended)
            }
            fail(amount, Self.notCharged(error))
        }
    }

    /// Why a card sale ended before anything was charged.
    private static func notCharged(_ error: Error) -> String {
        switch error {
        case let e as CardReadError: e.message
        case let e as APIError: refusal(e)
        default: "Sem conexão com a goonersPAY. Nenhum valor foi cobrado. Confira a internet e tente de novo."
        }
    }

    // MARK: a card on another phone of the shop (docs/05 §2.11)

    /// Has `phone` take the card. This phone makes the payment, says who takes it, and follows it at the platform.
    private func hand(_ phone: CardPhone, _ application: EmvApplication, _ installments: Int) {
        guard case let .choosingMethod(s) = state, let team = colleagues else { return }
        let amount = s.amount
        memory.phone = phone.device
        state = .preparing(amount)
        task = Task {
            let parcelas = Self.parcelas(application, installments)
            let made: PaymentIntent
            do {
                made = try await api().createIntent(IntentCreate(amount: amount.centavos, channel: "card_present", installments: parcelas))
            } catch {
                return fail(amount, Self.notCharged(error))
            }
            if Task.isCancelled { return abandon(made.id) } // the cashier left
            let method: PayMethod = application == .debit ? .debit : .credit
            let asked = Asked(payment: made.id, amount: amount, method: method, installments: parcelas?.count ?? 1)
            var sale = open(OpenSale(intentID: made.id, centavos: amount.centavos, method: method, at: clock(), label: Self.label(parcelas), handed: true))
            sale.onScreen = true
            handedSale = sale
            handedTo = (phone, asked)
            state = .handed(amount, phone: phone.name)
            let talk = Task { await team.hand(phone, asked) { [weak self] in self?.heard($0, of: made.id) } }
            defer { talk.cancel() }
            guard let (last, pi) = try? await handedEnd(made) else { return } // the cashier went on to something else
            let said: ChargeMessage.State? = if case let .handed(_, _, answer) = state { answer.state } else { nil }
            close(last, "", pi)
            show(last.intentID != made.id && !Self.continues(made, pi) ? .declined(amount, message: Wording.notThisSale)
                 : pi.status == "canceled" ? .declined(amount, message: Wording.notTaken(phone.name, said))
                 : Self.cardEnd(last, Self.answer(pi)))
        }
    }

    /// What the other phone says of the sale on screen.
    private func heard(_ a: Answer, of payment: String) {
        guard handedTo?.asked.payment == payment, var sale = handedSale, case let .handed(amount, phone, _) = state else { return }
        if let next = a.goesOnAs, next != sale.intentID {
            openSales.goesOn(sale.intentID, as: next)
            sale.intentID = next
            onScreen = sale
        }
        state = .handed(amount, phone: phone, answer: a)
        switch a.state {
        // Nothing was charged there, and nobody will charge it: the platform is told, and says whether it is so.
        case .busy, .unable, .refused, .declined, .ended: sale.givenUp = true
        case .approved: openSales.nudge()
        default: break
        }
        if sale != handedSale {
            handedSale = sale
            asking?.cancel() // and asked anew
        }
    }

    /// The payment of a sale handed over, once it has ended; the one that goes on with a PIN, if the other phone made one.
    private func handedEnd(_ made: PaymentIntent) async throws -> (OpenSale, PaymentIntent) {
        while let sale = handedSale {
            let question = Task {
                let pi = try await openSales.follow(sale) { _ in }
                // The other phone names that payment in a moment, unless it gave up.
                if sale.intentID == made.id, !sale.givenUp, Self.answer(pi).status == "pin_required" { try await Task.sleep(for: Self.pinWait) }
                return pi
            }
            asking = question
            let answer = await withTaskCancellationHandler { await question.result } onCancel: { question.cancel() }
            try Task.checkCancellation()
            if case let .success(pi) = answer, sale == handedSale { return (sale, pi) }
        }
        throw CancellationError()
    }

    /// Whether a payment the other phone named is the same sale once more: made after the first one, for the same amount.
    private nonisolated static func continues(_ made: PaymentIntent, _ pi: PaymentIntent) -> Bool {
        pi.amount == made.amount && pi.channel == made.channel && (pi.createdAt ?? "") >= (made.createdAt ?? "")
    }

    /// Takes the card of a sale that another phone of the shop made, as somebody here accepted. The
    /// platform's word on the payment counts, not that phone's: its amount, and that it waits for a card.
    public func take(_ taking: Colleagues.Taking) {
        guard state.idle else { return taking.says(.busy) }
        let asked = taking.asked
        let typed: Money = switch state {
        case let .entering(m, _): m
        case let .choosingMethod(s): s.amount
        default: .zero
        }
        task?.cancel()
        leave() // a crypto payment may still be arriving on the screen: the keypad says when it has
        taken = (taking, typed)
        risk.cleared()
        state = .preparing(asked.amount)
        taking.onCallOff = { [weak self, weak taking] in
            guard let self, let taking else { return }
            takenBack(taking)
        }
        task = Task {
            let pi: PaymentIntent
            do {
                pi = try await api().intent(asked.payment)
                try Task.checkCancellation()
            } catch {
                taking.says(.ended)
                return fail(asked.amount, (error as? APIError)?.status == 404 ? Wording.notThisCharge : Self.notCharged(error))
            }
            guard pi.status == "requires_payment_method", pi.channel == "card_present", pi.amount == asked.amount.centavos else {
                taking.says(.ended)
                return fail(asked.amount, pi.status == "canceled" ? Wording.calledOff(asked.from) : Wording.notThisCharge)
            }
            await read(asked.amount, asked.method == .debit ? .debit : .credit, pi.installments.flatMap { $0.count > 1 ? $0 : nil }, for: pi, taking)
        }
    }

    /// The phone that asked took the sale back. Once its card was read, the platform decides.
    private func takenBack(_ sale: Colleagues.Taking) {
        guard taken?.sale === sale else { return }
        switch state {
        case .preparing, .waitingForCard:
            task?.cancel()
            state = .declined(sale.asked.amount, message: Wording.calledOff(sale.asked.from), from: sale.asked.from)
        default: break
        }
    }

    /// Asks the platform what became of a card that was sent, for as long as it takes.
    private func check(_ sale: OpenSale) async throws -> PaymentIntent {
        state = .checking(sale.amount)
        let wait = Task { [weak self, patience] in
            try? await Task.sleep(for: patience)
            guard !Task.isCancelled, let self, case .checking = self.state else { return }
            self.state = .checking(sale.amount, unanswered: true)
        }
        defer { wait.cancel() }
        return try await openSales.follow(sale) { _ in }
    }

    public func pix() {
        guard case .choosingMethod = state else { return }
        let amount = state.amount
        state = .preparing(amount)
        task = Task {
            do {
                let authed = try api()
                let created = try await authed.createIntent(IntentCreate(amount: amount.centavos, paymentMethodTypes: ["pix"]), within: answer)
                try Task.checkCancellation()
                let sale = open(OpenSale(intentID: created.id, centavos: amount.centavos, method: .pix, at: clock()))
                let confirmed = try await authed.confirmPix(created.id, within: answer)
                try Task.checkCancellation()
                guard let code = confirmed.nextAction?.brCode else {
                    return noCharge(amount, "O Pix não está disponível agora. Nenhum valor foi cobrado. Use o cartão.")
                }
                let decoded = try BrCode.decode(code) // a corrupt or foreign code is never shown to the customer
                if let a = decoded.amount, a != amount.decimal() { return noCharge(amount, "O QR Code não confere com o valor. Nenhum valor foi cobrado.") }
                try await awaitPayment(sale, .pixQR(amount, intentID: created.id, brCode: code))
            } catch {
                if Task.isCancelled { return } // the cashier left, and the screen is not this sale's any more
                leave() // a charge that was made after all: nobody will see its code
                if unanswered(error), let made = code(for: amount) { return await pixByCode(amount, made) }
                fail(amount, Self.stopped(error) ?? "Não foi possível gerar o Pix agora. Nenhum valor foi cobrado. Tente de novo.")
            }
        }
    }

    /// The platform did not answer, or the phone has no session to ask with; a refusal is an answer.
    private func unanswered(_ e: Error) -> Bool { !connected() || e is URLError || ((e as? APIError)?.status ?? 0) >= 500 }

    /// A static code of this shop, with an identifier no other sale has; nil when this phone cannot make one.
    private func code(for amount: Money) -> (txid: String, brCode: String)? {
        guard let shop = pixCode(), amount.centavos <= shop.maxAmount else { return nil }
        let txid = BrCode.saleTxid(shop)
        return (try? BrCode.code(for: shop, txid: txid, centavos: amount.centavos)).map { (txid, $0) }
    }

    /// Pix without the platform (docs/02 §4.4). The customer pays the code from their own phone;
    /// this one hears of it once there is a connection.
    private func pixByCode(_ amount: Money, _ made: (txid: String, brCode: String)) async {
        let sale = open(OpenSale(intentID: made.txid, centavos: amount.centavos, method: .pix, at: clock(), byCode: true))
        log("pix_static_shown", amount, ["txid": made.txid])
        try? await awaitPayment(sale, .staticQR(amount, brCode: made.brCode)) // it fails only when the cashier left
    }

    /// "Vi o Pix feito": the cashier saw it on the customer's phone and goes on; the keypad says when it has come.
    public func sawThePix() {
        guard let sale = onScreen, sale.byCode else { return }
        onScreen = nil
        openSales.release(sale.intentID)
        nextSale()
    }

    /// A sale in cash: the phone's journal keeps it, and needs no connection for that (docs/03 §7.1).
    public func cash() {
        guard case .choosingMethod = state else { return }
        let amount = state.amount
        guard let entry = try? journal()?.cashSale(amount) else { return state = .declined(amount, message: Wording.cashNotKept) }
        show(.approved(Sale(amount: amount, method: PayMethod.cash.label, claimURL: nil, netAvailable: nil, instant: false, intentID: entry.id, paidWith: .cash)))
    }

    /// A crypto charge: the customer sends a stablecoin; the merchant receives reais (docs/09).
    public func crypto() {
        guard case .choosingMethod = state, let choice = cryptoOffer() else { return }
        let amount = state.amount
        state = .preparing(amount)
        task = Task {
            do {
                let authed = try api()
                let created = try await authed.createIntent(IntentCreate(amount: amount.centavos, channel: "crypto"))
                try Task.checkCancellation()
                let sale = open(OpenSale(intentID: created.id, centavos: amount.centavos, method: .crypto, at: clock(), label: choice.label))
                let a = try await authed.confirmCrypto(created.id, asset: choice.asset, network: choice.network).nextAction
                try Task.checkCancellation()
                guard let a, a.type == "crypto_transfer", let address = a.address, let units = a.amount else {
                    return noCharge(amount, "Cripto não está disponível agora. Nenhum valor foi cobrado. Use Pix ou cartão.")
                }
                try await awaitPayment(sale, .cryptoQR(amount, CryptoCharge(
                    intentID: created.id, asset: a.asset ?? choice.asset, network: a.network ?? choice.network,
                    units: units, address: address, memo: a.memo, uri: a.uri ?? address, expiresAt: a.expiresAt ?? "")))
            } catch {
                noCharge(amount, Self.stopped(error) ?? "Não foi possível gerar a cobrança em cripto agora. Nenhum valor foi cobrado. Tente de novo.")
            }
        }
    }

    /// Keeps a QR code on screen until it is paid or runs out. A lost connection ends nothing:
    /// the customer pays with their own phone. Crypto the customer has sent takes the code away,
    /// so that nobody pays it twice.
    private func awaitPayment(_ sale: OpenSale, _ qr: CheckoutState) async throws {
        state = qr
        try await Task.sleep(for: pixPoll)
        let pi = try await openSales.follow(sale) { heard in
            if let step = openSales.step(sale.intentID) {
                let now = CheckoutState.arriving(sale.amount, step: step, offline: !heard)
                if state != now { state = now }
                return
            }
            switch state {
            case let .pixQR(m, id, code, offline) where offline == heard: state = .pixQR(m, intentID: id, brCode: code, offline: !heard)
            case let .staticQR(m, code, offline) where offline == heard: state = .staticQR(m, brCode: code, offline: !heard)
            case let .cryptoQR(m, c, offline) where offline == heard: state = .cryptoQR(m, c, offline: !heard)
            default: break
            }
        }
        try Task.checkCancellation()
        var seen = sale
        seen.step = openSales.step(sale.intentID)
        let end = Self.qrEnd(seen, pi)
        close(sale, Self.qrResult(end), pi)
        show(end)
    }

    /// The charge cannot be shown: nobody will pay it, and the platform is told.
    private func noCharge(_ amount: Money, _ message: String) {
        if Task.isCancelled { return } // the cashier left, and the screen is not this sale's any more
        leave()
        fail(amount, message)
    }

    /// The sentence for a sale refused because operations stopped this version; nil for another failure.
    private static func stopped(_ error: Error) -> String? {
        guard let e = error as? APIError else { return nil }
        return e.updateRequired ? Wording.updateSale : e.cardsOff ? Wording.cardsOffSale : nil
    }

    /// Why the platform refused a card sale.
    private static func refusal(_ e: APIError) -> String { stopped(e) ?? Wording.saleRefused(code: e.problem?.code, detail: e.problem?.detail) }

    private func fail(_ amount: Money, _ message: String) {
        if !Task.isCancelled { state = .declined(amount, message: message, from: taken?.sale.asked.from) }
    }

    /// How long after the bank asked for the PIN the phone that has the card takes to say so.
    private nonisolated static let pinWait = Duration.seconds(10)

    public nonisolated static let pinAgain = "O banco do cliente pediu a senha de novo. Nenhum valor foi cobrado. Tente outro cartão ou Pix."
    public nonisolated static let cryptoReview =
        "O pagamento chegou e passa por uma verificação de segurança. A venda entra no saldo assim que ela terminar; acompanhe em Vendas. Pode seguir atendendo."

    public nonisolated static let cryptoReturn =
        "Venda em cripto não se desfaz pelo app. A venda continua valendo: para devolver, peça o endereço da carteira do cliente e envie pelo console (Cripto › Enviar)."

    nonisolated static func utcNow() -> String {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime]
        return f.string(from: Date())
    }

    /// The journal's result values (nostr/schemas/kind-7714).
    public nonisolated static func journalResult(_ status: String) -> String {
        ["approved", "timeout", "canceled"].contains(status) ? status : "declined"
    }

    /// The payment a card was sent for, as the terminal's answer left it.
    private nonisolated static func paid(_ pi: PaymentIntent, _ r: TerminalResult, debit: Bool) -> PaymentIntent {
        var out = pi
        (out.status, out.amountCaptured) = ("captured", pi.amount)
        out.latestAttempt = Attempt(card: r.card.map { c in
            CardView(brand: c.brand, last4: c.last4, funding: c.funding.flatMap { $0.isEmpty ? nil : $0 } ?? (debit ? "debit" : "credit"))
        })
        out.receipt = r.receipt.map { ReceiptView(nostrEventId: $0.nostrEventId, claimQr: $0.claimQr, claimUrl: $0.claimUrl ?? $0.claimQr) }
        return out
    }

    /// The answer to a card sale that never came, read off the payment once it has ended.
    /// refused is why the platform did not take the card, when it said so.
    nonisolated static func answer(_ pi: PaymentIntent, refused: String? = nil) -> TerminalResult {
        let a = pi.latestAttempt
        switch pi.status {
        case "failed":
            return TerminalResult(status: a?.declineCode == "authentication_required" ? "pin_required" : "declined", paymentIntentId: pi.id,
                                  declineCode: a?.declineCode, customerMessage: a?.customerMessage, card: a?.card)
        case "canceled":
            return TerminalResult(status: "canceled", paymentIntentId: pi.id, customerMessage: refused ?? Wording.notSent)
        default:
            let receipt = pi.receipt.map { ReceiptView(nostrEventId: $0.nostrEventId, claimQr: $0.claimQr ?? $0.claimUrl, claimUrl: $0.claimUrl) }
            return TerminalResult(status: "approved", paymentIntentId: pi.id, card: a?.card, receipt: receipt)
        }
    }

    /// What a card sale shows once it has ended.
    private nonisolated static func cardEnd(_ sale: OpenSale, _ r: TerminalResult) -> CheckoutState {
        let end = outcome(sale.amount, r)
        guard case var .approved(s) = end else { return end }
        s.intentID = sale.intentID
        s.paidWith = sale.method
        s.method = [s.method, sale.label].filter { !$0.isEmpty }.joined(separator: " · ")
        return .approved(s)
    }

    /// What a Pix or crypto charge shows once it has ended.
    private nonisolated static func qrEnd(_ sale: OpenSale, _ pi: PaymentIntent) -> CheckoutState {
        switch pi.status {
        case "processing": .reviewing(sale.amount, message: cryptoReview)
        case "canceled", "failed":
            .declined(sale.amount, message: sale.byCode ? Wording.codeUnpaid
                      : sale.method == .pix ? "O Pix expirou sem pagamento. Nenhum valor entrou. Gere um novo QR Code."
                      : pi.latestAttempt?.status == "blocked" ? Wording.blocked
                      : sale.step != nil ? Wording.unconfirmed
                      : "A cobrança em cripto expirou sem pagamento. Nenhum valor entrou. Gere outra.")
        default:
            .approved(Sale(amount: sale.byCode ? Money(pi.amount) : sale.amount, method: sale.label.isEmpty ? sale.method.label : sale.label,
                           claimURL: pi.receipt?.claimUrl, netAvailable: nil, instant: true, intentID: pi.id, paidWith: sale.method,
                           note: sale.byCode && pi.amount != sale.centavos ? Wording.otherAmount(asked: sale.amount) : nil))
        }
    }

    private nonisolated static func qrResult(_ end: CheckoutState) -> String {
        switch end {
        case .approved: "approved"
        case .reviewing: "under_review"
        default: "canceled"
        }
    }

    public nonisolated static func outcome(_ amount: Money, _ r: TerminalResult) -> CheckoutState {
        switch r.status {
        case "approved":
            let method = [r.card?.brand.map { $0.prefix(1).uppercased() + $0.dropFirst() }, r.card?.last4.map { "•••• " + $0 }]
                .compactMap { $0 }.joined(separator: " ")
            return .approved(Sale(amount: amount, method: method, claimURL: r.receipt?.claimQr, netAvailable: r.settlement?.netAvailable,
                                  instant: r.settlement?.mode == "instant", held: r.settlement?.held == true,
                                  note: r.settlement.flatMap { Wording.saleNote(reserve: $0.reserve ?? 0, limited: $0.limited ?? false) }))
        case "timeout": return .declined(amount, message: "Tempo esgotado. Nenhum valor foi cobrado. Aproxime o cartão de novo.")
        // Reached only after a PIN went with the card: the checkout asks for it once (card(_:)).
        case "pin_required": return .declined(amount, message: pinAgain)
        default: return .declined(amount, message: r.customerMessage ?? "Pagamento recusado pelo banco do cliente. Nenhum valor foi cobrado. Tente outro cartão ou Pix.")
        }
    }
}
