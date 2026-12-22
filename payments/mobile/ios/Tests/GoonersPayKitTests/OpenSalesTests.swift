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
        case lost
        /// Lost too, but only once the gate opens.
        case lostLater(DispatchSemaphore)
    }

    private let lock = NSLock()
    private var now = Story.intent("requires_payment_method")
    private var scripted: [String: @Sendable () -> Answer] = [:]
    private var requests: [(line: String, key: String?)] = []
    private var faces = 0

    /// The payment as the platform has it.
    var intent: String {
        get { lock.withLock { now } }
        set { lock.withLock { now = newValue } }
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
        if let script { return script() }
        switch line {
        case "POST /v1/payment-intents": intent = Self.intent("requires_payment_method")
        case "POST \(payment)/confirm": intent = Self.intent("requires_action", #","next_action":{"type":"pix_qr_code","br_code":"\#(Self.pixCode)"}"#)
        case "POST \(payment)/cancel": intent = Self.intent("canceled")
        case "GET \(payment)": break
        case "POST /v1/refunds": return .ok(#"{"id":"re_1","status":"succeeded","amount":4500}"#)
        default: return .refused(404, "not_found")
        }
        return .ok(intent)
    }
}

/// Carries the requests to the story instead of the network.
private final class Wire: URLProtocol {
    nonisolated(unsafe) static var story = Story()
    private let lock = NSLock()
    private var stopped = false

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
                if !me.lock.withLock({ me.stopped }) { me.client?.urlProtocol(me, didFailWithError: URLError(.networkConnectionLost)) }
            }
        case let .ok(body): (status, json) = (200, body)
        case let .refused(code, problem, detail): (status, json) = (code, #"{"title":"x","status":\#(code),"code":"\#(problem)","detail":"\#(detail)"}"#)
        }
        client?.urlProtocol(self, didReceive: HTTPURLResponse(url: request.url!, statusCode: status, httpVersion: "HTTP/1.1", headerFields: nil)!, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: Data(json.utf8))
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() { lock.withLock { stopped = true } }
}

private struct Traces: StanSource {
    func next() -> String { "000007" }
}

/// One phone of one shop, and what it keeps while the app is closed.
@MainActor private final class Shop {
    let story = Story()
    let memory = InMemorySales()
    private let key = NostrKeys.generate()
    let journal: Journal
    private let api: GoonersPayAPI
    private var apps: [CheckoutController] = []

    init() {
        Wire.story = story
        let c = URLSessionConfiguration.ephemeral
        c.protocolClasses = [Wire.self]
        api = GoonersPayAPI(baseURL: "https://api.goonerspay.example", session: URLSession(configuration: c))
        journal = Journal(store: MemoryJournalStore(), devicePubkeyHex: key.publicKeyHex, merchantRootPubHex: key.publicKeyHex, appVersion: "1")
    }

    struct NoFace: Error {}

    func session(expiresIn: Int64 = 3600) -> GoonersPayAPI.Authed {
        api.authed(deviceKey: { [story] in story.login(); throw NoFace() }, dpop: SoftwareP256Signer(),
                   session: Session(sessionToken: "t", tokenType: "DPoP", expiresIn: expiresIn, merchantId: "mer_1", deviceId: "dev_1",
                                    terminalId: "T0000001", accountId: "acc_1"))
    }

    /// Starts the app; memory is what an earlier one left behind.
    func open(_ memory: InMemorySales? = nil, patience: Duration = .seconds(60), api: (@MainActor () throws -> GoonersPayAPI.Authed)? = nil) -> CheckoutController {
        let usual = session()
        let journal = journal
        let c = CheckoutController(api: api ?? { usual }, reader: { SandboxCardReader(devKey: Data(count: 32)) }, stan: Traces(), pixPoll: .milliseconds(20),
                                   journal: { journal }, cryptoOffer: { CryptoChoice() }, autoReturn: .seconds(60), sales: memory ?? self.memory, patience: patience)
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

    /// The results the journal has, in order.
    func results() throws -> [String] {
        try journal.signPending(key)
        return try journal.toUpload().compactMap {
            let entry = try JSONSerialization.jsonObject(with: Data($0.content.utf8)) as! [String: Any]
            return entry["type"] as? String == "auth_result" ? entry["result"] as? String : nil
        }
    }
}

@MainActor private final class Box {
    var session: GoonersPayAPI.Authed?
}

/// Sales whose answer is lost on the way (docs/05 §3.3): the phone asks what became of them, and never guesses.
final class OpenSalesTests: XCTestCase {
    private struct TooLate: Error, CustomStringConvertible { let description: String }

    /// Waits up to five seconds for a value.
    @MainActor @discardableResult
    private func until<T>(_ what: String = "", _ value: () -> T?) async throws -> T {
        for _ in 0..<1000 {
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
        try await until("declined") { if case let .declined(_, m) = c.state { m } else { nil } }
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
    }

    /// Two taps on the sheet, or on two of its methods, are one sale.
    @MainActor
    func testASecondTapStartsNothing() async throws {
        let shop = Shop(), story = shop.story, c = shop.open()
        defer { shop.shut() }
        story.on(sale) { story.intent = Story.intent("captured"); return .ok(#"{"status":"approved","payment_intent_id":"pi_1"}"#) }
        sell(c, .credit)
        XCTAssertEqual(c.state, .preparing(Money(4_500)))
        XCTAssertFalse(c.state.idle)
        c.choose(.credit)
        c.choose(.pix)
        _ = try await approved(c)
        try await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(story.asked("POST /v1/payment-intents"), 1)
        XCTAssertEqual(story.asked(sale), 1)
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
        story.intent = Story.intent("captured", #","receipt":{"claim_url":"https://r.example/c#k=1"}"#)
        story.on("GET \(payment)", nil)
        let found = try await ended(c)
        XCTAssertEqual(found.words, "A venda foi aprovada.")
        c.digit(7)
        XCTAssertEqual(c.state.amount, Money(7))
        c.see(found)
        guard case let .approved(shown) = c.state else { return XCTFail("\(c.state)") }
        XCTAssertEqual(shown.claimURL, "https://r.example/c#k=1")
        XCTAssertNil(shown.returnsIn)
        XCTAssertTrue(c.openSales.list.isEmpty)
        XCTAssertEqual(try shop.results(), ["approved"])
        let undone = try await undo(c) // and can still be taken back
        XCTAssertEqual(undone.message, Wording.cancelled)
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
        let c = shop.open(left) {
            guard let session = box.session else { throw Shop.NoFace() }
            return session
        }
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
        let c = shop.open(patience: .milliseconds(50)) { renewed.session ?? (story.asked("POST /v1/terminal/authorizations") == 0 ? good : old) }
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
        var r = try await undo(c)
        XCTAssertTrue(r.done)
        XCTAssertEqual(r.message, Wording.returnedCard)
        XCTAssertEqual(story.asked("POST /v1/refunds"), 1)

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
        XCTAssertEqual(story.asked("POST /v1/refunds"), 1)
    }

    /// A payout asked twice because its answer was lost goes once.
    @MainActor
    func testARepeatedPayoutIsTheSameRequest() async throws {
        let shop = Shop(), story = shop.story, payouts = "POST /v1/payouts", a = shop.session()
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
