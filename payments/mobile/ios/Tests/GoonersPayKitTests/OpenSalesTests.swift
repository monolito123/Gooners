import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
import XCTest
@testable import GoonersPayKit

private let payment = "/v1/payment-intents/pi_1"

/// The platform as a test tells it: the payment changes as the story goes on, and any request
/// can lose its answer.
private final class Story: @unchecked Sendable {
    enum Answer {
        case ok(String)
        case refused(Int, String, String = "")
        /// Somebody else's answer on the way, such as a gateway's.
        case page(Int)
        case lost
        /// Lost too, but only once the gate opens.
        case lostLater(DispatchSemaphore)
    }

    private let lock = NSLock()
    private var now = Story.intent("requires_payment_method")
    private var scripted: [String: @Sendable () -> Answer] = [:]
    private var requests: [(line: String, key: String?)] = []
    private var faces = 0
    private var gone = false
    /// The payments that static codes brought, the newest first, by txid.
    private var came: [String: [String]] = [:]

    /// The payment as the platform has it.
    var intent: String {
        get { lock.withLock { now } }
        set { lock.withLock { now = newValue } }
    }

    /// Nobody answers: every request is cut.
    var away: Bool {
        get { lock.withLock { gone } }
        set { lock.withLock { gone = newValue } }
    }

    /// The customer pays a static code, and the platform makes a sale of it.
    func paid(_ txid: String, id: String = "pi_9", amount: Int = 4_500) {
        let sale = #"{"id":"\#(id)","status":"captured","amount":\#(amount),"merchant_id":"mer_1","receipt":{"claim_url":"https://r.example/c#k=9"}}"#
        lock.withLock { came[txid, default: []].insert(sale, at: 0) }
    }

    /// Answers "METHOD /path" differently from the usual; nil goes back to it.
    func on(_ line: String, _ answer: (@Sendable () -> Answer)?) { lock.withLock { scripted[line] = answer } }

    func asked(_ line: String) -> Int { lock.withLock { requests.filter { $0.line == line }.count } }
    func keys(_ line: String) -> [String] { lock.withLock { requests.filter { $0.line == line }.compactMap(\.key) } }

    /// How often a face was asked for.
    var logins: Int { lock.withLock { faces } }
    func login() { lock.withLock { faces += 1 } }

    static func intent(_ status: String, _ extra: String = "") -> String {
        #"{"id":"pi_1","status":"\#(status)","amount":4500,"merchant_id":"mer_1"\#(extra)}"#
    }

    static let receipt = #","receipt":{"claim_url":"https://r.example/c#k=1"}"#

    static let pixCode: String = {
        func f(_ id: String, _ value: String) -> String { id + String(format: "%02d", value.count) + value }
        let body = f("00", "01") + f("01", "12") + f("26", f("00", "br.gov.bcb.pix") + f("25", "pix.example/qr/v2/1")) + f("52", "0000") + f("53", "986")
            + f("54", "45.00") + f("58", "BR") + f("59", "Banca") + f("60", "Natal") + f("62", f("05", "***")) + "6304"
        return body + BrCode.crc16(body)
    }()

    func answer(_ request: URLRequest) -> Answer {
        let line = "\(request.httpMethod!) \(request.url!.path)"
        let script = lock.withLock {
            requests.append((line, request.value(forHTTPHeaderField: "Idempotency-Key")))
            return scripted[line]
        }
        if away { return .lost }
        if let script { return script() }
        switch line {
        case "POST /v1/payment-intents": intent = Self.intent("requires_payment_method")
        case "POST \(payment)/confirm": intent = Self.intent("requires_action", #","next_action":{"type":"pix_qr_code","br_code":"\#(Self.pixCode)"}"#)
        case "POST \(payment)/cancel": intent = Self.intent("canceled")
        case "GET \(payment)": break
        case "GET /v1/payment-intents":
            let txid = URLComponents(url: request.url!, resolvingAgainstBaseURL: false)!.queryItems!.first { $0.name == "txid" }!.value!
            return .ok(#"{"data":[\#(lock.withLock { came[txid] ?? [] }.joined(separator: ","))],"has_more":false}"#)
        case "POST /v1/refunds": return .ok(#"{"id":"re_1","status":"succeeded","amount":4500}"#)
        default: return .refused(404, "not_found")
        }
        return .ok(intent)
    }
}

/// Carries the requests to the story instead of the network.
private final class Wire: URLProtocol {
    nonisolated(unsafe) static var story = Story()
    private let stopped = DispatchSemaphore(value: 0)

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() {
        let (status, json): (Int, String)
        switch Self.story.answer(request) {
        case .lost: return client!.urlProtocol(self, didFailWithError: URLError(.networkConnectionLost))
        case let .lostLater(gate):
            nonisolated(unsafe) let me = self
            return Thread.detachNewThread {
                gate.wait()
                // A request canceled in the meantime has ended by itself.
                if me.stopped.wait(timeout: .now() + .milliseconds(50)) == .timedOut { me.client?.urlProtocol(me, didFailWithError: URLError(.networkConnectionLost)) }
            }
        case let .ok(body): (status, json) = (200, body)
        case let .page(code): (status, json) = (code, "<html></html>")
        case let .refused(code, problem, detail): (status, json) = (code, #"{"title":"x","status":\#(code),"code":"\#(problem)","detail":"\#(detail)"}"#)
        }
        client?.urlProtocol(self, didReceive: HTTPURLResponse(url: request.url!, statusCode: status, httpVersion: "HTTP/1.1", headerFields: nil)!, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: Data(json.utf8))
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() { stopped.signal() }
}

private struct Traces: StanSource {
    func next() -> String { "000007" }
}

/// The time of day, as a test sets it.
private final class Clock: @unchecked Sendable {
    private let lock = NSLock()
    private var time: Int64 = 1_793_295_000
    var now: Int64 { lock.withLock { time } }
    func pass(_ seconds: Int64) { lock.withLock { time += seconds } }
}

/// One phone of one shop, and what it keeps while the app is closed.
@MainActor private final class Shop {
    let story = Story()
    let memory = InMemorySales()
    let reach = Reach()
    private let key = NostrKeys.generate()
    let journal: Journal
    let api: GoonersPayAPI
    /// What the phone keeps of its own sales (Records).
    var taken: [PaymentIntent] = []
    private var apps: [CheckoutController] = []

    init() {
        Wire.story = story
        let c = URLSessionConfiguration.ephemeral
        c.protocolClasses = [Wire.self]
        api = GoonersPayAPI(baseURL: "https://api.goonerspay.example", session: URLSession(configuration: c), reach: reach)
        journal = Journal(store: MemoryJournalStore(), devicePubkeyHex: key.publicKeyHex, merchantRootPubHex: key.publicKeyHex, appVersion: "1")
    }

    struct NoFace: Error {}

    static let code = PixCode(key: "12345678000195", description: "Banca", merchantName: "Banca", merchantCity: "Natal", txidPrefix: "GPA43WG9TM7C",
                              maxAmount: 100_000_00, brCode: "the counter's")

    /// With `face`, somebody at the phone unlocks its key.
    func session(expiresIn: Int64 = 3600, face: Bool = false) -> GoonersPayAPI.Authed {
        api.authed(deviceKey: { [story] in
            story.login()
            if !face { throw NoFace() }
            return NostrKeys.generate()
        }, dpop: SoftwareP256Signer(),
                   session: Session(sessionToken: "t", tokenType: "DPoP", expiresIn: expiresIn, merchantId: "mer_1", deviceId: "dev_1",
                                    terminalId: "T0000001", accountId: "acc_1"))
    }

    /// Starts the app; memory is what an earlier one left behind.
    func open(_ memory: InMemorySales? = nil, patience: Duration = .seconds(60), connected: @escaping @MainActor () -> Bool = { true }, code: PixCode? = nil,
              answer: Duration = GoonersPayAPI.answerTime, clock: Clock? = nil, returns: Duration = .seconds(60),
              api: (@MainActor () throws -> GoonersPayAPI.Authed)? = nil) -> CheckoutController {
        let usual = session()
        let journal = journal
        let c = CheckoutController(api: api ?? { usual }, reader: { SandboxCardReader(devKey: Data(count: 32)) }, stan: Traces(), pixPoll: .milliseconds(20),
                                   journal: { journal }, cryptoOffer: { CryptoChoice() }, autoReturn: returns, sales: memory ?? self.memory, patience: patience,
                                   clock: { clock?.now ?? Int64(Date().timeIntervalSince1970) }, connected: connected, pixCode: { code }, answer: answer,
                                   seen: { [weak self] p in self?.taken.append(p) })
        apps.append(c)
        return c
    }

    /// Closes the app as the system does: nothing of it runs on, and the next one finds what it wrote.
    func kill(_ c: CheckoutController) -> InMemorySales {
        let left = InMemorySales(memory.text)
        c.nextSale()
        c.openSales.clear()
        return left
    }

    /// Ends every app of the test, so none asks the next test's platform.
    func shut() { apps.forEach { _ = kill($0) } }

    /// The journal's entries of a type, in order: of each field its text, and of the amount its centavos.
    func entries(_ type: String) throws -> [[String: String]] {
        try journal.signPending(key)
        return try journal.toUpload().compactMap {
            guard case let .object(entry) = try JSONDecoder().decode(JSONValue.self, from: Data($0.content.utf8)), entry["type"] == .string(type) else { return nil }
            return entry.compactMapValues {
                switch $0 {
                case let .string(s): s
                case let .object(amount): if case let .int(centavos)? = amount["value"] { String(centavos) } else { nil }
                default: nil
                }
            }
        }
    }

    /// The results the journal has, in order.
    func results() throws -> [String] { try entries("auth_result").compactMap { $0["result"] } }
}

@MainActor private final class Box {
    var session: GoonersPayAPI.Authed?
}

/// Sales whose answer is lost on the way (docs/05 §3.3): the phone asks what became of them, and never guesses.
final class OpenSalesTests: XCTestCase {
    private struct TooLate: Error, CustomStringConvertible { let description: String }

    /// Waits up to half a minute for a value: the first test of a run starts cold, on a machine that may be compiling.
    @MainActor @discardableResult
    private func until<T>(_ what: String = "", _ value: () -> T?) async throws -> T {
        for _ in 0..<6000 {
            if let v = value() { return v }
            try await Task.sleep(for: .milliseconds(5))
        }
        throw TooLate(description: "waited in vain: \(what)")
    }

    @MainActor private func sell(_ c: CheckoutController, _ method: PayMethod, installments: Int = 1) {
        for d in [4, 5, 0, 0] { c.digit(d) }
        c.charge()
        c.choose(method, installments: installments)
    }

    @MainActor private func approved(_ c: CheckoutController) async throws -> Sale {
        try await until("approved") { if case let .approved(s) = c.state { s } else { nil } }
    }

    @MainActor private func declined(_ c: CheckoutController) async throws -> String {
        try await until("declined") { if case let .declined(_, m, _) = c.state { m } else { nil } }
    }

    @MainActor private func onQR(_ c: CheckoutController, offline: Bool = false) async throws {
        try await until("QR, offline \(offline)") { if case .pixQR(_, _, _, offline) = c.state { true } else { nil } }
    }

    @MainActor private func ended(_ c: CheckoutController) async throws -> OpenSale {
        try await until("ended") { c.openSales.list.first { $0.end != nil } }
    }

    @MainActor private func gone(_ c: CheckoutController) async throws {
        try await until("gone") { c.openSales.list.isEmpty ? true : nil }
    }

    private let sale = "POST /v1/terminal/authorizations"

    @MainActor
    func testALostAnswerIsAskedForAndTheSaleIsShown() async throws {
        let shop = Shop(), story = shop.story, c = shop.open()
        defer { shop.shut() }
        story.on(sale) { story.intent = Story.intent("processing"); return .lost }
        sell(c, .credit, installments: 3)
        try await until { c.state == .checking(Money(4_500)) ? true : nil }
        XCTAssertFalse(c.state.idle) // no update screen takes its place
        try await until { story.asked("GET \(payment)") >= 2 ? true : nil } // not decided yet
        XCTAssertEqual(c.state, .checking(Money(4_500)))
        story.intent = Story.intent("captured", #","receipt":{"claim_url":"https://r.example/c#k=1"},"latest_attempt":{"type":"card","card":{"brand":"visa","last4":"1111","funding":"credit"}}"#)
        let sold = try await approved(c)
        XCTAssertEqual(sold, Sale(amount: Money(4_500), method: "Visa •••• 1111 · 3×", claimURL: "https://r.example/c#k=1", netAvailable: nil, instant: false,
                                  intentID: "pi_1", paidWith: .credit))
        XCTAssertNil(sold.returnsIn) // it stays until the cashier has read it
        XCTAssertEqual(story.asked("POST \(payment)/cancel"), 0)
        XCTAssertTrue(c.openSales.list.isEmpty)
        XCTAssertEqual(shop.memory.text, "[]")
        XCTAssertEqual(try shop.results(), ["approved"])
        XCTAssertEqual(shop.taken.map(\.status), ["captured"])
    }

    /// Two taps on the sheet, or on two of its methods, are one sale.
    @MainActor
    func testASecondTapStartsNothing() async throws {
        let shop = Shop(), story = shop.story, c = shop.open()
        defer { shop.shut() }
        story.on(sale) {
            story.intent = Story.intent("captured")
            return .ok(#"{"status":"approved","payment_intent_id":"pi_1","card":{"brand":"visa","last4":"1111"},"receipt":{"nostr_event_id":"ab","claim_qr":"https://r.example/c#k=2"}}"#)
        }
        sell(c, .credit)
        XCTAssertEqual(c.state, .preparing(Money(4_500)))
        XCTAssertFalse(c.state.idle)
        c.choose(.credit)
        c.choose(.pix)
        _ = try await approved(c)
        try await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(story.asked("POST /v1/payment-intents"), 1)
        XCTAssertEqual(story.asked(sale), 1)
        // The phone keeps the sale as it was approved, and then as it is now.
        let undone = try await undo(c)
        XCTAssertTrue(undone.done)
        XCTAssertEqual(shop.taken.map(\.status), ["captured", "canceled"])
        XCTAssertEqual(shop.taken[0].amountCaptured, 4_500)
        XCTAssertEqual(shop.taken[0].latestAttempt?.card, CardView(brand: "visa", last4: "1111", funding: "credit"))
        XCTAssertEqual(shop.taken[0].receipt?.claimUrl, "https://r.example/c#k=2")
        XCTAssertEqual(shop.taken[0].receipt?.nostrEventId, "ab")
    }

    @MainActor
    func testASaleThatFailedSaysWhyInThePlatformsWords() async throws {
        let shop = Shop(), story = shop.story, c = shop.open()
        defer { shop.shut() }
        story.on(sale) {
            story.intent = Story.intent("failed", #","latest_attempt":{"type":"card","decline_code":"connection_lost","customer_message":"A conexão caiu e nada foi cobrado. Tente de novo."}"#)
            return .lost
        }
        sell(c, .debit)
        let why = try await declined(c)
        XCTAssertEqual(why, "A conexão caiu e nada foi cobrado. Tente de novo.")
        c.back() // "Tentar de novo" keeps the amount
        XCTAssertEqual(c.state, .entering(Money(4_500), repeat: .debit))
        XCTAssertEqual(try shop.results(), ["declined"])
    }

    /// The request itself was lost: the payment is canceled, so that it cannot charge anybody any more.
    @MainActor
    func testACardThatNeverArrivedIsCanceled() async throws {
        let shop = Shop(), story = shop.story, c = shop.open()
        defer { shop.shut() }
        story.on(sale) { .lost }
        sell(c, .credit)
        let why = try await declined(c)
        XCTAssertEqual(why, Wording.notSent)
        XCTAssertEqual(story.asked("POST \(payment)/cancel"), 1)
        XCTAssertEqual(try shop.results(), ["canceled"])

        // It arrived just before the cancellation did: the sale stands.
        c.nextSale()
        story.on("POST \(payment)/cancel") { story.intent = Story.intent("captured"); return .refused(409, "conflict", "conflict: cannot cancel a processing payment intent") }
        sell(c, .credit)
        _ = try await approved(c)
        XCTAssertEqual(try shop.results(), ["canceled", "approved"])
        XCTAssertEqual(shop.taken.map(\.status), ["captured"], "only what was sold")
    }

    /// An error is no proof that nothing was charged: a proxy on the way may answer for a platform that sold.
    @MainActor
    func testAnErrorIsCheckedToo() async throws {
        let shop = Shop(), story = shop.story, c = shop.open()
        defer { shop.shut() }
        for status in [409, 500, 503] {
            story.on(sale) { story.intent = Story.intent("captured"); return .refused(status, "conflict") }
            sell(c, .credit)
            _ = try await approved(c)
            c.nextSale()
        }
        story.on(sale) { .refused(409, "conflict", "conflict: the terminal is frozen for a risk review") }
        sell(c, .credit)
        var why = try await declined(c)
        XCTAssertTrue(why.hasPrefix("Este terminal está parado"), why)
        c.nextSale()
        story.on(sale) { .refused(403, "card_version_blocked") }
        sell(c, .credit)
        why = try await declined(c)
        XCTAssertEqual(why, Wording.cardsOffSale)
    }

    @MainActor
    func testALostRequestForThePINIsAskedForAgain() async throws {
        let shop = Shop(), story = shop.story, c = shop.open()
        defer { shop.shut() }
        story.on(sale) {
            if story.asked("POST /v1/terminal/authorizations") > 1 { return .ok(#"{"status":"approved","payment_intent_id":"pi_1"}"#) }
            story.intent = Story.intent("failed", #","latest_attempt":{"type":"card","decline_code":"authentication_required"}"#)
            return .lost
        }
        sell(c, .debit)
        _ = try await approved(c)
        XCTAssertEqual(story.asked(sale), 2)
        XCTAssertEqual(try shop.results(), ["declined", "approved"])
    }

    /// No answer for a while: the cashier goes on, the app goes on asking, and says what it found on the keypad.
    @MainActor
    func testTheCashierGoesOnWhileNobodyKnows() async throws {
        let shop = Shop(), story = shop.story, c = shop.open(patience: .milliseconds(100))
        defer { shop.shut() }
        story.on(sale) { .lost }
        story.on("GET \(payment)") { .lost }
        sell(c, .credit)
        try await until { c.state == .checking(Money(4_500), unanswered: true) ? true : nil }
        c.nextSale()
        XCTAssertEqual(c.state, .entering(.zero, repeat: .credit))
        let open = try XCTUnwrap(c.openSales.list.first)
        XCTAssertTrue(open.showsOnKeypad)
        XCTAssertTrue(open.words.hasPrefix("Ainda sem resposta."), open.words)
        XCTAssertEqual(try shop.results(), []) // nothing is known, so nothing is written

        // The connection is back: the sale had passed. Its result waits for the cashier.
        story.intent = Story.intent("captured")
        story.on("GET \(payment)", nil)
        let found = try await ended(c)
        XCTAssertEqual(found.words, "A venda foi aprovada.")
        c.digit(7)
        XCTAssertEqual(c.state.amount, Money(7))
        c.see(found)
        guard case var .approved(shown) = c.state else { return XCTFail("\(c.state)") }
        XCTAssertNil(shown.claimURL)
        XCTAssertNil(shown.returnsIn)
        XCTAssertTrue(c.openSales.list.isEmpty)
        XCTAssertEqual(try shop.results(), ["approved"])
        story.intent = Story.intent("captured", Story.receipt) // signed only now
        try await until("the customer's code") { c.state == .approved(shown) ? nil : true }
        shown.claimURL = "https://r.example/c#k=1"
        XCTAssertEqual(c.state, .approved(shown))
        let undone = try await undo(c) // and can still be taken back
        XCTAssertEqual(undone.message, Wording.cancelled)
    }

    /// The platform says that a sale is paid a moment before it has signed the receipt: the tick does not wait, and the customer's code follows.
    @MainActor
    func testTheReceiptComesAfterTheTick() async throws {
        let shop = Shop(), story = shop.story, c = shop.open(returns: .seconds(2))
        defer { shop.shut() }
        sell(c, .pix)
        try await onQR(c)
        story.intent = Story.intent("captured")
        var paid = try await approved(c)
        XCTAssertNil(paid.claimURL)
        story.intent = Story.intent("captured", Story.receipt)
        try await until("the customer's code") { c.state == .approved(paid) ? nil : true }
        paid.claimURL = "https://r.example/c#k=1"
        XCTAssertEqual(c.state, .approved(paid))
        try await until("the keypad comes back by itself all the same") { if case .entering = c.state { true } else { nil } }
        // One that never comes is asked about while the sale is on the screen, and not after it.
        sell(c, .pix)
        try await onQR(c)
        story.intent = Story.intent("captured")
        _ = try await approved(c)
        let before = story.asked("GET \(payment)")
        try await until("it is asked about") { story.asked("GET \(payment)") > before + 2 ? true : nil }
        guard case let .approved(still) = c.state else { return XCTFail("\(c.state)") }
        XCTAssertNil(still.claimURL)
        c.nextSale()
        try await Task.sleep(for: .milliseconds(50))
        let after = story.asked("GET \(payment)")
        try await Task.sleep(for: .milliseconds(500))
        XCTAssertEqual(story.asked("GET \(payment)"), after)
        // Nobody is asked for a face for it.
        let over = shop.session(expiresIn: 0)
        let none = await shop.open(api: { over }).openSales.receipt("pi_1")
        XCTAssertNil(none)
        XCTAssertEqual(story.logins, 0)
    }

    /// The app was closed while the bank was thinking.
    @MainActor
    func testTheAppFindsItsOpenSalesWhenItStarts() async throws {
        let shop = Shop(), story = shop.story, before = shop.open()
        defer { shop.shut() }
        story.on(sale) { story.intent = Story.intent("processing"); return .lost }
        sell(before, .credit, installments: 2)
        try await until { before.state == .checking(Money(4_500)) ? true : nil }
        let left = shop.kill(before), written = left.text
        XCTAssertTrue(written.contains(#""intentID":"pi_1""#) && !written.contains("onScreen"), written)

        story.intent = Story.intent("captured", #","latest_attempt":{"type":"card","card":{"brand":"visa","last4":"1111"}}"#)
        let box = Box() // nobody logged in yet
        let c = shop.open(left, api: {
            guard let session = box.session else { throw Shop.NoFace() }
            return session
        })
        try await Task.sleep(for: .milliseconds(100))
        XCTAssertNil(try XCTUnwrap(c.openSales.list.first).end)
        box.session = shop.session()
        c.openSales.nudge()
        var found = try await ended(c)
        guard case let .approved(s)? = found.end else { return XCTFail("\(found)") }
        XCTAssertEqual(s.method, "Visa •••• 1111 · 2×")
        found.at = 1_793_467_920
        let nbsp = "\u{00A0}"
        XCTAssertEqual(found.title(now: Date(timeIntervalSince1970: 1_793_470_000)), "R$\(nbsp)45,00 · Crédito · 14:32")
        XCTAssertEqual(found.title(now: Date(timeIntervalSince1970: 1_793_570_000)), "R$\(nbsp)45,00 · Crédito · 31/10 14:32")

        // Started once more before anybody looked: it is found again, and written in the journal once.
        let again = InMemorySales(left.text), third = shop.open(again)
        third.see(try await ended(third))
        XCTAssertEqual(try shop.results(), ["approved"])
        XCTAssertEqual(shop.taken.map(\.status), ["captured"])
        XCTAssertEqual(again.text, "[]")

        // Text nobody can read, or a payment this merchant does not have, stops nothing.
        XCTAssertTrue(shop.open(InMemorySales("{broken")).openSales.list.isEmpty)
        let foreign = InMemorySales(written.replacingOccurrences(of: "pi_1", with: "pi_other"))
        try await gone(shop.open(foreign))
        XCTAssertEqual(foreign.text, "[]")
    }

    @MainActor
    func testAQRCodeOutlastsTheConnection() async throws {
        let shop = Shop(), story = shop.story, c = shop.open()
        defer { shop.shut() }
        story.on("GET \(payment)") { .lost }
        sell(c, .pix)
        try await onQR(c, offline: true)
        story.on("GET \(payment)") { .refused(503, "upstream_unavailable") }
        try await Task.sleep(for: .milliseconds(100))
        try await onQR(c, offline: true)
        story.on("GET \(payment)", nil)
        try await onQR(c)
        story.intent = Story.intent("captured")
        let paid = try await approved(c)
        XCTAssertEqual(paid.method, "Pix")
        XCTAssertEqual(paid.returnsIn, .seconds(60))
        XCTAssertEqual(try shop.results(), ["approved"])
    }

    /// "Cancelar" on a QR code: the platform is told, now or once it can be reached.
    @MainActor
    func testAQRCodeTakenAwayIsCanceledOrFoundPaid() async throws {
        let shop = Shop(), story = shop.story, c = shop.open()
        defer { shop.shut() }
        sell(c, .pix)
        try await onQR(c)
        story.on("GET \(payment)") { .lost }
        c.back()
        XCTAssertEqual(c.state, .entering(Money(4_500), repeat: .pix))
        try await Task.sleep(for: .milliseconds(100))
        let open = try XCTUnwrap(c.openSales.list.first)
        XCTAssertTrue(open.givenUp && !open.showsOnKeypad)
        story.on("GET \(payment)", nil)
        try await gone(c)
        XCTAssertEqual(story.asked("POST \(payment)/cancel"), 1)
        XCTAssertEqual(try shop.results(), ["canceled"])

        // The customer paid while the cashier canceled.
        c.nextSale()
        story.on("POST \(payment)/cancel") { story.intent = Story.intent("captured"); return .refused(409, "already_paid") }
        sell(c, .pix)
        try await onQR(c)
        c.nextSale()
        let paid = try await ended(c)
        XCTAssertTrue(paid.showsOnKeypad)
        XCTAssertTrue(paid.words.hasPrefix("O cliente pagou depois de você cancelar."), paid.words)
        c.see(paid)
        guard case let .approved(s) = c.state else { return XCTFail("\(c.state)") }
        XCTAssertEqual(s.paidWith, .pix)
        XCTAssertEqual(try shop.results(), ["canceled", "approved"])
    }

    /// The app closed with a QR code on screen: the customer may be paying it, so it is watched, not canceled.
    @MainActor
    func testAQRCodeOnScreenWhenTheAppClosedIsWatched() async throws {
        let shop = Shop(), story = shop.story, before = shop.open()
        defer { shop.shut() }
        sell(before, .pix)
        try await onQR(before)
        let left = InMemorySales(shop.memory.text)
        _ = shop.kill(before)
        try await Task.sleep(for: .milliseconds(100))
        story.intent = Story.intent("requires_action")
        let c = shop.open(left), polls = story.asked("GET \(payment)"), cancels = story.asked("POST \(payment)/cancel")
        try await until { story.asked("GET \(payment)") > polls + 1 ? true : nil }
        let open = try XCTUnwrap(c.openSales.list.first)
        XCTAssertTrue(open.showsOnKeypad && open.words.hasPrefix("O QR Code continua valendo."), open.words)
        XCTAssertEqual(story.asked("POST \(payment)/cancel"), cancels)
        c.openSales.giveUp(open.intentID) // "Cancelar cobrança" on the keypad
        try await gone(c)
        XCTAssertEqual(story.asked("POST \(payment)/cancel"), cancels + 1)
    }

    /// Starts a crypto sale and leaves its QR code on screen.
    @MainActor private func cryptoSale(_ c: CheckoutController, _ story: Story) async throws {
        story.on("POST \(payment)/confirm") {
            story.intent = Story.intent("requires_action", #","next_action":{"type":"crypto_transfer","asset":"BTC","network":"bitcoin","address":"bc1q","amount":"0.00012858","expires_at":"2030-01-01T00:00:00Z"}"#)
            return .ok(story.intent)
        }
        sell(c, .crypto)
        try await until("crypto QR") { if case .cryptoQR = c.state { true } else { nil } }
    }

    private func sent(_ status: String, _ step: String) -> String { Story.intent(status, #","latest_attempt":{"status":"\#(step)"}"#) }

    @MainActor private func arriving(_ c: CheckoutController, _ step: String, offline: Bool = false) async throws {
        try await until("\(step), offline \(offline)") { c.state == .arriving(Money(4_500), step: step, offline: offline) ? true : nil }
    }

    /// The customer sent it: the code goes away at once, and the screen waits for the network and the sale of the coins.
    @MainActor
    func testACryptoPaymentIsFollowedUntilItIsReais() async throws {
        let shop = Shop(), story = shop.story, c = shop.open()
        defer { shop.shut() }
        try await cryptoSale(c, story)
        story.intent = sent("processing", "confirming")
        try await arriving(c, "confirming")
        story.on("GET \(payment)") { .lost }
        try await arriving(c, "confirming", offline: true)
        story.on("GET \(payment)", nil)
        story.intent = sent("processing", "selling")
        try await arriving(c, "selling")
        story.intent = sent("captured", "paid")
        let paid = try await approved(c)
        XCTAssertEqual(paid.method, "USDT (Tron)")
        XCTAssertEqual(try shop.results(), ["approved"])
        XCTAssertEqual(story.asked("POST \(payment)/cancel"), 0)
    }

    /// The cashier goes on, or closes the app, while the network confirms: the keypad says how it ended.
    @MainActor
    func testACryptoPaymentLeftBehindIsFollowed() async throws {
        let shop = Shop(), story = shop.story, before = shop.open()
        defer { shop.shut() }
        try await cryptoSale(before, story)
        story.intent = sent("processing", "confirming")
        try await arriving(before, "confirming")
        before.nextSale()
        XCTAssertEqual(before.state, .entering(Money(0), repeat: .crypto))
        XCTAssertEqual(before.openSales.list.filter(\.showsOnKeypad).map(\.words), [Wording.arriving("confirming")])
        XCTAssertEqual(story.asked("POST \(payment)/cancel"), 0)

        let c = shop.open(shop.kill(before))
        XCTAssertEqual(c.openSales.list.filter(\.showsOnKeypad).map(\.words), [Wording.arriving("confirming")])
        story.intent = sent("captured", "paid")
        let end = try await ended(c)
        XCTAssertEqual(end.words, "A venda foi aprovada.")
        XCTAssertEqual(try shop.results(), ["approved"])
    }

    /// The cashier takes the code away as the customer sends the coins: the platform no longer cancels it, and the keypad says so.
    @MainActor
    func testCryptoSentAsTheCodeWasTakenAwayIsShown() async throws {
        let shop = Shop(), story = shop.story, c = shop.open()
        defer { shop.shut() }
        try await cryptoSale(c, story)
        let coming = sent("processing", "confirming")
        story.on("POST \(payment)/cancel") { story.intent = coming; return .refused(409, "already_paid") }
        c.back()
        let open = try await until("on the keypad") { c.openSales.list.first { $0.showsOnKeypad && $0.givenUp } }
        XCTAssertEqual(open.words, Wording.arriving("confirming"))
        story.intent = sent("captured", "paid")
        let end = try await ended(c)
        XCTAssertTrue(end.words.hasPrefix("O cliente pagou depois de você cancelar."), end.words)
    }

    @MainActor
    func testACryptoPaymentThatCameToNothingSaysWhy() async throws {
        let shop = Shop(), story = shop.story, c = shop.open()
        defer { shop.shut() }
        for (step, words) in [("expired", Wording.unconfirmed), ("blocked", Wording.blocked)] {
            c.nextSale()
            try await cryptoSale(c, story)
            story.intent = sent("processing", "confirming")
            try await arriving(c, "confirming")
            story.intent = sent("canceled", step)
            let why = try await declined(c)
            XCTAssertEqual(why, words)
        }
        c.nextSale()
        try await cryptoSale(c, story)
        story.intent = sent("canceled", "expired") // nobody ever sent anything
        let why = try await declined(c)
        XCTAssertTrue(why.hasPrefix("A cobrança em cripto expirou sem pagamento."), why)
        XCTAssertEqual(try shop.results(), ["canceled", "canceled", "canceled"])
    }

    /// The charge was made, but the app never got its code.
    @MainActor
    func testAChargeNobodySawIsGivenUp() async throws {
        let shop = Shop(), story = shop.story, c = shop.open()
        defer { shop.shut() }
        story.on("POST \(payment)/confirm") { story.intent = Story.intent("requires_action"); return .lost }
        sell(c, .pix)
        let why = try await declined(c)
        XCTAssertTrue(why.hasPrefix("Não foi possível gerar o Pix agora."), why)
        try await gone(c)
        XCTAssertEqual(story.asked("POST \(payment)/cancel"), 1)
    }

    /// The cashier goes back while the platform is making the charge, and the failure comes after: it is not the next sale's.
    @MainActor
    func testAFailureOfASaleLeftBehindStaysBehind() async throws {
        let shop = Shop(), story = shop.story, c = shop.open()
        defer { shop.shut() }
        let fail = DispatchSemaphore(value: 0)
        story.on("POST \(payment)/confirm") { .lostLater(fail) }
        sell(c, .pix)
        try await until { story.asked("POST \(payment)/confirm") == 1 ? true : nil }
        c.back()
        c.nextSale()
        c.digit(7)
        fail.signal()
        try await gone(c)
        try await Task.sleep(for: .milliseconds(100))
        XCTAssertEqual(c.state, .entering(Money(7), repeat: .pix))
        XCTAssertEqual(story.asked("POST \(payment)/cancel"), 1)
    }

    /// An expired session is renewed once for the sale on screen; the watch never asks for a face.
    @MainActor
    func testOnlyTheCashierIsAskedForAFace() async throws {
        let shop = Shop(), story = shop.story
        defer { shop.shut() }
        // The session runs out while the bank is thinking.
        let good = shop.session(), old = shop.session(expiresIn: 0)
        let renewed = Box()
        let c = shop.open(patience: .milliseconds(50), api: { renewed.session ?? (story.asked("POST /v1/terminal/authorizations") == 0 ? good : old) })
        story.on(sale) { .lost }
        sell(c, .credit)
        try await until { c.state == .checking(Money(4_500), unanswered: true) ? true : nil }
        try await Task.sleep(for: .milliseconds(200))
        XCTAssertEqual(story.logins, 1)
        c.openSales.checkNow()
        try await until { story.logins == 2 ? true : nil }
        c.openSales.nudge()
        try await Task.sleep(for: .milliseconds(200))
        XCTAssertEqual(story.logins, 2)
        c.nextSale()
        try await Task.sleep(for: .milliseconds(200))
        XCTAssertEqual(story.logins, 2)
        c.openSales.checkNow() // on the keypad
        try await until { story.logins == 3 ? true : nil }
        try await Task.sleep(for: .milliseconds(200))
        XCTAssertEqual(story.logins, 3)
        story.intent = Story.intent("captured")
        renewed.session = shop.session() // any other call renewed it
        _ = try await ended(c)
    }

    // MARK: without the platform (docs/05 §2.5)

    /// Waits for the phone's own code, and returns it.
    @MainActor @discardableResult private func onCode(_ c: CheckoutController, offline: Bool = true) async throws -> String {
        try await until("static code, offline \(offline)") { if case .staticQR(_, let code, offline) = c.state { code } else { nil } }
    }

    private func plain(_ s: String?) -> String? { s?.replacingOccurrences(of: "\u{a0}", with: " ") }

    /// No answer to a Pix charge: the phone makes a code of its own, and finds the payment once it can ask.
    @MainActor
    func testPixGoesOnWithoutThePlatform() async throws {
        let shop = Shop(), story = shop.story, c = shop.open(code: Shop.code)
        defer { shop.shut() }
        story.away = true
        sell(c, .pix)
        let brCode = try await onCode(c)
        XCTAssertFalse(c.state.idle)
        let code = try BrCode.decode(brCode)
        XCTAssertFalse(code.dynamic)
        XCTAssertEqual([code.key, code.amount, code.merchantName], ["12345678000195", "45.00", "Banca"])
        let shown = try shop.entries("pix_static_shown")
        XCTAssertEqual(shown.count, 1)
        let txid = try XCTUnwrap(shown.first?["txid"])
        XCTAssertTrue(txid.hasPrefix("GPA43WG9TM7C") && brCode.contains("0522" + txid), brCode)
        XCTAssertEqual(shown[0]["amount"], "4500")
        XCTAssertTrue(shop.memory.text.contains(txid)) // on disk while it is on screen

        story.away = false // the connection is back, and then the Pix comes
        try await onCode(c, offline: false)
        story.paid(txid)
        let sold = try await approved(c)
        XCTAssertEqual(sold, Sale(amount: Money(4_500), method: "Pix", claimURL: "https://r.example/c#k=9", netAvailable: nil, instant: true, intentID: "pi_9",
                                  paidWith: .pix, returnsIn: .seconds(60)))
        let result = try shop.entries("auth_result")
        XCTAssertEqual(result.count, 1)
        XCTAssertEqual([result[0]["result"], result[0]["payment_intent_id"], result[0]["txid"]], ["approved", "pi_9", txid])
        XCTAssertEqual(shop.memory.text, "[]")
        XCTAssertEqual(story.logins, 0)
        let back = try await undo(c) // the real payment is what goes back
        XCTAssertEqual(back.message, Wording.returnedPix)
    }

    /// What the platform refuses is not sold behind its back, nor what no code can carry.
    @MainActor
    func testARefusalIsNoOutage() async throws {
        let shop = Shop(), story = shop.story, c = shop.open(code: Shop.code), create = "POST /v1/payment-intents"
        defer { shop.shut() }
        for (status, code) in [(403, "app_update_required"), (409, "merchant_not_active"), (422, "invalid_request")] {
            story.on(create) { .refused(status, code) }
            sell(c, .pix)
            _ = try await declined(c)
            c.nextSale()
        }
        story.on(create) { .refused(503, "upstream_unavailable") } // the bank is away: the code goes on
        sell(c, .pix)
        try await onCode(c)
        c.back()
        XCTAssertEqual(c.state, .entering(Money(4_500), repeat: .pix))
        var tooSmall = Shop.code
        tooSmall.maxAmount = 4_499
        var broken = Shop.code
        broken.txidPrefix = String(repeating: "X", count: 90)
        for shopCode in [tooSmall, broken, nil] {
            let other = shop.open(code: shopCode)
            sell(other, .pix)
            let why = try await declined(other)
            XCTAssertTrue(why.hasPrefix("Não foi possível gerar o Pix agora."), why)
        }
        XCTAssertEqual(try shop.entries("pix_static_shown").count, 1)
    }

    /// The charge was made, and its code came too late: the customer sees one code only, and the charge is canceled.
    @MainActor
    func testALateChargeIsCanceled() async throws {
        let shop = Shop(), story = shop.story, c = shop.open(code: Shop.code, answer: .milliseconds(200))
        defer { shop.shut() }
        let late = DispatchSemaphore(value: 0)
        defer { late.signal() }
        story.on("POST \(payment)/confirm") { story.intent = Story.intent("requires_action"); return .lostLater(late) }
        let from = ContinuousClock.now
        sell(c, .pix)
        try await onCode(c)
        XCTAssertLessThan(ContinuousClock.now - from, .seconds(4))
        try await until("canceled") { story.asked("POST \(payment)/cancel") == 1 && c.openSales.list.count == 1 ? true : nil }
        XCTAssertTrue(c.openSales.list[0].byCode)
        try await Task.sleep(for: .milliseconds(100))
        try await onCode(c, offline: false)
    }

    /// The cashier saw the Pix on the customer's phone and goes on; the keypad says when it has come, also after a restart.
    @MainActor
    func testAPixSeenOnTheCustomersPhoneIsConfirmedLater() async throws {
        let shop = Shop(), story = shop.story, before = shop.open(code: Shop.code)
        defer { shop.shut() }
        story.away = true
        sell(before, .pix)
        try await onCode(before)
        before.sawThePix()
        XCTAssertEqual(before.state, .entering(.zero, repeat: .pix))
        let open = try XCTUnwrap(before.openSales.list.first)
        XCTAssertTrue(open.showsOnKeypad)
        XCTAssertEqual(open.words, Wording.codeWaiting)
        before.sawThePix() // nothing is on screen any more
        XCTAssertEqual(before.openSales.list.count, 1)
        let left = shop.kill(before)

        story.away = false
        let c = shop.open(left, code: Shop.code)
        story.paid(open.intentID)
        let found = try await ended(c)
        XCTAssertEqual(found.words, Wording.codePaid)
        c.see(found)
        let sold = try await approved(c)
        XCTAssertEqual(sold.intentID, "pi_9")
        XCTAssertEqual(try shop.results(), ["approved"])
        XCTAssertEqual(shop.taken.map(\.id), ["pi_9"])
        XCTAssertEqual(left.text, "[]")
        XCTAssertEqual(story.asked("POST \(payment)/cancel"), 0)
    }

    /// "Não pagou": the keypad forgets it, and speaks up if the money comes after all, or comes in another amount.
    @MainActor
    func testACodeNobodyPaidIsStillWatched() async throws {
        let shop = Shop(), story = shop.story, c = shop.open(code: Shop.code)
        defer { shop.shut() }
        story.away = true
        sell(c, .pix)
        try await onCode(c)
        c.back()
        XCTAssertEqual(c.state, .entering(Money(4_500), repeat: .pix))
        let open = try XCTUnwrap(c.openSales.list.first)
        XCTAssertTrue(open.givenUp && !open.showsOnKeypad)
        story.away = false
        story.paid(open.intentID, amount: 4_000)
        let found = try await ended(c)
        XCTAssertTrue(found.showsOnKeypad)
        XCTAssertTrue(found.words.hasPrefix("O cliente pagou depois de você cancelar."), found.words)
        c.see(found)
        let sold = try await approved(c)
        XCTAssertEqual(sold.amount, Money(4_000))
        XCTAssertEqual(plain(sold.note), "O cliente pagou um valor diferente do pedido, que era R$ 45,00.")
        XCTAssertEqual(try shop.entries("auth_result").map { $0["amount"] }, ["4000"])

        // Paid twice, or first something else: the sale is the first one of its amount.
        c.nextSale()
        story.away = true
        sell(c, .pix)
        try await onCode(c)
        let txid = try XCTUnwrap(shop.entries("pix_static_shown").last?["txid"])
        story.paid(txid, id: "pi_10", amount: 100)
        story.paid(txid, id: "pi_11")
        story.paid(txid, id: "pi_12")
        story.away = false
        let first = try await approved(c)
        XCTAssertEqual(first.intentID, "pi_11")
    }

    /// A Pix that does not come: said after a while, asked about ever less often, and over after a day.
    @MainActor
    func testAPixThatNeverCameIsSaid() async throws {
        let clock = Clock(), shop = Shop(), story = shop.story, c = shop.open(code: Shop.code, clock: clock), poll = "GET /v1/payment-intents"
        defer { shop.shut() }
        story.away = true
        sell(c, .pix)
        try await onCode(c)
        c.sawThePix()
        clock.pass(3_600)
        try await Task.sleep(for: .milliseconds(100))
        XCTAssertEqual(c.openSales.list.map(\.words), [Wording.codeWaiting]) // nobody could be asked: nothing is known
        story.away = false
        try await until("missing") { c.openSales.list.first?.missing == true ? true : nil }
        XCTAssertEqual(c.openSales.list.map(\.words), [Wording.codeMissing])
        try await Task.sleep(for: .milliseconds(200))
        let polls = story.asked(poll)
        try await Task.sleep(for: .milliseconds(300))
        XCTAssertEqual(story.asked(poll), polls, "an hour later it is asked about every three minutes")
        clock.pass(200)
        try await until("asked again") { story.asked(poll) > polls ? true : nil }
        try await Task.sleep(for: .milliseconds(200))
        XCTAssertEqual(story.asked(poll), polls + 1)
        clock.pass(24 * 3_600)
        let over = try await ended(c)
        XCTAssertEqual(over.words, Wording.codeUnpaid)
        c.see(over) // "OK"
        XCTAssertTrue(c.openSales.list.isEmpty)
        XCTAssertEqual(c.state, .entering(.zero, repeat: .pix))
        XCTAssertEqual(try shop.results(), []) // no payment, so no result
    }

    /// Opened without a connection: Pix by code and cash, nobody is asked for a face, and it all comes together at the login.
    @MainActor
    func testAPhoneWithoutASessionSellsWhatItCan() async throws {
        let shop = Shop(), story = shop.story, box = Box()
        defer { shop.shut() }
        func there() throws -> GoonersPayAPI.Authed { if let s = box.session { return s } else { throw Shop.NoFace() } }
        let c = shop.open(connected: { box.session != nil }, code: Shop.code, api: { try there() })
        for d in [4, 5, 0, 0] { c.digit(d) }
        c.charge()
        XCTAssertEqual(c.state, .choosingMethod(MethodSheet(Money(4_500), methods: [.pix, .cash], offline: true)))
        c.choose(.credit)
        XCTAssertEqual(c.state, .choosingMethod(MethodSheet(Money(4_500), methods: [.pix, .cash], offline: true)))
        c.choose(.pix)
        try await onCode(c)
        c.sawThePix()
        for line in ["POST /v1/payment-intents", "GET /v1/payment-intents"] { XCTAssertEqual(story.asked(line), 0) }
        XCTAssertEqual(story.logins, 0)
        XCTAssertEqual(shop.open(connected: { false }, api: { try there() }).methods(), [.cash])
        box.session = shop.session()
        story.paid(try XCTUnwrap(c.openSales.list.first).intentID)
        c.openSales.nudge()
        let found = try await ended(c)
        XCTAssertEqual(found.words, Wording.codePaid)
        XCTAssertEqual(c.methods(), [.pix, .credit, .debit, .cash, .crypto])
    }

    /// With no connection, one failure speaks for every open sale: they are not all tried in vain, and none is left behind.
    @MainActor
    func testOneFailureSpeaksForAll() async throws {
        let shop = Shop(), story = shop.story, c = shop.open(code: Shop.code)
        defer { shop.shut() }
        story.away = true
        for _ in 0..<3 {
            sell(c, .pix)
            try await onCode(c)
            c.sawThePix()
        }
        let sales = c.openSales.list.map(\.intentID)
        XCTAssertEqual(Set(sales).count, 3)
        // On the keypad they are one card, whether they are to come or have come; one by itself keeps its own.
        var keypad = KeypadSales(c.openSales.list)
        XCTAssertEqual(keypad.waiting.map(\.intentID), sales)
        XCTAssertEqual(plain(Wording.codesWaiting(3, total: KeypadSales.total(keypad.waiting))),
                       "3 Pix por código a confirmar, R$ 135,00 no total. O app avisa aqui quando chegarem.")
        XCTAssertTrue(keypad.paid.isEmpty && keypad.others.isEmpty)
        var late = c.openSales.list
        late[0].missing = true
        XCTAssertEqual(KeypadSales(late).waiting.map(\.intentID), Array(sales.dropFirst()))
        XCTAssertEqual(KeypadSales(late).others.map(\.intentID), [sales[0]])
        story.away = false
        for id in sales { story.paid(id, id: "pi_" + id) }
        try await until("all ended") { c.openSales.list.allSatisfy { $0.end != nil } ? true : nil }
        XCTAssertEqual(try shop.results().count, 3)
        for s in c.openSales.list {
            guard case let .approved(sold)? = s.end else { return XCTFail("\(s)") }
            XCTAssertEqual(sold.intentID, "pi_" + s.intentID)
        }
        keypad = KeypadSales(c.openSales.list)
        XCTAssertEqual(keypad.paid.count, 3)
        XCTAssertEqual(plain(Wording.codesPaid(3, total: KeypadSales.total(keypad.paid))), "3 Pix por código chegaram, R$ 135,00 no total.")
        XCTAssertTrue(keypad.waiting.isEmpty && keypad.others.isEmpty)
        var one = c.openSales.list[0]
        XCTAssertEqual(KeypadSales([one]).others, [one])
        guard case var .approved(sold)? = one.end else { return XCTFail("\(one)") }
        sold.note = "outro valor"
        one.end = .approved(sold)
        XCTAssertEqual(KeypadSales(c.openSales.list.dropFirst() + [one]).others, [one]) // what is to be read has a card of its own
        c.openSales.done(Set(keypad.paid.map(\.intentID)))
        XCTAssertEqual(shop.memory.text, "[]")
    }

    /// A session that ended without a connection: the face is given once, and signs the journal although the login fails.
    @MainActor
    func testAFailedLoginStillSignsTheJournal() async throws {
        let shop = Shop(), story = shop.story, device = NostrKeys.generate(), secret = device.exportSecret()
        defer { shop.shut() }
        let own = Journal(store: MemoryJournalStore(), devicePubkeyHex: device.publicKeyHex, merchantRootPubHex: device.publicKeyHex, appVersion: "1")
        try own.cashSale(Money(1_250))
        let a = shop.api.authed(deviceKey: { story.login(); return try NostrKeys(secret: secret) }, dpop: SoftwareP256Signer(),
                                session: Session(sessionToken: "t", tokenType: "DPoP", expiresIn: 0, merchantId: "mer_1", deviceId: "dev_1",
                                                 terminalId: "T0000001", accountId: "acc_1"),
                                onKey: { _ = try? own.signPending($0) })
        story.away = true
        do {
            _ = try await a.balance()
            XCTFail("nobody could answer")
        } catch { XCTAssertTrue(error is URLError, "\(error)") }
        XCTAssertEqual(own.toUpload().count, 1)
        let c = shop.open(code: Shop.code, api: { a })
        sell(c, .pix)
        try await onCode(c)
        try await Task.sleep(for: .milliseconds(100))
        XCTAssertEqual(story.logins, 2) // asked once for the sale, and not again for the code
    }

    /// Cash needs nobody: the journal keeps the sale, and "Desfazer" takes it back.
    @MainActor
    func testCashIsWrittenDownAndUndone() async throws {
        let shop = Shop(), c = shop.open(connected: { false }, api: { throw Shop.NoFace() })
        defer { shop.shut() }
        sell(c, .cash)
        XCTAssertEqual(try shop.entries("cash_sale").map { $0["amount"] }, ["4500"])
        let entry = try XCTUnwrap(shop.journal.head)
        XCTAssertEqual(c.state, .approved(Sale(amount: Money(4_500), method: "Dinheiro", claimURL: nil, netAvailable: nil, instant: false, intentID: entry,
                                               paidWith: .cash, returnsIn: .seconds(60))))
        c.cancelSale()
        XCTAssertEqual(c.state, .cancelled(Money(4_500), done: true, message: Wording.cashUndone, sale: nil))
        XCTAssertEqual(try shop.entries("cash_sale_voided").map { $0["voids"] }, [entry])
        c.nextSale()
        XCTAssertEqual(c.state, .entering(.zero, repeat: .cash))
        XCTAssertTrue(c.openSales.list.isEmpty)
        XCTAssertEqual(try shop.results(), [])
    }

    /// What the last request came to says whether the platform is there; while it is not, it is asked now and then.
    @MainActor
    func testThePlatformIsAskedForWhileItIsAway() async throws {
        let shop = Shop(), story = shop.story, a = shop.session(), reach = shop.reach, health = "GET /healthz"
        _ = try await a.intent("pi_1")
        story.on("GET \(payment)") { .refused(500, "internal") } // its own error: it is there
        _ = try? await a.intent("pi_1")
        XCTAssertTrue(reach.answered)
        let never = DispatchSemaphore(value: 0)
        story.on("GET \(payment)") { .lostLater(never) }
        let left = Task { try await a.intent("pi_1") }
        try await until { story.asked("GET \(payment)") == 3 ? true : nil }
        left.cancel() // nobody waits for it any more, which says nothing of the platform
        _ = await left.result
        XCTAssertTrue(reach.answered)
        story.on("GET \(payment)") { .page(502) } // somebody else's answer
        _ = try? await a.intent("pi_1")
        XCTAssertFalse(reach.answered)
        story.on(health) { .page(503) }
        let there = await shop.api.reachable()
        XCTAssertFalse(there)
        let watch = Task { await Connection.watch(reach, every: .milliseconds(20)) { shop.api } }
        defer { watch.cancel() }
        try await until("asked now and then") { story.asked(health) >= 3 ? true : nil }
        XCTAssertFalse(reach.answered)
        story.on(health) { .ok("ok") } // no JSON, but an answer
        try await until("back") { reach.answered ? true : nil }
        try await Task.sleep(for: .milliseconds(50))
        let asked = story.asked(health)
        try await Task.sleep(for: .milliseconds(150))
        XCTAssertEqual(story.asked(health), asked, "it is there: nobody asks any more")
        story.on("POST /v1/payment-intents") { .lostLater(never) } // no answer in time is none
        do {
            _ = try await a.createIntent(IntentCreate(amount: 100), within: .milliseconds(50))
            XCTFail("nobody could answer")
        } catch { XCTAssertEqual((error as? URLError)?.code, .timedOut) }
        try await until("asked for again") { story.asked(health) > asked ? true : nil }

        // What the app says of it, and when it offers to connect.
        XCTAssertNil(Connection.of(session: true, reached: true, pix: true))
        XCTAssertEqual(Connection.of(session: true, reached: false, pix: true), Connection(words: Wording.offline(pix: true), canConnect: false))
        XCTAssertEqual(Connection.of(session: false, reached: false, pix: false), Connection(words: Wording.offline(pix: false), canConnect: true))
        XCTAssertEqual(Connection.of(session: false, reached: true, pix: true), Connection(words: Wording.backOnline, canConnect: true))
    }

    /// The shop's code is kept while nobody answers, and forgotten once the platform says there is none.
    @MainActor
    func testTheShopsCodeIsKeptWhileNobodyAnswers() async throws {
        let shop = Shop(), story = shop.story, a = shop.session(), line = "GET /v1/merchants/mer_1/pix-code"
        story.on(line) {
            .ok(#"{"merchant_id":"mer_1","key":"12345678000195","description":"Banca","merchant_name":"Banca","merchant_city":"Natal","#
                + #""txid_prefix":"GPA43WG9TM7C","max_amount":10000000,"br_code":"the counter's"}"#)
        }
        let told = await a.pixCode(kept: nil)
        XCTAssertEqual(told, Shop.code)
        let unanswered: [@Sendable () -> Story.Answer] = [{ .lost }, { .page(502) }, { .refused(503, "upstream_unavailable") }, { .refused(500, "internal") },
                                                          { .refused(429, "rate_limited") }]
        for answer in unanswered {
            story.on(line, answer)
            let kept = await a.pixCode(kept: Shop.code)
            XCTAssertEqual(kept, Shop.code)
        }
        for (status, code) in [(404, "not_found"), (409, "merchant_not_active"), (503, "not_configured")] {
            story.on(line) { .refused(status, code) }
            let none = await a.pixCode(kept: Shop.code)
            XCTAssertNil(none, code)
        }
    }

    /// What an earlier version of the app wrote down is still followed after the update.
    @MainActor
    func testAnUpdateKeepsTheOpenSales() async throws {
        let shop = Shop(), story = shop.story
        defer { shop.shut() }
        story.intent = Story.intent("captured")
        let c = shop.open(InMemorySales(#"[{"intentID":"pi_1","centavos":4500,"method":"pix","at":1793295000,"label":"","givenUp":false,"logged":false}]"#))
        let found = try await ended(c)
        XCTAssertFalse(found.byCode || found.missing)
        XCTAssertEqual(found.intentID, "pi_1")
    }

    // MARK: "Cancelar venda"

    @MainActor private func sold(_ c: CheckoutController, _ story: Story, _ method: PayMethod) async throws {
        story.on(sale) { story.intent = Story.intent("captured"); return .ok(#"{"status":"approved","payment_intent_id":"pi_1"}"#) }
        sell(c, method)
        if method == .pix {
            try await onQR(c)
            story.intent = Story.intent("captured")
        }
        _ = try await approved(c)
    }

    @MainActor private func undo(_ c: CheckoutController) async throws -> (done: Bool, message: String) {
        c.cancelSale()
        return try await until("cancelled") { if case let .cancelled(_, done, message, _) = c.state { (done, message) } else { nil } }
    }

    @MainActor
    func testACancellationWithoutAnAnswerIsAskedAgainAsTheSameRequest() async throws {
        let shop = Shop(), story = shop.story, c = shop.open(), refunds = "POST /v1/refunds"
        defer { shop.shut() }
        try await sold(c, story, .pix)
        let unknown: [@Sendable () -> Story.Answer] = [{ .lost }, { .refused(409, "idempotency_in_progress") }, { .refused(503, "upstream_unavailable") }]
        for answer in unknown {
            story.on(refunds, answer)
            let r = try await undo(c)
            XCTAssertFalse(r.done)
            XCTAssertTrue(r.message.contains("Ainda não se sabe"), r.message)
        }
        story.on(refunds, nil)
        let done = try await undo(c)
        XCTAssertTrue(done.done)
        XCTAssertEqual(done.message, Wording.returnedPix)
        XCTAssertEqual(story.keys(refunds).count, 4)
        XCTAssertEqual(Set(story.keys(refunds)).count, 1)

        // A refusal is an answer: the next try is a new request.
        c.nextSale()
        try await sold(c, story, .pix)
        story.on(refunds) { .refused(422, "insufficient_funds") }
        for _ in 0..<2 {
            let r = try await undo(c)
            XCTAssertTrue(r.message.hasPrefix("O saldo da loja não cobre a devolução."), r.message)
        }
        XCTAssertEqual(Set(story.keys(refunds)).count, 3)
        // Refused because an earlier try had given it all back.
        story.intent = Story.intent("refunded")
        story.on(refunds) { .refused(409, "conflict", "conflict: only captured payments can be refunded") }
        let back = try await undo(c)
        XCTAssertTrue(back.done)
    }

    @MainActor
    func testACardSaleOfAnotherDayIsRefunded() async throws {
        let shop = Shop(), story = shop.story, c = shop.open()
        defer { shop.shut() }
        try await sold(c, story, .credit)
        story.on("POST \(payment)/cancel") { .refused(409, "cancel_window_closed") }
        story.on("POST /v1/refunds") { story.intent = Story.intent("refunded"); return .ok(#"{"id":"re_1","status":"succeeded","amount":4500}"#) }
        var r = try await undo(c)
        XCTAssertTrue(r.done)
        XCTAssertEqual(r.message, Wording.returnedCard)
        XCTAssertEqual(story.asked("POST /v1/refunds"), 1)
        try await until { shop.taken.count == 2 ? true : nil }
        XCTAssertEqual(shop.taken.map(\.status), ["captured", "refunded"])

        c.nextSale()
        try await sold(c, story, .credit)
        story.on("POST \(payment)/cancel") { .refused(409, "conflict", "conflict: a chargeback already returns this money to the customer") }
        r = try await undo(c)
        XCTAssertFalse(r.done)
        XCTAssertTrue(r.message.hasPrefix("Esta venda não pode ser cancelada pelo app."), r.message)
        // The cancellation had gone through, and only its answer was lost.
        story.intent = Story.intent("canceled")
        r = try await undo(c)
        XCTAssertTrue(r.done)
        XCTAssertEqual(r.message, Wording.cancelled)
        XCTAssertEqual(shop.taken.last?.status, "canceled")
        XCTAssertEqual(story.asked("POST /v1/refunds"), 1)
    }

    /// A payout asked twice because its answer was lost goes once.
    @MainActor
    func testARepeatedPayoutIsTheSameRequest() async throws {
        let shop = Shop(), story = shop.story, payouts = "POST /v1/payouts", a = shop.session(face: true)
        story.on(payouts) { .lost }
        for _ in 0..<2 { _ = try? await a.payout(quoteID: "pq_1") }
        story.on(payouts) { .refused(503, "upstream_unavailable") }
        _ = try? await a.payout(quoteID: "pq_1")
        story.on(payouts) { .refused(409, "conflict", "conflict: quote not found or already used") }
        for _ in 0..<2 { _ = try? await a.payout(quoteID: "pq_1") }
        let keys = story.keys(payouts)
        XCTAssertEqual(keys.count, 5)
        XCTAssertEqual(Set(keys.prefix(4)).count, 1)
        XCTAssertNotEqual(keys[4], keys[3]) // the refusal was an answer
        _ = try? await a.payout(quoteID: "pq_2")
        XCTAssertFalse(keys.contains(try XCTUnwrap(story.keys(payouts).last)))
    }
}
