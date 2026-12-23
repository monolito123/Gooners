import Foundation
import Observation

/// Buying and selling at B3 from the owner's phone (docs/05 §2.9): the price and what the order
/// comes to, then the owner's face, then what became of it. An order whose answer is lost was
/// neither made nor refused as far as the phone knows. It looks for it among the merchant's orders,
/// where the platform writes every order before it asks the broker, and asking for it again is the
/// same request, which the platform carries out once.
@MainActor @Observable
public final class Investments {
    public enum Standing: Sendable, Equatable {
        case priced
        /// The price on the screen had grown old, and this is the new one.
        case renewed
        /// It was asked for, and its answer was lost: it may have been made.
        case unanswered
        /// The same, and it never reached the platform: nothing was done.
        case notReceived
    }

    /// An order as the platform priced it, waiting for the owner's face.
    public struct Draft: Sendable, Equatable {
        public let quote: InstrumentQuote
        public let estimate: OrderEstimate
        public fileprivate(set) var standing: Standing
        /// The merchant's orders before this one.
        fileprivate let before: Set<String>
        fileprivate(set) var key = UUID().uuidString.lowercased()
        /// When the price was seen, or the order last asked for.
        fileprivate var at: Int64
    }

    /// A ticker or a quantity as somebody typed it, that cannot be one.
    public struct Mistyped: LocalizedError, Equatable {
        public let words: String
        public var errorDescription: String? { words }
    }

    /// How long a price on the screen may be ordered at.
    nonisolated public static let fresh: Int64 = 120
    /// A request that is not among the orders by then never reached the platform, which gives each one less time than this.
    nonisolated public static let arrives: Int64 = 120
    /// Errors of the platform's that say that nothing was asked of the broker.
    private static let nothingDone: Set<String> = ["upstream_unavailable", "not_configured"]

    /// Nil until the platform has said what there is.
    public private(set) var portfolio: Portfolio?
    public private(set) var profile: InvestorProfile?
    /// The suitability questions are to be answered: there is no profile, or the owner wants to change it.
    public private(set) var questions = false
    public private(set) var draft: Draft?
    /// The last order placed here, with what is known of it.
    public private(set) var result: InvestmentOrder?

    @ObservationIgnored private let every: Duration
    @ObservationIgnored private let now: @Sendable () -> Int64
    @ObservationIgnored private var watching: Task<Void, Never>?

    public init(every: Duration = .seconds(5), now: @escaping @Sendable () -> Int64 = { Int64(Date().timeIntervalSince1970) }) {
        self.every = every
        self.now = now
    }

    private var waiting: Bool {
        draft?.standing == .unanswered || result?.status == "processing" || (portfolio?.orders ?? []).contains { $0.status == "processing" }
    }

    /// What the merchant holds, and the profile. Each stands alone: what does not answer stays as it was.
    public func refresh(_ a: GoonersPayAPI.Authed) async {
        if let p = try? await a.portfolio() { seen(p) }
        do {
            let p = try await a.investorProfile()
            questions = p == nil || (questions && profile != nil)
            profile = p
        } catch {}
        watch(a)
    }

    public func answer(_ a: GoonersPayAPI.Authed, _ answers: SuitabilityAnswers) async throws {
        profile = try await a.answerSuitability(answers)
        questions = false
    }

    /// Asks the questions again, or stops asking them.
    public func review(_ on: Bool) { questions = on || profile == nil }

    /// The price now, and what so many come to. The ticker and the quantity are as somebody typed them.
    public func quote(_ a: GoonersPayAPI.Authed, side: String, ticker: String, quantity: String) async throws {
        guard let code = Self.ticker(ticker) else { throw Mistyped(words: Wording.notATicker) }
        guard let n = Self.quantity(quantity) else { throw Mistyped(words: Wording.notAQuantity) }
        try await price(a, side: side, ticker: code, quantity: n, .priced)
    }

    private func price(_ a: GoonersPayAPI.Authed, side: String, ticker: String, quantity: Int64, _ standing: Standing) async throws {
        let q = try await a.instrument(ticker, side: side, quantity: quantity)
        guard let e = q.estimate else { throw URLError(.cannotParseResponse) }
        let p = try await a.portfolio() // to tell this order from those there are
        seen(p)
        draft = Draft(quote: q, estimate: e, standing: standing, before: Set(p.orders.map(\.id)), at: now())
        result = nil
    }

    public func dismiss() { draft = nil }

    /// Places the order after `unlock`, the owner's face. A price seen too long ago is asked for
    /// again instead, for the owner to see it first. Throws what the platform refused, and a
    /// URLError when nobody answered.
    public func confirm(_ a: GoonersPayAPI.Authed, unlock: () async throws -> Void) async throws {
        guard let d = draft else { return }
        let e = d.estimate
        if d.standing != .unanswered, now() - d.at > Self.fresh {
            return try await price(a, side: e.side, ticker: d.quote.ticker, quantity: e.quantity, .renewed)
        }
        try await unlock()
        let o: InvestmentOrder
        do {
            o = try await a.invest(InvestmentRequest(ticker: d.quote.ticker, side: e.side, quantity: e.quantity), key: d.key)
        } catch let x as APIError {
            if x.refusal {
                still(d) { $0.standing = .priced; $0.key = UUID().uuidString.lowercased() }
            } else if x.inProgress || (x.status >= 500 && !Self.nothingDone.contains(x.problem?.code ?? "")) {
                lost(a, d)
            }
            throw x
        } catch let x as URLError {
            lost(a, d)
            throw x
        }
        draft = nil
        result = o
        if let p = try? await a.portfolio() { seen(p) }
        watch(a)
    }

    private func lost(_ a: GoonersPayAPI.Authed, _ d: Draft) {
        still(d) { $0.standing = .unanswered; $0.at = now() }
        watch(a)
    }

    /// Changes the draft, if it is still this one: a second tap may have ended it.
    private func still(_ d: Draft, _ change: (inout Draft) -> Void) {
        guard var current = draft, current.key == d.key else { return }
        change(&current)
        draft = current
    }

    /// The phone's keys are gone, and with them whose shares these were.
    public func forget() {
        watching?.cancel()
        (portfolio, profile, questions, draft, result) = (nil, nil, false, nil, nil)
    }

    private func seen(_ p: Portfolio) {
        portfolio = p
        if let d = draft, d.standing == .unanswered {
            let found = p.orders.first {
                !d.before.contains($0.id) && $0.ticker == d.quote.ticker && $0.side == d.estimate.side && ($0.quantity == d.estimate.quantity || $0.partial == true)
            }
            if let found {
                (draft, result) = (nil, found)
            } else if now() - d.at > Self.arrives {
                draft?.standing = .notReceived
            }
        }
        if let r = result, let again = p.orders.first(where: { $0.id == r.id }) { result = again }
    }

    /// Looks at the orders again until none is without an answer, less often as time goes by. Never asks for a face.
    private func watch(_ a: GoonersPayAPI.Authed) {
        watching?.cancel()
        guard waiting else { return }
        watching = Task { [weak self, every] in
            var wait = every
            while self?.waiting == true {
                guard (try? await Task.sleep(for: wait)) != nil else { return }
                if await a.live, let p = try? await a.portfolio(), !Task.isCancelled { self?.seen(p) }
                wait = min(wait * 3 / 2, every * 12)
            }
        }
    }

    /// "petr4 " as B3 writes it, or nil when it cannot be a share, a unit, a fund or a BDR. The platform knows which there are.
    nonisolated public static func ticker(_ typed: String) -> String? {
        let t = typed.trimmingCharacters(in: .whitespacesAndNewlines).uppercased()
        guard t.range(of: "^[A-Z0-9]{4}[0-9]{1,2}F?$", options: .regularExpression) != nil else { return nil }
        return t.hasSuffix("F") ? String(t.dropLast()) : t
    }

    /// How many, as people type it ("150", "1.000"), or nil: a whole number an order can take.
    nonisolated public static func quantity(_ typed: String) -> Int64? {
        let t = typed.trimmingCharacters(in: .whitespacesAndNewlines)
        guard t.range(of: #"^([0-9]+|[0-9]{1,3}(\.[0-9]{3})+)$"#, options: .regularExpression) != nil,
              let n = Int64(t.replacingOccurrences(of: ".", with: "")), (1...1_000_000).contains(n) else { return nil }
        return n
    }
}
