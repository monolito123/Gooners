import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
import XCTest
@testable import GoonersPayKit

/// The platform's part in a shop's links, as a test tells it.
private final class Host: @unchecked Sendable {
    enum Answer {
        case ok(String)
        case refused(Int, String, String = "")
        /// Done, and nothing to say about it (204).
        case nothing
        case lost
    }

    struct Request {
        var line: String
        var key: String?
        var body: String
    }

    static let sign = "PUT /v1/payment-links/plink_1/event"
    static let profile = "/v1/merchants/mer_1/public-profile"

    private let lock = NSLock()
    private var scripted: [String: @Sendable () -> Answer] = [:]
    private var requests: [Request] = []
    private var time: Int64 = 1_793_295_000

    var now: Int64 { lock.withLock { time } }
    func pass(_ seconds: Int64) { lock.withLock { time += seconds } }

    func on(_ line: String, _ answer: (@Sendable () -> Answer)?) { lock.withLock { scripted[line] = answer } }
    /// Every request as "METHOD /path?query".
    var lines: [String] { lock.withLock { requests.map(\.line) } }
    func asked(_ line: String) -> [Request] { lock.withLock { requests.filter { $0.line == line } } }

    static func link(_ id: String = "plink_1", _ status: String = "open", title: String = "Cappuccino", amount: Int = 990, currency: String = "BRL", once: Bool = false, more: String = "") -> String {
        #"{"id":"\#(id)","object":"payment_link","merchant_id":"mer_1","status":"\#(status)","url":"https://pay.example/l/cafe/cappuccino","title":"\#(title)","amount":\#(amount),"#
            + #""currency":"\#(currency)","single_use":\#(once),"payments":{"count":0,"amount":0},"created_by":"device:dev_1","created_at":"2026-10-29T17:30:00Z"\#(more)}"#
    }

    static func shop(_ name: String = "cafe", more: String = "") -> String {
        #"{"object":"public_profile","merchant_id":"mer_1","name":"\#(name)","links_url":"https://pay.example/l/\#(name)","profile":{"v":1,"display_name":"Café","nip05":"\#(name)@api.example","city":"Natal","#
            + #""methods":["pix","payment_link"],"receipts":{"relays":["wss://relay.example"],"signer":"\#(String(repeating: "ab", count: 32))"}}\#(more)}"#
    }

    func answer(_ r: URLRequest) -> Answer {
        let path = "\(r.httpMethod!) \(r.url!.path)"
        let script = lock.withLock {
            requests.append(Request(line: path + (r.url!.query.map { "?" + $0 } ?? ""), key: r.value(forHTTPHeaderField: "Idempotency-Key"), body: Self.body(r)))
            return scripted[path]
        }
        if let script { return script() }
        switch path {
        case "POST /v1/payment-links", "GET /v1/payment-links/plink_1", Self.sign: return .ok(Self.link())
        case "GET " + Self.profile: return .ok(Self.shop())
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

/// Carries the requests to the host of their address instead of the network: what a phone still sends
/// in the background when its test is over reaches no other test.
private final class Line: URLProtocol {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var hosts: [String: Host] = [:]

    /// An address at which `host` answers.
    static func address(of host: Host) -> String {
        let name = UUID().uuidString.lowercased() + ".example"
        lock.withLock { hosts[name] = host }
        return "https://" + name
    }

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() {
        let (status, body): (Int, String)
        switch Self.lock.withLock({ Self.hosts[request.url!.host!]! }).answer(request) {
        case .lost: return client!.urlProtocol(self, didFailWithError: URLError(.networkConnectionLost))
        case .nothing: (status, body) = (204, "")
        case let .ok(json): (status, body) = (200, json)
        case let .refused(code, problem, detail): (status, body) = (code, #"{"title":"x","status":\#(code),"code":"\#(problem)","detail":"\#(detail)"}"#)
        }
        client?.urlProtocol(self, didReceive: HTTPURLResponse(url: request.url!, statusCode: status, httpVersion: "HTTP/1.1", headerFields: nil)!, cacheStoragePolicy: .notAllowed)
        if !body.isEmpty { client?.urlProtocol(self, didLoad: Data(body.utf8)) }
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() {}
}

/// Counts, from whatever thread.
private final class Times: @unchecked Sendable {
    private let lock = NSLock()
    private var n = 0
    var value: Int { lock.withLock { n } }
    @discardableResult func add() -> Int { lock.withLock { n += 1; return n } }
}

/// A phone of the shop, and its owner.
@MainActor private final class Shop {
    let host = Host()
    let s: ShopLinks
    let a: GoonersPayAPI.Authed
    let device = try! NostrKeys(secret: sha256("a phone"))
    let root = try! NostrKeys(secret: sha256("its owner"))
    let typed = LinkCreate(title: "Cappuccino", amount: 990)

    struct NoFace: Error {}

    init() {
        let c = URLSessionConfiguration.ephemeral
        c.protocolClasses = [Line.self]
        let api = GoonersPayAPI(baseURL: Line.address(of: host), session: URLSession(configuration: c), clock: { [host] in host.now })
        s = ShopLinks(every: .milliseconds(20), now: { [host] in host.now })
        a = api.authed(deviceKey: { throw NoFace() }, dpop: SoftwareP256Signer(),
                       session: Session(sessionToken: "t", tokenType: "DPoP", expiresIn: 100_000, merchantId: "mer_1", deviceId: "dev_1", terminalId: "T0000001", accountId: "acc_1"))
    }

    func make(_ l: LinkCreate? = nil) async throws { try await s.create(a, l ?? typed, root: root.publicKeyHex) { try NostrKeys(secret: device.exportSecret()) } }

    /// Runs what should fail, and returns how.
    func failure(_ work: () async throws -> Void) async -> Error? {
        do { try await work() } catch { return error }
        return nil
    }

    func calm(_ e: Error?) -> String { (e as? APIError).map { Wording.calm(status: $0.status, detail: $0.problem?.detail, code: $0.problem?.code) } ?? "\(String(describing: e))" }

    var signatures: [Host.Request] { host.asked(Host.sign) }
}

/// Payment links, and what a shop shows of itself (docs/05 §2.10).
final class ShopLinksTests: XCTestCase {
    private struct TooLate: Error {}
    private let create = "POST /v1/payment-links", one = "GET /v1/payment-links/plink_1", close = "POST /v1/payment-links/plink_1/close"

    @MainActor private func until(_ what: () -> Bool) async throws {
        for _ in 0..<6000 { // half a minute, for a cold, busy machine
            if what() { return }
            try await Task.sleep(for: .milliseconds(5))
        }
        throw TooLate()
    }

    @MainActor private func pause() async throws { try await Task.sleep(for: .milliseconds(100)) }

    func testLinksAsPeopleTypeThem() throws {
        let now = ISO8601DateFormatter().date(from: "2026-12-25T01:30:00Z")! // still the 24th in Brasília
        func typed(_ title: String, _ amount: String, _ once: Bool = false, _ days: Int? = nil) throws -> LinkCreate { try LinkCreate.typed(title: title, amount: amount, singleUse: once, days: days, now: now) }
        XCTAssertEqual(try typed("  Assinatura\u{a0} de\ndezembro ", "45,00"), LinkCreate(title: "Assinatura de dezembro", amount: 4_500))
        XCTAssertEqual(try typed("Bolo", " 1.234,56", true, 7), LinkCreate(title: "Bolo", amount: 123_456, singleUse: true, expiresAt: "2026-12-31T23:59:59-03:00"))
        XCTAssertEqual(try typed("Bolo", "1", false, 0).expiresAt, "2026-12-24T23:59:59-03:00")
        XCTAssertEqual(try typed(String(repeating: "🎂", count: 80), "1").title.unicodeScalars.count, 80)
        for title in ["", "  ", String(repeating: "a", count: 81)] { XCTAssertThrowsError(try typed(title, "1"), title) { XCTAssertEqual($0 as? NotTyped, NotTyped(message: Wording.noTitle)) } }
        for amount in ["", "0", "0,00", "12.34", "-1", "dez"] { XCTAssertThrowsError(try typed("Bolo", amount), amount) { XCTAssertEqual($0 as? NotTyped, NotTyped(message: Wording.notReais)) } }
    }

    @MainActor
    func testALinkIsMadeShownAndSigned() async throws {
        let o = Shop()
        try await o.make()
        let sent = o.host.asked(create)
        XCTAssertEqual(sent.map(\.body), [#"{"amount":990,"single_use":false,"title":"Cappuccino"}"#])
        XCTAssertEqual(o.s.shown?.id, "plink_1")
        XCTAssertEqual(o.s.links?.map(\.id), ["plink_1"])
        try await until { !o.signatures.isEmpty }
        let ev = try JSONDecoder().decode(NostrEvent.self, from: Data(o.signatures[0].body.utf8))
        XCTAssertTrue(ev.verify())
        XCTAssertEqual(ev.pubkey, o.device.publicKeyHex)
        XCTAssertEqual(ev.kind, 37710)
        XCTAssertEqual(ev.createdAt, 1_793_295_000)
        XCTAssertEqual(ev.tags, [["d", "cappuccino"], ["title", "Cappuccino"], ["price", "9.90", "BRL"], ["merchant", o.root.publicKeyHex]])
        try await o.make() // another customer, another link: another request
        XCTAssertEqual(Set(o.host.asked(create).compactMap(\.key)).count, 2)
        XCTAssertEqual(o.s.links?.count, 1) // the same ID is the same link
    }

    @MainActor
    func testWhoDoesNotUnlockMakesNoLink() async throws {
        let o = Shop()
        let e = await o.failure { try await o.s.create(o.a, o.typed, root: o.root.publicKeyHex) { throw Shop.NoFace() } }
        XCTAssertTrue(e is Shop.NoFace)
        XCTAssertTrue(o.host.lines.isEmpty)
        XCTAssertNil(o.s.shown)
    }

    /// The platform's answer is not what somebody typed: the link is there, and the phone does not vouch for it.
    @MainActor
    func testThePhoneSignsOnlyWhatWasTyped() async throws {
        let o = Shop()
        var ends = o.typed
        ends.expiresAt = "2026-11-05T23:59:59-03:00"
        for answer in [Host.link(amount: 99), Host.link(once: true), Host.link(title: "Café"), Host.link(currency: "USD")] {
            o.host.on(create) { .ok(answer) }
            try await o.make()
        }
        o.host.on(create) { .ok(Host.link(more: #","expires_at":"2026-11-07T02:59:59Z""#)) } // two days later than it was typed
        try await o.make(ends)
        o.host.on(create) { .ok(Host.link()) }
        try await o.make(ends)
        try await pause()
        XCTAssertEqual(o.s.shown?.id, "plink_1")
        XCTAssertTrue(o.signatures.isEmpty)
        o.host.on(create) { .ok(Host.link(more: #","expires_at":"2026-11-06T02:59:59Z""#)) }
        try await o.make(ends)
        try await until { !o.signatures.isEmpty }
        XCTAssertTrue(o.signatures[0].body.contains(#""expiration","1793933999""#), o.signatures[0].body)
    }

    @MainActor
    func testASignatureWithoutAnAnswerIsSentAgain() async throws {
        let o = Shop(), times = Times(), host = o.host
        host.on(Host.sign) {
            switch times.add() {
            case 1: .lost
            case 2: .refused(502, "bad_gateway")
            default: .ok(Host.link())
            }
        }
        try await o.make()
        try await until { times.value >= 3 }
        try await pause()
        XCTAssertEqual(times.value, 3)
        XCTAssertEqual(Set(o.signatures.map(\.body)).count, 1, "one signature")
        // Refused: the link was paid or closed meanwhile.
        host.on(Host.sign) { times.add(); return .refused(409, "conflict", "conflict: the link is closed") }
        try await o.make()
        try await until { times.value >= 4 }
        try await pause()
        XCTAssertEqual(times.value, 4)
        // The platform takes no signature older than ten minutes.
        host.on(Host.sign) { times.add(); host.pass(601); return .refused(503, "unavailable") }
        try await o.make()
        try await until { times.value >= 5 }
        try await pause()
        XCTAssertEqual(times.value, 5)
    }

    @MainActor
    func testAskingAgainAfterALostAnswerIsTheSameLink() async throws {
        let o = Shop()
        o.host.on(create) { .lost }
        let e = await o.failure { try await o.make() }
        XCTAssertTrue(e is URLError)
        XCTAssertNil(o.s.shown)
        o.host.on(create, nil)
        try await o.make()
        XCTAssertEqual(Set(o.host.asked(create).compactMap(\.key)).count, 1)
    }

    @MainActor
    func testALinkIsFollowedWhileItIsOnTheScreen() async throws {
        let o = Shop()
        o.host.on(create) { .ok(Host.link(once: true, more: #","expires_at":"2026-11-05T17:30:00Z""#)) }
        o.host.on(one) { .ok(Host.link(once: true)) }
        var typed = o.typed
        typed.singleUse = true
        try await o.make(typed)
        XCTAssertEqual(o.s.shown.map(Wording.link), "Aguardando")
        o.host.on(one) { .ok(Host.link("plink_1", "paid", once: true)) }
        try await until { o.s.shown?.status == "paid" }
        XCTAssertEqual(o.s.links?.map(\.status), ["paid"])
        try await pause()
        let n = o.host.asked(one).count
        try await pause()
        XCTAssertEqual(o.host.asked(one).count, n, "a paid link is asked about no more")
        var again = try XCTUnwrap(o.s.links?.first)
        again.status = "open"
        o.s.show(o.a, again)
        try await until { o.host.asked(one).count > n }
        o.s.hide()
        XCTAssertNil(o.s.shown)
        XCTAssertEqual(o.s.links?.map(\.status), ["paid"])
    }

    @MainActor
    func testClosingALink() async throws {
        let o = Shop()
        try await o.make()
        o.host.on(close) { .ok(Host.link("plink_1", "closed")) }
        try await o.s.close(o.a)
        XCTAssertEqual(o.s.shown?.status, "closed")
        XCTAssertEqual(o.s.links?.map(\.status), ["closed"])
        // The customer had just paid, and the screen has not heard of it.
        let s = ShopLinks(every: .seconds(60), now: { [host = o.host] in host.now })
        try await s.create(o.a, o.typed, root: o.root.publicKeyHex) { try NostrKeys(secret: o.device.exportSecret()) }
        o.host.on(one) { .ok(Host.link("plink_1", "paid")) }
        for (code, detail) in [("already_paid", "conflict: the customer had already paid; refund the payment"), ("conflict", "conflict: the link was already paid")] {
            o.host.on(close) { .refused(409, code, detail) }
            let e = await o.failure { try await s.close(o.a) }
            XCTAssertEqual(o.calm(e), "O cliente já tinha pago. O link já acabou, e a venda está em Dinheiro.")
        }
        XCTAssertEqual(s.shown?.status, "paid")
        s.hide()
        try await s.close(o.a) // nothing on the screen
        XCTAssertEqual(Set(o.host.asked(close).compactMap(\.key)).count, 3)
    }

    @MainActor
    func testTheListAPageAtATime() async throws {
        let o = Shop(), host = o.host
        host.on("GET /v1/payment-links") {
            host.lines.last?.hasSuffix("starting_after=plink_2") == true
                ? .ok(#"{"object":"list","data":[\#(Host.link("plink_1"))],"has_more":false,"next_cursor":null}"#)
                : .ok(#"{"object":"list","data":[\#(Host.link("plink_3")),\#(Host.link("plink_2"))],"has_more":true,"next_cursor":"plink_2"}"#)
        }
        try await o.s.refresh(o.a)
        XCTAssertEqual(o.s.links?.map(\.id), ["plink_3", "plink_2"])
        try await o.s.more(o.a)
        XCTAssertEqual(o.s.links?.map(\.id), ["plink_3", "plink_2", "plink_1"])
        try await o.s.more(o.a) // there are no more
        XCTAssertEqual(host.lines, ["GET /v1/payment-links?limit=5", "GET /v1/payment-links?limit=5&starting_after=plink_2"])
        try await o.s.refresh(o.a)
        let (s, a) = (o.s, o.a)
        async let one: Void = s.more(a)
        async let two: Void = s.more(a) // two taps, one page
        _ = try await (one, two)
        XCTAssertEqual(o.s.links?.map(\.id), ["plink_3", "plink_2", "plink_1"])
        o.s.forget()
        XCTAssertTrue(o.s.links == nil && o.s.next == nil && o.s.shown == nil && o.s.profile == nil)
    }

    @MainActor
    func testTheOwnerSignsTheProfile() async throws {
        let o = Shop(), receipts = String(repeating: "ab", count: 32)
        try await o.s.loadProfile(o.a)
        let p = try XCTUnwrap(o.s.profile?.profile)
        XCTAssertEqual(Wording.profile(p).map { "\($0.what): \($0.says)" }, ["Nome: Café", "Endereço no Nostr: cafe@api.example", "Cidade: Natal", "Recebe por: Pix, link de pagamento",
                                                                             "Recibos assinados por: \(receipts)", "Relays: wss://relay.example"])
        o.host.on("PUT " + Host.profile) { .ok(Host.shop(more: #","published":{"event_id":"\#(String(repeating: "cd", count: 32))","at":"2026-10-29T17:30:00Z","current":true}"#)) }
        try await o.s.publish(o.a, p, platformKeys: [receipts]) { try NostrKeys(secret: o.root.exportSecret()) }
        XCTAssertEqual(o.s.profile?.published?.current, true)
        let body = o.host.asked("PUT " + Host.profile)[0].body
        XCTAssertTrue(body.hasPrefix(#"{"event":{"#), body)
        let ev = try XCTUnwrap(GoonersPayAPI.decoder.decode(PublicProfileUpdate.self, from: Data(body.utf8)).event)
        XCTAssertTrue(ev.verify())
        XCTAssertEqual(ev.pubkey, o.root.publicKeyHex)
        XCTAssertEqual(ev.tags, [["v", "1"], ["relay", "wss://relay.example"]])
        XCTAssertFalse(ev.content.contains("cnpj")) // a shop without one says nothing of it

        o.host.on("DELETE " + Host.profile) { .nothing }
        try await o.s.withdraw(o.a)
        XCTAssertNil(o.s.profile?.published)
        XCTAssertEqual(o.s.profile?.name, "cafe")
    }

    /// Receipts signed by a key this app does not know, or a profile of another version: the root key is not even asked for.
    @MainActor
    func testWhatTheOwnerCannotCheckIsNotSigned() async throws {
        let o = Shop()
        try await o.s.loadProfile(o.a)
        var p = try XCTUnwrap(o.s.profile?.profile)
        let stranger = await o.failure { try await o.s.publish(o.a, p, platformKeys: [String(repeating: "cd", count: 32)]) { throw Shop.NoFace() } }
        XCTAssertEqual(stranger as? NotTyped, NotTyped(message: Wording.profileUnknown))
        p.v = 2
        let newer = await o.failure { try await o.s.publish(o.a, p) { throw Shop.NoFace() } }
        XCTAssertEqual(newer as? NotTyped, NotTyped(message: Wording.profileUnknown))
        XCTAssertTrue(o.host.asked("PUT " + Host.profile).isEmpty)
    }

    @MainActor
    func testAnotherName() async throws {
        let o = Shop()
        o.host.on("PUT " + Host.profile) { .ok(Host.shop("aurora")) }
        try await o.s.rename(o.a, " aurora ")
        XCTAssertEqual(o.host.asked("PUT " + Host.profile).map(\.body), [#"{"name":"aurora"}"#])
        XCTAssertEqual(o.s.profile?.linksUrl, "https://pay.example/l/aurora")
        let said: [(Int, String, String)] = [
            (409, "conflict: the name aurora is taken", "Este nome já é de outra loja. Nada mudou. Escolha outro."),
            (409, "conflict: the name aurora was withdrawn", "Este nome não pode mais ser usado. Nada mudou. A operação da goonersPAY o retirou; escolha outro."),
            (409, "conflict: a shop has at most 5 names; it can go back to one it had", "Esta loja já teve cinco nomes. Nada mudou. Ela pode voltar a um que já foi dela."),
            (422, "invalid request: name has 3 to 30 small letters, digits and single hyphens between them", "Este nome não serve. Nada mudou. Use de 3 a 30 letras minúsculas sem acento, números e hífens."),
            (422, "invalid request: name: pix is kept free, because customers would take it for somebody else", "Este nome é reservado. Nada mudou. Um cliente o tomaria por outra empresa; escolha outro."),
        ]
        for (status, detail, words) in said {
            o.host.on("PUT " + Host.profile) { .refused(status, status == 409 ? "conflict" : "invalid_request", detail) }
            let e = await o.failure { try await o.s.rename(o.a, "aurora") }
            XCTAssertEqual(o.calm(e), words)
        }
        XCTAssertEqual(o.s.profile?.name, "aurora")
    }

    func testWhatALinkSays() throws {
        func read(_ l: String) throws -> PaymentLink { try GoonersPayAPI.decoder.decode(PaymentLink.self, from: Data(l.utf8)) }
        XCTAssertEqual(try [Host.link(), Host.link(once: true), Host.link("plink_1", "paid", once: true), Host.link("plink_1", "expired"), Host.link("plink_1", "closed")].map { Wording.link(try read($0)) },
                       ["Aberto", "Aguardando", "Pago", "Venceu", "Encerrado"])
        let utc = TimeZone(identifier: "UTC")!
        var l = try read(Host.link())
        XCTAssertEqual(Wording.linkMessage("Café Aurora", l), "Café Aurora: Cappuccino, R$\u{a0}9,90. Pague com Pix em https://pay.example/l/cafe/cappuccino")
        XCTAssertNil(Wording.linkUntil(l, zone: utc))
        let closing = Wording.closeLink(l)
        for (count, amount, words) in [(0, 0, "Nenhum pagamento ainda"), (1, 990, "1 pagamento, R$\u{a0}9,90"), (12, 11_880, "12 pagamentos, R$\u{a0}118,80")] {
            l.payments = LinkPayments(count: count, amount: Int64(amount))
            XCTAssertEqual(Wording.linkPaid(l), words)
        }
        l.expiresAt = "2026-11-05T17:30:00Z"
        XCTAssertEqual(Wording.linkUntil(l, zone: utc), "Vale até 05/11 às 17:30.")
        l.singleUse = true
        XCTAssertNil(Wording.linkPaid(l))
        XCTAssertNotEqual(Wording.closeLink(l), closing)
        l.status = "closed"
        XCTAssertNil(Wording.linkUntil(l, zone: utc))
        XCTAssertEqual(Wording.calm(status: 409, detail: "conflict: the shop has too many links with this title", code: "conflict"), "Já há muitos links com este título. Nada foi feito. Escreva outro.")
        XCTAssertEqual(Wording.calm(status: 422, detail: "invalid request: amount is above the limit of 100000000 centavos per payment", code: "invalid_request"),
                       "Valor alto demais. Nada foi feito. O máximo por pagamento é R$\u{a0}1.000.000,00.")
        XCTAssertEqual(Wording.calm(status: 422, detail: "invalid request: title says what is paid for, in 1 to 80 characters", code: "invalid_request"), Wording.noTitle)
        XCTAssertEqual(Wording.calm(status: 409, detail: "merchant mer_1 is restricted", code: "merchant_not_active"), "A loja não pode receber nem sacar agora. Nada foi feito. Fale com o suporte.")
    }
}
