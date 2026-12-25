import Foundation

/// What a phone of the shop says to another about a card sale (kind 27710, docs/03 §4.6). It decides
/// nothing: what was paid is what the platform says of the payment it names.
public struct ChargeMessage: Decodable, Sendable, Equatable {
    public enum Action: String, Codable, Sendable { case charge, cancel, status }
    public enum Method: String, Codable, Sendable { case credit, debit }

    public enum State: String, Codable, Sendable, CaseIterable {
        /// It waits for somebody at the phone.
        case shown
        /// The phone is in the middle of another sale.
        case busy
        /// The phone takes no cards now: it has no reader, or its version was stopped.
        case unable
        /// Somebody there said no.
        case refused
        /// The phone waits for the card.
        case charging
        /// The card was sent.
        case authorizing
        case approved, declined
        /// Given up: nothing was charged.
        case ended
    }

    public struct Amount: Codable, Sendable, Equatable {
        public var value: Int64
        public var currency = "BRL"
        public var exponent: Int64 = 2

        public init(_ value: Int64, currency: String = "BRL", exponent: Int64 = 2) {
            self.value = value
            self.currency = currency
            self.exponent = exponent
        }
    }

    public static let kind = 27710
    /// A phone that hears nothing for so long takes the sale off its screen.
    public static let ttl: Int64 = 20

    public var action: Action
    public var payment: String
    public var amount: Amount
    /// Credit or debit, of a charge.
    public var method: Method?
    public var installments: Int64?
    /// What the sale is for, to show on the other phone.
    public var display: String?
    /// How it goes there, of a status.
    public var state: State?
    /// The bank asked for the PIN, which ends a payment: this one goes on for the same sale.
    public var goesOnAs: String?
    /// For how many seconds it holds.
    public var ttl = Self.ttl
    var v: Int64 = 1

    private enum CodingKeys: String, CodingKey {
        case action, payment = "payment_intent_id", amount, method, installments, display, state, goesOnAs = "goes_on_as", ttl = "ttl_s", v
    }

    public init(_ action: Action, _ payment: String, _ amount: Amount, method: Method? = nil, installments: Int64? = nil, display: String? = nil, state: State? = nil,
                goesOnAs: String? = nil) {
        self.action = action
        self.payment = payment
        self.amount = amount
        self.method = method
        self.installments = installments
        self.display = display
        self.state = state
        self.goesOnAs = goesOnAs
    }

    private var content: String {
        var o: [String: JSONValue] = ["v": .int(v), "action": .string(action.rawValue), "payment_intent_id": .string(payment), "ttl_s": .int(ttl),
                                      "amount": .object(["value": .int(amount.value), "currency": .string(amount.currency), "exponent": .int(amount.exponent)])]
        o["method"] = method.map { .string($0.rawValue) }
        o["installments"] = installments.map { .int($0) }
        o["display"] = display.map { .string($0) }
        o["state"] = state.map { .string($0.rawValue) }
        o["goes_on_as"] = goesOnAs.map { .string($0) }
        return JSONValue.object(o).canonical
    }

    /// The event for the message key `to` of a phone of the shop whose root key is `root`; `aux` is fixed only in tests.
    public func event(to: String, root: String, from: NostrKeys, vouched: MessageIdentity.Vouched, at: Int64, aux: Data? = nil) throws -> NostrEvent {
        try NostrEvent(createdAt: at, kind: Self.kind, tags: [["p", to], ["merchant", root], ["device", vouched.device, vouched.key.expiresAt, vouched.key.sig]],
                       content: content).signed(by: from, aux: aux)
    }

    /// A message that arrived, the device key of the phone that sent it, and the message key to answer.
    public struct Heard: Sendable {
        public var message: ChargeMessage
        public var device: String
        public var key: String
    }

    /// The message in an event of a phone of the shop whose root key is `root`; nil for anything else.
    /// The device key it names vouches for the key that signed it: whether that device key is one of the
    /// shop's is for the caller to know.
    public static func read(_ e: NostrEvent, root: String, now: Int64) -> Heard? {
        guard e.kind == kind, !root.isEmpty, let shop = e.tag("merchant"), shop.count > 1, shop[1] == root, let word = e.tag("device"), word.count == 4,
              MessageKey(pubkey: e.pubkey, expiresAt: word[2], sig: word[3]).vouched(by: word[1], now: now),
              let m = try? JSONDecoder().decode(ChargeMessage.self, from: Data(e.content.utf8)) else { return nil }
        // An ID goes into the address of a request, so it is nothing else.
        guard isPayment(m.payment), m.goesOnAs.map(isPayment) ?? true else { return nil }
        // Whoever wrote it chose its numbers, and one that does not fit ends the app: such a message has no age.
        let (age, absurd) = now.subtractingReportingOverflow(e.createdAt)
        let fresh = !absurd && (1...600).contains(m.ttl) && age <= m.ttl + MessageKey.skew && age >= -MessageKey.skew
        return m.v == 1 && fresh ? Heard(message: m, device: word[1], key: e.pubkey) : nil
    }

    private static func isPayment(_ id: String) -> Bool {
        id.hasPrefix("pi_") && id.utf8.count == 29 && id.utf8.dropFirst(3).allSatisfy { crockford.contains($0) }
    }

    private static let crockford = Set("0123456789ABCDEFGHJKMNPQRSTVWXYZ".utf8)
}

extension ChargeMessage {
    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        action = try c.decode(Action.self, forKey: .action)
        payment = try c.decode(String.self, forKey: .payment)
        amount = try c.decode(Amount.self, forKey: .amount)
        method = try c.decodeIfPresent(Method.self, forKey: .method)
        installments = try c.decodeIfPresent(Int64.self, forKey: .installments)
        display = try c.decodeIfPresent(String.self, forKey: .display)
        state = try c.decodeIfPresent(State.self, forKey: .state)
        goesOnAs = try c.decodeIfPresent(String.self, forKey: .goesOnAs)
        ttl = try c.decode(Int64.self, forKey: .ttl)
        v = try c.decode(Int64.self, forKey: .v)
    }
}
