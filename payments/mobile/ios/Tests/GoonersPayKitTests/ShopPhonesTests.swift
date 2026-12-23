import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
import XCTest
@testable import GoonersPayKit

/// The platform's part, as a test tells it.
private final class Shop: @unchecked Sendable {
    enum Answer {
        case ok(String)
        case refused(Int, String)
        case lost
    }

    struct Request {
        var url: String
        var path: String
        var headers: [String: String]
        var body: Data
        var key: String? { headers["Idempotency-Key"] }
    }

    private let lock = NSLock()
    private var scripted: [String: @Sendable (Int) -> Answer] = [:]
    private var requests: [Request] = []
    private var time: Int64 = 1_793_295_000
    private var keys: [NostrKeys] = []
    let device = NostrKeys.generate()

    var now: Int64 { lock.withLock { time } }
    func pass(_ seconds: Int64) { lock.withLock { time += seconds } }

    /// Every key the app unwrapped: each is wiped once it signed.
    var unwrapped: [NostrKeys] { lock.withLock { keys } }
    func unwrap() throws -> NostrKeys {
        let k = try NostrKeys(secret: device.exportSecret())
        lock.withLock { keys.append(k) }
        return k
    }

    /// The answer to "METHOD /path", by how often it was asked for.
    func on(_ line: String, _ answer: @escaping @Sendable (Int) -> Answer) { lock.withLock { scripted[line] = answer } }
    func on(_ line: String, _ json: String) { on(line) { _ in .ok(json) } }
    func asked(_ path: String) -> [Request] { lock.withLock { requests.filter { $0.path == path } } }

    func answer(_ r: URLRequest) -> Answer {
        let path = r.url!.path
        let (script, times) = lock.withLock {
            requests.append(Request(url: r.url!.absoluteString, path: path, headers: r.allHTTPHeaderFields ?? [:], body: Self.body(r)))
            return (scripted["\(r.httpMethod!) \(path)"], requests.filter { $0.path == path }.count)
        }
        return script?(times) ?? .refused(404, "not_found")
    }

    private static func body(_ r: URLRequest) -> Data {
        if let b = r.httpBody { return b }
        guard let s = r.httpBodyStream else { return Data() }
        s.open()
        defer { s.close() }
        var out = Data(), part = [UInt8](repeating: 0, count: 4096)
        while case let n = s.read(&part, maxLength: part.count), n > 0 { out.append(contentsOf: part[..<n]) }
        return out
    }
}

private final class Line: URLProtocol {
    nonisolated(unsafe) static var shop = Shop()

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() {
        let (status, body): (Int, String)
        switch Self.shop.answer(request) {
        case .lost: return client!.urlProtocol(self, didFailWithError: URLError(.networkConnectionLost))
        case let .ok(json): (status, body) = (200, json)
        case let .refused(code, problem): (status, body) = (code, #"{"title":"x","status":\#(code),"code":"\#(problem)"}"#)
        }
        client?.urlProtocol(self, didReceive: HTTPURLResponse(url: request.url!, statusCode: status, httpVersion: "HTTP/1.1", headerFields: nil)!, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: Data(body.utf8))
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() {}
}

/// The shop's phones: stopping a lost one, and what only somebody at the phone can ask for (docs/02 §3.2, §8.10).
final class ShopPhonesTests: XCTestCase {
    private static let payout = #"{"id":"po_1","status":"paid","amount":1000}"#
    private static let session = #"{"session_token":"tok2","token_type":"DPoP","expires_in":900,"merchant_id":"mer_1","device_id":"dev_1","account_id":"acc_1"}"#

    private func open() throws -> (Shop, GoonersPayAPI.Authed) {
        let shop = Shop()
        Line.shop = shop
        let config = URLSessionConfiguration.ephemeral
        config.protocolClasses = [Line.self]
        let api = GoonersPayAPI(baseURL: "https://api.example", session: URLSession(configuration: config), clock: { shop.now })
        shop.on("POST /v1/auth/nostr", Self.session)
        let first = try GoonersPayAPI.decoder.decode(Session.self, from: Data(Self.session.replacingOccurrences(of: "tok2", with: "tok").utf8))
        return (shop, api.authed(deviceKey: { try shop.unwrap() }, dpop: SoftwareP256Signer(), session: first))
    }

    /// The request's Step-Up, checked as the platform does: the phone's key signed this method, address, body and key, now.
    @discardableResult
    private func confirmed(_ r: Shop.Request, _ shop: Shop, line: UInt = #line) throws -> NostrEvent {
        let header = try XCTUnwrap(r.headers["Step-Up"], line: line)
        let ev = try JSONDecoder().decode(NostrEvent.self, from: XCTUnwrap(Data(base64Encoded: String(header.dropFirst("Nostr ".count))), line: line))
        XCTAssertTrue(ev.verify(), line: line)
        XCTAssertEqual(ev.pubkey, shop.device.publicKeyHex, line: line)
        XCTAssertEqual(ev.tags, [["u", r.url], ["method", "POST"], ["payload", sha256(r.body).hex], ["idempotency-key", r.key ?? ""]], line: line)
        XCTAssertTrue(ev.kind == 27235 && ev.content.isEmpty && ev.createdAt == shop.now, line: line)
        return ev
    }

    private func failure(_ work: () async throws -> Void) async -> Error? {
        do { try await work() } catch { return error }
        return nil
    }

    func testMoneyOutIsSignedByThePhoneSomebodyIsAt() async throws {
        let (shop, a) = try open()
        shop.on("POST /v1/payouts", Self.payout)
        let p = try await a.payout(quoteID: "pq_1")
        XCTAssertEqual(p.status, "paid")
        try confirmed(XCTUnwrap(shop.asked("/v1/payouts").first), shop)
        // Nothing else asks for the phone's own key while the session lasts.
        _ = await failure { _ = try await a.balance() }
        XCTAssertNil(shop.asked("/v1/accounts/acc_1/balance").first?.headers["Step-Up"])
        XCTAssertEqual(shop.unwrapped.map { $0.exportSecret() }, [Data(count: 32)]) // wiped once it signed
    }

    /// The answer is lost: asked again, it is the same request under the same key, and somebody confirmed it anew.
    func testAnUnansweredPayoutIsConfirmedAnew() async throws {
        let (shop, a) = try open()
        shop.on("POST /v1/payouts") { $0 == 1 ? .lost : .ok(Self.payout) }
        let lost = await failure { _ = try await a.payout(quoteID: "pq_1") }
        XCTAssertTrue(lost is URLError)
        let first = try confirmed(shop.asked("/v1/payouts")[0], shop)
        shop.pass(300)
        _ = try await a.payout(quoteID: "pq_1")
        let second = try confirmed(shop.asked("/v1/payouts")[1], shop)
        XCTAssertNotEqual(first.id, second.id)
        _ = try await a.payout(quoteID: "pq_1") // answered: the next one is another request
        let keys = shop.asked("/v1/payouts").map(\.key)
        XCTAssertTrue(keys[0] == keys[1] && keys[1] != keys[2], "\(keys)")
    }

    /// The session ended meanwhile: the phone logs in and signs the same request again.
    func testARenewedSessionConfirmsAgain() async throws {
        let (shop, a) = try open()
        shop.on("POST /v1/payouts") { $0 == 1 ? .refused(401, "unauthorized") : .ok(Self.payout) }
        _ = try await a.payout(quoteID: "pq_1")
        let sent = shop.asked("/v1/payouts")
        XCTAssertTrue(sent.count == 2 && sent[0].key == sent[1].key)
        try sent.forEach { try confirmed($0, shop) }
        XCTAssertEqual(sent[1].headers["Authorization"], "DPoP tok2")
        // Refused for want of a confirmation, it is still the same request when it is asked for again.
        shop.on("POST /v1/payouts") { _ in .refused(403, "step_up_required") }
        for _ in 0..<2 {
            let e = await failure { _ = try await a.payout(quoteID: "pq_2") }
            XCTAssertEqual((e as? APIError)?.status, 403)
        }
        XCTAssertEqual(Set(shop.asked("/v1/payouts").dropFirst(2).map(\.key)).count, 1)
    }

    func testStoppingAnotherPhoneIsConfirmedAndLeavingIsNot() async throws {
        let (shop, a) = try open()
        func phone(_ id: String, _ status: String = "active", _ more: String = "") -> String {
            #"{"id":"\#(id)","merchant_id":"mer_1","device_npub":"\#(shop.device.npub)","platform":"ios","status":"\#(status)","listed":true\#(more)}"#
        }
        shop.on("GET /v1/merchants/mer_1/devices", #"{"data":[\#(phone("dev_1")),\#(phone("dev_2", "active", #","last_seen_at":"2026-12-23T17:32:00Z""#))],"has_more":false,"next_cursor":null}"#)
        let phones = try await a.devices()
        XCTAssertEqual(phones.map(\.lastSeenAt), [nil, "2026-12-23T17:32:00Z"])
        shop.on("POST /v1/merchants/mer_1/devices/dev_2/revoke", phone("dev_2", "revoked"))
        let stopped = try await a.stopDevice("dev_2", reason: "perdido ou roubado")
        XCTAssertEqual(stopped.status, "revoked")
        let stop = try XCTUnwrap(shop.asked("/v1/merchants/mer_1/devices/dev_2/revoke").first)
        try confirmed(stop, shop)
        XCTAssertEqual(String(decoding: stop.body, as: UTF8.self), #"{"reason":"perdido ou roubado"}"#)
        shop.on("POST /v1/merchants/mer_1/devices/dev_1/revoke", phone("dev_1", "revoked"))
        try await a.leave()
        XCTAssertNil(shop.asked("/v1/merchants/mer_1/devices/dev_1/revoke")[0].headers["Step-Up"])
    }

    private let brt = TimeZone(identifier: "America/Sao_Paulo")!
    private let keys = (0..<6).map { _ in NostrKeys.generate() }
    private func d(_ i: Int, _ label: String? = nil, _ status: String = "active", by: String? = nil, device: String? = nil, listed: Bool = true,
                   seen: String? = nil, model: String? = nil, platform: String = "android") -> Device {
        Device(id: "dev_\(i)", merchantId: "mer_1", deviceNpub: keys[i].npub, platform: platform, label: label, model: model, status: status, lastSeenAt: seen, listed: listed,
               revokedAt: status == "active" ? nil : "2026-12-24T01:05:00Z", revokedBy: by, revokedByDevice: device)
    }

    func testTheOwnersAnswerComesFirstOnTheScreen() throws {
        let shop = [
            d(0, "Caixa 1", seen: "2026-12-23T17:32:00Z"), d(1, "Dono", platform: "ios"),
            d(2, "Caixa 2", "revoked", by: "device", device: "dev_0"), // the owner has not answered for it yet
            d(3, nil, "revoked", by: "operator", model: "Pixel 9"),
            d(4, "Caixa 4", "revoked", by: "root_key", listed: false), // taken off by the owner: no longer the shop's
            d(5, "Caixa 5", "revoked", by: "device", device: "dev_5"),
        ]
        let rows = try ShopPhone.of(shop, own: keys[1].publicKeyHex, zone: brt)
        XCTAssertEqual(rows.map(\.name), ["Caixa 2", "Pixel 9", "Caixa 5", "Dono", "Caixa 1"])
        XCTAssertEqual(rows.map(\.line), ["Parado em 23/12 às 22:05 por Caixa 1", "Parado pelo atendimento em 23/12 às 22:05", "Saiu da loja em 23/12 às 22:05",
                                          "iPhone · ainda não abriu o app", "Android · usado em 23/12 às 14:32"])
        XCTAssertEqual(rows.map(\.stopped), [true, true, true, false, false])
        XCTAssertEqual(rows.map(\.holdsPayouts), [true, false, false, false, false]) // only what another phone did makes the money wait
        XCTAssertEqual(rows.filter(\.own).map(\.name), ["Dono"])
        XCTAssertEqual(Wording.phoneLine(d(2, nil, "revoked", by: "device", device: "dev_9"), shop, zone: brt), "Parado em 23/12 às 22:05 por outro aparelho da loja")
        XCTAssertEqual(Wording.phoneLine(shop[4], shop, zone: brt), "Tirado pelo dono em 23/12 às 22:05")

        let kept = [DeviceList.Entry(pubkeyHex: keys[1].publicKeyHex, platform: "ios", label: "Dono"), DeviceList.Entry(pubkeyHex: keys[0].publicKeyHex, platform: "android", label: " ")]
        XCTAssertEqual(ShopPhone.of(kept, own: keys[1].publicKeyHex).map { [$0.name, $0.line] }, [["Dono", "iPhone"], ["Android", "Android"]])
    }

    func testWhatAStoppedPhoneSaysWhenItOpens() {
        func said(_ by: String?, owner: Bool = false, at: String? = "2026-12-24T01:05:00Z") -> String { Wording.removed(at: at, by: by, owner: owner, zone: brt) }
        XCTAssertEqual(said("device"), "Outro aparelho da loja parou este em 23/12 às 22:05. Para voltar a vender, peça ao dono para devolvê-lo ou adicioná-lo em Aparelhos.")
        XCTAssertTrue(said("root_key").hasPrefix("O dono tirou este aparelho da loja em 23/12 às 22:05."))
        XCTAssertTrue(said("partner").hasPrefix("O atendimento parou este aparelho em") && said("operator") == said("partner"))
        XCTAssertTrue(said(nil).hasPrefix("Este aparelho foi parado em") && said(nil, at: nil).hasPrefix("Este aparelho não está na lista da loja. Para voltar"))
        XCTAssertTrue(said("device", owner: true).hasSuffix("digite um código de pareamento, feito em outro aparelho da loja ou pelo atendimento."))
    }

    func testWhyTheMoneyWaitsAndWhoCanEndIt() {
        XCTAssertEqual(Wording.calm(status: 409, detail: "payouts are frozen until 2026-12-24T03:26:18Z, or until the owner's phone confirms that another one was stopped", zone: brt, code: "payouts_frozen"),
                       "Um aparelho da loja foi parado por outro, e os saques esperam o dono confirmar em Aparelhos, no celular dele. Sem resposta, voltam em 24/12 às 00:26. As vendas continuam.")
        XCTAssertTrue(Wording.calm(status: 403, detail: "x", code: "step_up_required").contains("Nada foi feito."))
        XCTAssertEqual(Wording.calm(status: 403, detail: "x", code: "device_in_doubt"), Wording.forked)
        XCTAssertEqual(Wording.calm(status: 409, detail: "conflict: the device is already revoked"), "Este aparelho já estava parado.")
        XCTAssertEqual(Wording.calm(status: 403, detail: "x"), "Este aparelho não pode fazer isso. Peça ao dono da loja.")
        XCTAssertTrue(Wording.stopPhone(owner: false).contains("saques") && !Wording.stopPhone(owner: true).contains("saques"))
    }

    /// The owner's own phone was stopped and found: a code leads it back only to its shop, with the root key it holds.
    func testACodeLeadsTheOwnersPhoneBack() throws {
        let root = keys[0].publicKeyHex
        func code(_ merchant: String = "mer_1", _ npub: String?) -> Enrollment { Enrollment(merchantId: merchant, tradeName: "Loja", rootNpub: npub, expiresAt: "2026-12-24T03:26:18Z") }
        try code("mer_1", keys[0].npub).leadsBack(merchantID: "mer_1", root: root)
        for (e, why) in [(code("mer_2", keys[0].npub), OwnerPhoneError.otherShopsCode), (code("mer_1", keys[1].npub), .rootReplaced), (code("mer_1", nil), .rootReplaced)] {
            XCTAssertThrowsError(try e.leadsBack(merchantID: "mer_1", root: root)) { XCTAssertEqual($0 as? OwnerPhoneError, why) }
        }
    }

    /// One look at Face ID unlocks the keys for 30 seconds, and no longer (docs/05 §2.6).
    func testAFaceUnlocksTheKeysForHalfAMinute() throws {
        final class Face { var seen = false; var gone = false }
        final class Time: @unchecked Sendable { var now = ContinuousClock.now }
        final class Faces: @unchecked Sendable { var all: [Face] = []; var asked = 0 }
        let time = Time(), faces = Faces()
        let w = UnlockWindow<Face>(now: { time.now }, make: { faces.all.append(Face()); return faces.all.last! }, discard: { $0.gone = true })
        /// As the system does: it asks for the face on a context that has not seen it, and never again on one that has.
        func unwrap(_ ok: Bool = true) throws {
            try w.use { f in
                XCTAssertFalse(f.gone)
                if f.seen { return }
                faces.asked += 1
                if !ok { throw CancellationError() }
                f.seen = true
            }
        }
        XCTAssertThrowsError(try unwrap(false)) // turned away: nothing is open
        time.now += .seconds(60)
        try unwrap()
        time.now += .seconds(29)
        try unwrap()
        XCTAssertEqual(faces.asked, 2)
        time.now += .seconds(1)
        try unwrap()
        XCTAssertEqual(faces.asked, 3)
        // Asked for a payout, the face also unlocks the key that signs it, and the half minute runs from there.
        let payout = Face()
        payout.seen = true
        w.open(payout)
        time.now += .seconds(29)
        try unwrap()
        XCTAssertEqual(faces.asked, 3)
        time.now += .seconds(1)
        try unwrap()
        XCTAssertTrue(faces.asked == 4 && payout.gone)
        w.close()
        try unwrap()
        XCTAssertEqual(faces.asked, 5)
    }
}
