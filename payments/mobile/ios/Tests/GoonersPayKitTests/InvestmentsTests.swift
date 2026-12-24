import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
import XCTest
@testable import GoonersPayKit

/// The platform's part in an order at B3, as a test tells it.
private final class Desk: @unchecked Sendable {
    enum Answer {
        case ok(String)
        case refused(Int, String, String = "")
        /// Somebody else's answer on the way, such as a gateway's.
        case page(Int)
        case lost
    }

    struct Request {
        var line: String
        var key: String?
        var body: String
    }

    private let lock = NSLock()
    private var scripted: [String: Answer] = [:]
    private var requests: [Request] = []
    private var listed: [String] = []
    private var time: Int64 = 1_000
    private var faces = 0

    /// The merchant's orders as the platform lists them.
    var orders: [String] {
        get { lock.withLock { listed } }
        set { lock.withLock { listed = newValue } }
    }

    var now: Int64 { lock.withLock { time } }
    func pass(_ seconds: Int64) { lock.withLock { time += seconds } }
    /// How often the device key was asked for.
    var logins: Int { lock.withLock { faces } }
    func login() { lock.withLock { faces += 1 } }

    func on(_ line: String, _ answer: Answer?) { lock.withLock { scripted[line] = answer } }
    /// The requests for "METHOD /path?query".
    func asked(_ line: String) -> [Request] { lock.withLock { requests.filter { $0.line == line } } }
    var silent: Bool { lock.withLock { requests.isEmpty } }

    static func order(_ id: String, _ status: String = "executed", side: String = "buy", quantity: Int = 150, more: String = "") -> String {
        #"{"id":"\#(id)","ticker":"PETR4","side":"\#(side)","quantity":\#(quantity),"total":577674,"status":"\#(status)","settles_on":"2026-12-29"\#(more)}"#
    }

    static func quote(_ last: String = "38.50") -> String {
        #"{"ticker":"PETR4","name":"PETROBRAS PN","kind":"share","lot":100,"last":"\#(last)","at":"2026-12-23T17:32:00Z","market_open":true,"#
            + #""estimate":{"side":"buy","quantity":150,"gross":577500,"fees":174,"total":577674,"set_aside":589224,"settles_on":"2026-12-29"}}"#
    }

    func answer(_ r: URLRequest) -> Answer {
        let path = "\(r.httpMethod!) \(r.url!.path)"
        let script = lock.withLock {
            requests.append(Request(line: path + (r.url!.query.map { "?" + $0 } ?? ""), key: r.value(forHTTPHeaderField: "Idempotency-Key"), body: Self.body(r)))
            return scripted[path]
        }
        if let script { return script }
        switch path {
        case "GET /v1/investments/positions": return .ok(#"{"positions":[],"orders":[\#(orders.joined(separator: ","))],"available":true}"#)
        case "GET /v1/investments/profile": return .refused(404, "investor_profile_missing")
        case "GET /v1/investments/quotes/PETR4": return .ok(Self.quote())
        case "POST /v1/investments/orders":
            orders.insert(Self.order("inv_1"), at: 0)
            return .ok(Self.order("inv_1"))
        default: return .refused(404, "not_found")
        }
    }

    private static func body(_ r: URLRequest) -> String {
        if let b = r.httpBody { return String(decoding: b, as: UTF8.self) }
        guard let s = r.httpBodyStream else { return "" }
        s.open()
        defer { s.close() }
        var out = Data(), part = [UInt8](repeating: 0, count: 4096)
        while case let n = s.read(&part, maxLength: part.count), n > 0 { out.append(contentsOf: part[..<n]) }
        return String(decoding: out, as: UTF8.self)
    }
}

/// Carries the requests to the desk instead of the network.
private final class Line: URLProtocol {
    nonisolated(unsafe) static var desk = Desk()

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() {
        let (status, body): (Int, String)
        switch Self.desk.answer(request) {
        case .lost: return client!.urlProtocol(self, didFailWithError: URLError(.networkConnectionLost))
        case let .ok(json): (status, body) = (200, json)
        case let .page(code): (status, body) = (code, "<html></html>")
        case let .refused(code, problem, detail): (status, body) = (code, #"{"title":"x","status":\#(code),"code":"\#(problem)","detail":"\#(detail)"}"#)
        }
        client?.urlProtocol(self, didReceive: HTTPURLResponse(url: request.url!, statusCode: status, httpVersion: "HTTP/1.1", headerFields: nil)!, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: Data(body.utf8))
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() {}
}

/// The owner's phone at the B3 card.
@MainActor private final class Owner {
    let desk = Desk()
    let i: Investments
    let a: GoonersPayAPI.Authed
    var faces = 0

    struct NoFace: Error {}

    init() {
        Line.desk = desk
        let c = URLSessionConfiguration.ephemeral
        c.protocolClasses = [Line.self]
        let api = GoonersPayAPI(baseURL: "https://api.goonerspay.example", session: URLSession(configuration: c), clock: { [desk] in desk.now })
        i = Investments(every: .milliseconds(20), now: { [desk] in desk.now })
        a = api.authed(deviceKey: { [desk] in desk.login(); throw NoFace() }, dpop: SoftwareP256Signer(),
                       session: Session(sessionToken: "t", tokenType: "DPoP", expiresIn: 100_000, merchantId: "mer_1", deviceId: "dev_1",
                                        terminalId: "T0000001", accountId: "acc_1"))
    }

    func quoted() async throws { try await i.quote(a, side: "buy", ticker: " petr4f", quantity: "150") }
    func confirm() async throws { try await i.confirm(a) { faces += 1 } }

    /// Confirms what should fail, and returns how.
    func failure() async -> Error? {
        do { try await confirm() } catch { return error }
        return nil
    }

    /// The orders asked for, by their keys.
    var placed: Set<String> { Set(desk.asked("POST /v1/investments/orders").compactMap(\.key)) }
    var looks: Int { desk.asked("GET /v1/investments/positions").count }
}

/// Buying and selling at B3 from the owner's phone (docs/05 §2.9): one order, whatever happens to its answer.
final class InvestmentsTests: XCTestCase {
    private struct TooLate: Error {}
    private let orders = "POST /v1/investments/orders"

    @MainActor private func until(_ what: () -> Bool) async throws {
        for _ in 0..<6000 { // half a minute, for a cold, busy machine
            if what() { return }
            try await Task.sleep(for: .milliseconds(5))
        }
        throw TooLate()
    }

    func testCodesAndQuantitiesAsPeopleTypeThem() {
        for (typed, code) in ["petr4 ": "PETR4", "PETR4F": "PETR4", "b3sa3": "B3SA3", "M1TA34": "M1TA34", "KLBN11F": "KLBN11", "BOVA11": "BOVA11"] {
            XCTAssertEqual(Investments.ticker(typed), code, typed)
        }
        for typed in ["", "PETR", "PETR4 VALE3", "../PETR4", "PETROBRAS", "PETR4?x", "PÉTR4"] { XCTAssertNil(Investments.ticker(typed), typed) }
        for (typed, n) in ["150": 150, " 1 ": 1, "1.000": 1_000, "1.000.000": 1_000_000] as [String: Int64] { XCTAssertEqual(Investments.quantity(typed), n, typed) }
        for typed in ["", "0", "-1", "1,5", "1.5", "10.00", "1.000.001", "99999999999999999999", "dez"] { XCTAssertNil(Investments.quantity(typed), typed) }
    }

    @MainActor
    func testThePriceFirstThenTheFaceThenTheOrder() async throws {
        let o = Owner(), i = o.i
        o.desk.orders = [Desk.order("inv_0")]
        try await o.quoted()
        let d = try XCTUnwrap(i.draft)
        XCTAssertEqual(d.quote.ticker, "PETR4")
        XCTAssertEqual(d.estimate.total, 577_674)
        XCTAssertEqual(d.standing, .priced)
        XCTAssertEqual(o.desk.asked("GET /v1/investments/quotes/PETR4?side=buy&quantity=150").count, 1)
        XCTAssertTrue(o.placed.isEmpty)
        try await o.confirm()
        let sent = o.desk.asked(orders)
        XCTAssertEqual(sent.map(\.body), [#"{"quantity":150,"side":"buy","ticker":"PETR4"}"#])
        XCTAssertEqual(sent.first?.key, d.key)
        XCTAssertEqual(o.faces, 1)
        XCTAssertNil(i.draft)
        XCTAssertEqual(i.result?.id, "inv_1")
        XCTAssertEqual(i.portfolio?.orders.map(\.id), ["inv_1", "inv_0"])
        try await o.quoted() // what became of the last one makes room for the next
        XCTAssertNil(i.result)
        XCTAssertNotEqual(i.draft?.key, d.key)
        i.dismiss()
        XCTAssertNil(i.draft)
    }

    @MainActor
    func testWhatNobodyCanMeanIsNotAskedFor() async throws {
        let o = Owner()
        for (ticker, quantity, why) in [("PETROBRAS", "150", Wording.notATicker), ("PETR4", "1,5", Wording.notAQuantity)] {
            do {
                try await o.i.quote(o.a, side: "buy", ticker: ticker, quantity: quantity)
                XCTFail("asked for \(quantity) \(ticker)")
            } catch {
                XCTAssertEqual(error.localizedDescription, why)
            }
        }
        XCTAssertTrue(o.desk.silent)
    }

    @MainActor
    func testWithoutTheFaceNothingIsSent() async throws {
        let o = Owner()
        try await o.quoted()
        do {
            try await o.i.confirm(o.a) { throw Owner.NoFace() }
            XCTFail("ordered without a face")
        } catch { XCTAssertTrue(error is Owner.NoFace) }
        XCTAssertTrue(o.placed.isEmpty)
        XCTAssertEqual(o.i.draft?.standing, .priced)
    }

    /// A price seen some minutes ago is not one to order at: the owner sees the new one first.
    @MainActor
    func testAnOldPriceIsAskedForAgain() async throws {
        let o = Owner()
        try await o.quoted()
        let old = o.i.draft
        o.desk.pass(Investments.fresh + 1)
        o.desk.on("GET /v1/investments/quotes/PETR4", .ok(Desk.quote("39.10")))
        try await o.confirm()
        let d = try XCTUnwrap(o.i.draft)
        XCTAssertEqual(d.standing, .renewed)
        XCTAssertEqual(d.quote.last, "39.10")
        XCTAssertNotEqual(d.key, old?.key)
        XCTAssertEqual(o.faces, 0)
        XCTAssertTrue(o.placed.isEmpty)
        try await o.confirm()
        XCTAssertEqual(o.i.result?.id, "inv_1")
    }

    /// The order went in and the answer never came: the phone finds it among the orders, and says so.
    @MainActor
    func testALostAnswerIsLookedFor() async throws {
        let o = Owner(), i = o.i
        o.desk.orders = [Desk.order("inv_0")] // the same order, made last week
        try await o.quoted()
        o.desk.on(orders, .lost)
        let e = await o.failure()
        XCTAssertTrue(e is URLError)
        XCTAssertEqual(i.draft?.standing, .unanswered)
        let looked = o.looks
        try await until { o.looks >= looked + 2 }
        XCTAssertEqual(i.draft?.standing, .unanswered, "last week's is another")
        o.desk.orders.insert(Desk.order("inv_9", side: "sell", quantity: 120), at: 0) // nor are these, placed from the console meanwhile
        o.desk.orders.insert(Desk.order("inv_8", quantity: 10), at: 0)
        try await Task.sleep(for: .milliseconds(60))
        XCTAssertNil(i.result)
        o.desk.orders.insert(Desk.order("inv_1", "processing"), at: 0)
        try await until { i.result != nil }
        XCTAssertEqual(i.result?.id, "inv_1")
        XCTAssertNil(i.draft)
        o.desk.orders[0] = Desk.order("inv_1", quantity: 100, more: #","partial":true"#) // and what became of it
        try await until { i.result?.status == "executed" }
        XCTAssertEqual(i.result?.partial, true)
        try await Task.sleep(for: .milliseconds(60))
        let done = o.looks
        try await Task.sleep(for: .milliseconds(100))
        XCTAssertEqual(o.looks, done, "nothing is waited for any more")
    }

    /// Confirmed again, it is the same request: the platform carries it out once.
    @MainActor
    func testAskedForAgainItIsTheSameOrder() async throws {
        let o = Owner()
        try await o.quoted()
        o.desk.on(orders, .lost)
        _ = await o.failure()
        o.desk.on(orders, .refused(409, "idempotency_in_progress"))
        var e = await o.failure()
        XCTAssertEqual((e as? APIError)?.inProgress, true)
        XCTAssertEqual(o.i.draft?.standing, .unanswered)
        o.desk.on(orders, .refused(503, "upstream_unavailable")) // this says nothing of the first
        e = await o.failure()
        XCTAssertEqual((e as? APIError)?.status, 503)
        XCTAssertEqual(o.i.draft?.standing, .unanswered)
        o.desk.pass(60)
        o.desk.on(orders, nil)
        try await o.confirm()
        XCTAssertEqual(o.placed.count, 1)
        XCTAssertEqual(o.i.result?.id, "inv_1")
    }

    /// What is not among the orders two minutes later never arrived: nothing was done, and the price is old.
    @MainActor
    func testAnOrderThatNeverArrived() async throws {
        let o = Owner()
        try await o.quoted()
        o.desk.on(orders, .lost)
        _ = await o.failure()
        o.desk.pass(Investments.arrives + 1)
        try await until { o.i.draft?.standing == .notReceived }
        o.desk.on(orders, nil)
        try await o.confirm()
        XCTAssertEqual(o.i.draft?.standing, .renewed)
        XCTAssertEqual(o.placed.count, 1)
        try await o.confirm()
        XCTAssertEqual(o.i.result?.id, "inv_1")
        XCTAssertEqual(o.placed.count, 2, "a new price is a new order")
    }

    @MainActor
    func testARefusalEndsTheRequest() async throws {
        let o = Owner()
        try await o.quoted()
        let first = o.i.draft
        o.desk.on(orders, .refused(422, "insufficient_funds", "insufficient funds: about R$ 5.892,24 needed, R$ 10,00 available"))
        let e = await o.failure()
        XCTAssertEqual((e as? APIError)?.status, 422)
        XCTAssertEqual(o.i.draft?.standing, .priced)
        XCTAssertNotEqual(o.i.draft?.key, first?.key, "with the same key the platform would only repeat itself")
        o.desk.on(orders, .refused(503, "upstream_unavailable")) // no price: the broker was not asked
        _ = await o.failure()
        XCTAssertEqual(o.i.draft?.standing, .priced)
        o.desk.on(orders, .page(502)) // nobody knows
        _ = await o.failure()
        XCTAssertEqual(o.i.draft?.standing, .unanswered)
        // Nor does an answer nobody can read say that nothing was done.
        o.i.dismiss()
        try await o.quoted()
        o.desk.on(orders, .ok("{}"))
        let garbled = await o.failure()
        XCTAssertTrue(garbled is URLError)
        XCTAssertEqual(o.i.draft?.standing, .unanswered)
    }

    /// Two taps on "Comprar" are one order, and the second does not bring the card back.
    @MainActor
    func testTwoTapsAreOneOrder() async throws {
        let o = Owner()
        try await o.quoted()
        async let first: Void = o.confirm()
        async let second: Void = o.confirm()
        try await first
        try await second
        XCTAssertEqual(o.placed.count, 1)
        XCTAssertEqual(o.i.result?.id, "inv_1")
        XCTAssertNil(o.i.draft)
    }

    @MainActor
    func testTheQuestionsComeFirst() async throws {
        let o = Owner(), i = o.i
        await i.refresh(o.a)
        XCTAssertTrue(i.questions)
        XCTAssertNil(i.profile)
        func profile(_ name: String, _ h: Int, _ t: Int, _ e: Int) -> Desk.Answer {
            .ok(#"{"merchant_id":"mer_1","profile":"\#(name)","answers":{"horizon":\#(h),"tolerance":\#(t),"experience":\#(e)},"updated_at":"2026-12-23T12:00:00Z"}"#)
        }
        o.desk.on("PUT /v1/investments/profile", profile("conservador", 2, 0, 1))
        try await i.answer(o.a, SuitabilityAnswers(horizon: 2, tolerance: 0, experience: 1))
        XCTAssertEqual(o.desk.asked("PUT /v1/investments/profile").map(\.body), [#"{"answers":{"experience":1,"horizon":2,"tolerance":0}}"#])
        XCTAssertFalse(i.questions)
        XCTAssertEqual(i.profile?.buys, false)
        i.review(true)
        XCTAssertTrue(i.questions)
        o.desk.on("GET /v1/investments/profile", profile("moderado", 1, 1, 1))
        await i.refresh(o.a)
        XCTAssertTrue(i.questions, "somebody is answering them")
        XCTAssertEqual(i.profile?.buys, true)
        i.review(false)
        XCTAssertFalse(i.questions)
        o.desk.on("GET /v1/investments/profile", .lost) // what does not answer stays as it was
        o.desk.on("GET /v1/investments/positions", .lost)
        await i.refresh(o.a)
        XCTAssertEqual(i.profile?.profile, "moderado")
        XCTAssertEqual(i.portfolio?.orders, [])
        i.forget()
        XCTAssertNil(i.portfolio)
        XCTAssertNil(i.profile)
    }

    /// Looking at the orders never asks for the face: once the session is over, it waits for one.
    @MainActor
    func testLookingNeverAsksForTheFace() async throws {
        let o = Owner()
        o.desk.orders = [Desk.order("inv_0", "processing")]
        await o.i.refresh(o.a)
        try await until { o.looks >= 3 }
        o.desk.pass(200_000) // the session ran out
        try await Task.sleep(for: .milliseconds(60))
        let looked = o.looks
        try await Task.sleep(for: .milliseconds(100))
        XCTAssertEqual(o.looks, looked)
        XCTAssertEqual(o.desk.logins, 0)
    }
}
