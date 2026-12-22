import Foundation
import Observation

/// A sale the customer may have paid while this phone does not know it yet. It is written down
/// before its card is sent or its QR code is asked for, and forgotten once the cashier has
/// seen how it ended.
public struct OpenSale: Codable, Sendable, Equatable, Identifiable {
    public var intentID: String
    public var centavos: Int64
    public var method: PayMethod
    /// When it was charged, in seconds since the epoch.
    public var at: Int64
    /// What its result adds to the method: "3×", or the coin and its network.
    public var label = ""
    /// A card sale's trace number, for the journal.
    public var stan: String?
    /// The cashier took its QR code away: nobody should pay it any more.
    public var givenUp = false
    /// Its result is in the journal.
    public var logged = false
    /// Where a crypto payment the customer has sent stands: confirming or selling (docs/02 §11.1).
    public var step: String?
    /// The checkout screen follows it.
    public var onScreen = false
    /// How it ended while the cashier was doing something else.
    public var end: CheckoutState?

    /// What is written down: not what the screen is doing, nor a result that can be asked for again.
    private enum CodingKeys: String, CodingKey { case intentID, centavos, method, at, label, stan, givenUp, logged, step }

    public var id: String { intentID }
    public var amount: Money { Money(centavos) }
    public var isCard: Bool { method == .credit || method == .debit }

    /// The keypad shows it: not while the checkout does, nor a QR code taken away that nobody paid.
    public var showsOnKeypad: Bool { !onScreen && (end != nil || !givenUp || step != nil) }

    /// "R$ 45,00 · Crédito · 14:32", with the day once it is over.
    public func title(zone: TimeZone = TimeZone(identifier: "America/Sao_Paulo")!, now: Date = Date()) -> String {
        let when = Date(timeIntervalSince1970: TimeInterval(at))
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = zone
        let f = DateFormatter()
        f.locale = Locale(identifier: "pt_BR")
        f.timeZone = zone
        f.dateFormat = calendar.isDate(when, inSameDayAs: now) ? "HH:mm" : "dd/MM HH:mm"
        return [amount.format(), method.label, f.string(from: when)].joined(separator: " · ")
    }

    /// What the keypad says of it.
    public var words: String {
        switch end {
        case .approved?: Wording.openSale(card: isCard, givenUp: givenUp, approved: true, result: nil)
        case let .declined(_, message)?, let .reviewing(_, message)?: Wording.openSale(card: isCard, givenUp: givenUp, approved: false, result: message)
        default: Wording.openSale(card: isCard, givenUp: givenUp, approved: false, result: nil, step: step)
        }
    }
}

/// Keeps the open sales, as text, while the app is closed. A set text is on disk when set returns.
@MainActor public protocol SaleMemory: AnyObject {
    var text: String { get set }
}

@MainActor public final class InMemorySales: SaleMemory {
    public var text: String
    public init(_ text: String = "") { self.text = text }
}

/// The open sales of this phone (docs/05 §3.3). The checkout follows the one on its screen; the
/// others are asked about until each has ended: a card whose answer was lost, a QR code taken
/// away without a connection, whatever was under way when the app was closed.
@MainActor @Observable
public final class OpenSales {
    public private(set) var list: [OpenSale]

    @ObservationIgnored private let api: @MainActor () throws -> GoonersPayAPI.Authed
    @ObservationIgnored private let memory: SaleMemory
    @ObservationIgnored private let poll: Duration
    /// What the result screen shows of a sale that ended.
    @ObservationIgnored private var ended: (OpenSale, PaymentIntent) -> CheckoutState? = { _, _ in nil }
    @ObservationIgnored private var watched: [OpenSale] = []
    @ObservationIgnored private var watching: Task<Void, Never>?
    @ObservationIgnored private var nudges = 0
    @ObservationIgnored private var tapped = false
    /// The wait between two questions about the sale on screen.
    @ObservationIgnored private var nap: Task<Void, Never>?

    init(api: @escaping @MainActor () throws -> GoonersPayAPI.Authed, memory: SaleMemory, poll: Duration) {
        self.api = api
        self.memory = memory
        self.poll = poll
        list = (try? JSONDecoder().decode([OpenSale].self, from: Data(memory.text.utf8))) ?? []
    }

    func start(_ ended: @escaping (OpenSale, PaymentIntent) -> CheckoutState?) {
        self.ended = ended
        watchOthers()
    }

    /// Asks now rather than at the next turn: the phone has just logged in.
    public func nudge() {
        nudges += 1
        nap?.cancel()
        watchOthers(now: true)
    }

    /// "Conferir agora": the cashier wants to know, so an expired session may ask for their face.
    public func checkNow() {
        tapped = true
        nudge()
    }

    private func edit(_ f: (inout [OpenSale]) -> Void) {
        var sales = list
        f(&sales)
        if let data = try? JSONEncoder().encode(sales) { memory.text = String(decoding: data, as: UTF8.self) }
        list = sales
        watchOthers()
    }

    private func change(_ id: String, _ f: (inout OpenSale) -> Void) {
        edit { l in for i in l.indices where l[i].intentID == id { f(&l[i]) } }
    }

    /// Writes the checkout's sale down; it can be paid from here on.
    func add(_ s: OpenSale) {
        var s = s
        s.onScreen = true
        edit { $0.append(s) }
    }

    /// The cashier has seen how it ended.
    func done(_ id: String) { edit { $0.removeAll { $0.intentID == id } } }

    /// The cashier took the QR code away; the platform hears of it now, or once there is a connection.
    public func giveUp(_ id: String) {
        change(id) {
            $0.givenUp = true
            $0.onScreen = false
        }
    }

    /// The cashier went on to another sale while this one had no answer.
    func release(_ id: String) { change(id) { $0.onScreen = false } }

    /// Where the crypto payment of a sale stands; nil while none was seen.
    func step(_ id: String) -> String? { list.first { $0.intentID == id }?.step }

    /// The phone was unpaired.
    public func clear() { edit { $0 = [] } }

    private struct SessionExpired: Error {}

    /// The payment, once it has ended; nil until then. mayAsk lets an expired session be
    /// renewed, for which the phone may ask for a face.
    private func look(_ s: OpenSale, mayAsk: Bool) async throws -> PaymentIntent? {
        let a = try api()
        let live = await a.live
        guard mayAsk || live else { throw SessionExpired() }
        var pi = try await a.intent(s.intentID)
        if pi.status == "requires_payment_method" || (s.givenUp && pi.status == "requires_action") {
            // The card never reached the platform, or nobody wants this QR code paid. It ends
            // here, so that nothing still on its way charges anybody.
            do {
                pi = try await a.cancel(s.intentID)
            } catch let e as APIError where e.status == 409 {
                pi = try await a.intent(s.intentID) // the card, or the money, arrived meanwhile
            }
        }
        if !Self.undecided.contains(pi.status) { return pi }
        guard s.method == .crypto, pi.status == "processing" else { return nil }
        // The customer has paid. The network confirms it and the coins are sold while the phone
        // waits; compliance may take days, so the phone leaves that to Vendas.
        guard let step = pi.latestAttempt?.status, Self.arriving.contains(step) else { return pi }
        if !Task.isCancelled, self.step(s.intentID) != step { change(s.intentID) { $0.step = step } }
        return nil
    }

    /// Asks about the sale on screen until it has ended; heard says whether the platform
    /// answered. An expired session is renewed once; after that, only when the cashier taps.
    func follow(_ s: OpenSale, heard: (Bool) -> Void) async throws -> PaymentIntent {
        var mayAsk = true
        var seen = nudges
        while true {
            do {
                let pi = try await look(s, mayAsk: mayAsk)
                try Task.checkCancellation()
                if let pi { return pi }
                heard(true)
            } catch {
                try Task.checkCancellation() // the cashier left; otherwise the sale goes on without us
                let live = await (try? api())?.live
                try Task.checkCancellation()
                if live != true { mayAsk = false }
                heard(false)
            }
            await rest(after: seen)
            try Task.checkCancellation()
            if nudges != seen { // also one that came while the platform was being asked
                seen = nudges
                if tapped { mayAsk = true }
                tapped = false
            }
        }
    }

    /// Waits for the next turn, or until a nudge.
    private func rest(after seen: Int) async {
        guard nudges == seen else { return }
        let sleep = Task { [poll] in _ = try? await Task.sleep(for: poll) }
        nap = sleep
        await withTaskCancellationHandler { await sleep.value } onCancel: { sleep.cancel() }
    }

    /// Keeps asking about the sales that are not on screen and have not ended.
    private func watchOthers(now: Bool = false) {
        let sales = list.filter { !$0.onScreen && $0.end == nil }
        guard now || sales != watched else { return }
        watched = sales
        watching?.cancel()
        watching = sales.isEmpty ? nil : Task { [weak self] in await self?.watch(sales) }
    }

    private func watch(_ sales: [OpenSale]) async {
        var mayAsk = tapped
        tapped = false
        var wait = poll
        while !Task.isCancelled {
            for s in sales {
                let pi: PaymentIntent?
                do {
                    pi = try await look(s, mayAsk: mayAsk)
                } catch {
                    if !Task.isCancelled, (error as? APIError)?.status == 404 { done(s.intentID) } // this merchant has no such payment
                    pi = nil
                }
                mayAsk = false // the session is good now, or the face was not given
                guard !Task.isCancelled else { return }
                guard let pi, let end = ended(s, pi) else { continue }
                if s.givenUp, case .declined = end {
                    done(s.intentID) // nobody paid it, as the cashier wanted
                } else {
                    change(s.intentID) {
                        $0.end = end
                        $0.logged = true
                    }
                }
                guard !Task.isCancelled else { return } // the others are watched anew
            }
            _ = try? await Task.sleep(for: wait)
            wait = min(wait * 2, max(Self.maxWait, poll))
        }
    }

    private static let arriving: Set<String> = ["confirming", "selling"]
    private static let undecided: Set<String> = ["requires_payment_method", "requires_confirmation", "requires_action", "processing", "authorized"]
    private static let maxWait = Duration.seconds(15)
}
