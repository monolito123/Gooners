import Crypto
import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
import XCTest
@testable import GoonersPayKit

private final class Counter: StanSource, @unchecked Sendable {
    private let lock = NSLock()
    private var n = 0
    func next() -> String {
        lock.withLock {
            n += 1
            let s = String(n)
            return String(repeating: "0", count: 6 - s.count) + s
        }
    }
}

/// A reader whose card was taken away before it was read.
private struct Unread: CardReader {
    static let message = "O cartão não foi aproximado a tempo. Nenhum valor foi cobrado. Tente de novo."
    let name = "Leitor de teste"
    let product = "sandbox-reader/1"
    func read(amount: Money, application: EmvApplication, pin: Bool) async throws -> EncryptedCard { throw CardReadError(Self.message) }
}

/// The app's protocol against a live sandbox (go run ./cmd/smoke -serve FILE, then
/// GOONERSPAY_SANDBOX=FILE). Skipped when the variable is not set.
final class SandboxIntegrationTests: XCTestCase {
    struct Info: Decodable {
        var apiUrl, apiKey, devCardKey: String
        var terminalUrl: String?
    }

    /// The owner's phone is lost and the root key is on paper (docs/03 §4.4): a new phone types
    /// it, keeps the cashier's phone and drops the lost one, which stops at once.
    func testANewPhoneTakesTheLostOnesPlace() async throws {
        guard let file = ProcessInfo.processInfo.environment["GOONERSPAY_SANDBOX"] else { throw XCTSkip("GOONERSPAY_SANDBOX not set") }
        let info = try GoonersPayAPI.decoder.decode(Info.self, from: Data(contentsOf: URL(fileURLWithPath: file)))
        func partner(_ path: String, _ body: String) async throws -> [String: Any] {
            var req = URLRequest(url: URL(string: info.apiUrl + path)!)
            req.httpMethod = "POST"
            req.httpBody = Data(body.utf8)
            for (k, v) in ["Authorization": "Bearer \(info.apiKey)", "Idempotency-Key": UUID().uuidString, "Content-Type": "application/json"] { req.setValue(v, forHTTPHeaderField: k) }
            let (data, resp) = try await URLSession.shared.data(for: req)
            XCTAssertEqual((resp as! HTTPURLResponse).statusCode, 201, String(decoding: data, as: UTF8.self))
            return try JSONSerialization.jsonObject(with: data) as! [String: Any]
        }
        let merchant = try await partner("/v1/merchants", #"{"legal":{"document":{"type":"cnpj","number":"12345678000195"},"legal_name":"Banca Swift Ltda","trade_name":"Banca Swift","mcc":"5994","city":"Natal"}}"#)["id"] as! String
        func code() async throws -> String { try await partner("/v1/merchants/\(merchant)/enrollment-codes", "")["code"] as! String }
        let api = GoonersPayAPI(baseURL: info.apiUrl)
        let now = Int64(Date().timeIntervalSince1970)
        let root = NostrKeys.generate(), lost = NostrKeys.generate(), cashier = NostrKeys.generate(), fresh = NostrKeys.generate()
        func entry(_ k: NostrKeys, _ label: String) -> DeviceList.Entry { DeviceList.Entry(pubkeyHex: k.publicKeyHex, platform: "ios", label: label) }
        func create(_ k: NostrKeys, _ signer: NostrKeys, _ list: [DeviceList.Entry], _ at: Int64) throws -> DeviceCreate {
            DeviceCreate(deviceNpub: k.npub, platform: "ios", model: "XCTest", attestation: ["type": "none"],
                         authorizationEvent: try DeviceList.event(root: signer, merchantID: merchant, devices: list, createdAt: at))
        }

        _ = try await api.enroll(code: code(), create(lost, root, [entry(lost, "Dono")], now - 2))
        let dpop = SoftwareP256Signer()
        let secret = lost.exportSecret()
        let session = try await api.login(device: lost, dpop: dpop)
        XCTAssertEqual(session.rootNpub, root.npub)
        let owner = api.authed(deviceKey: { try NostrKeys(secret: secret) }, dpop: dpop, session: session)
        _ = try await owner.registerDevice(create(cashier, root, [entry(lost, "Dono"), entry(cashier, "Caixa")], now - 1))

        let again = try await code()
        let e = try await api.lookupEnrollment(code: again)
        XCTAssertEqual(e.rootNpub, root.npub)
        XCTAssertEqual(Set((e.devices ?? []).map(\.deviceNpub)), [lost.npub, cashier.npub])
        let nsec = root.nsec()
        let words = stride(from: 0, to: nsec.count, by: 4).map { String(nsec.dropFirst($0).prefix(4)) }.joined(separator: " ")
        let typed = try WrittenRootKey.read(words, rootNpub: root.npub)
        let stay = try (e.devices ?? []).filter { $0.deviceNpub != lost.npub }.map(DeviceList.entry)
        XCTAssertEqual(stay, [entry(cashier, "Caixa")])
        _ = try await api.enroll(code: again, create(fresh, typed, DeviceList.first(own: entry(fresh, "Dono novo"), stay: stay), now))

        let there = try await api.login(device: fresh, dpop: SoftwareP256Signer())
        XCTAssertEqual(there.rootNpub, root.npub)
        let till = try await api.login(device: cashier, dpop: SoftwareP256Signer())
        XCTAssertEqual(till.merchantId, merchant)
        do {
            _ = try await api.login(device: lost, dpop: SoftwareP256Signer())
            XCTFail("the lost phone still logs in")
        } catch let e as APIError {
            XCTAssertTrue(e.deviceNotListed, "\(e)")
        }
    }

    /// A phone is lost (docs/02 §8.10): the cashier's stops it at once, and payouts wait until the
    /// owner signs a list without it. Then somebody stops the owner's own, which comes back with a
    /// code and the root key it still holds.
    @MainActor
    func testALostPhoneIsStoppedFromAnother() async throws {
        guard let file = ProcessInfo.processInfo.environment["GOONERSPAY_SANDBOX"] else { throw XCTSkip("GOONERSPAY_SANDBOX not set") }
        let info = try GoonersPayAPI.decoder.decode(Info.self, from: Data(contentsOf: URL(fileURLWithPath: file)))
        func partner(_ path: String, _ body: String) async throws -> [String: Any] {
            var req = URLRequest(url: URL(string: info.apiUrl + path)!)
            req.httpMethod = "POST"
            req.httpBody = Data(body.utf8)
            for (k, v) in ["Authorization": "Bearer \(info.apiKey)", "Idempotency-Key": UUID().uuidString, "Content-Type": "application/json"] { req.setValue(v, forHTTPHeaderField: k) }
            let (data, resp) = try await URLSession.shared.data(for: req)
            XCTAssertEqual((resp as! HTTPURLResponse).statusCode, 201, String(decoding: data, as: UTF8.self))
            return try JSONSerialization.jsonObject(with: data) as! [String: Any]
        }
        func refusal(_ work: () async throws -> Void) async -> APIError? {
            do { try await work() } catch { return error as? APIError }
            return nil
        }
        let merchant = try await partner("/v1/merchants", #"{"legal":{"document":{"type":"cnpj","number":"12345678000195"},"legal_name":"Feira Swift Ltda","trade_name":"Feira Swift","mcc":"5812","city":"Belém"},"settlement":{"default_speed":"instant"}}"#)["id"] as! String
        let api = GoonersPayAPI(baseURL: info.apiUrl)
        let root = NostrKeys.generate(), ownKey = NostrKeys.generate(), tillKey = NostrKeys.generate(), lostKey = NostrKeys.generate()
        var at = Int64(Date().timeIntervalSince1970) - 10
        func create(_ k: NostrKeys, _ list: [DeviceList.Entry]) throws -> DeviceCreate {
            at += 1
            return DeviceCreate(deviceNpub: k.npub, platform: "ios", model: "XCTest", attestation: ["type": "none"],
                                authorizationEvent: try DeviceList.event(root: root, merchantID: merchant, devices: list, createdAt: at))
        }
        func phone(_ k: NostrKeys) async throws -> GoonersPayAPI.Authed {
            let dpop = SoftwareP256Signer(), secret = k.exportSecret()
            return api.authed(deviceKey: { try NostrKeys(secret: secret) }, dpop: dpop, session: try await api.login(device: k, dpop: dpop))
        }
        func entry(_ k: NostrKeys, _ label: String) -> DeviceList.Entry { DeviceList.Entry(pubkeyHex: k.publicKeyHex, platform: "ios", label: label) }
        let dono = entry(ownKey, "Dono"), caixa = entry(tillKey, "Caixa"), perdido = entry(lostKey, "Entrega")
        let first = try await partner("/v1/merchants/\(merchant)/enrollment-codes", "")["code"] as! String
        _ = try await api.enroll(code: first, create(ownKey, [dono]))
        var owner = try await phone(ownKey)
        _ = try await owner.registerDevice(create(tillKey, [dono, caixa]))
        let lostID = try await owner.registerDevice(create(lostKey, [dono, caixa, perdido])).id
        let till = try await phone(tillKey), lost = try await phone(lostKey)

        let sale = CheckoutController(api: { till }, reader: { SandboxCardReader(devKey: Data(hex: info.devCardKey)!) }, stan: Counter())
        for d in [5, 0, 0, 0] { sale.digit(d) }
        sale.charge()
        sale.card(.credit)
        for _ in 0..<600 {
            if case .approved = sale.state { break }
            try await Task.sleep(for: .milliseconds(50))
        }
        guard case .approved = sale.state else { return XCTFail("\(sale.state)") }
        let quote = try await owner.quote(amount: 1_000, destination: PixDestination(keyType: "cnpj", key: "12345678000195"))

        let stopped = try await till.stopDevice(lostID, reason: Wording.stopReasons[0])
        XCTAssertEqual(stopped.status, "revoked")
        let gone = await refusal { _ = try await lost.payout(quoteID: quote.id) }
        XCTAssertTrue(gone?.deviceNotListed == true && gone?.problem?.revokedBy == "device" && gone?.problem?.revokedAt != nil, "\(String(describing: gone))")
        let row = try await ShopPhone.of(owner.devices(), own: ownKey.publicKeyHex)[0]
        XCTAssertTrue(row.name == "Entrega" && row.holdsPayouts && row.line.hasSuffix("por Caixa"), "\(row)")
        let waits = await refusal { _ = try await owner.payout(quoteID: quote.id) }
        XCTAssertTrue(Wording.calm(status: waits?.status ?? 0, detail: waits?.problem?.detail, code: waits?.problem?.code).contains("esperam o dono confirmar"), "\(String(describing: waits))")
        // The owner answers: a list without it. The same quote goes on from there.
        _ = try await owner.registerDevice(create(ownKey, [dono, caixa]))
        let two = try await ShopPhone.of(owner.devices(), own: ownKey.publicKeyHex)
        XCTAssertEqual(two.map(\.name), ["Dono", "Caixa"])
        let paid = try await owner.payout(quoteID: quote.id)
        XCTAssertEqual(paid.status, "paid")

        // The owner's own phone is stopped, and found.
        _ = try await till.stopDevice(owner.session.deviceId, reason: "perdido ou roubado")
        let out = await refusal { _ = try await phone(ownKey) }
        XCTAssertTrue(out?.deviceNotListed == true)
        let code = try await till.createEnrollmentCode().code
        let e = try await api.lookupEnrollment(code: code)
        try e.leadsBack(merchantID: merchant, root: root.publicKeyHex)
        let stay = try (e.devices ?? []).map(DeviceList.entry)
        XCTAssertEqual(stay, [caixa])
        _ = try await api.enroll(code: code, create(ownKey, DeviceList.first(own: dono, stay: stay)))
        owner = try await phone(ownKey)
        // The cashier's phone is unpaired: nobody has to answer for that, and nothing waits.
        let left = try await till.leave()
        XCTAssertEqual(left.status, "revoked")
        let after = try await ShopPhone.of(owner.devices(), own: ownKey.publicKeyHex)[0]
        XCTAssertTrue(after.stopped && !after.holdsPayouts && after.line.hasPrefix("Saiu da loja"), "\(after)")
        let last = try await owner.quote(amount: 1_000, destination: PixDestination(keyType: "cnpj", key: "12345678000195"))
        let sent = try await owner.payout(quoteID: last.id)
        XCTAssertEqual(sent.status, "paid")
    }

    /// A card sale made at the counter, on a phone without a reader, is paid on the phone in the hall
    /// (docs/05 §2.11). They know each other from the platform's list alone; their messages do without the
    /// relay here, because Foundation has no WebSockets on Linux (RelaySocketTests has them on macOS).
    @MainActor
    func testACardIsTakenOnAColleaguesPhone() async throws {
        guard let file = ProcessInfo.processInfo.environment["GOONERSPAY_SANDBOX"] else { throw XCTSkip("GOONERSPAY_SANDBOX not set") }
        let info = try GoonersPayAPI.decoder.decode(Info.self, from: Data(contentsOf: URL(fileURLWithPath: file)))
        func partner(_ path: String, _ body: String) async throws -> [String: Any] {
            var req = URLRequest(url: URL(string: info.apiUrl + path)!)
            req.httpMethod = "POST"
            req.httpBody = Data(body.utf8)
            for (k, v) in ["Authorization": "Bearer \(info.apiKey)", "Idempotency-Key": UUID().uuidString, "Content-Type": "application/json"] { req.setValue(v, forHTTPHeaderField: k) }
            let (data, resp) = try await URLSession.shared.data(for: req)
            XCTAssertEqual((resp as! HTTPURLResponse).statusCode, 201, String(decoding: data, as: UTF8.self))
            return try JSONSerialization.jsonObject(with: data) as! [String: Any]
        }
        struct TooLate: Error, CustomStringConvertible { let description: String }
        func until<T>(_ what: String, _ value: () -> T?) async throws -> T {
            for _ in 0..<1200 {
                if let v = value() { return v }
                try await Task.sleep(for: .milliseconds(25))
            }
            throw TooLate(description: "waited in vain: \(what)")
        }
        let merchant = try await partner("/v1/merchants", #"{"legal":{"document":{"type":"cnpj","number":"12345678000195"},"legal_name":"Bar Swift Ltda","trade_name":"Bar Swift","mcc":"5812","city":"Olinda"},"settlement":{"default_speed":"instant"}}"#)["id"] as! String
        let api = GoonersPayAPI(baseURL: info.apiUrl), at = Int64(Date().timeIntervalSince1970) - 10
        let root = NostrKeys.generate(), counterKey = NostrKeys.generate(), hallKey = NostrKeys.generate()
        let atCounter = DeviceList.Entry(pubkeyHex: counterKey.publicKeyHex, platform: "ios", label: "Balcão"), inHall = DeviceList.Entry(pubkeyHex: hallKey.publicKeyHex, platform: "ios", label: "Salão")
        func create(_ k: NostrKeys, _ at: Int64, _ list: DeviceList.Entry...) throws -> DeviceCreate {
            DeviceCreate(deviceNpub: k.npub, platform: "ios", model: "XCTest", attestation: ["type": "none"],
                         authorizationEvent: try DeviceList.event(root: root, merchantID: merchant, devices: list, createdAt: at))
        }
        _ = try await api.enroll(code: partner("/v1/merchants/\(merchant)/enrollment-codes", "")["code"] as! String, create(counterKey, at, atCounter))
        let air = Air(), stan = Counter()

        @MainActor final class Phone {
            let authed: GoonersPayAPI.Authed
            let team: Colleagues
            var checkout: CheckoutController!
            var taken: [String] = []

            init(_ api: GoonersPayAPI, _ key: NostrKeys, _ root: String, _ air: Air, _ stan: Counter, _ reader: SandboxCardReader?) async throws {
                let me = MessageIdentity(), dpop = SoftwareP256Signer(), secret = key.exportSecret()
                let authed = api.authed(deviceKey: { try NostrKeys(secret: secret) }, dpop: dpop, session: try await api.login(device: key, dpop: dpop, me: me), me: me)
                self.authed = authed
                weak var phone: Phone?
                team = Colleagues(me: me, line: AirLine(air, me.keys.publicKeyHex), root: { root }, phonesNow: { try await authed.devices() },
                                  busy: { phone?.checkout.state.idle != true }, takesCards: { phone?.checkout.takesCards == true })
                team.relays = await authed.session.relays ?? []
                checkout = CheckoutController(api: { authed }, reader: {
                    if let reader { return reader }
                    throw CardReadError("Nenhum leitor de cartão disponível neste aparelho. Use Pix.")
                }, stan: stan, seen: { phone?.taken.append($0.id) }, colleagues: team, readsCards: { reader != nil })
                phone = self
            }
        }
        let counter = try await Phone(api, counterKey, root.publicKeyHex, air, stan, nil)
        _ = try await counter.authed.registerDevice(create(hallKey, at + 1, atCounter, inHall))
        let hall = try await Phone(api, hallKey, root.publicKeyHex, air, stan, SandboxCardReader(devKey: Data(hex: info.devCardKey)!))
        for p in [counter, hall] {
            XCTAssertTrue(p.team.relays.count == 1 && p.team.relays[0].hasPrefix("ws://"), "\(p.team.relays)")
            p.team.know(try await p.authed.devices()) // as the app does at each login
            XCTAssertEqual(p.team.relays, p.team.wanted)
        }

        // R$ 129,90 in three parcelas, then an amount for which the bank wants the PIN.
        for (amount, parcelas) in [(Int64(12_990), 3), (25_065, 1)] {
            counter.checkout.set(Money(amount))
            counter.checkout.charge()
            guard case let .choosingMethod(sheet) = counter.checkout.state else { return XCTFail("\(counter.checkout.state)") }
            XCTAssertEqual("Salão", sheet.phone?.name)
            counter.checkout.choose(.credit, installments: parcelas)
            let asked = try await until("the hall is asked") { hall.team.request }
            XCTAssertTrue(asked.amount == Money(amount) && asked.installments == parcelas && asked.from == "Balcão", "\(asked)")
            hall.checkout.take(try XCTUnwrap(hall.team.accept()))
            func approved(_ p: Phone) async throws -> Sale {
                try await until("approved") { () -> Sale? in
                    if case let .approved(s) = p.checkout.state { return s }
                    if case let .declined(_, message, _) = p.checkout.state { XCTFail(message) }
                    return nil
                }
            }
            let here = try await approved(hall), there = try await approved(counter)
            XCTAssertEqual(here.method, there.method)
            let code = try await until("the receipt, signed a moment later") { counter.checkout.receipt }
            XCTAssertEqual(here.claimURL, code)
            let pi = try await counter.authed.intent(XCTUnwrap(there.intentID))
            XCTAssertTrue(pi.sold && pi.amount == amount && (pi.installments?.count ?? 1) == parcelas, "\(pi)")
            XCTAssertEqual(pi.id, hall.taken.last)
            XCTAssertEqual(amount == 25_065, pi.id != asked.payment, "a PIN makes one payment more")
            for p in [counter, hall] {
                p.checkout.nextSale()
                XCTAssertTrue(p.checkout.openSales.list.isEmpty)
            }
        }
        XCTAssertTrue(counter.taken.isEmpty, "the phone that asked wrote nothing down")

        // Taken back while it waits for somebody there: both phones and the platform know.
        counter.checkout.set(Money(700))
        counter.checkout.charge()
        counter.checkout.choose(.debit)
        let asked = try await until("the hall is asked") { hall.team.request }
        counter.checkout.back()
        _ = try await until("it leaves the screen") { hall.team.request == nil ? true : nil }
        for _ in 0..<600 {
            if try await counter.authed.intent(asked.payment).status == "canceled" { return }
            try await Task.sleep(for: .milliseconds(50))
        }
        XCTFail("the platform was not told")
    }

    /// What a shop shows on the internet (docs/05 §2.10): links customers pay, signed by the phone that made them, and a profile signed by the owner.
    @MainActor
    func testAShopOnTheInternet() async throws {
        guard let file = ProcessInfo.processInfo.environment["GOONERSPAY_SANDBOX"] else { throw XCTSkip("GOONERSPAY_SANDBOX not set") }
        let info = try GoonersPayAPI.decoder.decode(Info.self, from: Data(contentsOf: URL(fileURLWithPath: file)))
        func ask(_ method: String, _ url: String, _ body: String = "", key: Bool = false) async throws -> (Int, Data) {
            var req = URLRequest(url: URL(string: url)!)
            req.httpMethod = method
            if method == "POST" { req.httpBody = Data(body.utf8) }
            if key { for (k, v) in ["Authorization": "Bearer \(info.apiKey)", "Idempotency-Key": UUID().uuidString, "Content-Type": "application/json"] { req.setValue(v, forHTTPHeaderField: k) } }
            let (data, resp) = try await URLSession.shared.data(for: req)
            return ((resp as! HTTPURLResponse).statusCode, data)
        }
        func partner(_ path: String, _ body: String) async throws -> [String: Any] {
            let (code, data) = try await ask("POST", info.apiUrl + path, body, key: true)
            XCTAssertTrue((200...201).contains(code), "\(path): \(code) \(String(decoding: data, as: UTF8.self))")
            return try JSONSerialization.jsonObject(with: data) as! [String: Any]
        }
        let merchant = try await partner("/v1/merchants", #"{"legal":{"document":{"type":"cnpj","number":"12345678000195"},"legal_name":"Sorveteria Swift Ltda","trade_name":"Sorveteria Swift","mcc":"5451","city":"Recife"}}"#)["id"] as! String
        let api = GoonersPayAPI(baseURL: info.apiUrl)
        let root = NostrKeys.generate(), device = NostrKeys.generate(), dpop = SoftwareP256Signer(), secret = device.exportSecret(), rootSecret = root.exportSecret()
        let list = try DeviceList.event(root: root, merchantID: merchant, devices: [DeviceList.Entry(pubkeyHex: device.publicKeyHex, platform: "ios", label: "Dono")], createdAt: Int64(Date().timeIntervalSince1970))
        let code = try await partner("/v1/merchants/\(merchant)/enrollment-codes", "")["code"] as! String
        _ = try await api.enroll(code: code, DeviceCreate(deviceNpub: device.npub, platform: "ios", model: "XCTest", attestation: ["type": "none"], authorizationEvent: list))
        let a = api.authed(deviceKey: { try NostrKeys(secret: secret) }, dpop: dpop, session: try await api.login(device: device, dpop: dpop))
        let links = ShopLinks(every: .milliseconds(200))
        func make(_ title: String, _ price: String, once: Bool) async throws -> PaymentLink {
            try await links.create(a, LinkCreate.typed(title: title, amount: price, singleUse: once, days: nil), root: root.publicKeyHex) { try NostrKeys(secret: secret) }
            return try XCTUnwrap(links.shown)
        }
        func shown(_ what: (PaymentLink) -> Bool) async throws {
            for _ in 0..<600 where !(links.shown.map(what) ?? false) { try await Task.sleep(for: .milliseconds(50)) }
            XCTAssertTrue(links.shown.map(what) ?? false, "\(String(describing: links.shown))")
        }
        func pays(_ l: PaymentLink) async throws { // the customer presses the page's button, then pays in the bank's app
            let (code, data) = try await ask("POST", l.url + "/payments")
            XCTAssertEqual(code, 200, String(decoding: data, as: UTF8.self))
            let charge = try JSONSerialization.jsonObject(with: data) as! [String: Any]
            _ = try await partner("/v1/sandbox/pix/payments/\(charge["id"] as! String)", "")
        }

        // One that anybody pays, signed by the phone: whoever has the address can read what it signed.
        let scoop = try await make("Uma bola", "9,90", once: false)
        XCTAssertTrue(scoop.url.hasSuffix("/uma-bola"), scoop.url)
        var signed: NostrEvent?
        for _ in 0..<600 where signed == nil {
            let (code, data) = try await ask("GET", scoop.url + "/event")
            if code == 200 { signed = try JSONDecoder().decode(NostrEvent.self, from: data) } else { try await Task.sleep(for: .milliseconds(50)) }
        }
        XCTAssertTrue(signed?.verify() == true && signed?.pubkey == device.publicKeyHex)
        try await pays(scoop)
        try await shown { $0.payments.count == 1 && $0.payments.amount == 990 }
        try await links.close(a)
        XCTAssertEqual(links.shown?.status, "closed")
        let late = try await ask("POST", scoop.url + "/payments")
        XCTAssertEqual(late.0, 409)

        // What one customer owes: the screen changes when it is paid.
        let cake = try await make("Torta de sorvete", "129,90", once: true)
        XCTAssertTrue(cake.open && cake.expiresAt != nil)
        try await pays(cake)
        try await shown { $0.status == "paid" }
        try await links.refresh(a)
        XCTAssertEqual(links.links?.map(\.status), ["paid", "closed"])

        // The owner's signature makes the shop's name an address in Nostr apps.
        try await links.loadProfile(a)
        try await links.rename(a, "sorveteria-" + merchant.suffix(6).lowercased())
        let name = try XCTUnwrap(links.profile?.name), content = try XCTUnwrap(links.profile?.profile)
        XCTAssertEqual(content.displayName, "Sorveteria Swift")
        try await links.publish(a, content) { try NostrKeys(secret: rootSecret) }
        XCTAssertEqual(links.profile?.published?.current, true)
        func known() async throws -> String? {
            let (_, data) = try await ask("GET", "\(info.apiUrl)/.well-known/nostr.json?name=\(name)")
            return ((try JSONSerialization.jsonObject(with: data) as! [String: Any])["names"] as? [String: String])?[name]
        }
        let out = try await known()
        XCTAssertEqual(out, root.publicKeyHex)
        try await links.withdraw(a)
        XCTAssertNil(links.profile?.published)
        let gone = try await known()
        XCTAssertNil(gone)
    }

    /// The kill switch (docs/05 §2.4) with the versions the sandbox keeps stopped: a phone whose
    /// reader was stopped goes on by Pix; one whose app was stopped finishes the sale it is in
    /// and has to update.
    @MainActor
    func testAStoppedVersionLosesCardsOrHasToUpdate() async throws {
        guard let file = ProcessInfo.processInfo.environment["GOONERSPAY_SANDBOX"] else { throw XCTSkip("GOONERSPAY_SANDBOX not set") }
        let info = try GoonersPayAPI.decoder.decode(Info.self, from: Data(contentsOf: URL(fileURLWithPath: file)))
        func partner(_ path: String, _ body: String) async throws -> [String: Any] {
            var req = URLRequest(url: URL(string: info.apiUrl + path)!)
            req.httpMethod = "POST"
            req.httpBody = Data(body.utf8)
            for (k, v) in ["Authorization": "Bearer \(info.apiKey)", "Idempotency-Key": UUID().uuidString, "Content-Type": "application/json"] { req.setValue(v, forHTTPHeaderField: k) }
            let (data, resp) = try await URLSession.shared.data(for: req)
            XCTAssertEqual((resp as! HTTPURLResponse).statusCode, 201, String(decoding: data, as: UTF8.self))
            return try JSONSerialization.jsonObject(with: data) as! [String: Any]
        }
        let merchant = try await partner("/v1/merchants", #"{"legal":{"document":{"type":"cnpj","number":"12345678000195"},"legal_name":"Quiosque Swift Ltda","trade_name":"Quiosque Swift","mcc":"5812","city":"Maceió"}}"#)["id"] as! String
        let code = try await partner("/v1/merchants/\(merchant)/enrollment-codes", "")["code"] as! String

        final class Running { var app = "ios/7" }
        let running = Running()
        let version = AppVersion { running.app }
        let api = GoonersPayAPI(baseURL: info.apiUrl, version: version)
        func mustUpdate(_ call: () async throws -> Void) async {
            do {
                try await call()
                XCTFail("a stopped version went on")
            } catch let e as APIError {
                XCTAssertTrue(e.updateRequired, "\(e)")
            } catch { XCTFail("\(error)") }
        }
        await mustUpdate { _ = try await api.lookupEnrollment(code: code) }
        XCTAssertTrue(version.mustUpdate)
        running.app = "ios/100 sandbox-reader/0.7"
        let device = NostrKeys.generate(), root = NostrKeys.generate()
        let list = try DeviceList.event(root: root, merchantID: merchant, devices: [.init(pubkeyHex: device.publicKeyHex, platform: "ios", label: "Dono")], createdAt: Int64(Date().timeIntervalSince1970))
        _ = try await api.enroll(code: code, DeviceCreate(deviceNpub: device.npub, platform: "ios", model: "XCTest", attestation: ["type": "none"], authorizationEvent: list))
        let secret = device.exportSecret()
        let dpop = SoftwareP256Signer()
        let authed = api.authed(deviceKey: { try NostrKeys(secret: secret) }, dpop: dpop, session: try await api.login(device: device, dpop: dpop))
        XCTAssertTrue(version.cardsOff && !version.mustUpdate)

        let reader = SandboxCardReader(devKey: Data(hex: info.devCardKey)!), stans = Counter()
        func until(_ c: CheckoutController, _ ended: (CheckoutState) -> Bool) async throws -> CheckoutState {
            for _ in 0..<300 where !ended(c.state) { try await Task.sleep(for: .milliseconds(100)) }
            return c.state
        }
        let checkout = CheckoutController(api: { authed }, reader: { reader }, stan: stans, pixPoll: .milliseconds(200), version: version)
        for d in [1, 5, 0, 0] { checkout.digit(d) }
        checkout.charge()
        XCTAssertEqual(checkout.state, .choosingMethod(MethodSheet(Money(1_500), methods: [.pix], cardsOff: true, here: false)))
        checkout.choose(.credit)
        XCTAssertEqual(checkout.state, .choosingMethod(MethodSheet(Money(1_500), methods: [.pix], cardsOff: true, here: false)))
        checkout.choose(.pix)
        let shown = try await until(checkout) { if case .pixQR = $0 { true } else { $0.isFinal } }
        guard case let .pixQR(_, waiting, _, _) = shown else { return XCTFail("\(shown)") }
        XCTAssertFalse(shown.idle)

        // The app itself is stopped while the customer pays: this sale ends as any other, the next does not start.
        running.app = "ios/7 sandbox-reader/0.7"
        let pending = try await authed.intent(waiting)
        XCTAssertEqual(pending.status, "requires_action")
        let cancelled = try await authed.cancel(waiting)
        XCTAssertEqual(cancelled.status, "canceled")
        checkout.nextSale()
        for d in [5, 0, 0] { checkout.digit(d) }
        checkout.charge()
        checkout.choose(.pix)
        let refused = try await until(checkout, \.isFinal)
        XCTAssertEqual(refused, .declined(Money(500), message: Wording.updateSale))
        XCTAssertTrue(version.mustUpdate && refused.idle)
        await mustUpdate { _ = try await api.login(device: device, dpop: SoftwareP256Signer()) }

        // Updated, it sells by card again; a reader stopped later is refused at the card sale.
        running.app = "ios/101 sandbox-reader/1"
        let fresh = SoftwareP256Signer()
        let updated = api.authed(deviceKey: { try NostrKeys(secret: secret) }, dpop: fresh, session: try await api.login(device: device, dpop: fresh))
        XCTAssertFalse(version.mustUpdate || version.cardsOff)
        let cards = CheckoutController(api: { updated }, reader: { reader }, stan: stans, version: version)
        func sell() async throws -> CheckoutState {
            for d in [8, 0, 0] { cards.digit(d) }
            cards.charge()
            cards.choose(.credit)
            let ended = try await until(cards, \.isFinal)
            cards.nextSale()
            return ended
        }
        let approved = try await sell()
        guard case .approved = approved else { return XCTFail("\(approved)") }
        running.app = "ios/101 sandbox-reader/0.7"
        let off = try await sell()
        XCTAssertEqual(off, .declined(Money(800), message: Wording.cardsOffSale))
        XCTAssertEqual(cards.methods(), [.pix])
        for k in [root, device] { k.wipe() }
    }

    @MainActor
    func testEnrollLoginSellAndPayOut() async throws {
        guard let file = ProcessInfo.processInfo.environment["GOONERSPAY_SANDBOX"] else { throw XCTSkip("GOONERSPAY_SANDBOX not set") }
        let info = try GoonersPayAPI.decoder.decode(Info.self, from: Data(contentsOf: URL(fileURLWithPath: file)))

        // The partner creates the merchant and its enrollment code (the only steps the app does not do).
        func partner(_ path: String, _ body: String) async throws -> [String: Any] {
            var req = URLRequest(url: URL(string: info.apiUrl + path)!)
            req.httpMethod = "POST"
            req.httpBody = Data(body.utf8)
            req.setValue("Bearer \(info.apiKey)", forHTTPHeaderField: "Authorization")
            req.setValue(UUID().uuidString, forHTTPHeaderField: "Idempotency-Key")
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            let (data, resp) = try await URLSession.shared.data(for: req)
            XCTAssertEqual((resp as! HTTPURLResponse).statusCode, 201, String(decoding: data, as: UTF8.self))
            return try JSONSerialization.jsonObject(with: data) as! [String: Any]
        }
        let merchantID = try await partner("/v1/merchants", #"{"legal":{"document":{"type":"cnpj","number":"12345678000195"},"legal_name":"Padaria Swift Ltda","trade_name":"Padaria Swift","mcc":"5812","city":"Recife"},"settlement":{"default_speed":"instant"}}"#)["id"] as! String
        let code = try await partner("/v1/merchants/\(merchantID)/enrollment-codes", "")["code"] as! String

        // The phone: lookup, root key and device key, device list, enrollment, login.
        let api = GoonersPayAPI(baseURL: info.apiUrl)
        let enrollment = try await api.lookupEnrollment(code: code)
        XCTAssertEqual(enrollment.merchantId, merchantID)
        XCTAssertNil(enrollment.rootNpub)
        let root = NostrKeys.generate()
        let device = NostrKeys.generate()
        let dpop = SoftwareP256Signer()
        let now = Int64(Date().timeIntervalSince1970)
        let owner = DeviceList.Entry(pubkeyHex: device.publicKeyHex, platform: "ios", label: "Caixa 1")
        let list = try DeviceList.event(root: root, merchantID: merchantID, devices: [owner], createdAt: now)
        let bound = try await api.enroll(code: code, DeviceCreate(deviceNpub: device.npub, platform: "ios", model: "XCTest", attestation: ["type": "none"], authorizationEvent: list))
        XCTAssertNotNil(bound.terminalId)
        let secret = device.exportSecret()
        let journal = Journal(store: MemoryJournalStore(), devicePubkeyHex: device.publicKeyHex, merchantRootPubHex: root.publicKeyHex, appVersion: "test")
        try journal.append("session_start")
        let authed = api.authed(deviceKey: { try NostrKeys(secret: secret) }, dpop: dpop, session: try await api.login(device: device, dpop: dpop),
                                onKey: { _ = try? journal.signPending($0) })
        let merchant = try await authed.merchant()
        XCTAssertEqual(merchant.id, merchantID)

        // A card sale through the real checkout controller and the sandbox reader.
        let reader = SandboxCardReader(devKey: Data(hex: info.devCardKey)!, card: .mastercard)
        let stans = Counter() // one terminal, one counter: a STAN is used once a day
        let checkout = CheckoutController(api: { authed }, reader: { reader }, stan: stans, pixPoll: .milliseconds(200), journal: { journal })
        func settled() async throws -> CheckoutState {
            for _ in 0..<300 {
                if checkout.state.isFinal { return checkout.state }
                if case .pixQR = checkout.state { return checkout.state }
                try await Task.sleep(for: .milliseconds(100))
            }
            return checkout.state
        }
        for d in [1, 2, 9, 9, 0] { checkout.digit(d) }
        checkout.charge()
        checkout.card(.credit)
        let sale = try await settled()
        guard case let .approved(paid) = sale else { return XCTFail("\(sale)") }
        XCTAssertEqual(paid.amount, Money(12990))
        XCTAssertTrue(paid.method.contains("5555") || paid.method.contains("4444"), paid.method)
        XCTAssertTrue(paid.claimURL?.contains("#k=") ?? false)
        XCTAssertEqual(paid.returnsIn, .seconds(4)) // back to the keypad by itself (docs/06 §5)

        // Online PIN: the sandbox issuer asks for the PIN of amounts ending in 65. The customer
        // taps again and types it (the development format carries it in its blob); the issuer
        // checks it, and a wrong one is declined.
        let pinReader = SandboxCardReader(devKey: Data(hex: info.devCardKey)!, card: .elo)
        let pinSales = CheckoutController(api: { authed }, reader: { pinReader }, stan: stans, pixPoll: .milliseconds(200), journal: { journal })
        func sellWithPIN(_ digits: [Int]) async throws -> CheckoutState {
            for d in digits { pinSales.digit(d) }
            pinSales.charge()
            pinSales.card(.debit)
            var ended = pinSales.state
            for _ in 0..<300 where !ended.isFinal {
                try await Task.sleep(for: .milliseconds(100))
                ended = pinSales.state
            }
            pinSales.nextSale()
            return ended
        }
        let withPIN = try await sellWithPIN([2, 7, 0, 6, 5])
        guard case .approved = withPIN else { return XCTFail("\(withPIN)") }
        pinReader.testPIN = "4321"
        let wrongPIN = try await sellWithPIN([3, 1, 0, 6, 5])
        XCTAssertEqual(wrongPIN, .declined(Money(31_065), message: "Senha incorreta. Tente de novo."))

        // A reader that reads nothing (the customer took the card away): the cashier sees the
        // reader's sentence, and the app cancels the intent nothing was sent for.
        let unread = CheckoutController(api: { authed }, reader: { Unread() }, stan: Counter(), pixPoll: .milliseconds(200), journal: { journal })
        for d in [7, 0, 0] { unread.digit(d) }
        unread.charge()
        unread.card(.debit)
        var ended = unread.state
        for _ in 0..<100 where !ended.isFinal {
            try await Task.sleep(for: .milliseconds(100))
            ended = unread.state
        }
        guard case let .declined(_, message, _) = ended else { return XCTFail("\(ended)") }
        XCTAssertEqual(message, Unread.message)

        // The terminal's certificate (docs/05 §2.4): a CSR for a key of its own (the Secure
        // Enclave's on a phone, a software key here), signed by the platform's terminal CA. Card
        // sales over mutual TLS with it are the app's (URLSession with the keychain identity):
        // URLSession on Linux cannot present a client certificate, and the Android test covers them.
        let terminalKey = P256.Signing.PrivateKey()
        let ownTerminal = await authed.session.terminalId
        let terminalID = try XCTUnwrap(ownTerminal)
        let csr = try TerminalCertificate.csr(terminalID: terminalID, publicKey: terminalKey.publicKey) { try terminalKey.signature(for: $0).derRepresentation }
        let issued = try await authed.certifyTerminal(CertificateRequest(csr: csr))
        XCTAssertEqual(issued.terminalId, terminalID)
        XCTAssertEqual(issued.terminalUrl, info.terminalUrl)
        let certificates = TerminalCertificate.certificates(pem: try XCTUnwrap(issued.certificate))
        XCTAssertEqual(certificates.count, 1)
        XCTAssertEqual(sha256(certificates[0]).hex, issued.certificateSha256)
        XCTAssertNotNil(certificates[0].range(of: terminalKey.publicKey.derRepresentation)) // for this key

        // Pix: a dynamic QR whose amount the app checks before showing it.
        checkout.nextSale()
        for d in [2, 3, 9, 0] { checkout.digit(d) }
        checkout.charge()
        checkout.pix()
        let qr = try await settled()
        guard case let .pixQR(_, takenAway, brCode, _) = qr else { return XCTFail("\(qr)") }
        let decoded = try BrCode.decode(brCode)
        XCTAssertTrue(decoded.dynamic && decoded.url != nil && (decoded.amount == nil || decoded.amount == "23.90"))
        checkout.nextSale()
        for _ in 0..<100 where !checkout.openSales.list.isEmpty { try await Task.sleep(for: .milliseconds(100)) }
        let canceled = try await authed.intent(takenAway) // taken away, so canceled at the platform
        XCTAssertEqual(canceled.status, "canceled")

        // Crypto paid from a sanctioned wallet: held for compliance, neither approved nor declined.
        let crypto = CheckoutController(api: { authed }, reader: { reader }, stan: Counter(), pixPoll: .milliseconds(200), journal: { journal },
                                        cryptoOffer: { CryptoChoice(asset: "USDT", network: "tron") })
        for d in [4, 5, 0, 0] { crypto.digit(d) }
        crypto.charge()
        crypto.crypto()
        var charge: CryptoCharge?
        for _ in 0..<100 where charge == nil {
            if case let .cryptoQR(_, c, _) = crypto.state { charge = c } else { try await Task.sleep(for: .milliseconds(100)) }
        }
        let held = try await authed.simulateCryptoPayment(try XCTUnwrap(charge).intentID, from: "TSanctionedTestAddressForSandbox12")
        XCTAssertEqual(held.status, "processing")
        var reviewed = crypto.state
        for _ in 0..<100 {
            reviewed = crypto.state
            if reviewed.isFinal { break }
            try await Task.sleep(for: .milliseconds(100))
        }
        XCTAssertEqual(reviewed, .reviewing(Money(4500), message: CheckoutController.cryptoReview))
        crypto.nextSale()

        // Without the platform (docs/05 §2.5): the phone makes the Pix code itself, the customer pays it at
        // their bank, and the phone finds the sale once it can ask. Cash goes in the journal; one sale is undone.
        let told = await authed.pixCode(kept: nil)
        let shop = try XCTUnwrap(told)
        XCTAssertEqual(shop.merchantName, "Padaria Swift")
        struct NoSession: Error {}
        @MainActor final class Line { var up = false }
        let line = Line()
        let alone = CheckoutController(api: { if line.up { return authed } else { throw NoSession() } }, reader: { throw NoSession() }, stan: Counter(),
                                       pixPoll: .milliseconds(200), journal: { journal }, connected: { line.up }, pixCode: { shop })
        func sellAlone(_ centavos: Int64, _ method: PayMethod) {
            alone.set(Money(centavos))
            alone.charge()
            XCTAssertEqual(Set(alone.methods()), [.pix, .cash])
            alone.choose(method)
        }
        sellAlone(4_500, .pix)
        var ownCode: String?
        for _ in 0..<50 where ownCode == nil {
            if case let .staticQR(_, code, _) = alone.state { ownCode = code } else { try await Task.sleep(for: .milliseconds(100)) }
        }
        var atTheBank = URLRequest(url: URL(string: info.apiUrl + "/v1/sandbox/pix/payments")!)
        atTheBank.httpMethod = "POST"
        atTheBank.httpBody = try JSONSerialization.data(withJSONObject: ["br_code": try XCTUnwrap(ownCode)])
        for (k, v) in ["Authorization": "Bearer \(info.apiKey)", "Idempotency-Key": UUID().uuidString, "Content-Type": "application/json"] { atTheBank.setValue(v, forHTTPHeaderField: k) }
        let (paidBody, paidAnswer) = try await URLSession.shared.data(for: atTheBank)
        XCTAssertEqual((paidAnswer as! HTTPURLResponse).statusCode, 200, String(decoding: paidBody, as: UTF8.self))
        let brought = try GoonersPayAPI.decoder.decode(PaymentIntent.self, from: paidBody)
        alone.sawThePix()
        let before = try await authed.daySummary()
        sellAlone(1_250, .cash)
        alone.nextSale()
        sellAlone(9_900, .cash)
        alone.cancelSale()
        XCTAssertEqual(alone.state, .cancelled(Money(9_900), done: true, message: Wording.cashUndone, sale: nil))
        alone.nextSale()
        line.up = true
        alone.openSales.nudge()
        for _ in 0..<100 where alone.openSales.list.allSatisfy({ $0.end == nil }) { try await Task.sleep(for: .milliseconds(100)) }
        alone.see(try XCTUnwrap(alone.openSales.list.first))
        guard case let .approved(byCode) = alone.state else { return XCTFail("\(alone.state)") }
        XCTAssertEqual(byCode.intentID, brought.id)
        for _ in 0..<100 where alone.receipt == nil { try await Task.sleep(for: .milliseconds(100)) } // signed a moment later
        XCTAssertTrue(byCode.amount == Money(4_500) && alone.receipt?.contains("#k=") == true, "\(alone.state)")
        XCTAssertEqual(journal.cashNotCounted(from: before.date, to: before.date), CashTotal(sales: 1, gross: 1_250))

        // The journal: signed with the key unwrapped for login, uploaded in order, linked from the sale.
        try journal.signPending(device)
        let sent = journal.toUpload()
        let synced = try await authed.syncJournal(journal)
        XCTAssertEqual(synced?.status, "consistent")
        XCTAssertEqual(synced?.head?.seq, journal.lastSeq)
        XCTAssertEqual(synced?.accepted, sent.count)
        let state = try await authed.journalState()
        XCTAssertEqual(state.status, "consistent")
        let tap = try XCTUnwrap(sent.first { $0.content.contains("\"tap_started\"") })
        guard case let .object(fields) = try JSONDecoder().decode(JSONValue.self, from: Data(tap.content.utf8)),
              case let .string(saleID) = fields["payment_intent_id"] else { return XCTFail("tap_started without a payment") }
        var req = URLRequest(url: URL(string: info.apiUrl + "/v1/payment-intents/\(saleID)/journal")!)
        req.setValue("Bearer \(info.apiKey)", forHTTPHeaderField: "Authorization")
        let (body, _) = try await URLSession.shared.data(for: req)
        let evidence = try JSONSerialization.jsonObject(with: body) as! [String: Any]
        XCTAssertEqual((evidence["data"] as? [Any])?.count, 2) // tap_started and auth_result

        // The day at a glance counts the sale.
        let day = try await authed.daySummary()
        XCTAssertEqual(day.cash?.gross, (before.cash?.gross ?? 0) + 1_250) // the platform counts the cash now, and the phone adds nothing
        XCTAssertEqual(journal.cashNotCounted(from: before.date, to: before.date), CashTotal())
        alone.cancelSale() // a Pix by the phone's own code goes back as any other
        for _ in 0..<100 where !alone.state.isFinal { try await Task.sleep(for: .milliseconds(100)) }
        XCTAssertEqual(alone.state, .cancelled(Money(4_500), done: true, message: Wording.returnedPix, sale: nil))
        XCTAssertTrue(day.sales >= 1 && day.gross == day.hourly.reduce(0, +) && !day.recent.isEmpty)
        // The last 7 days by day, through a query string the DPoP proof leaves out (RFC 9449 §4.2).
        let ymd = DateFormatter()
        ymd.calendar = Calendar(identifier: .gregorian)
        ymd.locale = Locale(identifier: "en_US_POSIX")
        ymd.timeZone = TimeZone(identifier: "UTC")
        ymd.dateFormat = "yyyy-MM-dd"
        let weekStart = ymd.string(from: try XCTUnwrap(ymd.date(from: day.date)).addingTimeInterval(-6 * 86_400))
        let week = try await authed.periodSummary(from: weekStart, to: day.date)
        XCTAssertTrue(week.days == 7 && week.daily.count == 7 && week.daily.last?.date == day.date)
        XCTAssertTrue(week.gross >= day.gross && week.daily.reduce(0) { $0 + $1.gross } == week.gross && week.previous.to < week.from)

        // Balance and a payout to a Pix key.
        let balance = try await authed.balance()
        XCTAssertGreaterThan(balance.available, 0)
        let quote = try await authed.quote(amount: min(balance.available, 5_000), destination: PixDestination(keyType: "cnpj", key: "12345678000195"))
        let payout = try await authed.payout(quoteID: quote.id)
        XCTAssertEqual(payout.status, "paid")
        let again = try await authed.payoutNow(payout.id)
        XCTAssertEqual(again, payout)
        let entries = try await authed.entries(limit: 5)
        XCTAssertFalse(entries.data.isEmpty)

        // The balance goes out by itself, to a key somebody mistyped first, until somebody stops it (docs/02 §7.3).
        let none = try await authed.standingPayout()
        XCTAssertNil(none)
        func monthly(_ key: String) throws -> PayoutTerms {
            try PayoutTerms.typed(frequency: "monthly", weekday: 1, day: "31", hour: 18, minute: 0, keep: "10", keyType: "phone", key: key)
        }
        do {
            _ = try await authed.schedulePayouts(monthly("987654"))
            XCTFail("a key of six digits was taken")
        } catch let e as APIError {
            XCTAssertTrue(Wording.calm(status: e.status, detail: e.problem?.detail).hasPrefix("A chave Pix não confere"))
        }
        let standing = try await authed.schedulePayouts(monthly("(11) 98765-4321"))
        XCTAssertEqual(standing.terms, try monthly("+5511987654321"))
        XCTAssertTrue(standing.active && Wording.standingNext(standing, zone: TimeZone(identifier: "America/Sao_Paulo")!).hasSuffix(" às 18:00."))
        let listed = try await authed.standingPayout()
        XCTAssertEqual(listed, standing)
        let stopped = try await authed.stopStandingPayout(standing.id)
        let last = try await authed.standingPayout()
        XCTAssertTrue(!stopped.active && last == stopped)

        // Statements: the session sees only its own merchant's (today's closes after 01:00 tomorrow).
        let settlements = try await authed.settlements()
        XCTAssertTrue(settlements.data.allSatisfy { $0.merchantId == merchantID })

        // The last days on the phone (docs/03 §7.2): of today, as many sales and as much as the platform's summary has.
        let records = Records(store: MemoryRecords())
        try await records.sync(authed, keys: [])
        let (kept, days) = await (records.sales(day.date), records.days)
        XCTAssertTrue(kept.count == day.sales && kept.gross.centavos == day.gross, "\(kept.count) \(kept.gross), and \(day.sales) \(day.gross)")
        XCTAssertTrue(kept.shown.contains { $0.sold && $0.receipt?.claimUrl != nil })
        XCTAssertEqual(days.count, Records.span)

        // B3 from the owner's phone (docs/05 §2.9): the price, the questions, the order, and a sale of what it brought.
        let b3 = Investments()
        func refusal(_ call: () async throws -> Void) async -> String? {
            do { try await call() } catch { return (error as? APIError)?.problem?.code ?? "\(error)" }
            return nil
        }
        await b3.refresh(authed)
        XCTAssertTrue(b3.questions && b3.portfolio?.available == true)
        let unlisted = await refusal { try await b3.quote(authed, side: "buy", ticker: "XXXX3", quantity: "2") }
        XCTAssertEqual(unlisted, "unlisted_instrument")
        try await b3.quote(authed, side: "buy", ticker: " b3sa3", quantity: "2")
        let priced = try XCTUnwrap(b3.draft)
        XCTAssertTrue(!priced.quote.name.isEmpty && priced.estimate.total > priced.estimate.gross && priced.estimate.setAside ?? 0 > priced.estimate.total, "\(priced)")
        XCTAssertTrue(Wording.lastPrice(priced.quote).contains(" às "), priced.quote.at)
        let unasked = await refusal { try await b3.confirm(authed) {} }
        XCTAssertEqual(unasked, "investor_profile_missing")
        try await b3.answer(authed, SuitabilityAnswers(horizon: 2, tolerance: 1, experience: 1))
        XCTAssertEqual(b3.profile?.buys, true)
        try await b3.confirm(authed) {}
        let bought = try XCTUnwrap(b3.result)
        XCTAssertTrue(bought.status == "executed" && bought.total == priced.estimate.total && bought.side == "buy", "\(bought)")
        XCTAssertEqual(b3.portfolio?.positions.map { "\($0.quantity) \($0.ticker)" }, ["2 B3SA3"])
        try await b3.quote(authed, side: "sell", ticker: "B3SA3", quantity: "3")
        let tooMany = await refusal { try await b3.confirm(authed) {} }
        XCTAssertEqual(tooMany, "insufficient_funds")
        try await b3.quote(authed, side: "sell", ticker: "B3SA3F", quantity: "2")
        try await b3.confirm(authed) {}
        XCTAssertEqual(b3.result?.status, "executed")
        XCTAssertTrue(b3.portfolio?.positions.isEmpty == true && b3.portfolio?.orders.count == 2)

        // The owner's phone adds a cashier phone, then removes it: its session ends at once.
        let cashier = NostrKeys.generate()
        let cashierDpop = SoftwareP256Signer()
        let both = try DeviceList.event(root: root, merchantID: merchantID, devices: [owner, .init(pubkeyHex: cashier.publicKeyHex, platform: "android", label: "Caixa 2")], createdAt: now + 1)
        _ = try await authed.registerDevice(DeviceCreate(deviceNpub: cashier.npub, platform: "android", authorizationEvent: both))
        let cashierSecret = cashier.exportSecret()
        let cashierAuthed = api.authed(deviceKey: { try NostrKeys(secret: cashierSecret) }, dpop: cashierDpop,
                                       session: try await api.login(device: cashier, dpop: cashierDpop))
        let cashierTerminal = await cashierAuthed.session.terminalId
        let ownerTerminal = await authed.session.terminalId
        XCTAssertNotNil(cashierTerminal)
        XCTAssertNotEqual(cashierTerminal, ownerTerminal)
        let onlyOwner = try DeviceList.event(root: root, merchantID: merchantID, devices: [owner], createdAt: now + 2)
        _ = try await authed.registerDevice(DeviceCreate(deviceNpub: device.npub, platform: "ios", authorizationEvent: onlyOwner))
        do {
            _ = try await cashierAuthed.merchant()
            XCTFail("a removed device kept its session")
        } catch let e as APIError {
            XCTAssertEqual(e.status, 401)
        }
        for k in [root, device, cashier] { k.wipe() }
    }
}

private extension CheckoutController {
    /// The receipt's link on the screen of a sale.
    var receipt: String? { if case let .approved(s) = state { s.claimURL } else { nil } }
}
