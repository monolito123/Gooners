import Foundation

/// Where the records are: files only this app reads, out of backups.
public protocol RecordStore: Sendable {
    func names() -> [String]
    /// Nil when there is none of that name.
    func read(_ name: String) -> Data?
    func write(_ name: String, _ data: Data) throws
    func delete(_ name: String)
}

/// What is here of one Brasília day.
public struct RecordedDay: Codable, Sendable, Equatable, Identifiable {
    /// YYYY-MM-DD.
    public var date: String
    /// When the platform listed its sales, in seconds since the epoch; 0 until it has.
    public var asked: Int64 = 0
    /// It did so after the day had ended: every sale is here.
    public var whole = false
    /// Its signed statement, once it is out.
    public var statement: RecordedStatement?
    /// This phone sold something that no statement had when the phone last looked.
    public var open = false
    /// Those sales, by payment, once a statement should have had them.
    public var unlisted: [String: OwnSale] = [:]

    public var id: String { date }
    /// Something about it needs the merchant's eyes.
    public var wrong: Bool { !unlisted.isEmpty || statement?.ok == false }
}

/// A statement in the list of days: its text is in a file of its own.
public struct RecordedStatement: Codable, Sendable, Equatable {
    public var sales: Int
    public var net: Int64
    /// It passed every check on this phone (docs/03 §6.5).
    public var ok: Bool
}

/// What a customer was charged on this phone, and when the phone saw it approved.
public struct OwnSale: Codable, Sendable, Equatable {
    public var centavos: Int64
    public var at: Int64
}

/// The payments of a day, the newest first, and which of them this phone made.
public struct DaySales: Codable, Sendable, Equatable {
    public var payments: [PaymentIntent] = []
    public var own: [String: OwnSale] = [:]

    public init() {}

    /// What there is to show: not the charges that nobody paid or tried to.
    public var shown: [PaymentIntent] {
        payments.filter { $0.status != "requires_payment_method" && !($0.status == "canceled" && ($0.amountCaptured ?? 0) == 0) }
    }
    public var count: Int { payments.filter(\.sold).count }
    public var gross: Money { Money(payments.filter(\.sold).reduce(0) { $0 + ($1.amountCaptured ?? 0) }) }
    public var returned: Money { Money(payments.filter(\.sold).reduce(0) { $0 + ($1.amountRefunded ?? 0) }) }
}

/// The shop's sales and signed statements of the last `span` days, kept on the phone to be read
/// without a connection (docs/03 §7.2). They come from the platform; what this phone sells is added
/// the moment a sale ends, and is looked for in the statements afterwards: the platform cannot leave
/// one of these sales out, or change its amount, without this phone noticing.
public actor Records {
    /// How many days are kept, today among them.
    public static let span = 31
    /// Today's sales are not asked for again before this.
    static let fresh: Int64 = 60

    private struct Signed: Codable {
        var statement: NostrEvent
        var root: NostrEvent
    }

    private static let index = "index", salesOf = "sales-", statementOf = "statement-"

    private let store: RecordStore
    private let now: @Sendable () -> Int64
    /// The days there is something of, the newest first.
    public private(set) var days: [RecordedDay] { didSet { tell.yield(days) } }
    /// The same as they change, for one listener.
    public nonisolated let changes: AsyncStream<[RecordedDay]>
    private let tell: AsyncStream<[RecordedDay]>.Continuation
    private var syncing = false
    /// Counts what was forgotten: an answer that comes after that writes nothing.
    private var pairing = 0

    public init(store: RecordStore, now: @escaping @Sendable () -> Int64 = { Int64(Date().timeIntervalSince1970) }) {
        self.store = store
        self.now = now
        days = Self.read(store, Self.index) ?? []
        (changes, tell) = AsyncStream.makeStream(bufferingPolicy: .bufferingNewest(1))
        tell.yield(days)
    }

    private static func read<T: Decodable>(_ store: RecordStore, _ name: String) -> T? {
        store.read(name).flatMap { try? JSONDecoder().decode(T.self, from: $0) }
    }

    private func write<T: Encodable>(_ name: String, _ value: T) throws { try store.write(name, JSONEncoder().encode(value)) }

    private func day(_ date: String) -> RecordedDay? { days.first { $0.date == date } }

    private func update(_ date: String, _ of: Int, _ change: (inout RecordedDay) throws -> Void) throws {
        guard of == pairing else { throw CancellationError() } // this shop was forgotten
        var next = day(date) ?? RecordedDay(date: date)
        try change(&next)
        try save((days.filter { $0.date != date } + [next]).sorted { $0.date > $1.date })
    }

    private func save(_ next: [RecordedDay]) throws {
        try write(Self.index, next)
        days = next
    }

    /// A day's payments, as far as they are here.
    public func sales(_ date: String) -> DaySales { Self.read(store, Self.salesOf + date) ?? DaySales() }

    private func keep(_ date: String, _ of: Int, _ change: (inout DaySales) -> Void) throws {
        guard of == pairing else { throw CancellationError() }
        let had = sales(date)
        var next = had
        change(&next)
        for i in next.payments.indices { next.payments[i].nextAction = nil } // it is only good now
        next.payments.sort { ($0.createdAt ?? "", $0.id) > ($1.createdAt ?? "", $1.id) }
        if next != had { try write(Self.salesOf + date, next) }
    }

    /// A payment this phone took, as the platform has it: when it is approved, and again when it is undone.
    public func seen(_ p: PaymentIntent) throws {
        let at = now()
        let date = Self.day(p.createdAt.flatMap { ISO8601DateFormatter().date(from: $0) }.map { Int64($0.timeIntervalSince1970) } ?? at)
        try keep(date, pairing) { s in
            s.payments = s.payments.filter { $0.id != p.id } + [p]
            if s.own[p.id] == nil { s.own[p.id] = OwnSale(centavos: p.amountCaptured.flatMap { $0 > 0 ? $0 : nil } ?? p.amount, at: at) }
        }
        try update(date, pairing) { $0.open = true }
    }

    /// Asks the platform for all the sales of a day.
    public func ask(_ a: GoonersPayAPI.Authed, _ date: String) async throws {
        let (of, at) = (pairing, now())
        var all: [PaymentIntent] = [], more = true
        while more {
            let page = try await a.payments(on: date, after: all.last?.id)
            all += page.data
            more = page.hasMore == true && !page.data.isEmpty
        }
        let listed = all, ids = Set(all.map(\.id))
        try keep(date, of) { s in s.payments = listed + s.payments.filter { s.own[$0.id] != nil && !ids.contains($0.id) } } // its own sales stay, whatever the answer lacks
        try update(date, of) { ($0.asked, $0.whole) = (at, at >= Self.closes(date)) }
    }

    /// Brings the last days up to date: today's sales, the statements that came out, and each past
    /// day once. One request after another, the newest day first; after a failure the next time goes
    /// on from there. It never asks for a face. `keys` are the platform's, which signed the statements.
    public func sync(_ a: GoonersPayAPI.Authed, keys: Set<String>) async throws {
        if syncing { return }
        syncing = true
        defer { syncing = false }
        let today = Self.day(now())
        try trim(today)
        if await a.live, abs(now() - (day(today)?.asked ?? 0)) >= Self.fresh { try await ask(a, today) }
        try await statements(a, today, keys)
        for back in 1..<Self.span {
            guard await a.live else { return }
            let date = Self.day(today, plus: -back)
            if day(date)?.whole != true { try await ask(a, date) }
        }
        try await compare(a, today)
    }

    private func trim(_ today: String) throws {
        let first = Self.day(today, plus: 1 - Self.span)
        if days.contains(where: { $0.date < first }) { try save(days.filter { $0.date >= first }) }
        for name in store.names() where name != Self.index && name.suffix(first.count) < first { store.delete(name) }
    }

    /// Each statement is checked when it arrives; one that failed is fetched and checked again.
    private func statements(_ a: GoonersPayAPI.Authed, _ today: String, _ keys: Set<String>) async throws {
        let of = pairing, first = Self.day(today, plus: 1 - Self.span)
        guard await a.live else { return }
        for s in try await a.settlements(limit: Self.span).data where s.date >= first && day(s.date)?.statement?.ok != true {
            guard await a.live else { return }
            let signed = Signed(statement: try await a.statement(s.id), root: try await a.transparencyRoot(s.date).event)
            let merchant = await a.session.merchantId
            try update(s.date, of) {
                try write(Self.statementOf + s.date, signed)
                let checked = statement(s.date, merchantId: merchant, keys: keys)
                $0.statement = RecordedStatement(sales: checked?.lines.count ?? s.transactionCount ?? 0, net: checked?.net ?? s.net ?? 0, ok: checked?.check.ok == true)
            }
        }
    }

    /// A day's statement, checked again each time it is read; nil when it is not here, or cannot be read.
    public func statement(_ date: String, merchantId: String, keys: Set<String>) -> Statement? {
        guard let s: Signed = Self.read(store, Self.statementOf + date),
              var out = try? Statement.verify(statement: s.statement, root: s.root, merchantId: merchantId, platformKeys: keys) else { return nil }
        if out.date != date { out.check.rootSigned = false }
        return out
    }

    private struct Listed: Hashable {
        var receipt: String
        var amount: Int64
    }

    /// Looks for this phone's sales in the statements. A sale is in its day's, or in the next one
    /// when its receipt was not ready by then: once that one is out too, a sale in none was left
    /// out, or has another amount there.
    private func compare(_ a: GoonersPayAPI.Authed, _ today: String) async throws {
        let of = pairing, open = days.filter { $0.open && $0.date < today }
        guard let oldest = open.last?.date else { return }
        let merchant = await a.session.merchantId
        let listed = Set(days.filter { $0.statement != nil && $0.date >= oldest }.flatMap { d in
            (statement(d.date, merchantId: merchant, keys: [])?.lines ?? []).map { Listed(receipt: $0.receiptEventId, amount: $0.amount) }
        })
        var closed: String?
        for d in open {
            var s = sales(d.date)
            if s.payments.contains(where: { s.own[$0.id] != nil && $0.receipt?.nostrEventId == nil }), await a.live { // signed after the day was asked for
                try await ask(a, d.date)
                s = sales(d.date)
            }
            let receipts = Dictionary(s.payments.map { ($0.id, $0.receipt?.nostrEventId) }) { $1 }
            let lost = s.own.filter { id, sale in
                guard let receipt = receipts[id] ?? nil else { return true }
                return !listed.contains(Listed(receipt: receipt, amount: sale.centavos))
            }
            if !lost.isEmpty && closed == nil {
                guard let day = try await lastClosed(a, today) else { return }
                closed = day
            }
            try update(d.date, of) {
                $0.open = !lost.isEmpty
                $0.unlisted = lost.filter { Self.day($0.value.at) < closed ?? "" }
            }
        }
    }

    /// The last day whose statements are out: they come out in order.
    private func lastClosed(_ a: GoonersPayAPI.Authed, _ today: String) async throws -> String? {
        for back in 1...3 {
            guard await a.live else { return nil }
            do {
                _ = try await a.transparencyRoot(Self.day(today, plus: -back))
                return Self.day(today, plus: -back)
            } catch let e as APIError where e.status == 404 {}
        }
        return nil
    }

    /// The sales a day's statement may list, by receipt: the day's, and those of the day before.
    public func byReceipt(_ date: String) -> [String: PaymentIntent] {
        let sold = [Self.day(date, plus: -1), date].flatMap { sales($0).payments }
        return Dictionary(sold.compactMap { p in p.receipt?.nostrEventId.map { ($0, p) } }) { $1 }
    }

    /// The phone leaves the shop: nothing of it stays here.
    public func forget() {
        pairing += 1
        days = []
        store.names().forEach(store.delete)
    }

    // MARK: days

    private static let brasilia = {
        var cal = Calendar(identifier: .gregorian)
        cal.timeZone = TimeZone(identifier: "America/Sao_Paulo")!
        return cal
    }()

    /// The Brasília day of a moment, in seconds since the epoch.
    static func day(_ epoch: Int64) -> String { Wording.isoDay(Date(timeIntervalSince1970: TimeInterval(epoch))) }

    /// The day so many days after `date`, or before it.
    public static func day(_ date: String, plus days: Int) -> String {
        Wording.isoDay(noon(date).flatMap { brasilia.date(byAdding: .day, value: days, to: $0) } ?? Date(timeIntervalSince1970: 0))
    }

    private static func noon(_ date: String, hour: Int = 12) -> Date? {
        let p = date.split(separator: "-").compactMap { Int($0) }
        return p.count == 3 ? brasilia.date(from: DateComponents(year: p[0], month: p[1], day: p[2], hour: hour)) : nil
    }

    /// An hour after a day's end the last of its sales have ended too, and its statement is made.
    private static func closes(_ date: String) -> Int64 { Int64((noon(day(date, plus: 1), hour: 1) ?? .distantFuture).timeIntervalSince1970) }
}
