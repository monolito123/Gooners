import Foundation
import Observation

/// How the customer pays.
public enum PayMethod: String, Sendable, CaseIterable, Codable {
    case credit, debit, pix, crypto

    public var label: String {
        switch self {
        case .credit: "Crédito"
        case .debit: "Débito"
        case .pix: "Pix"
        case .crypto: "Cripto"
        }
    }
}

/// Remembers the last method, so the sheet puts it first and a long press repeats it (docs/06 §5).
@MainActor public protocol MethodMemory: AnyObject {
    var last: PayMethod? { get set }
}

@MainActor public final class InMemoryMethods: MethodMemory {
    public var last: PayMethod?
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
/// waits, as when the sale was held and the message needs reading).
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

/// What the checkout screen shows (docs/05 §3.3). Every state is a value tests can compare.
public enum CheckoutState: Sendable, Equatable {
    /// The keypad. repeat is the method a long press on Cobrar starts.
    case entering(Money, repeat: PayMethod? = nil)
    /// The method sheet, the last method first. cardsOff: this version may not take cards (AppVersion).
    case choosingMethod(Money, methods: [PayMethod], cardsOff: Bool = false)
    /// pin: the bank asked for the card's PIN, so the customer taps again and types it.
    case waitingForCard(Money, readerName: String, pin: Bool = false)
    case authorizing(Money)
    case pixQR(Money, intentID: String, brCode: String)
    case cryptoQR(Money, CryptoCharge)
    case approved(Sale)
    /// "Cancelar venda" is on its way.
    case undoing(Money)
    /// The outcome of "Cancelar venda"; when it failed, sale is the sale to try again.
    case cancelled(Money, done: Bool, message: String, sale: Sale?)
    case declined(Money, message: String)
    /// A crypto payment arrived and the platform is checking who sent it (docs/09 §6.5): the
    /// sale is neither done nor lost. The cashier goes on; it shows in Vendas once cleared.
    case reviewing(Money, message: String)

    public var amount: Money {
        switch self {
        case let .entering(m, _), let .choosingMethod(m, _, _), let .waitingForCard(m, _, _), let .authorizing(m), let .pixQR(m, _, _),
             let .cryptoQR(m, _), let .undoing(m), let .cancelled(m, _, _, _), let .declined(m, _), let .reviewing(m, _): m
        case let .approved(s): s.amount
        }
    }

    /// No sale is under way or just made: another screen may take this one's place.
    public var idle: Bool {
        switch self {
        case .entering, .choosingMethod, .declined, .reviewing: true
        default: false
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
/// is paid. Two taps from amount to payment, one with a long press (docs/06 §5).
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
    @ObservationIgnored private var task: Task<Void, Never>?
    @ObservationIgnored private var autoTask: Task<Void, Never>?

    public init(api: @escaping @MainActor () throws -> GoonersPayAPI.Authed, reader: @escaping @MainActor () throws -> CardReader,
                stan: StanSource, pixPoll: Duration = .seconds(2), journal: @escaping @MainActor () -> Journal? = { nil },
                risk: RiskMonitor = RiskMonitor(), memory: MethodMemory = InMemoryMethods(),
                cryptoOffer: @escaping @MainActor () -> CryptoChoice? = { nil }, autoReturn: Duration = .seconds(4), version: AppVersion? = nil) {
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
        state = entering()
    }

    private func entering(_ amount: Money = .zero) -> CheckoutState {
        let last = memory.last.flatMap { methods().contains($0) ? $0 : nil }
        return .entering(amount, repeat: last)
    }

    private var cardsOff: Bool { version?.cardsOff == true }

    /// The methods this phone offers, the last one used first.
    public func methods() -> [PayMethod] {
        let all = PayMethod.allCases.filter {
            switch $0 {
            case .credit, .debit: !cardsOff
            case .pix: true
            case .crypto: cryptoOffer() != nil
            }
        }
        guard let last = memory.last, all.contains(last) else { return all }
        return [last] + all.filter { $0 != last }
    }

    private func log(_ type: String, _ intentID: String, _ amount: Money, _ extra: [String: String] = [:]) {
        var fields: [String: JSONValue] = ["payment_intent_id": .string(intentID), "amount": Journal.amount(amount)]
        for (k, v) in extra { fields[k] = .string(v) }
        journal()?.append(type, fields: fields)
    }

    /// Cancels a card intent nothing was sent for (the reader failed, the cashier went back).
    /// Once an authorization was sent its outcome may be unknown, and the platform's reversal
    /// handles it; the app never cancels then.
    private func abandon(_ intentID: String?, sent: Bool) {
        guard let intentID, !sent else { return }
        risk.cancelled()
        guard let authed = try? api() else { return }
        Task { _ = try? await authed.cancel(intentID) }
    }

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

    /// Tap 1: Cobrar opens the method sheet.
    public func charge() {
        if case let .entering(m, _) = state, !m.isZero { state = choosing(m) }
    }

    /// A long press on Cobrar: the last method straight away, one tap in all.
    public func repeatLast() {
        guard case let .entering(m, last?) = state, !m.isZero else { return }
        state = choosing(m)
        choose(last)
    }

    private func choosing(_ amount: Money) -> CheckoutState { .choosingMethod(amount, methods: methods(), cardsOff: cardsOff) }

    /// Tap 2: the method. Credit in parcelas when installments > 1.
    public func choose(_ method: PayMethod, installments: Int = 1) {
        guard case let .choosingMethod(amount, _, _) = state else { return }
        guard methods().contains(method) else {
            state = choosing(amount) // cards went off since the sheet opened: it says so
            return
        }
        memory.last = method
        switch method {
        case .credit: card(.credit, installments: installments)
        case .debit: card(.debit)
        case .pix: pix()
        case .crypto: crypto()
        }
    }

    public func back() {
        task?.cancel()
        var id: String?
        if case let .pixQR(_, intentID, _) = state { id = intentID }
        if case let .cryptoQR(_, c) = state { id = c.intentID }
        if let id {
            // The customer left: cancel the charge, so a late payment of an abandoned QR is refused.
            log("auth_result", id, state.amount, ["result": "canceled"])
            if let authed = try? api() { Task { _ = try? await authed.cancel(id) } }
        }
        switch state {
        case .approved, .undoing, .cancelled, .reviewing: state = entering()
        default: state = entering(state.amount)
        }
    }

    public func nextSale() {
        task?.cancel()
        autoTask?.cancel()
        risk.cleared()
        state = entering()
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

    private func approved(_ sale: Sale) {
        var s = sale
        if !s.held { s.returnsIn = autoReturn }
        state = .approved(s)
        guard let wait = s.returnsIn else { return }
        let shown = s
        autoTask?.cancel()
        autoTask = Task { [weak self] in
            try? await Task.sleep(for: wait)
            guard let self, !Task.isCancelled, case let .approved(now) = self.state, now == shown else { return }
            self.nextSale()
        }
    }

    /// "Cancelar venda" on the result screen, instead of a confirmation on every right sale
    /// (docs/06 §5): a card sale is reversed before clearing; a Pix or crypto sale, which
    /// cannot be reversed, is refunded to the payer.
    public func cancelSale() {
        let sale: Sale
        switch state {
        case let .approved(s): sale = s
        case let .cancelled(_, _, _, s?): sale = s
        default: return
        }
        autoTask?.cancel()
        if sale.paidWith == .crypto {
            // Crypto goes back only to an address the customer gives, and its price has moved.
            state = .cancelled(sale.amount, done: false, message: Self.cryptoReturn, sale: nil)
            return
        }
        state = .undoing(sale.amount)
        task = Task {
            do {
                let a = try api()
                let message: String
                switch sale.paidWith {
                case .credit, .debit:
                    _ = try await a.cancel(sale.intentID)
                    message = "Venda cancelada. O cliente não será cobrado."
                case .pix:
                    _ = try await a.refund(sale.intentID, amount: sale.amount.centavos)
                    message = "Venda cancelada. O valor volta ao cliente por Pix."
                case .crypto:
                    message = Self.cryptoReturn
                }
                state = .cancelled(sale.amount, done: true, message: message, sale: nil)
            } catch is CancellationError {
            } catch {
                state = .cancelled(sale.amount, done: false,
                                   message: "Não foi possível cancelar agora. A venda continua valendo; tente de novo em instantes.", sale: sale)
            }
        }
    }

    public func card(_ application: EmvApplication, installments: Int = 1) {
        guard case let .choosingMethod(amount, _, _) = state else { return }
        task = Task {
            var intentID: String?
            var sent = false
            do {
                let authed = try api()
                guard let terminal = await authed.session.terminalId else {
                    return fail(amount, "Este aparelho não tem terminal de cartão. Nenhum valor foi cobrado. Use Pix.")
                }
                let parcelas = installments > 1 && application == .credit ? Installments(count: installments) : nil
                let r = try reader()
                // The bank may ask for the card's PIN (pin_required). That sale is over, so the
                // checkout starts one more on a new intent: the customer taps again and types the PIN.
                var pin = false
                while true {
                    intentID = nil
                    sent = false
                    let intent = try await authed.createIntent(IntentCreate(amount: amount.centavos, channel: "card_present", installments: parcelas))
                    intentID = intent.id
                    state = .waitingForCard(amount, readerName: r.name, pin: pin)
                    let card = try await r.read(amount: amount, application: application, pin: pin)
                    try Task.checkCancellation()
                    let report = risk.tapped(amount)
                    state = .authorizing(amount)
                    let stanValue = stan.next()
                    let tap = journal()?.append("tap_started", fields: ["payment_intent_id": .string(intent.id), "amount": Journal.amount(amount),
                                                                       "terminal_id": .string(terminal), "stan": .string(stanValue)])
                    sent = true
                    let result = try await authed.authorize(TerminalAuthorization(
                        paymentIntentId: intent.id, terminalId: terminal, stan: stanValue, emvApplication: application.rawValue,
                        localTime: Self.utcNow(), sred: Sred(format: card.format, ksn: card.ksn.isEmpty ? nil : card.ksn,
                                                             ciphertext: card.ciphertext.base64EncodedString()),
                        journalEventId: tap?.id, deviceRisk: DeviceRisk(score: Double(report.milli) / 1000, model: report.model, signals: report.signals),
                        pin: card.pin.map { OnlinePIN(format: $0.format, ksn: $0.ksn, ciphertext: $0.block.base64EncodedString()) }))
                    risk.result(result.status)
                    log("auth_result", intent.id, amount, ["result": Self.journalResult(result.status), "stan": stanValue])
                    guard !Task.isCancelled else { return }
                    // Once a PIN went with the card, asking again would only repeat the answer.
                    if result.status == "pin_required" && !pin && card.pin == nil {
                        pin = true
                        continue
                    }
                    switch Self.outcome(amount, result) {
                    case var .approved(s):
                        s.intentID = intent.id
                        s.paidWith = application == .debit ? .debit : .credit
                        s.method = [s.method.isEmpty ? nil : s.method, parcelas.map { "\($0.count)×" }].compactMap { $0 }.joined(separator: " · ")
                        approved(s)
                    case let other:
                        state = other
                    }
                    return
                }
            } catch is CancellationError {
                abandon(intentID, sent: sent)
            } catch let e as CardReadError {
                abandon(intentID, sent: sent)
                fail(amount, e.message)
            } catch let e as APIError {
                let stopped = Self.stopped(e)
                abandon(intentID, sent: sent && stopped == nil) // a stopped version's sale never reached the network
                fail(amount, stopped ?? (e.status == 409 ? e.message : "A goonersPAY não autorizou agora. Nenhum valor foi cobrado. Tente de novo ou use Pix."))
            } catch {
                abandon(intentID, sent: sent)
                fail(amount, sent ? "Sem resposta da goonersPAY. Se o cartão foi cobrado, a cobrança é desfeita sozinha. Tente de novo."
                     : "Sem conexão com a goonersPAY. Nenhum valor foi cobrado. Confira a internet e tente de novo.")
            }
        }
    }

    public func pix() {
        guard case let .choosingMethod(amount, _, _) = state else { return }
        task = Task {
            do {
                let authed = try api()
                let created = try await authed.createIntent(IntentCreate(amount: amount.centavos, paymentMethodTypes: ["pix"]))
                let confirmed = try await authed.confirmPix(created.id)
                guard let code = confirmed.nextAction?.brCode else {
                    return fail(amount, "O Pix não está disponível agora. Nenhum valor foi cobrado. Use o cartão.")
                }
                let decoded = try BrCode.decode(code) // a corrupt or foreign code is never shown to the customer
                if let a = decoded.amount, a != amount.decimal() { return fail(amount, "O QR Code não confere com o valor. Nenhum valor foi cobrado.") }
                try Task.checkCancellation()
                state = .pixQR(amount, intentID: created.id, brCode: code)
                try await awaitPayment(authed, created.id, amount, label: "Pix", method: .pix,
                                       expired: "O Pix expirou sem pagamento. Nenhum valor entrou. Gere um novo QR Code.")
            } catch is CancellationError {
            } catch {
                fail(amount, Self.stopped(error) ?? "Não foi possível gerar o Pix agora. Nenhum valor foi cobrado. Tente de novo.")
            }
        }
    }

    /// A crypto charge: the customer sends a stablecoin; the merchant receives reais (docs/09).
    public func crypto() {
        guard case let .choosingMethod(amount, _, _) = state, let choice = cryptoOffer() else { return }
        task = Task {
            do {
                let authed = try api()
                let created = try await authed.createIntent(IntentCreate(amount: amount.centavos, channel: "crypto"))
                let a = try await authed.confirmCrypto(created.id, asset: choice.asset, network: choice.network).nextAction
                guard let a, a.type == "crypto_transfer", let address = a.address, let units = a.amount else {
                    return fail(amount, "Cripto não está disponível agora. Nenhum valor foi cobrado. Use Pix ou cartão.")
                }
                try Task.checkCancellation()
                state = .cryptoQR(amount, CryptoCharge(intentID: created.id, asset: a.asset ?? choice.asset, network: a.network ?? choice.network,
                                                       units: units, address: address, memo: a.memo, uri: a.uri ?? address, expiresAt: a.expiresAt ?? ""))
                try await awaitPayment(authed, created.id, amount, label: choice.label, method: .crypto,
                                       expired: "A cobrança em cripto expirou sem pagamento. Nenhum valor entrou. Gere outra.")
            } catch is CancellationError {
            } catch {
                fail(amount, Self.stopped(error) ?? "Não foi possível gerar a cobrança em cripto agora. Nenhum valor foi cobrado. Tente de novo.")
            }
        }
    }

    /// The sentence for a sale refused because operations stopped this version; nil for another failure.
    private static func stopped(_ error: Error) -> String? {
        guard let e = error as? APIError else { return nil }
        return e.updateRequired ? Wording.updateSale : e.cardsOff ? Wording.cardsOffSale : nil
    }

    private func awaitPayment(_ authed: GoonersPayAPI.Authed, _ id: String, _ amount: Money, label: String, method: PayMethod, expired: String) async throws {
        while true {
            try await Task.sleep(for: pixPoll)
            let pi = try await authed.intent(id)
            switch pi.status {
            case "captured":
                log("auth_result", id, amount, ["result": "approved"])
                approved(Sale(amount: amount, method: label, claimURL: pi.receipt?.claimUrl, netAvailable: nil, instant: true, intentID: id, paidWith: method))
                return
            case "canceled", "failed":
                log("auth_result", id, amount, ["result": "canceled"])
                return fail(amount, expired)
            case "processing" where method == .crypto:
                log("auth_result", id, amount, ["result": "under_review"])
                if !Task.isCancelled { state = .reviewing(amount, message: Self.cryptoReview) }
                return
            default:
                continue
            }
        }
    }

    private func fail(_ amount: Money, _ message: String) {
        if !Task.isCancelled { state = .declined(amount, message: message) }
    }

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
        switch status {
        case "approved": "approved"
        case "timeout": "timeout"
        default: "declined"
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
