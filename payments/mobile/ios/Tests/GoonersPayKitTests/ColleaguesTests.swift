import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
import XCTest
@testable import GoonersPayKit

/// A platform that keeps the shop's payments, and the banks behind it.
private final class Bank: @unchecked Sendable {
    struct Payment {
        var id: String
        var amount: Int64
        var installments: Int?
        var at = "2026-10-29T17:00:00Z"
        var status = "requires_payment_method"
        var attempt = "null"
        var next = "null"
        var channel = "card_present"

        var json: String {
            let parcelas = installments.map { #""installments":{"count":\#($0),"type":"merchant"},"# } ?? ""
            let receipt = status == "captured" ? #""receipt":{"claim_url":"https://r.example/c#k=\#(id.suffix(1))"},"# : ""
            return #"{"id":"\#(id)","status":"\#(status)","amount":\#(amount),"merchant_id":"mer_1","channel":"\#(channel)","created_at":"\#(at)",\#(parcelas)\#(receipt)"#
                + #""next_action":\#(next),"latest_attempt":\#(attempt)}"#
        }
    }

    static let visa = #"{"brand":"visa","last4":"1111","funding":"credit"}"#
    static func id(_ n: Int) -> String { "pi_" + String(format: "%026d", n) }

    private let lock = NSRecursiveLock()
    private var payments: [String: Payment] = [:]
    private var lines: [String] = []
    private var answers: [String] = []
    private var isShut = false
    private var vouched: [MessageKey?] = []
    private var refusing: Int?
    private var gate: DispatchSemaphore?

    func payment(_ n: Int) -> Payment? { lock.withLock { payments[Self.id(n)] } }
    func status(_ n: Int) -> String? { payment(n)?.status }
    var count: Int { lock.withLock { payments.count } }
    var seen: [String] { lock.withLock { lines } }
    func put(_ p: Payment) { lock.withLock { payments[p.id] = p } }
    func change(_ n: Int, _ f: (inout Payment) -> Void) { lock.withLock { f(&payments[Self.id(n)]!) } }
    /// What the bank says next; it approves once they run out.
    func next(_ said: String) { lock.withLock { answers.append(said) } }
    /// It opens no payment more.
    var shut: Bool {
        get { lock.withLock { isShut } }
        set { lock.withLock { isShut = newValue } }
    }
    /// The message key each login named, and how logins are refused.
    var logins: [MessageKey?] { lock.withLock { vouched } }
    func refuseLogins(_ status: Int?) { lock.withLock { refusing = status } }
    /// The bank takes its time from here until `goOn`.
    func think() { lock.withLock { gate = DispatchSemaphore(value: 0) } }
    func goOn() {
        let g = lock.withLock {
            defer { gate = nil }
            return gate
        }
        for _ in 0..<8 { g?.signal() }
    }

    /// The gate a request has to wait at.
    func gate(_ r: URLRequest) -> DispatchSemaphore? { lock.withLock { r.url!.path == "/v1/terminal/authorizations" ? gate : nil } }

    private struct Body: Decodable {
        struct Count: Decodable { var count: Int }
        var amount: Int64?
        var installments: Count?
        var paymentIntentId: String?
        var messageKey: MessageKey?
    }

    private static func body(_ r: URLRequest) -> Data {
        if let b = r.httpBody { return b }
        guard let s = r.httpBodyStream else { return Data() }
        s.open()
        defer { s.close() }
        var out = Data(), buf = [UInt8](repeating: 0, count: 4096)
        while case let n = s.read(&buf, maxLength: buf.count), n > 0 { out.append(contentsOf: buf[..<n]) }
        return out
    }

    /// What it answers at once, and, of a card, what it answers in the end.
    func answer(_ r: URLRequest) -> () -> (Int, String) {
        let path = r.url!.path
        let body = try? GoonersPayAPI.decoder.decode(Body.self, from: Self.body(r))
        func say(_ status: Int, _ json: String) -> () -> (Int, String) { { (status, json) } }
        return lock.withLock {
            lines.append("\(r.httpMethod!) \(path)")
            if path == "/v1/auth/nostr" {
                vouched.append(body!.messageKey)
                if let refusing { return say(refusing, "{}") }
                return say(200, #"{"session_token":"t","token_type":"DPoP","expires_in":900,"merchant_id":"mer_1","device_id":"dev_1","account_id":"acc_1"}"#)
            }
            if path == "/v1/payment-intents" {
                if isShut { return say(503, #"{"code":"not_configured"}"#) }
                let n = payments.count + 1
                let p = Payment(id: Self.id(n), amount: body!.amount!, installments: body!.installments?.count, at: String(format: "2026-10-29T17:42:%02dZ", n))
                payments[p.id] = p
                return say(200, p.json)
            }
            if path == "/v1/terminal/authorizations" {
                guard let id = body!.paymentIntentId, let p = payments[id] else { return say(404, "{}") }
                if p.status != "requires_payment_method" { return say(409, #"{"code":"invalid_state"}"#) }
                payments[id]!.status = "processing"
                return { self.authorize(id) }
            }
            let parts = path.split(separator: "/").map(String.init)
            guard parts.count > 2, var p = payments[parts[2]] else { return say(404, #"{"code":"not_found"}"#) }
            if parts.last == "cancel" {
                if p.status != "requires_payment_method" && p.status != "canceled" { return say(409, #"{"code":"invalid_state"}"#) }
                p.status = "canceled"
            } else if parts.last == "confirm" {
                p.next = #"{"type":"crypto_transfer","asset":"USDT","network":"tron","amount":"8.25","address":"TAddress","uri":"tron:TAddress"}"#
                p.status = "requires_action"
            }
            payments[p.id] = p
            return say(200, p.json)
        }
    }

    private func authorize(_ id: String) -> (Int, String) {
        lock.withLock {
            let said = answers.isEmpty ? "approved" : answers.removeFirst()
            if said == "approved" {
                payments[id]!.attempt = #"{"card":\#(Self.visa)}"#
                payments[id]!.status = "captured"
                return (200, #"{"status":"approved","payment_intent_id":"\#(id)","card":\#(Self.visa),"receipt":{"nostr_event_id":"ab","claim_qr":"https://r.example/c#k=\#(id.suffix(1))"},"settlement":{"mode":"instant","net_available":12576}}"#)
            }
            payments[id]!.attempt = said == "pin_required" ? #"{"decline_code":"authentication_required","card":\#(Self.visa)}"#
                : #"{"decline_code":"insufficient_funds","customer_message":"Saldo insuficiente.","card":\#(Self.visa)}"#
            payments[id]!.status = "failed"
            return (200, #"{"status":"\#(said)","payment_intent_id":"\#(id)","customer_message":"Saldo insuficiente."}"#)
        }
    }
}

/// Carries the requests to the bank instead of the network.
private final class Till: URLProtocol {
    nonisolated(unsafe) static var bank = Bank()

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() {
        let answer = Self.bank.answer(request)
        guard let gate = Self.bank.gate(request) else { return finish(answer()) }
        nonisolated(unsafe) let (me, wait) = (self, answer)
        Thread.detachNewThread {
            _ = gate.wait(timeout: .now() + 20)
            me.finish(wait())
        }
    }
    private func finish(_ answer: (status: Int, json: String)) {
        client?.urlProtocol(self, didReceive: HTTPURLResponse(url: request.url!, statusCode: answer.status, httpVersion: "HTTP/1.1", headerFields: nil)!, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: Data(answer.json.utf8))
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() {}
}

/// The time of day. It stands still until a test moves it on: nothing here happens because the machine was slow, or fails to because it was fast.
private final class Clock: @unchecked Sendable {
    private let lock = NSLock()
    private var time = Int64(Date().timeIntervalSince1970)
    var now: Int64 { lock.withLock { time } }
    func pass(_ seconds: Int64) { lock.withLock { time += seconds } }
}

/// A reader whose customer waits for the test.
private final class Patient: CardReader, @unchecked Sendable {
    private let lock = NSLock()
    private var taps = 0
    private var readers = 0
    private var failure: CardReadError?
    private let inner = SandboxCardReader(devKey: Data(count: 32))
    let name = "Leitor"
    var product: String { inner.product }
    /// The reads under way.
    var reading: Int { lock.withLock { readers } }

    func tap(_ failure: CardReadError? = nil) {
        lock.withLock {
            taps += 1
            self.failure = failure
        }
    }

    private func tapped() -> Bool {
        lock.withLock {
            guard taps > 0 else { return false }
            taps -= 1
            return true
        }
    }

    func read(amount: Money, application: EmvApplication, pin: Bool) async throws -> EncryptedCard {
        lock.withLock { readers += 1 }
        defer { lock.withLock { readers -= 1 } }
        while !tapped() { try await Task.sleep(for: .milliseconds(3)) }
        if let failure = lock.withLock({ failure }) { throw failure }
        return try await inner.read(amount: amount, application: application, pin: pin)
    }
}

private struct Traces: StanSource {
    func next() -> String { "000001" }
}

/// Joins phones without a relay: what one sends reaches the one it is wrapped for, when both are up.
@MainActor final class Air { fileprivate(set) var lines: [String: AirLine] = [:] }

@MainActor final class AirLine: GoonersPayKit.Line {
    private let air: Air
    private(set) var up = true
    var changed: (() -> Void)?
    let heard: AsyncStream<NostrEvent>
    private let brings: AsyncStream<NostrEvent>.Continuation
    private(set) var sent = 0
    /// What reached it.
    private(set) var wraps: [NostrEvent] = []
    /// The relays it was last told to stay on.
    private(set) var over: [String]?

    init(_ air: Air, _ key: String) {
        self.air = air
        (heard, brings) = AsyncStream.makeStream(of: NostrEvent.self)
        air.lines[key] = self
    }

    func goes(up: Bool) {
        self.up = up
        changed?()
    }

    func send(_ wrap: NostrEvent) {
        guard up else { return }
        sent += 1
        guard let to = air.lines[wrap.tag("p")![1]], to.up else { return }
        to.wraps.append(wrap)
        to.brings.yield(wrap)
    }

    /// How often a connection that was lost was to be tried again at once.
    private(set) var woken = 0
    func wake() { woken += 1 }

    func stay(_ relays: [String]) async {
        over = relays
        try? await Task.sleep(for: .seconds(3600))
        over = nil
    }
}

/// The phones of a shop, and those that are not.
@MainActor private final class Shop {
    let clock = Clock()
    let bank = Bank()
    let root = NostrKeys.generate()
    let air = Air()
    var phones: [Phone] = []
    /// Phones that were stopped: the platform lists them as such.
    var lost: [Phone] = []
    /// How often the platform was asked which phones the shop has.
    var asked = 0
    let http: URLSession

    init() {
        Till.bank = bank
        let c = URLSessionConfiguration.ephemeral
        c.protocolClasses = [Till.self]
        http = URLSession(configuration: c)
    }

    var devices: [Device] { phones.map { $0.listed() } + lost.map { $0.listed("revoked") } }

    /// Ends every app of the test, so none asks the next test's platform.
    func shut() {
        bank.goOn()
        air.lines.values.forEach { $0.goes(up: false) }
        (phones + others).forEach { $0.close() }
    }

    var others: [Phone] = []
}

@MainActor private final class Phone {
    let name: String
    private let shop: Shop
    private let terminal: String?
    private let reads: Bool
    private let opened: String
    let device = NostrKeys.generate()
    var me = MessageIdentity()
    private(set) var line: AirLine
    let reader = Patient()
    /// What it keeps of its own sales (Records), and of what it did.
    var taken: [String] = []
    let memory = InMemoryMethods()
    var sales = InMemorySales()
    let journal: Journal
    private let authed: GoonersPayAPI.Authed
    private let version = AppVersion { "ios/1" }
    /// How often it asks the platform about a sale by itself.
    private let poll: Duration
    /// It has a connection.
    var online = true
    private(set) var checkout: CheckoutController!
    private(set) var team: Colleagues!

    init(_ shop: Shop, _ name: String, terminal: String? = "T0000001", reads: Bool = true, opened: String = "2026-10-29T12:00:00Z", listed: Bool = true, noCards: Bool = false,
         left: String = "", poll: Duration = .milliseconds(20)) throws {
        (self.shop, self.name, self.terminal, self.reads, self.opened, self.poll) = (shop, name, terminal, reads, opened, poll)
        me.accepted(try me.vouch(device, now: shop.clock.now))
        line = AirLine(shop.air, me.keys.publicKeyHex)
        journal = Journal(store: MemoryJournalStore(), devicePubkeyHex: device.publicKeyHex, merchantRootPubHex: shop.root.publicKeyHex, appVersion: "1")
        var session = Session(sessionToken: "t", tokenType: "DPoP", expiresIn: 3600, merchantId: "mer_1", deviceId: "dev_\(name)", terminalId: terminal, accountId: "acc_1")
        if noCards { session.restrictions = ["no_card"] }
        let secret = device.exportSecret()
        authed = GoonersPayAPI(baseURL: "https://api.goonerspay.example", session: shop.http)
            .authed(deviceKey: { try NostrKeys(secret: secret) }, dpop: SoftwareP256Signer(), session: session)
        version.loggedIn(session)
        if !left.isEmpty { sales = InMemorySales(left) }
        if listed { shop.phones.append(self) } else { shop.others.append(self) }
        start()
    }

    private func start() {
        let (authed, journal, shop) = (authed, journal, shop)
        team = Colleagues(me: me, line: line, root: { shop.root.publicKeyHex }, phonesNow: {
            shop.asked += 1
            return shop.devices
        }, busy: { [weak self] in self?.checkout.state.idle != true }, takesCards: { [weak self] in self?.checkout.takesCards == true }, clock: { [clock = shop.clock] in clock.now },
           again: .milliseconds(60))
        team.relays = ["wss://relay"]
        checkout = CheckoutController(api: { authed }, reader: { [reader, reads] in
            if reads { return reader }
            throw CardReadError("Nenhum leitor de cartão disponível neste aparelho. Use Pix.")
        }, stan: Traces(), pixPoll: poll, journal: { journal }, memory: memory, cryptoOffer: { CryptoChoice() }, autoReturn: .milliseconds(300), version: version,
           sales: sales, clock: { [clock = shop.clock] in clock.now }, connected: { [weak self] in self?.online == true }, seen: { [weak self] p in self?.taken.append(p.id) }, colleagues: team, readsCards: { [reads] in reads })
    }

    /// The app is closed and opened: what it had in memory is gone, its message key too.
    func opensAgain() throws {
        close()
        me = MessageIdentity()
        me.accepted(try me.vouch(device, now: shop.clock.now))
        line = AirLine(shop.air, me.keys.publicKeyHex)
        start()
    }

    func close() {
        checkout.nextSale()
        checkout.openSales.clear()
    }

    func listed(_ status: String = "active") -> Device {
        Device(id: "dev_\(name)", merchantId: "mer_1", deviceNpub: try! Bech32.npub(device.publicKeyHex), platform: "ios", label: name, status: status, terminalId: terminal,
               lastSeenAt: opened, messageKey: me.vouched!.key)
    }

    var state: CheckoutState { checkout.state }
    var sheet: MethodSheet? { if case let .choosingMethod(s) = state { s } else { nil } }
    var typed: Money? { if case let .entering(m, _) = state { m } else { nil } }
    var answer: Answer? { if case let .handed(_, _, a) = state { a } else { nil } }
    var declined: String? { if case let .declined(_, message, _) = state { message } else { nil } }
    var approved: Sale? { if case let .approved(s) = state { s } else { nil } }
    var waitingForCard: Bool { if case .waitingForCard = state { true } else { false } }
    var waitingForPIN: Bool { if case .waitingForCard(_, _, true) = state { true } else { false } }

    /// The keypad, then the sheet; the app knows the shop's phones as after a login.
    @discardableResult func charge(_ amount: Int64) throws -> MethodSheet {
        team.know(shop.devices)
        checkout.set(Money(amount))
        checkout.charge()
        return try XCTUnwrap(sheet)
    }

    /// The sale's card goes to the phone of that name, or to the only other one.
    func hands(_ amount: Int64, to name: String? = nil, _ method: PayMethod = .credit, installments: Int = 1) throws {
        let s = try charge(amount)
        checkout.cardOn(try XCTUnwrap(name == nil ? s.phones.only : s.phones.first { $0.name == name }))
        checkout.choose(method, installments: installments)
    }

    func accept() throws { checkout.take(try XCTUnwrap(team.accept())) }

    /// Says `m` to `to`, by hand: also what the app would not say.
    func says(_ to: Phone, _ m: ChargeMessage, vouched: MessageIdentity.Vouched? = nil, root: String? = nil, at: Int64? = nil) throws {
        let e = try m.event(to: to.me.keys.publicKeyHex, root: root ?? shop.root.publicKeyHex, from: me.keys, vouched: vouched ?? me.vouched!, at: at ?? shop.clock.now)
        line.send(try GiftWrap.wrap(e, author: me.keys, to: to.me.keys.publicKeyHex))
    }

    /// What the others said to its app so far.
    var told: [ChargeMessage] {
        line.wraps.compactMap { GiftWrap.open($0, me.keys) }.compactMap { ChargeMessage.read($0, root: shop.root.publicKeyHex, now: shop.clock.now)?.message }
    }

    /// What the journal has, in order.
    func types() throws -> [String] {
        try journal.signPending(device)
        return try journal.toUpload().compactMap {
            guard case let .object(entry) = try JSONDecoder().decode(JSONValue.self, from: Data($0.content.utf8)), case let .string(type)? = entry["type"] else { return nil }
            return type
        }
    }
}

private extension Array {
    var only: Element? { count == 1 ? first : nil }
}

/// A card sale made on one phone of the shop and paid on another (docs/05 §2.11, docs/03 §4.6).
final class ColleaguesTests: XCTestCase {
    private struct TooLate: Error, CustomStringConvertible { let description: String }

    /// Waits up to half a minute for a value: the first test of a run starts cold, on a machine that may be compiling.
    @MainActor @discardableResult
    private func until<T>(_ what: String, _ value: () -> T?) async throws -> T {
        for _ in 0..<6000 {
            if let v = value() { return v }
            try await Task.sleep(for: .milliseconds(5))
        }
        throw TooLate(description: "waited in vain: \(what)")
    }

    @MainActor private func eventually(_ what: String, _ yes: () -> Bool) async throws { try await until(what) { yes() ? true : nil } }
    @MainActor private func asked(_ p: Phone) async throws -> Asked { try await until("\(p.name) is asked") { p.team.request } }
    @MainActor private func hears(_ p: Phone, _ state: ChargeMessage.State) async throws { try await eventually("\(p.name) hears \(state)") { p.answer?.state == state } }
    @MainActor private func approved(_ p: Phone) async throws -> Sale { try await until("\(p.name) approved") { p.approved } }
    @MainActor private func declined(_ p: Phone) async throws -> String { try await until("\(p.name) declined") { p.declined } }
    @MainActor private func wait(_ ms: Int) async throws { try await Task.sleep(for: .milliseconds(ms)) }

    @MainActor
    func testACardIsTakenOnAColleaguesPhone() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão", terminal: nil, reads: false)
        let till = try Phone(shop, "Caixa 1", opened: "2026-10-29T12:00:00Z")
        let hall = try Phone(shop, "Salão", opened: "2026-10-29T13:00:00Z")
        _ = try Phone(shop, "Escritório", terminal: nil)
        let sheet = try counter.charge(12_990)
        // The ones with a terminal, the one used last first; this phone reads no card, so it starts with one of them.
        XCTAssertEqual([CardPhone(device: hall.device.publicKeyHex, name: "Salão"), CardPhone(device: till.device.publicKeyHex, name: "Caixa 1")], sheet.phones)
        XCTAssertEqual("Salão", sheet.phone?.name)
        XCTAssertFalse(sheet.here)
        counter.checkout.cardOn(nil)
        XCTAssertEqual(sheet, counter.sheet, "a phone without a reader does not choose itself")
        counter.checkout.cardOn(sheet.phones[1])
        counter.checkout.choose(.credit, installments: 3)

        let asks = try await asked(till)
        XCTAssertEqual(Asked(payment: Bank.id(1), amount: Money(12_990), method: .credit, installments: 3, display: nil, from: "Balcão"), asks)
        try await hears(counter, .shown)
        XCTAssertEqual(1, counter.line.woken, "a connection that was lost is tried again now")
        XCTAssertEqual(.entering(.zero), till.state)
        try till.accept()
        XCTAssertNil(till.team.request)
        try await eventually("the till waits for the card") { till.waitingForCard }
        try await hears(counter, .charging)
        XCTAssertTrue(counter.state.waits && till.state.waits, "both screens stay on")
        XCTAssertEqual(.handed(Money(12_990), phone: "Caixa 1", answer: Answer(state: .charging)), counter.state)
        XCTAssertFalse(counter.answer!.sent || counter.state.idle)

        shop.bank.think()
        till.reader.tap()
        try await hears(counter, .authorizing)
        XCTAssertTrue(counter.answer!.sent)
        shop.bank.goOn()
        let paid = try await approved(counter)
        XCTAssertEqual(Sale(amount: Money(12_990), method: "Visa •••• 1111 · 3×", claimURL: "https://r.example/c#k=1", netAvailable: nil, instant: false, intentID: Bank.id(1),
                            paidWith: .credit, returnsIn: .milliseconds(300)), paid)
        let there = try await approved(till)
        XCTAssertEqual("Visa •••• 1111 · 3×", there.method)
        XCTAssertFalse(CheckoutState.approved(paid).waits || CheckoutState.entering(.zero).waits || CheckoutState.declined(Money(1), message: "").waits)

        // One payment, one card; the phone that took it writes it down, and the other does not.
        XCTAssertEqual(1, shop.bank.count)
        XCTAssertEqual([Bank.id(1)], till.taken)
        XCTAssertTrue(counter.taken.isEmpty)
        XCTAssertEqual(["tap_started", "auth_result"], try till.types())
        XCTAssertEqual([], try counter.types())
        XCTAssertTrue(counter.checkout.openSales.list.isEmpty && till.checkout.openSales.list.isEmpty)
        try await eventually("the keypad is back") { counter.typed == .zero }
        // Nobody asks any more, and next time it starts with the phone it used.
        let sent = counter.line.sent
        try await wait(200)
        XCTAssertEqual(sent, counter.line.sent)
        XCTAssertEqual("Caixa 1", try counter.charge(500).phone?.name)
        XCTAssertEqual(0, hall.reader.reading)
        XCTAssertNil(hall.team.request)
        // A phone that reads cards starts with itself.
        try await eventually("the till's keypad too") { till.typed != nil }
        let own = try till.charge(500)
        XCTAssertNil(own.phone)
        XCTAssertTrue(own.here)
    }

    @MainActor
    func testTheOtherPhoneSaysNoOrIsBusy() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão"), till = try Phone(shop, "Caixa 1")
        try counter.hands(5_000, .debit)
        let asks = try await asked(till)
        XCTAssertEqual(.debit, asks.method)
        till.team.refuse()
        let no = try await declined(counter)
        XCTAssertEqual("Caixa 1 não aceitou a cobrança. Nenhum valor foi cobrado.", no)
        XCTAssertEqual("canceled", shop.bank.status(1))
        XCTAssertNil(till.team.request)
        XCTAssertNil(till.team.accept())
        counter.checkout.back() // the amount is there for another method

        // In the middle of a sale of its own, or with another phone's on the screen.
        XCTAssertEqual(Money(5_000), counter.typed)
        try till.charge(700)
        till.checkout.choose(.credit)
        try await eventually("the till waits for a card") { till.waitingForCard }
        try counter.hands(5_000)
        let busy = try await declined(counter)
        XCTAssertEqual("Caixa 1 está no meio de outra venda. Nenhum valor foi cobrado.", busy)
        XCTAssertNil(till.team.request)
        XCTAssertEqual(Money(700), till.state.amount)
        till.checkout.back()

        let hall = try Phone(shop, "Salão")
        till.team.know(shop.devices)
        counter.checkout.back()
        try counter.hands(100, to: "Caixa 1")
        let first = try await asked(till)
        XCTAssertEqual("Balcão", first.from)
        try hall.hands(200, to: "Caixa 1")
        let second = try await declined(hall)
        XCTAssertEqual("Caixa 1 está no meio de outra venda. Nenhum valor foi cobrado.", second)
        XCTAssertEqual("Balcão", till.team.request?.from)
        // The one that asks is busy as well.
        till.checkout.nextSale()
        try till.hands(300, to: "Balcão")
        let back = try await declined(till)
        XCTAssertEqual("Balcão está no meio de outra venda. Nenhum valor foi cobrado.", back)
        // One without a reader does not bother the person who holds it.
        _ = try Phone(shop, "Escritório", reads: false)
        till.checkout.nextSale()
        try till.hands(400, to: "Escritório")
        let unable = try await declined(till)
        XCTAssertEqual("Escritório não aceita cartão agora. Nenhum valor foi cobrado.", unable)
    }

    @MainActor
    func testThePhoneThatAsksTakesItBack() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão"), till = try Phone(shop, "Caixa 1")
        // Before anybody there answered.
        try counter.hands(1_000)
        _ = try await asked(till)
        counter.checkout.back()
        XCTAssertEqual(.entering(Money(1_000), repeat: .credit), counter.state)
        try await eventually("it leaves the screen") { till.team.request == nil }
        try await eventually("the platform is told") { shop.bank.status(1) == "canceled" }

        // While it waits for the card: its reader stops, and what was being typed there is back.
        till.checkout.set(Money(4_321))
        try counter.hands(2_000)
        _ = try await asked(till)
        try till.accept()
        try await eventually("the till waits for the card") { till.waitingForCard && till.reader.reading == 1 }
        try await hears(counter, .charging)
        counter.checkout.nextSale()
        _ = try await declined(till)
        XCTAssertEqual(.declined(Money(2_000), message: "Balcão cancelou a cobrança. Nenhum valor foi cobrado.", from: "Balcão"), till.state)
        try await eventually("the reader stops") { till.reader.reading == 0 }
        try await eventually("the platform is told") { shop.bank.status(2) == "canceled" }
        XCTAssertEqual("Balcão cancelou a cobrança. Nenhum valor foi cobrado.", till.declined)
        till.checkout.back()
        XCTAssertEqual(Money(4_321), till.typed)
        till.checkout.nextSale()
        XCTAssertEqual(.zero, till.typed)

        // The card got there first: nothing is taken back, and the keypad says so.
        shop.bank.think()
        try counter.hands(3_000)
        _ = try await asked(till)
        try till.accept()
        try await eventually("the till waits for the card") { till.waitingForCard }
        try await hears(counter, .charging)
        counter.line.goes(up: false) // it has not heard that the card was read
        till.reader.tap()
        try await eventually("the bank has the card") { shop.bank.status(3) == "processing" }
        counter.checkout.back()
        XCTAssertEqual(Money(3_000), counter.typed)
        try await wait(100)
        XCTAssertEqual("processing", shop.bank.status(3))
        // Nor when the till hears of it after the card.
        counter.line.goes(up: true)
        let before = counter.told.count
        try counter.says(till, ChargeMessage(.cancel, Bank.id(3), .init(3_000)))
        try await eventually("the till answers") { counter.told.count > before }
        XCTAssertEqual(.authorizing, counter.told.last?.state)
        XCTAssertEqual(.authorizing(Money(3_000)), till.state)
        shop.bank.goOn()
        _ = try await approved(till)
        let sale = try await until("the keypad says that it was paid") { KeypadSales(counter.checkout.openSales.list).others.only.flatMap { $0.end == nil ? nil : $0 } }
        XCTAssertEqual("O cliente pagou depois de você cancelar. Veja a venda para ficar com ela ou devolver o valor.", sale.words)
        XCTAssertTrue(counter.taken.isEmpty)
        XCTAssertEqual([], try counter.types())
        counter.checkout.see(sale)
        XCTAssertEqual(Bank.id(3), counter.approved?.intentID)
    }

    @MainActor
    func testOnceTheCardWasReadTheCashierGoesOn() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão"), till = try Phone(shop, "Caixa 1")
        shop.bank.think()
        till.checkout.set(Money(4_321))
        try counter.hands(9_900, .debit)
        _ = try await asked(till)
        try till.accept()
        till.reader.tap()
        try await hears(counter, .authorizing)
        let told = counter.line.sent
        counter.checkout.nextSale()
        try await wait(150)
        XCTAssertEqual(told, counter.line.sent, "nothing is taken back")
        XCTAssertEqual("processing", shop.bank.status(1))
        XCTAssertEqual("Ainda sem resposta. O app continua conferindo se a venda passou.", counter.checkout.openSales.list.only?.words)
        shop.bank.goOn()
        _ = try await approved(till)
        try await eventually("the keypad says how it ended") { counter.checkout.openSales.list.only?.words == "A venda foi aprovada." }
        XCTAssertTrue(counter.taken.isEmpty)
        let typed = try await until("the till's keypad") { till.typed }
        XCTAssertEqual(Money(4_321), typed, "what was being typed there is back")
    }

    /// "Cobrar" while a sale of its own has begun there: that one goes on, and the phone that asks hears it.
    @MainActor
    func testASaleUnderWayIsNotLeftForAnother() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão"), till = try Phone(shop, "Caixa 1")
        try counter.hands(5_000)
        _ = try await asked(till)
        try till.charge(700)
        till.checkout.choose(.credit)
        try await eventually("the till waits for a card") { till.waitingForCard }
        try till.accept()
        let busy = try await declined(counter)
        XCTAssertEqual("Caixa 1 está no meio de outra venda. Nenhum valor foi cobrado.", busy)
        XCTAssertTrue(till.waitingForCard)
        XCTAssertEqual(Money(700), till.state.amount)
        till.reader.tap()
        let own = try await approved(till)
        XCTAssertEqual(Bank.id(2), own.intentID)
    }

    /// It is taken back just after the card was read: the card goes to the bank, and the platform decides.
    @MainActor
    func testACardThatWasReadIsNotTakenBack() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão"), till = try Phone(shop, "Caixa 1")
        shop.bank.think()
        try counter.hands(1_000)
        _ = try await asked(till)
        let taking = try XCTUnwrap(till.team.accept())
        till.checkout.take(taking)
        till.reader.tap()
        try await hears(counter, .authorizing)
        taking.onCallOff?()
        XCTAssertEqual(.authorizing(Money(1_000)), till.state)
        shop.bank.goOn()
        let here = try await approved(till), there = try await approved(counter)
        XCTAssertEqual([Bank.id(1), Bank.id(1)], [here.intentID, there.intentID])
    }

    /// Its word that the sale went through has the platform asked at once, not at the next turn.
    @MainActor
    func testTheResultIsThereAtOnce() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão", poll: .seconds(600)), till = try Phone(shop, "Caixa 1")
        try counter.hands(1_000)
        _ = try await asked(till)
        try till.accept()
        till.reader.tap()
        let paid = try await approved(counter)
        XCTAssertEqual(Bank.id(1), paid.intentID)
    }

    /// A crypto payment still on its way leaves the screen to the card, and is followed all the same.
    @MainActor
    func testAPaymentThatArrivesMakesRoom() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão"), till = try Phone(shop, "Caixa 1")
        try till.charge(4_500)
        till.checkout.choose(.crypto)
        try await eventually("its code is there") { if case .cryptoQR = till.state { true } else { false } }
        shop.bank.change(1) { ($0.attempt, $0.status) = (#"{"status":"confirming"}"#, "processing") }
        try await eventually("it arrives") { if case .arriving = till.state { true } else { false } }
        try counter.hands(1_000)
        _ = try await asked(till)
        try till.accept()
        try await eventually("the till waits for the card") { till.waitingForCard }
        try await wait(100) // the platform is asked about the crypto payment all the while
        XCTAssertTrue(till.waitingForCard, "\(till.state)")
        till.reader.tap()
        let here = try await approved(till), there = try await approved(counter)
        XCTAssertEqual([Bank.id(2), Bank.id(2)], [here.intentID, there.intentID])
        XCTAssertEqual("confirming", till.checkout.openSales.list.only?.step)
        shop.bank.change(1) { $0.status = "captured" }
        try await eventually("the keypad says that it came") { if case .approved? = till.checkout.openSales.list.only?.end { true } else { false } }
    }

    @MainActor
    func testTheBankWantsThePIN() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão"), till = try Phone(shop, "Caixa 1")
        shop.bank.next("pin_required")
        try counter.hands(25_065, installments: 2)
        _ = try await asked(till)
        try till.accept()
        till.reader.tap()
        try await eventually("the till waits for the PIN") { till.waitingForPIN }
        XCTAssertEqual(Money(25_065), till.state.amount)
        try await eventually("the counter hears which payment goes on") { counter.answer?.goesOnAs == Bank.id(2) }
        XCTAssertEqual([Bank.id(2)], counter.checkout.openSales.list.map(\.intentID))
        till.reader.tap()
        let paid = try await approved(counter)
        XCTAssertEqual([Bank.id(2), "Visa •••• 1111 · 2×"], [paid.intentID, paid.method])
        XCTAssertEqual(["failed", "captured"], [shop.bank.status(1), shop.bank.status(2)])
        XCTAssertEqual(2, shop.bank.payment(2)?.installments)

        // The bank refuses: both say why.
        try await eventually("both keypads are back") { till.typed != nil && counter.typed != nil }
        shop.bank.next("declined")
        try counter.hands(100, .debit)
        _ = try await asked(till)
        try till.accept()
        till.reader.tap()
        _ = try await declined(counter)
        XCTAssertEqual(.declined(Money(100), message: "Saldo insuficiente."), counter.state)
        _ = try await declined(till)
        XCTAssertEqual(.declined(Money(100), message: "Saldo insuficiente.", from: "Balcão"), till.state, "it is the other phone's to try again")
        till.checkout.back()
        counter.checkout.nextSale()
        shop.bank.next("declined")
        try till.charge(200)
        till.checkout.choose(.credit)
        till.reader.tap()
        _ = try await declined(till)
        XCTAssertEqual(.declined(Money(200), message: "Saldo insuficiente."), till.state, "its own is its own")
        till.checkout.nextSale()

        // The platform says it before the till can: the counter waits for its word.
        shop.bank.next("pin_required")
        try counter.hands(300)
        _ = try await asked(till)
        try till.accept()
        try await hears(counter, .charging)
        counter.line.goes(up: false)
        till.reader.tap()
        try await eventually("the till waits for the PIN") { till.waitingForPIN }
        try await wait(200)
        XCTAssertNotNil(counter.answer, "\(counter.state)")
        counter.line.goes(up: true)
        till.reader.tap()
        let late = try await approved(counter)
        XCTAssertEqual(Bank.id(6), late.intentID)
        try await eventually("both keypads are back") { till.typed != nil && counter.typed != nil }

        // The payment for the PIN cannot be made: the sale is over on both, and the counter does not wait for it.
        shop.bank.next("pin_required")
        try counter.hands(400)
        _ = try await asked(till)
        shop.bank.shut = true
        try till.accept()
        till.reader.tap()
        let failed = try await declined(till)
        XCTAssertEqual("A goonersPAY não autorizou agora. Nenhum valor foi cobrado. Tente de novo ou use Pix.", failed)
        let began = ContinuousClock.now
        let over = try await declined(counter)
        XCTAssertEqual(CheckoutController.pinAgain, over)
        XCTAssertLessThan(ContinuousClock.now - began, .seconds(5))
        XCTAssertFalse(shop.bank.seen.contains { $0.hasSuffix("/cancel") }, "a payment that is over is left alone")
    }

    @MainActor
    func testAPaymentOfAnotherSaleIsNotTakenForThisOne() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão"), till = try Phone(shop, "Caixa 1")
        // One was made before the sale, the other is for another amount.
        shop.bank.put(.init(id: Bank.id(98), amount: 5_000, at: "2026-10-29T10:00:00Z", status: "captured", attempt: #"{"card":\#(Bank.visa)}"#))
        shop.bank.put(.init(id: Bank.id(99), amount: 4_999, at: "2026-10-29T18:00:00Z", status: "captured", attempt: #"{"card":\#(Bank.visa)}"#))
        for other in [98, 99] {
            try counter.hands(5_000)
            let asks = try await asked(till)
            // The bank asked for the PIN, so the counter waits for the payment that goes on.
            shop.bank.change(Int(asks.payment.dropFirst(3))!) { ($0.status, $0.attempt) = ("failed", #"{"decline_code":"authentication_required","card":\#(Bank.visa)}"#) }
            till.team.accept()!.says(.charging, goesOnAs: Bank.id(other))
            _ = try await declined(counter)
            XCTAssertEqual(.declined(Money(5_000), message: Wording.notThisSale), counter.state)
            counter.checkout.nextSale()
        }
    }

    @MainActor
    func testWhatThePlatformSaysOfThePaymentCounts() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão"), till = try Phone(shop, "Caixa 1")
        counter.team.know(shop.devices)
        let to = try XCTUnwrap(counter.team.cardPhones.only)
        func refused(_ payment: Int, _ amount: Int64, _ message: String) async throws {
            var answers: [ChargeMessage.State?] = []
            let asking = Task { await counter.team.hand(to, Asked(payment: Bank.id(payment), amount: Money(amount), method: .credit)) { answers.append($0.state) } }
            defer { asking.cancel() }
            _ = try await asked(till)
            try till.accept()
            let said = try await declined(till)
            XCTAssertEqual(message, said)
            try await eventually("the phone that asks hears that it ended") { answers.contains(.ended) }
            XCTAssertEqual(0, till.reader.reading)
            till.checkout.nextSale()
        }
        shop.bank.put(.init(id: Bank.id(50), amount: 12_990))
        try await refused(50, 100, Wording.notThisCharge) // it says another amount
        XCTAssertEqual("requires_payment_method", shop.bank.status(50), "nobody ends a payment that is not what was asked")
        try await refused(51, 100, Wording.notThisCharge) // no payment of this shop
        shop.bank.put(.init(id: Bank.id(52), amount: 100, status: "captured"))
        try await refused(52, 100, Wording.notThisCharge) // paid already
        shop.bank.put(.init(id: Bank.id(53), amount: 100, status: "canceled"))
        try await refused(53, 100, "Balcão cancelou a cobrança. Nenhum valor foi cobrado.")
        shop.bank.put(.init(id: Bank.id(54), amount: 100, channel: "ecommerce"))
        try await refused(54, 100, Wording.notThisCharge) // not for a card
        XCTAssertFalse(shop.bank.seen.contains("POST /v1/terminal/authorizations"))
    }

    @MainActor
    func testACardThatCannotBeReadEndsTheSaleOnBoth() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão"), till = try Phone(shop, "Caixa 1")
        try counter.hands(800)
        _ = try await asked(till)
        try till.accept()
        till.reader.tap(CardReadError("O cartão não pôde ser lido. Nenhum valor foi cobrado."))
        let here = try await declined(till), there = try await declined(counter)
        XCTAssertEqual("O cartão não pôde ser lido. Nenhum valor foi cobrado.", here)
        XCTAssertEqual("Caixa 1 não terminou a cobrança. Nenhum valor foi cobrado. Tente de novo ou use Pix.", there)
        XCTAssertEqual("canceled", shop.bank.status(1))

        // So does a cashier there who goes back.
        till.checkout.nextSale()
        counter.checkout.back()
        try counter.hands(800)
        _ = try await asked(till)
        try till.accept()
        try await eventually("the till waits for the card") { till.waitingForCard }
        till.checkout.back()
        XCTAssertEqual(.entering(.zero), till.state)
        let again = try await declined(counter)
        XCTAssertEqual("Caixa 1 não terminou a cobrança. Nenhum valor foi cobrado. Tente de novo ou use Pix.", again)
        try await eventually("the platform is told") { shop.bank.status(2) == "canceled" }

        // Even when the phone that asked cannot be told.
        counter.checkout.back()
        try counter.hands(800)
        _ = try await asked(till)
        try till.accept()
        try await eventually("the till waits for the card") { till.waitingForCard }
        counter.line.goes(up: false)
        till.checkout.back()
        let untold = try await declined(counter)
        XCTAssertEqual(Wording.notSent, untold)
        XCTAssertEqual("canceled", shop.bank.status(3))
    }

    @MainActor
    func testAPhoneThatDoesNotAnswerIsCalledUntilItDoes() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão"), till = try Phone(shop, "Caixa 1")
        till.line.goes(up: false)
        try counter.hands(1_000)
        let calling = try await until("handed") { counter.answer }
        XCTAssertEqual("Chamando…", Wording.handed(calling))
        let sent = counter.line.sent
        try await eventually("it is asked again and again") { counter.line.sent > sent + 3 }
        XCTAssertEqual(false, counter.answer?.silent)
        shop.clock.pass(11)
        try await eventually("nobody answers") { counter.answer?.silent == true }
        XCTAssertEqual("Ainda sem resposta. Abra a goonersPAY nesse aparelho, com a tela ligada. O app continua chamando.", Wording.handed(counter.answer!))
        // This phone's own line is down: opening the app on the other one would not help.
        counter.line.goes(up: false)
        XCTAssertEqual("Este aparelho não alcança os outros agora. O app continua tentando. Se preferir, digite a venda direto no outro aparelho.", Wording.handed(counter.answer!))
        counter.line.goes(up: true)
        XCTAssertEqual(false, counter.answer?.apart)

        // Its app is opened again: it has another message key, which the platform knows, and the sale comes up there.
        try till.opensAgain()
        let known = shop.asked
        shop.clock.pass(11)
        let asks = try await asked(till)
        XCTAssertEqual("Balcão", asks.from)
        XCTAssertTrue((1...3).contains(shop.asked - known), "the platform is asked, not each time: \(shop.asked - known)")
        try await hears(counter, .shown)
        XCTAssertEqual("A cobrança está na tela desse aparelho. Toque em Cobrar lá.", Wording.handed(counter.answer!))

        // It goes quiet while it has the sale: that may go on there.
        try till.accept()
        try await hears(counter, .charging)
        till.line.goes(up: false)
        try await eventually("it is quiet") { // a word still on its way starts the wait anew
            shop.clock.pass(1)
            return counter.answer?.silent == true
        }
        XCTAssertEqual("Sem notícias desse aparelho agora. A cobrança pode continuar lá, e o resultado aparece aqui.", Wording.handed(counter.answer!))
        shop.clock.pass(700) // for as long as somebody here looks at it, too
        try await wait(100)
        XCTAssertEqual("requires_payment_method", shop.bank.status(1))
        till.reader.tap()
        let paid = try await approved(counter)
        XCTAssertEqual(Bank.id(1), paid.intentID, "the platform says how it ended")
    }

    /// The method sheet is open while the app on the other phone is closed and opened: that one is found at once, not after a silence.
    @MainActor
    func testAPhoneOpenedMeanwhileIsFoundAtOnce() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão"), till = try Phone(shop, "Caixa 1")
        let sheet = try counter.charge(1_000)
        try await eventually("the platform was asked for the sheet") { shop.asked > 0 }
        try await wait(50)
        till.line.goes(up: false)
        try till.opensAgain()
        shop.clock.pass(11)
        counter.checkout.cardOn(try XCTUnwrap(sheet.phones.only))
        counter.checkout.choose(.credit)
        let asks = try await asked(till)
        XCTAssertEqual("Balcão", asks.from)
        try await hears(counter, .shown)
        XCTAssertEqual(false, counter.answer?.silent)
    }

    /// What another phone says of a sale it was not asked to take changes nothing on the screen of the one that asks.
    @MainActor
    func testOnlyThePhoneThatWasAskedAnswers() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão"), till = try Phone(shop, "Caixa 1"), hall = try Phone(shop, "Salão")
        try counter.hands(1_000, to: "Caixa 1")
        _ = try await asked(till)
        try await hears(counter, .shown)
        try hall.says(counter, ChargeMessage(.status, Bank.id(1), .init(1_000), state: .refused))
        try await eventually("it came") { counter.told.contains { $0.state == .refused } }
        try await wait(100)
        XCTAssertEqual(.shown, counter.answer?.state)
        XCTAssertEqual("requires_payment_method", shop.bank.status(1))
    }

    /// At each login the device key vouches for the app's message key. What the platform did not take, the app does not say to others.
    @MainActor
    func testEachLoginVouchesForTheMessageKey() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let device = NostrKeys.generate(), me = MessageIdentity()
        let api = GoonersPayAPI(baseURL: "https://api.goonerspay.example", session: shop.http, clock: { [clock = shop.clock] in clock.now })
        shop.bank.refuseLogins(422)
        do {
            _ = try await api.login(device: device, dpop: SoftwareP256Signer(), me: me)
            XCTFail("the platform refused the login")
        } catch let e as APIError { XCTAssertEqual(422, e.status) }
        XCTAssertNil(me.vouched)
        shop.bank.refuseLogins(nil)
        _ = try await api.login(device: device, dpop: SoftwareP256Signer(), me: me)
        let sent = try XCTUnwrap(shop.bank.logins.last ?? nil)
        XCTAssertEqual(me.keys.publicKeyHex, sent.pubkey)
        XCTAssertTrue(sent.vouched(by: device.publicKeyHex, now: shop.clock.now))
        XCTAssertEqual(device.publicKeyHex, me.vouched?.device)
        XCTAssertEqual(sent, me.vouched?.key)
        // An app that says nothing to others names no key.
        _ = try await api.login(device: device, dpop: SoftwareP256Signer())
        XCTAssertEqual(3, shop.bank.logins.count)
        XCTAssertNil(shop.bank.logins[2])
    }

    @MainActor
    func testASaleNobodyAsksForAnyMoreLeavesTheScreen() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão"), till = try Phone(shop, "Caixa 1")
        try counter.hands(1_000)
        _ = try await asked(till)
        shop.clock.pass(15)
        try await wait(200)
        XCTAssertNotNil(till.team.request, "it is asked again before that")
        counter.line.goes(up: false)
        try await wait(100)
        shop.clock.pass(18)
        try await wait(100)
        XCTAssertNotNil(till.team.request, "twenty seconds are not over")
        try await eventually("it leaves the screen") {
            shop.clock.pass(1)
            return till.team.request == nil
        }
        // The connection is back, and so is the sale.
        counter.line.goes(up: true)
        let again = try await asked(till)
        XCTAssertEqual(Bank.id(1), again.payment)
    }

    @MainActor
    func testOnlyThePhonesOfTheShopAreHeard() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let till = try Phone(shop, "Caixa 1"), counter = try Phone(shop, "Balcão")
        let stranger = try Phone(shop, "Estranho", listed: false), stopped = try Phone(shop, "Perdido", listed: false)
        shop.lost.append(stopped)
        till.team.know(shop.devices)
        let word = counter.me.vouched!
        func charge(_ payment: Int = 1, _ amount: Int64 = 100, method: ChargeMessage.Method? = .credit, currency: String = "BRL", exponent: Int64 = 2, action: ChargeMessage.Action = .charge) -> ChargeMessage {
            ChargeMessage(action, Bank.id(payment), .init(amount, currency: currency, exponent: exponent), method: method)
        }
        func unheard(_ what: String, _ f: () throws -> Void) async throws {
            try f()
            for _ in 0..<15 {
                try await wait(10)
                XCTAssertNil(till.team.request, what)
            }
        }
        try await unheard("a phone of another shop") { try stranger.says(till, charge()) }
        try await unheard("a phone that was stopped") { try stopped.says(till, charge()) }
        try await unheard("a stranger who names a phone of the shop") { try stranger.says(till, charge(), vouched: word) }
        try await unheard("a word that is over") {
            try counter.says(till, charge(), vouched: .init(device: word.device, key: MessageKey.sign(counter.device, pubkey: word.key.pubkey, until: shop.clock.now - 1)))
        }
        try await unheard("another shop's sale") { try counter.says(till, charge(), root: stranger.device.publicKeyHex) }
        try await unheard("an old message") { try counter.says(till, charge(), at: shop.clock.now - 200) }
        try await unheard("no method") { try counter.says(till, charge(method: nil)) }
        try await unheard("no money") { try counter.says(till, charge(1, 0)) }
        try await unheard("dollars") { try counter.says(till, charge(currency: "USD")) }
        try await unheard("tenths of a centavo") { try counter.says(till, charge(exponent: 3)) }
        try await unheard("more than a till takes") { try counter.says(till, charge(1, Money.maxKeypad + 1)) }
        try await unheard("what was taken back before it came") {
            try counter.says(till, charge(2, action: .cancel))
            try counter.says(till, charge(2))
        }
        try counter.says(till, charge())
        let asks = try await asked(till)
        XCTAssertEqual("Balcão", asks.from)
        XCTAssertEqual(1, asks.installments)

        // Another phone neither takes it back nor asks in its place.
        let hall = try Phone(shop, "Salão")
        till.team.know(shop.devices)
        try hall.says(till, charge(action: .cancel))
        try hall.says(till, charge(1, 999))
        try await wait(150)
        XCTAssertEqual(asks, till.team.request)
        till.team.refuse()
        try await eventually("the one that asked hears the answer") { counter.told.last?.payment == Bank.id(1) && counter.told.last?.state == .refused }
        XCTAssertTrue(hall.told.isEmpty, "and nobody else")
        // Its app is opened again and asks once more: the answer goes to its new key.
        counter.line.goes(up: false)
        try counter.opensAgain()
        try counter.says(till, charge())
        try await eventually("it hears it once more") { counter.told.last?.state == .refused }
        // A phone added since then: the platform is asked who it is. Two messages in a row are both heard.
        let new = try Phone(shop, "Novo")
        shop.clock.pass(11)
        try new.says(till, charge(3))
        try new.says(till, charge(3, action: .cancel))
        try new.says(till, charge(4))
        let fromNew = try await asked(till)
        XCTAssertEqual("Novo", fromNew.from)
        try await eventually("the one taken back is gone") { till.team.request?.payment == Bank.id(4) }
    }

    @MainActor
    func testAVersionThatTakesNoCardsHandsThemOver() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let till = try Phone(shop, "Caixa 1"), counter = try Phone(shop, "Balcão", noCards: true)
        let sheet = try counter.charge(1_000)
        XCTAssertTrue(sheet.cardsOff && !sheet.here)
        XCTAssertEqual("Caixa 1", sheet.phone?.name)
        XCTAssertTrue(sheet.methods.contains(.credit))
        counter.checkout.choose(.credit)
        let asks = try await asked(till)
        XCTAssertEqual(Money(1_000), asks.amount)
        counter.checkout.back()
        // With no other phone open, only the rest is there.
        shop.clock.pass(MessageKey.life + 1)
        let alone = try counter.charge(1_000)
        XCTAssertTrue(alone.phones.isEmpty && alone.phone == nil)
        XCTAssertFalse(alone.methods.contains(.credit) || alone.methods.contains(.debit))
    }

    @MainActor
    func testThePhonesOnTheSheetAreTheOnesOpenNow() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão", reads: false), till = try Phone(shop, "Caixa 1")
        counter.checkout.set(Money(500))
        counter.checkout.charge() // this phone has just been opened: the platform is asked while the sheet is there
        XCTAssertEqual([], counter.sheet?.phones)
        try await eventually("the phone is there") { counter.sheet?.phone?.name == "Caixa 1" }
        counter.checkout.cardOn(CardPhone(device: till.device.publicKeyHex, name: "Caixa 1"))
        let hall = try Phone(shop, "Salão", opened: "2026-10-29T15:00:00Z")
        counter.checkout.back()
        shop.clock.pass(11)
        counter.checkout.charge()
        try await eventually("both are there") { counter.sheet?.phones.count == 2 }
        XCTAssertEqual(["Salão", "Caixa 1"], counter.sheet?.phones.map(\.name))
        XCTAssertEqual("Caixa 1", counter.sheet?.phone?.name, "a phone chosen or shown first stays chosen")
        counter.checkout.cardOn(counter.sheet?.phones[0])
        counter.checkout.choose(.credit)
        XCTAssertEqual(hall.device.publicKeyHex, counter.memory.phone)
        // It asks at most every ten seconds.
        try await wait(50)
        let n = shop.asked
        counter.checkout.back()
        counter.checkout.charge()
        counter.checkout.back()
        counter.checkout.charge()
        try await wait(100)
        XCTAssertEqual(n, shop.asked)
        counter.checkout.back()
        counter.online = false
        counter.checkout.charge()
        XCTAssertEqual([], counter.sheet?.phones, "without a connection nobody can be asked")
    }

    @MainActor
    func testTheLineIsUpWhileTheShopHasAnotherPhone() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão")
        XCTAssertEqual([], counter.team.wanted, "it knows of no other")
        counter.team.know([counter.listed()])
        XCTAssertEqual([], counter.team.wanted, "alone")
        let till = try Phone(shop, "Caixa 1")
        counter.team.know([counter.listed(), till.listed("revoked")])
        XCTAssertEqual([], counter.team.wanted, "the other was stopped")
        counter.team.know(shop.devices)
        XCTAssertEqual(["wss://relay"], counter.team.wanted)
        let staying = Task { await counter.team.stay(on: counter.team.wanted) }
        try await eventually("two phones") { counter.line.over == ["wss://relay"] }
        XCTAssertEqual(1, try counter.charge(100).phones.count)
        counter.team.relays = []
        XCTAssertEqual([], counter.team.wanted, "a platform without relays")
        counter.checkout.back()
        XCTAssertTrue(try counter.charge(100).phones.isEmpty, "nobody could be asked")
        counter.team.relays = ["wss://a"]
        // This phone leaves the shop, with a sale on its screen.
        counter.checkout.nextSale()
        try till.hands(100)
        _ = try await asked(counter)
        counter.team.forget()
        XCTAssertNil(counter.team.request)
        XCTAssertTrue(counter.team.phones.isEmpty && counter.team.wanted.isEmpty)
        staying.cancel()
        try await eventually("the app left the screen") { counter.line.over == nil }
    }

    @MainActor
    func testASaleHandedOverSurvivesTheApp() async throws {
        let shop = Shop()
        defer { shop.shut() }
        let counter = try Phone(shop, "Balcão"), till = try Phone(shop, "Caixa 1")
        try counter.hands(1_000)
        _ = try await asked(till)
        try till.accept()
        try await eventually("the till waits for the card") { till.waitingForCard }
        let written = counter.sales.text // the app is closed in the middle of it
        counter.line.goes(up: false)
        var sale = try XCTUnwrap(JSONDecoder().decode([OpenSale].self, from: Data(written.utf8)).only)
        XCTAssertTrue(sale.handed && sale.intentID == Bank.id(1))
        let again = try Phone(shop, "Balcão, aberto de novo", left: written)
        try await wait(150)
        XCTAssertEqual("requires_payment_method", shop.bank.status(1), "the other phone has it still")
        till.reader.tap()
        _ = try await approved(till)
        try await eventually("the keypad says how it ended") { if case .approved? = again.checkout.openSales.list.only?.end { true } else { false } }
        XCTAssertTrue(again.taken.isEmpty)
        XCTAssertEqual([], try again.types())

        // One whose card never came ends after ten minutes.
        shop.bank.put(.init(id: Bank.id(7), amount: 100))
        (sale.intentID, sale.at) = (Bank.id(7), shop.clock.now - 590)
        let late = try Phone(shop, "Outro", left: String(decoding: JSONEncoder().encode([sale]), as: UTF8.self))
        try await wait(150)
        XCTAssertEqual("requires_payment_method", shop.bank.status(7))
        shop.clock.pass(11)
        late.checkout.openSales.nudge()
        try await eventually("nobody waits for its card any more") { shop.bank.status(7) == "canceled" }
    }
}
