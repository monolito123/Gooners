import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
import XCTest
@testable import GoonersPayKit

/// Files of the phone, as a test keeps them.
final class MemoryRecords: RecordStore, @unchecked Sendable {
    private let lock = NSLock()
    private var all: [String: Data] = [:]

    func names() -> [String] { lock.withLock { all.keys.sorted() } }
    func read(_ name: String) -> Data? { lock.withLock { all[name] } }
    func write(_ name: String, _ data: Data) { lock.withLock { all[name] = data } }
    func delete(_ name: String) { lock.withLock { all[name] = nil } }
}

private struct Down: Error {}

/// The platform's payments, by the UTC moment each was created at, and the statements it has made.
private final class Host: @unchecked Sendable {
    private let lock = NSLock()
    private var payments: [String: String] = [:]
    private var made: [String: (statement: NostrEvent, root: NostrEvent)] = [:]
    /// Days whose root is out though this shop has no statement.
    private var quiet: Set<String> = []
    private var requests: [String] = []
    private var hook: (@Sendable (String) -> Int?)?
    private var time: Int64 = 0
    let key = try! NostrKeys(secret: sha256("the platform"))

    /// Thursday, 24 December 2026, 14:00 in Brasília.
    init() { at("2026-12-24T17:00:00Z") }

    static func seconds(_ utc: String) -> Int64 { Int64(ISO8601DateFormatter().date(from: utc)!.timeIntervalSince1970) }
    static func receipt(_ id: String) -> String { sha256(id).hex }

    var now: Int64 { lock.withLock { time } }
    func at(_ utc: String) { lock.withLock { time = Self.seconds(utc) } }
    func pass(_ seconds: Int64) { lock.withLock { time += seconds } }

    /// What to do before a request is answered: a status answers it.
    func before(_ f: (@Sendable (String) -> Int?)?) { lock.withLock { hook = f } }
    func asked(_ line: String) -> Int { lock.withLock { requests.filter { $0.contains(line) }.count } }
    var lines: [String] { lock.withLock { requests } }
    func close(_ days: String...) { lock.withLock { quiet.formUnion(days) } }
    func clear() { lock.withLock { payments = [:] } }
    func forgetRequests() { lock.withLock { requests = [] } }
    func statement(_ date: String) -> (statement: NostrEvent, root: NostrEvent) { lock.withLock { made[date]! } }
    func state(_ date: String, _ pair: (statement: NostrEvent, root: NostrEvent)) { lock.withLock { made[date] = pair } }

    /// A payment the platform has: `at` is UTC.
    func pay(_ id: String, _ at: String, _ amount: Int, _ status: String = "captured", more: String = "", signed: Bool = true) {
        let captured = ["failed", "requires_action"].contains(status) ? 0 : amount
        let receipt = signed ? #"{"nostr_event_id":"\#(Self.receipt(id))","claim_url":"https://r.example/c#k=\#(id)"}"# : "null"
        let json = #"{"id":"\#(id)","status":"\#(status)","amount":\#(amount),"amount_captured":\#(captured),"merchant_id":"mer_1","channel":"card_present","#
            + #""installments":{"count":1,"type":"none"},"created_at":"\#(at)","receipt":\#(receipt),"#
            + #""latest_attempt":{"type":"card","card":{"brand":"visa","last4":"1111","funding":"credit"}},"next_action":{"type":"none"}\#(more)}"#
        lock.withLock { payments[at] = json }
    }

    func payment(_ id: String) -> PaymentIntent {
        let json = lock.withLock { payments.values.first { $0.contains("\"\(id)\"") }! }
        return try! GoonersPayAPI.decoder.decode(PaymentIntent.self, from: Data(json.utf8))
    }

    func root(_ date: String, _ hash: String) -> NostrEvent {
        try! NostrEvent(pubkey: key.publicKeyHex, createdAt: 1, kind: 7715, tags: [], content: #"{"date":"\#(date)","root":"\#(hash)","tree_size":1,"v":1}"#).signed(by: key)
    }

    /// The day's statement with these sales, signed and in a public log of its own.
    func state(_ date: String, _ sales: [(id: String, amount: Int64)], by: NostrKeys? = nil) {
        let by = by ?? key
        let gross = sales.reduce(0) { $0 + $1.amount }, fees = Int64(10 * sales.count)
        var body: [String: JSONValue] = [
            "v": .int(1), "merchant_id": .string("mer_1"), "date": .string(date), "currency": .string("BRL"), "receipts_root": .string("00"),
            "lines": .array(sales.map { .object(["receipt_event_id": .string(Self.receipt($0.id)), "amount": .int($0.amount), "fee": .int(10), "settles": .string("standard")]) }),
            "totals": .object(["gross": .int(gross), "fees": .int(fees), "refunds": .int(0), "chargebacks": .int(0), "net": .int(gross - fees)]),
        ]
        let commitment = sha256(JSONValue.object(body).canonical).hex
        let salt = String(repeating: "5a", count: 32)
        let root = root(date, Merkle.leafHash(Merkle.statementLeafData(saltHex: salt, commitmentHex: commitment)).hex)
        body["statement_commitment"] = .string(commitment)
        body["transparency"] = .object(["leaf_salt": .string(salt), "leaf_index": .int(0), "tree_size": .int(1), "audit_path": .array([]), "root_event_id": .string(root.id)])
        let e = try! NostrEvent(pubkey: by.publicKeyHex, createdAt: 1, kind: 7713, tags: [], content: JSONValue.object(body).canonical).signed(by: by)
        state(date, (e, root))
    }

    private func json(_ e: NostrEvent) -> String { String(decoding: try! JSONEncoder().encode(e), as: UTF8.self) }

    func answer(_ r: URLRequest) -> (Int, String) {
        let c = URLComponents(url: r.url!, resolvingAgainstBaseURL: false)!
        let q = Dictionary(uniqueKeysWithValues: (c.queryItems ?? []).map { ($0.name, $0.value!) })
        let line = c.path + (c.query.map { "?" + $0 } ?? "")
        let hook = lock.withLock { requests.append(line); return self.hook }
        if let status = hook?(line) { return (status, "{}") }
        return lock.withLock {
            if c.path == "/v1/payment-intents" {
                precondition(q["from"] == q["to"])
                let day = payments.sorted { $0.key > $1.key }.filter { Records.day(Self.seconds($0.key)) == q["from"] }.map(\.value)
                let left = q["starting_after"].map { after in day.drop { !$0.contains("\"\(after)\"") }.dropFirst() } ?? day[...]
                return (200, #"{"data":[\#(left.prefix(2).joined(separator: ","))],"has_more":\#(left.count > 2)}"#) // short pages
            }
            if c.path == "/v1/settlements" {
                let all = made.keys.sorted(by: >).map { #"{"id":"st_\#($0)","merchant_id":"mer_1","date":"\#($0)","transaction_count":7,"net":7}"# }
                return (200, #"{"data":[\#(all.joined(separator: ","))],"has_more":false}"#)
            }
            if c.path.hasPrefix("/v1/settlements/") { return (200, json(made[String(c.path.dropFirst("/v1/settlements/st_".count).prefix(10))]!.statement)) }
            let date = String(c.path.dropFirst("/v1/transparency/".count))
            guard let root = made[date]?.root ?? (quiet.contains(date) ? root(date, String(repeating: "00", count: 32)) : nil) else {
                return (404, #"{"title":"x","status":404,"code":"not_found"}"#)
            }
            return (200, #"{"date":"\#(date)","tree_size":1,"root":"00","event":\#(json(root))}"#)
        }
    }
}

/// Carries the requests to the host of their address instead of the network.
private final class Line: URLProtocol {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var hosts: [String: Host] = [:]

    static func address(of host: Host) -> String {
        let name = UUID().uuidString.lowercased() + ".example"
        lock.withLock { hosts[name] = host }
        return "https://" + name
    }

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() {
        let (status, body) = Self.lock.withLock({ Self.hosts[request.url!.host!]! }).answer(request)
        client?.urlProtocol(self, didReceive: HTTPURLResponse(url: request.url!, statusCode: status, httpVersion: "HTTP/1.1", headerFields: nil)!, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: Data(body.utf8))
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() {}
}

/// One phone of the shop, and the platform it asks.
private struct Phone {
    let host = Host()
    let files = MemoryRecords()
    let records: Records
    let a: GoonersPayAPI.Authed

    init() {
        records = Records(store: files, now: { [host] in host.now })
        a = Self.session(host, 100 * 86_400)
    }

    static func session(_ host: Host, _ expiresIn: Int64) -> GoonersPayAPI.Authed {
        let c = URLSessionConfiguration.ephemeral
        c.protocolClasses = [Line.self]
        let api = GoonersPayAPI(baseURL: Line.address(of: host), session: URLSession(configuration: c), clock: { host.now })
        return api.authed(deviceKey: { throw Down() }, dpop: SoftwareP256Signer(),
                          session: Session(sessionToken: "t", tokenType: "DPoP", expiresIn: expiresIn, merchantId: "mer_1", deviceId: "dev_1", terminalId: "T0000001", accountId: "acc_1"))
    }

    var keys: Set<String> { [host.key.publicKeyHex] }

    func sync(_ r: Records? = nil, with other: GoonersPayAPI.Authed? = nil) async throws { try await (r ?? records).sync(other ?? a, keys: keys) }
    func day(_ date: String) async -> RecordedDay? { await records.days.first { $0.date == date } }
    func sales(_ date: String) async -> DaySales { await records.sales(date) }

    /// This phone sold it, just now.
    func sell(_ id: String, _ at: String, _ amount: Int, signed: Bool = true) async throws {
        host.pay(id, at, amount, signed: signed)
        host.at(at)
        try await records.seen(host.payment(id))
    }
}

/// Past sales and statements on the phone (docs/03 §7.2): read without a connection, and compared with what the phone sold.
/// The Android core has the same tests (RecordsTest.kt).
final class RecordsTests: XCTestCase {
    private let zone = TimeZone(identifier: "America/Sao_Paulo")!
    private func today(_ iso: String) -> DateComponents {
        let p = iso.split(separator: "-").compactMap { Int($0) }
        return DateComponents(year: p[0], month: p[1], day: p[2])
    }

    func testTheLastDaysOpenWithoutAConnection() async throws {
        let p = Phone(), h = p.host
        h.pay("pi_1", "2026-12-24T12:00:00Z", 1_000)
        h.pay("pi_8", "2026-12-24T12:30:00Z", 100, "refunded", more: #","amount_refunded":100"#)
        h.pay("pi_2", "2026-12-24T13:00:00Z", 2_000, "partially_refunded", more: #","amount_refunded":500"#)
        h.pay("pi_3", "2026-12-24T14:00:00Z", 4_000, "failed")
        h.pay("pi_4", "2026-12-24T15:00:00Z", 8_000, "requires_payment_method")
        h.pay("pi_5", "2026-12-24T02:59:59Z", 16_000) // 23:59:59 of the 23rd in Brasília
        h.pay("pi_6", "2026-11-24T12:00:00Z", 32_000) // the first of the 31 days
        h.pay("pi_7", "2026-11-23T12:00:00Z", 64_000) // the day before it
        h.state("2026-12-23", [("pi_5", 16_000)])
        try await p.sync()

        let offline = Records(store: p.files, now: { h.now }) // the app was closed since
        let now = await offline.sales("2026-12-24")
        XCTAssertEqual(now.payments.map(\.id), ["pi_4", "pi_3", "pi_2", "pi_8", "pi_1"])
        XCTAssertEqual(now.shown.map(\.id), ["pi_3", "pi_2", "pi_8", "pi_1"])
        XCTAssertEqual(now.count, 3)
        XCTAssertEqual(now.gross, Money(3_100))
        XCTAssertEqual(now.returned, Money(600))
        XCTAssertNil(now.payments[0].nextAction, "what is only good now is not kept")
        XCTAssertEqual(now.payments[4].receipt?.claimUrl, "https://r.example/c#k=pi_1")
        XCTAssertEqual(Wording.paidBy(now.payments[4]), "Crédito · Visa •••• 1111")
        let (yesterday, first, days) = await (offline.sales("2026-12-23"), offline.sales("2026-11-24"), offline.days)
        XCTAssertEqual(yesterday.payments.map(\.id), ["pi_5"])
        XCTAssertEqual(first.payments.map(\.id), ["pi_6"])
        XCTAssertEqual(days.count, 31)
        XCTAssertEqual(days[0], RecordedDay(date: "2026-12-24", asked: h.now))
        XCTAssertEqual(days[1], RecordedDay(date: "2026-12-23", asked: h.now, whole: true, statement: RecordedStatement(sales: 1, net: 15_990, ok: true)))
        let read = await offline.statement("2026-12-23", merchantId: "mer_1", keys: p.keys)
        let s = try XCTUnwrap(read)
        XCTAssertTrue(s.check.ok, "\(s.check)")
        for day in ["2026-12-23", "2026-12-24"] { // the second lists what came a day late
            let sold = await offline.byReceipt(day)
            XCTAssertEqual(sold[s.lines[0].receiptEventId]?.id, "pi_5")
        }
        let none = await offline.statement("2026-12-22", merchantId: "mer_1", keys: p.keys)
        XCTAssertNil(none)
        XCTAssertEqual(h.asked("2026-11-23"), 0)
    }

    func testOnlyWhatMayHaveChangedIsAskedForAgain() async throws {
        let p = Phone(), h = p.host
        try await p.sync()
        XCTAssertEqual(h.asked("/v1/payment-intents?from="), 31)
        h.state("2026-12-23", [])
        try await p.sync() // nothing is a minute old yet
        XCTAssertEqual(h.asked("/v1/payment-intents?from="), 31)
        XCTAssertEqual(h.asked("/v1/settlements/st_2026-12-23/statement"), 1)
        h.pass(60)
        try await p.sync()
        XCTAssertEqual(h.asked("from=2026-12-24"), 2)
        XCTAssertEqual(h.asked("from=2026-12-23"), 1)
        XCTAssertEqual(h.asked("/v1/settlements/st_2026-12-23/statement"), 1)
        // The 24th ends: at half past midnight its last sales may still be under way.
        h.at("2026-12-25T03:30:00Z")
        try await p.sync()
        var ended = await p.day("2026-12-24")
        XCTAssertEqual(ended?.whole, false)
        h.at("2026-12-25T04:00:00Z")
        try await p.sync()
        ended = await p.day("2026-12-24")
        XCTAssertEqual(ended?.whole, true)
        h.pass(60)
        try await p.sync()
        XCTAssertEqual(h.asked("from=2026-12-24"), 4)
        XCTAssertEqual(h.asked("from=2026-12-23"), 1)
        // A day on the screen is asked for whatever it is.
        h.pay("pi_1", "2026-12-23T12:00:00Z", 1_000, "refunded")
        try await p.records.ask(p.a, "2026-12-23")
        let again = await p.sales("2026-12-23")
        XCTAssertEqual(again.payments.map(\.status), ["refunded"])
    }

    func testAfterAFailureItGoesOnFromThere() async throws {
        let p = Phone(), h = p.host
        h.before { $0.contains("from=2026-12-20") ? 503 : nil }
        do {
            try await p.sync()
            XCTFail("it said nothing of the failure")
        } catch let e as APIError { XCTAssertEqual(e.status, 503) }
        var (got, not) = await (p.day("2026-12-21"), p.day("2026-12-20"))
        XCTAssertEqual(got?.whole, true)
        XCTAssertNil(not)
        h.before(nil)
        try await p.sync()
        XCTAssertEqual(h.asked("from=2026-12-21"), 1)
        (got, not) = await (p.day("2026-12-20"), p.day("2026-11-24"))
        XCTAssertTrue(got?.whole == true && not?.whole == true)
    }

    func testNobodyIsAskedForAFace() async throws {
        let p = Phone(), h = p.host
        try await p.sync(with: Phone.session(h, 20)) // it ends in less than the half minute a request may take
        XCTAssertEqual(h.lines, [])
        let ends = Phone.session(h, 100)
        h.before { line in
            if line.contains("from=2026-12-22") { h.pass(80) }
            return nil
        }
        try await p.sync(with: ends)
        let (last, next) = await (p.day("2026-12-22"), p.day("2026-12-21"))
        XCTAssertEqual(last?.whole, true)
        XCTAssertNil(next)
    }

    func testWhatThisPhoneSoldIsHereAtOnce() async throws {
        let p = Phone(), h = p.host
        try await p.sync()
        try await p.sell("pi_1", "2026-12-24T17:10:00Z", 1_000)
        var s = await p.sales("2026-12-24")
        XCTAssertEqual(s.payments.map(\.id), ["pi_1"])
        // The cashier cancels it: the same payment, as it is now. What the customer was charged stays written down.
        h.pass(10)
        var undone = h.payment("pi_1")
        (undone.status, undone.amount) = ("canceled", 1)
        try await p.records.seen(undone)
        s = await p.sales("2026-12-24")
        XCTAssertEqual(s.payments.map(\.status), ["canceled"])
        XCTAssertEqual(s.own, ["pi_1": OwnSale(centavos: 1_000, at: h.now - 10)])
        // The platform's list lacks it: it stays, and another phone's sale comes beside it.
        h.clear()
        h.pay("pi_2", "2026-12-24T17:20:00Z", 2_000)
        h.pass(60)
        try await p.sync()
        s = await p.sales("2026-12-24")
        XCTAssertEqual(s.payments.map(\.id), ["pi_2", "pi_1"])
        XCTAssertEqual(Set(s.own.keys), ["pi_1"])
        XCTAssertEqual(h.asked("/v1/transparency/"), 0, "today's are in no statement yet")
        // Of the other phones' sales it shows what the list has now.
        h.clear()
        h.pass(60)
        try await p.sync()
        s = await p.sales("2026-12-24")
        XCTAssertEqual(s.payments.map(\.id), ["pi_1"])
        h.pay("pi_2", "2026-12-24T17:20:00Z", 2_000)
        h.pass(60)
        try await p.sync()
        // What was charged is what was captured.
        var less = h.payment("pi_2")
        (less.id, less.amountCaptured) = ("pi_3", 1_900)
        try await p.records.seen(less)
        s = await p.sales("2026-12-24")
        XCTAssertEqual(s.own["pi_3"], OwnSale(centavos: 1_900, at: h.now))
        XCTAssertEqual(s.payments.map(\.id), ["pi_3", "pi_2", "pi_1"])
    }

    func testASaleOfThisPhoneIsLookedForInTheStatements() async throws {
        let p = Phone(), h = p.host
        try await p.sell("pi_0", "2026-12-23T17:10:00Z", 500)
        h.state("2026-12-23", [("pi_0", 500)])
        try await p.sell("pi_1", "2026-12-24T17:10:00Z", 1_000)
        try await p.sell("pi_2", "2026-12-24T17:20:00Z", 2_000) // its receipt is ready only the day after
        try await p.sell("pi_3", "2026-12-24T17:30:00Z", 3_000)
        try await p.sell("pi_4", "2026-12-24T17:40:00Z", 4_000)
        // The 24th's statement is out, and what it lacks may be in the 25th's.
        h.state("2026-12-24", [("pi_1", 1_000), ("pi_4", 3_999)])
        h.at("2026-12-25T05:00:00Z")
        try await p.sync()
        var d = await p.day("2026-12-24")
        XCTAssertEqual(d?.unlisted, [:])
        d = await p.day("2026-12-23")
        XCTAssertEqual(d?.open, false, "the day before is settled")
        XCTAssertEqual(h.asked("/v1/transparency/2026-12-25"), 0, "not asked for before it can matter")
        // Two days later, and the 25th is not closed yet.
        h.at("2026-12-26T03:20:00Z")
        try await p.sync()
        d = await p.day("2026-12-24")
        XCTAssertEqual(d?.unlisted, [:])
        // It is: one sale came in it, one is nowhere, one has another amount.
        h.state("2026-12-25", [("pi_2", 2_000)])
        h.at("2026-12-26T05:00:00Z")
        try await p.sync()
        d = await p.day("2026-12-24")
        let lost = try XCTUnwrap(d?.unlisted)
        XCTAssertEqual(Set(lost.keys), ["pi_3", "pi_4"])
        XCTAssertEqual(Wording.unlisted(Array(lost.values), today: today("2026-12-26")),
                       "2 vendas feitas neste celular faltam nos extratos, ou estão lá com outro valor: R$\u{00A0}70,00 no total, a primeira 24/12. Fale com o suporte.")
        // Whoever left them out puts them into a later statement.
        h.state("2026-12-26", [("pi_3", 3_000), ("pi_4", 4_000)])
        h.at("2026-12-27T05:00:00Z")
        try await p.sync()
        d = await p.day("2026-12-24")
        XCTAssertEqual(d?.unlisted, [:])
        XCTAssertEqual(d?.open, false)
        h.forgetRequests()
        h.pass(60)
        try await p.sync()
        XCTAssertEqual(h.asked("/v1/transparency/"), 0, "it looks no more")
    }

    func testAReceiptSignedLateIsLookedForToo() async throws {
        let p = Phone(), h = p.host
        try await p.sell("pi_1", "2026-12-23T17:10:00Z", 1_000, signed: false) // the signer is down
        try await p.sell("pi_2", "2026-12-24T17:10:00Z", 2_000, signed: false)
        h.close("2026-12-23", "2026-12-24")
        h.at("2026-12-25T05:00:00Z")
        try await p.sync()
        var d = await p.day("2026-12-23")
        XCTAssertEqual(d.map { Set($0.unlisted.keys) }, ["pi_1"], "in no statement yet")
        // Both receipts are signed that morning, when the phone has the two days already, and go into the next statement.
        h.pay("pi_1", "2026-12-23T17:10:00Z", 1_000)
        h.pay("pi_2", "2026-12-24T17:10:00Z", 2_000)
        h.state("2026-12-25", [("pi_1", 1_000), ("pi_2", 2_000)])
        h.at("2026-12-26T05:00:00Z")
        h.before { line in
            if line.contains("from=2026-12-24") { h.pass(80) }
            return nil
        }
        try await p.sync(with: Phone.session(h, 100)) // it ends after the first of the two
        d = await p.day("2026-12-24")
        XCTAssertEqual(d?.open, false)
        d = await p.day("2026-12-23")
        XCTAssertEqual(d?.open, true)
        h.before(nil)
        try await p.sync()
        d = await p.day("2026-12-23")
        XCTAssertTrue(d?.open == false && d?.wrong == false)
    }

    func testADayWithoutAStatementCountsToo() async throws {
        let p = Phone(), h = p.host
        try await p.sell("pi_1", "2026-12-24T17:10:00Z", 1_000)
        h.close("2026-12-24", "2026-12-25") // closed, and this shop has nothing in either
        h.at("2026-12-26T05:00:00Z")
        try await p.sync()
        let d = await p.day("2026-12-24")
        XCTAssertEqual(d?.unlisted, ["pi_1": OwnSale(centavos: 1_000, at: Host.seconds("2026-12-24T17:10:00Z"))])
        XCTAssertEqual(Wording.unlisted(Array(d!.unlisted.values), today: today("2026-12-26")),
                       "1 venda feita neste celular falta nos extratos, ou está lá com outro valor: R$\u{00A0}10,00, 24/12. Fale com o suporte.")
    }

    func testASaleApprovedDaysLaterIsNotMissedTooSoon() async throws {
        let p = Phone(), h = p.host
        // A crypto payment of the 24th that was held for a check until the 26th.
        h.pay("pi_1", "2026-12-24T17:10:00Z", 1_000)
        h.at("2026-12-26T17:00:00Z")
        try await p.records.seen(h.payment("pi_1"))
        h.close("2026-12-24", "2026-12-25", "2026-12-26")
        h.at("2026-12-27T05:00:00Z")
        try await p.sync()
        var d = await p.day("2026-12-24")
        XCTAssertEqual(d?.unlisted, [:], "it may be in the 27th's")
        XCTAssertEqual(d?.open, true)
        h.close("2026-12-27")
        h.at("2026-12-28T05:00:00Z")
        try await p.sync()
        d = await p.day("2026-12-24")
        XCTAssertEqual(d.map { Set($0.unlisted.keys) }, ["pi_1"])
    }

    func testAStatementThatDoesNotCheckOutIsSaid() async throws {
        let p = Phone(), h = p.host
        h.state("2026-12-22", [("pi_1", 1_000)], by: try NostrKeys(secret: sha256("somebody else")))
        h.state("2026-12-21", [("pi_2", 2_000)])
        let other = h.statement("2026-12-21")
        h.state("2026-12-20", other) // another day's, with its own root
        var none = other.statement
        none.content = "no statement"
        h.state("2026-12-19", (none, other.root))
        try await p.sync()
        func statement(_ date: String) async -> RecordedStatement? { await p.day(date)?.statement }
        var s = await statement("2026-12-22")
        XCTAssertEqual(s, RecordedStatement(sales: 1, net: 990, ok: false))
        s = await statement("2026-12-21")
        XCTAssertEqual(s, RecordedStatement(sales: 1, net: 1_990, ok: true))
        s = await statement("2026-12-20")
        XCTAssertEqual(s, RecordedStatement(sales: 1, net: 1_990, ok: false))
        s = await statement("2026-12-19")
        XCTAssertEqual(s, RecordedStatement(sales: 7, net: 7, ok: false), "the platform's own figures")
        let (wrong, unread) = await (p.records.statement("2026-12-20", merchantId: "mer_1", keys: p.keys), p.records.statement("2026-12-19", merchantId: "mer_1", keys: p.keys))
        XCTAssertEqual(wrong?.check.ok, false)
        XCTAssertNil(unread)
        // It is asked for again until it does.
        h.state("2026-12-22", [("pi_1", 1_000)])
        try await p.sync()
        s = await statement("2026-12-22")
        XCTAssertEqual(s, RecordedStatement(sales: 1, net: 990, ok: true))
        XCTAssertEqual(h.asked("/v1/settlements/st_2026-12-21/statement"), 1)
        XCTAssertEqual(h.asked("/v1/settlements/st_2026-12-20/statement"), 2)
        XCTAssertEqual(Wording.failedStatements(["2026-12-20"], today: today("2026-12-24")), "O extrato de 20/12 não conferiu. Não use esse extrato e fale com o suporte.")
        XCTAssertEqual(Wording.failedStatements(["2026-12-23", "2026-12-20"], today: today("2026-12-24")),
                       "2 extratos não conferiram: ontem, 20/12. Não use esses extratos e fale com o suporte.")
    }

    func testOldDaysGoAway() async throws {
        let p = Phone(), h = p.host
        try await p.sell("pi_1", "2026-12-24T17:10:00Z", 1_000)
        h.state("2026-12-23", [("pi_0", 500)])
        try await p.sync()
        XCTAssertTrue(p.files.names().contains("sales-2026-12-24") && p.files.names().contains("statement-2026-12-23"))
        h.at("2027-01-23T12:00:00Z") // the 24th is the first of the 31 days
        try await p.sync()
        XCTAssertEqual(p.files.names(), ["index", "sales-2026-12-24"])
        var last = await p.records.days.last?.date
        XCTAssertEqual(last, "2026-12-24")
        h.at("2027-01-24T12:00:00Z")
        h.before { _ in 503 } // whether or not the platform answers
        try? await p.sync()
        XCTAssertEqual(p.files.names(), ["index"])
        last = await p.records.days.last?.date
        XCTAssertEqual(last, "2026-12-25")
    }

    func testAShopThatIsLeftLeavesNothing() async throws {
        let p = Phone(), h = p.host
        try await p.sell("pi_1", "2026-12-24T17:10:00Z", 1_000)
        h.state("2026-12-23", [("pi_0", 500)])
        h.pay("pi_9", "2026-12-22T17:10:00Z", 700)
        // It is forgotten while an answer is on its way: a day's sales, or a statement.
        var days: [RecordedDay] = []
        for last in ["from=2026-12-22", "/v1/transparency/2026-12-23"] {
            h.before { [records = p.records] line in
                guard line.contains(last) else { return nil }
                let done = DispatchSemaphore(value: 0)
                Task { await records.forget(); done.signal() }
                done.wait()
                return nil
            }
            do {
                try await p.sync()
                XCTFail("it went on: \(last)")
            } catch is CancellationError {}
            XCTAssertEqual(p.files.names(), [], last)
            days = await p.records.days
            XCTAssertEqual(days, [], last)
        }
        h.before(nil)
        try await p.sync() // the next shop's
        days = await p.records.days
        XCTAssertEqual(days.count, 31)
        let s = await p.sales("2026-12-24")
        XCTAssertEqual(s.own, [:])
    }

    func testADamagedFileIsReplaced() async throws {
        let p = Phone(), h = p.host
        try await p.sell("pi_1", "2026-12-24T17:10:00Z", 1_000)
        p.files.write("index", Data("{".utf8))
        let again = Records(store: p.files, now: { h.now })
        let days = await again.days
        XCTAssertEqual(days, [])
        try await p.sync(again)
        var s = await again.sales("2026-12-24")
        XCTAssertEqual(Set(s.own.keys), ["pi_1"], "what this phone sold is still known")
        p.files.write("sales-2026-12-24", Data("[]".utf8))
        s = await again.sales("2026-12-24")
        XCTAssertEqual(s, DaySales())
        h.pass(60)
        try await p.sync(again)
        s = await again.sales("2026-12-24")
        XCTAssertEqual(s.payments.map(\.id), ["pi_1"])
    }

    /// The screen hears of each change, and of what was here when it opened.
    func testTheScreenHearsOfChanges() async throws {
        let p = Phone()
        var heard = p.records.changes.makeAsyncIterator()
        var days = await heard.next()
        XCTAssertEqual(days, [])
        try await p.sell("pi_1", "2026-12-24T17:10:00Z", 1_000)
        days = await heard.next()
        XCTAssertEqual(days?.map(\.date), ["2026-12-24"])
        await p.records.forget()
        days = await heard.next()
        XCTAssertEqual(days, [])
    }

    func testTheWordsForADay() throws {
        let h = Host(), now = h.now
        let at = Date(timeIntervalSince1970: TimeInterval(now))
        let own = "Sem conexão. Aqui aparecem só as vendas feitas neste celular."
        XCTAssertEqual(Wording.kept(nil, now: at, zone: zone), own)
        XCTAssertEqual(Wording.kept(RecordedDay(date: "2026-12-24", open: true), now: at, zone: zone), own)
        XCTAssertEqual(Wording.kept(RecordedDay(date: "2026-12-24", asked: now - 60), now: at, zone: zone), "Guardado neste celular hoje às 13:59. O que veio depois pode faltar.")
        XCTAssertEqual(Wording.kept(RecordedDay(date: "2026-12-22", asked: now - 86_400, whole: true), now: at, zone: zone), "Guardado neste celular ontem às 14:00.")
        XCTAssertEqual(Wording.sold(1, Money(1_000)), "1 venda · R$\u{00A0}10,00")
        XCTAssertEqual(Wording.sold(12, Money(123_456)), "12 vendas · R$\u{00A0}1.234,56")
        XCTAssertEqual(Wording.cashApart(0, .zero), "As vendas em dinheiro não entram nesta lista.")
        XCTAssertEqual(Wording.cashApart(2, Money(1_500)), "Em dinheiro, neste celular: 2 vendas · R$\u{00A0}15,00, fora desta lista.")
        h.pay("pi_1", "2026-12-24T12:00:00Z", 1_000)
        var p = h.payment("pi_1")
        p.installments?.count = 3
        XCTAssertEqual(Wording.paidBy(p), "Crédito · Visa •••• 1111 · 3×")
        p.latestAttempt = nil
        p.installments = nil
        XCTAssertEqual(Wording.paidBy(p), "Cartão")
        p.channel = "pix"
        XCTAssertEqual(Wording.paidBy(p), "Pix")
    }
}
