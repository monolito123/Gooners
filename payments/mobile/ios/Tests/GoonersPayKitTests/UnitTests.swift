import Foundation
import XCTest
@testable import GoonersPayKit

final class UnitTests: XCTestCase {
    func testParsesWhatPeopleType() {
        let ok: [String: Int64] = ["150": 15000, "150,5": 15050, "150,05": 15005, " 0,99 ": 99, "1.234,56": 123456, "1.234.567": 123456700]
        for (s, want) in ok { XCTAssertEqual(Money.parseReais(s)?.centavos, want, s) }
        for s in ["", ",50", "1,234", "12.34", "1.23,00", "abc", "-5", "1,2,3", "12345678901"] { XCTAssertNil(Money.parseReais(s), s) }
    }

    func testAmountInReais() {
        XCTAssertEqual(Money(12990).reais, Decimal(string: "129.9", locale: Locale(identifier: "en_US_POSIX")))
        XCTAssertEqual(Money(5).reais, Decimal(string: "0.05", locale: Locale(identifier: "en_US_POSIX")))
        XCTAssertEqual(Money(100_000_00).reais, Decimal(100_000))
    }

    func testKeypadEntry() {
        var m = Money.zero
        for d in [1, 2, 9, 9, 0] { m = m.typed(d) }
        XCTAssertEqual(m.centavos, 12990)
        XCTAssertEqual(m.backspace().centavos, 1299)
        XCTAssertEqual(Money(Money.maxKeypad).typed(9), Money(Money.maxKeypad))
    }

    func testDPoPProofVerifiesWithTheJWK() throws {
        let signer = SoftwareP256Signer()
        let proof = try DPoP.proof(signer: signer, method: "POST", url: "https://api.example/v1/payouts?x=1#f", accessToken: "sess_test_abc", now: 1_700_000_000)
        let parts = proof.split(separator: ".").map(String.init)
        XCTAssertEqual(parts.count, 3)
        let header = try JSONSerialization.jsonObject(with: Data(base64URL: parts[0])!) as! [String: Any]
        let claims = try JSONSerialization.jsonObject(with: Data(base64URL: parts[1])!) as! [String: Any]
        XCTAssertEqual(header["typ"] as? String, "dpop+jwt")
        XCTAssertEqual(claims["htu"] as? String, "https://api.example/v1/payouts")
        XCTAssertEqual(claims["ath"] as? String, sha256("sess_test_abc").base64URL)
        XCTAssertEqual((header["jwk"] as? [String: String])?["x"], signer.publicJWK.x)
        XCTAssertEqual(Data(base64URL: parts[2])?.count, 64)
    }

    func testEventJSONRoundTripsThroughTheAPIDecoder() throws {
        let k = NostrKeys.generate()
        let ev = try NostrEvent(createdAt: 1_700_000_000, kind: 1, tags: [["t", "a\"b\\c\n"]], content: "olá\u{01}").signed(by: k)
        XCTAssertTrue(ev.verify())
        XCTAssertEqual(try GoonersPayAPI.decoder.decode(NostrEvent.self, from: Data(ev.json().utf8)), ev)
        XCTAssertEqual(try GoonersPayAPI.decoder.decode(NostrEvent.self, from: GoonersPayAPI.encoder.encode(ev)), ev)
        // Plain coders keep NIP-01's field names too.
        let plain = String(decoding: try JSONEncoder().encode(ev), as: UTF8.self)
        XCTAssertTrue(plain.contains("\"created_at\":") && !plain.contains("createdAt"))
        XCTAssertEqual(try JSONDecoder().decode(NostrEvent.self, from: Data(plain.utf8)), ev)
        k.wipe()
        XCTAssertEqual(k.exportSecret(), Data(count: 32))
    }

    func testOutcomeMessages() {
        let r = TerminalResult(status: "approved", paymentIntentId: "pi_1", card: CardView(brand: "visa", last4: "1111"),
                               receipt: ReceiptView(claimQr: "https://r/#k=1"), settlement: SettlementView(mode: "instant", netAvailable: 950))
        XCTAssertEqual(CheckoutController.outcome(Money(1000), r),
                       .approved(Sale(amount: Money(1000), method: "Visa •••• 1111", claimURL: "https://r/#k=1", netAvailable: 950, instant: true)))
        XCTAssertEqual(CheckoutController.outcome(Money(1), TerminalResult(status: "pin_required", paymentIntentId: "pi")),
                       .declined(Money(1), message: CheckoutController.pinAgain))
    }

    /// ISO 9564 format 0 blocks; the platform's pkg/pinblock tests and the Android core use the same.
    func testPINBlocksInIsoFormat0() throws {
        XCTAssertEqual(try PINBlock.format0(pin: "1234", pan: "4012345678909").hex.uppercased(), "041274EDCBA9876F") // ANSI X9.24-1 Annex A
        XCTAssertEqual(try PINBlock.format0(pin: "1234", pan: "4111111111111111").hex.uppercased(), "041225EEEEEEEEEE")
        XCTAssertEqual(try PINBlock.format0(pin: "92389", pan: "5555555555554444").hex.uppercased(), "05926DCAAAAAABBB")
        XCTAssertEqual(try PINBlock.format0(pin: "123456789012", pan: "400000000004").hex.uppercased(), "0C123056789012FF")
        for (pin, pan) in [("123", "4111111111111111"), ("1234567890123", "4111111111111111"), ("12a4", "4111111111111111"),
                           ("1234", "41111111111"), ("1234", "41111111111111111111"), ("1234", "4111-1111-1111")] {
            XCTAssertThrowsError(try PINBlock.format0(pin: pin, pan: pan), "\(pin) \(pan)")
        }
    }

    /// Asked for the PIN, the sandbox reader puts the typed PIN in its development blob, as a clear
    /// format 0 block the platform encrypts under the network's key.
    func testTheSandboxReaderPutsThePINInItsBlob() async throws {
        let key = Data(count: 32)
        let reader = SandboxCardReader(devKey: key, card: .elo)
        let plain = try await reader.read(amount: Money(25_065), application: .debit)
        XCTAssertNil(try DevFormat.decrypt(key: key, ksn: plain.ksn, blob: plain.ciphertext).pinBlock)
        reader.testPIN = "4321"
        let typed = try await reader.read(amount: Money(25_065), application: .debit, pin: true)
        XCTAssertNil(typed.pin) // the development format carries it inside
        let card = try DevFormat.decrypt(key: key, ksn: typed.ksn, blob: typed.ciphertext)
        XCTAssertEqual(card.pinBlock, try PINBlock.format0(pin: "4321", pan: reader.pan(of: .elo)).hex.uppercased())
        XCTAssertEqual(reader.testPIN, "4321")
        XCTAssertEqual(SandboxCardReader(devKey: key).testPIN, PINBlock.testPIN)
    }

    /// Spoken amounts (docs/06 §4); the Android core is held to the same table.
    func testSpokenAmounts() {
        let table: [Int64: String] = [
            12990: "cento e vinte e nove reais e noventa centavos", 100: "um real", 1: "um centavo", 0: "zero real",
            10000: "cem reais", 10100: "cento e um reais", 99: "noventa e nove centavos", 2000: "vinte reais",
            100000: "mil reais", 110000: "mil e cem reais", 102000: "mil e vinte reais", 123456: "mil duzentos e trinta e quatro reais e cinquenta e seis centavos",
            200000000: "dois milhões de reais", 100000000: "um milhão de reais", 250000000: "dois milhões e quinhentos mil reais",
            99999999: "novecentos e noventa e nove mil novecentos e noventa e nove reais e noventa e nove centavos", 1400: "catorze reais",
            -500: "menos cinco reais",
        ]
        for (c, want) in table { XCTAssertEqual(Money(c).spoken(), want, "\(c)") }
    }

    func testWording() {
        let today = DateComponents(year: 2026, month: 10, day: 31)
        XCTAssertEqual(Wording.day("2026-10-31", today: today), "hoje")
        XCTAssertEqual(Wording.day("2026-11-01", today: today), "amanhã")
        XCTAssertEqual(Wording.day("2026-10-30T10:00:00Z", today: today), "ontem")
        XCTAssertEqual(Wording.day("2026-11-28", today: today), "28/11")
        XCTAssertEqual(Wording.day("2027-01-04", today: today), "04/01/2027")
        XCTAssertEqual(Wording.entry("investment_buy"), "Compra na B3")
        XCTAssertEqual(Wording.entry("something_new"), "something new")
        XCTAssertNil(Wording.saleNote(reserve: 0, limited: false))
        XCTAssertEqual(Wording.saleNote(reserve: 1200, limited: false)?.replacingOccurrences(of: "\u{a0}", with: " "),
                       "Mais R$ 12,00 na reserva de garantia. Em Dinheiro você vê quando ela volta.")
        XCTAssertTrue(Wording.saleNote(reserve: 1200, limited: true)!.contains("sem tarifa de antecipação"))
        XCTAssertTrue(Wording.calm(status: 422, detail: "insufficient funds: available 0 plus the 5000 that can be advanced within the merchant's limit is less than 9000")
            .contains("antecipado agora"))
        XCTAssertTrue(Wording.calm(status: 422, detail: "insufficient funds: the wallet holds less than 10").hasPrefix("Saldo insuficiente."))
        XCTAssertEqual(Wording.calm(status: 422, detail: "invalid request: the amount is too small to convert: the exchange trades at least 0.00001 BTC and R$ 10.00"),
                       "Quantia pequena demais. Nada foi cobrado. O mínimo na corretora é 0,00001 BTC e R$ 10,00.")
        // What became of a conversion, of an order at B3 and of a payout.
        var x = Conversion(id: "cv_1", side: "buy", asset: "BTC", amount: "0.00143", brlUnits: 50_000, fee: 500, total: 50_500, price: "350000", status: "executed", expiresAt: "")
        XCTAssertEqual(Wording.conversion(x), "Comprado: 0,00143 BTC.")
        (x.side, x.partial) = ("sell", true)
        XCTAssertEqual(Wording.conversion(x), "Vendido: 0,00143 BTC. Só esta parte foi negociada; o resto voltou para o saldo.")
        x.status = "processing"
        XCTAssertTrue(Wording.conversion(x).hasPrefix("Em processamento") && Wording.conversion(x).hasSuffix("Não peça de novo."))
        x.status = "failed"
        XCTAssertEqual(Wording.conversion(x), "A conversão não foi feita. A quantia voltou para o saldo.")
        var o = InvestmentOrder(id: "inv_1", ticker: "PETR4", side: "buy", quantity: 130, total: 5_000, status: "executed", settlesOn: "2026-11-01")
        XCTAssertEqual(Wording.order(o, today: today), "Compra de 130 PETR4: liquida amanhã")
        (o.side, o.status) = ("sell", "processing")
        XCTAssertEqual(Wording.order(o, today: today), "Venda de 130 PETR4: em processamento")
        o.status = "failed"
        XCTAssertEqual(Wording.order(o, today: today), "Venda de 130 PETR4: não executada")
        // Without the platform.
        func plain(_ s: String) -> String { s.replacingOccurrences(of: "\u{a0}", with: " ") }
        XCTAssertEqual(Wording.offline(pix: true), "Sem resposta da goonersPAY. O cartão precisa da internet; Pix e dinheiro continuam.")
        XCTAssertEqual(Wording.offline(pix: false), "Sem resposta da goonersPAY. Cartão e Pix precisam da internet; dinheiro continua.")
        XCTAssertEqual(plain(Wording.otherAmount(asked: Money(4_500))), "O cliente pagou um valor diferente do pedido, que era R$ 45,00.")
        XCTAssertEqual(Wording.unpair(owner: false, unsent: CashTotal()), "As chaves deste aparelho serão apagadas.")
        XCTAssertEqual(plain(Wording.unpair(owner: true, unsent: CashTotal(sales: 2, gross: 4_250))),
                       "As chaves deste aparelho serão apagadas. Sem a chave raiz anotada, você não poderá autorizar novos aparelhos. "
                           + "Vendas em dinheiro que a goonersPAY ainda não recebeu se perdem: R$ 42,50. Para guardá-las, conecte antes.")
        XCTAssertEqual(Wording.isoDay(Date(timeIntervalSince1970: 1_793_329_199)), "2026-10-29") // a second before midnight in Brasília
        XCTAssertTrue(Wording.upcoming("2026-10-31", today: today) && !Wording.upcoming("2026-10-30", today: today) && !Wording.upcoming(nil, today: today))
        var p = Payout(id: "po_1", status: "paid", amount: 150_00)
        func said() -> String { Wording.payout(p).replacingOccurrences(of: "\u{a0}", with: " ") }
        XCTAssertEqual(said(), "Saque de R$ 150,00 enviado.")
        p.status = "processing"
        XCTAssertTrue(said().hasPrefix("Saque de R$ 150,00 em andamento") && said().hasSuffix("Não peça de novo."))
        p.status = "failed"
        XCTAssertEqual(said(), "O saque de R$ 150,00 não foi feito. O valor voltou para o saldo.")
        p.failureDetail = "Conta de destino encerrada"
        XCTAssertEqual(said(), "O saque de R$ 150,00 não foi feito. O valor voltou para o saldo. O banco disse: Conta de destino encerrada.")
        XCTAssertEqual(Wording.calm(status: 0, detail: nil), "Sem resposta da goonersPAY. Confira a internet e tente de novo: o mesmo pedido não é feito duas vezes.")
        XCTAssertTrue(Wording.calm(status: 503, detail: "x").contains("não é feito duas vezes"))
        XCTAssertTrue(Wording.calm(status: 409, detail: "conflict: quote not found or already used").hasPrefix("Este pedido já foi feito."))
        XCTAssertTrue(Wording.calm(status: 409, detail: "A request with this key is still in progress").hasPrefix("Este pedido ainda está em andamento."))
        XCTAssertEqual(Wording.calm(status: 409, detail: "payouts are frozen until 2026-12-23T12:15:00Z: the merchant's root key changed", zone: TimeZone(identifier: "America/Sao_Paulo")!),
                       "Os saques voltam em 23/12 às 09:15. A chave da loja foi trocada, e o dinheiro espera um dia por segurança. As vendas continuam.")
        XCTAssertTrue(Wording.calm(status: 409, detail: "payouts are frozen while the merchant's root key is replaced").hasPrefix("Os saques estão parados"))
        XCTAssertTrue(Wording.calm(status: 409, detail: "conflict: the merchant's root key is being replaced; phones enroll with the code operations give out").contains("o suporte entrega ao dono"))
    }

    /// The tones of docs/06 §7: two rising notes, one low note, a click; soft edges, no clipping.
    func testTones() {
        let rate = 8_000.0
        func crossings(_ s: ArraySlice<Float>) -> Int { zip(s, s.dropFirst()).filter { ($0 < 0) != ($1 < 0) }.count }
        let approved = Tone.approved.samples(sampleRate: rate)
        XCTAssertEqual(approved.count, Int(0.12 * rate) + Int(0.03 * rate) + Int(0.16 * rate))
        let first = approved[0..<Int(0.12 * rate)], second = approved[Int(0.15 * rate)...]
        // Zero crossings per second are twice the frequency: about 1047 Hz, then 1568 Hz.
        XCTAssertEqual(Double(crossings(first)) / 0.12 / 2, 1_046.5, accuracy: 60)
        XCTAssertEqual(Double(crossings(second)) / 0.16 / 2, 1_568, accuracy: 60)
        let declined = Tone.declined.samples(sampleRate: rate)
        XCTAssertEqual(Double(crossings(declined[...])) / 0.35 / 2, 220, accuracy: 20)
        for t in Tone.allCases {
            let s = t.samples(sampleRate: rate)
            XCTAssertLessThanOrEqual(s.map(abs).max() ?? 1, 0.5, "\(t) clips")
            XCTAssertLessThan(abs(s.first!) + abs(s.last!), 0.01, "\(t) clicks at its edges")
        }
    }

    /// The method sheet puts the last method first; a long press repeats it (docs/06 §5).
    @MainActor
    func testTheLastMethodComesFirst() {
        struct Fixed: StanSource { func next() -> String { "000001" } }
        let memory = InMemoryMethods()
        final class Offer { var choice: CryptoChoice? }
        let offer = Offer()
        let c = CheckoutController(api: { throw APIError(status: 0, problem: nil) }, reader: { throw APIError(status: 0, problem: nil) },
                                   stan: Fixed(), memory: memory, cryptoOffer: { offer.choice })
        XCTAssertEqual(c.methods(), [.credit, .debit, .pix])
        XCTAssertEqual(c.state, .entering(.zero, repeat: nil))
        for d in [5, 0, 0] { c.digit(d) }
        c.charge()
        c.choose(.pix)
        XCTAssertEqual(memory.last, .pix)
        c.nextSale()
        XCTAssertEqual(c.state, .entering(.zero, repeat: .pix))
        XCTAssertEqual(c.methods(), [.pix, .credit, .debit])
        memory.last = .crypto
        XCTAssertEqual(c.methods(), [.credit, .debit, .pix]) // crypto only where the merchant takes it
        offer.choice = CryptoChoice()
        XCTAssertEqual(c.methods(), [.crypto, .credit, .debit, .pix])
        c.nextSale()
        c.set(Money(5_000))
        XCTAssertEqual(c.state.amount, Money(5_000))
    }
}

extension CardView {
    init(brand: String, last4: String) { self.init(brand: brand, last4: last4, funding: nil) }
}

extension ReceiptView {
    init(claimQr: String) { self.init(nostrEventId: nil, claimQr: claimQr, claimUrl: nil) }
}

extension SettlementView {
    init(mode: String, netAvailable: Int64) { self.init(mode: mode, merchantDiscount: nil, advanceFee: nil, netAvailable: netAvailable, settlesOn: nil, held: nil, reserve: nil, limited: nil) }
}


extension TerminalResult {
    init(status: String, paymentIntentId: String, card: CardView? = nil, receipt: ReceiptView? = nil, settlement: SettlementView? = nil) {
        self.init(status: status, paymentIntentId: paymentIntentId, responseCode: nil, authorizationCode: nil, declineCode: nil,
                  customerMessage: nil, card: card, receipt: receipt, settlement: settlement)
    }
}

/// The owner's new phone: the written root key, and the phones that stay (docs/03 §4.4).
final class OwnerPhoneTests: XCTestCase {
    func testAMistypedKeyIsRefusedBeforeItSignsAnything() throws {
        let root = NostrKeys.generate()
        let nsec = root.nsec()
        XCTAssertEqual(try WrittenRootKey.read("  \(nsec.uppercased())\n", rootNpub: root.npub).publicKeyHex, root.publicKeyHex)
        let last = nsec.last == "q" ? "p" : "q"
        for bad in ["", "nsec1", String(nsec.dropLast()) + last, String(nsec.dropLast()), root.npub] {
            XCTAssertThrowsError(try WrittenRootKey.read(bad, rootNpub: root.npub), bad) { XCTAssertEqual($0 as? OwnerPhoneError, .unreadableKey) }
        }
        XCTAssertThrowsError(try WrittenRootKey.read(NostrKeys.generate().nsec(), rootNpub: root.npub)) { XCTAssertEqual($0 as? OwnerPhoneError, .anotherMerchantsKey) }
    }

    func testTheFirstListIsThisPhoneAndTheOnesThatStay() throws {
        func e(_ i: Int) -> DeviceList.Entry { DeviceList.Entry(pubkeyHex: String(repeating: "0", count: 62) + String(format: "%02x", i), platform: "ios", label: "\(i)") }
        XCTAssertEqual(try DeviceList.first(own: e(1), stay: [e(2), e(1)]), [e(1), e(2)])
        XCTAssertEqual(try DeviceList.first(own: e(0), stay: (1...19).map(e)).count, 20)
        XCTAssertThrowsError(try DeviceList.first(own: e(0), stay: (1...20).map(e))) { XCTAssertEqual($0 as? OwnerPhoneError, .tooManyPhones) }
    }
}
