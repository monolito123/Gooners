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
        XCTAssertEqual(Wording.owes(137_000).replacingOccurrences(of: "\u{a0}", with: " "),
                       "A loja deve R$ 1.370,00: uma contestação ou um Pix devolvido foi maior que o saldo. As próximas vendas pagam isso primeiro.")
        XCTAssertEqual(Wording.calm(status: 422, detail: "insufficient funds: the merchant owes 137000, which its next credits pay first"), "Nada saiu. " + Wording.owes(137_000))
        XCTAssertTrue(Wording.calm(status: 409, detail: "conflict: the balance changed, and what the quote counted on is no longer there; request a new quote").hasSuffix("peça outra."))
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
        orders(o, today)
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

    /// The console's cases (tools/check.mjs).
    func testUnitsAreNeverGuessed() {
        for (typed, units) in ["0,5": "0.5", "1.234,56": "1234.56", "0.001": "0.001", "1.5": "1.5", "100.00": "100.00", "1.000.000": "1000000", " 7 ": "7"] {
            XCTAssertEqual(Money.parseUnits(typed), units, typed)
        }
        for typed in ["1.000", "12.345", "", "-1", "1,2,3", "abc"] { XCTAssertNil(Money.parseUnits(typed), typed) }
    }

    /// An order at B3: what it costs before, and what became of it after.
    private func orders(_ failed: InvestmentOrder, _ today: DateComponents) {
        func plain(_ s: String) -> String { s.replacingOccurrences(of: "\u{a0}", with: " ") }
        func o(_ side: String = "buy", _ status: String = "executed", _ change: (inout InvestmentOrder) -> Void = { _ in }) -> String {
            var x = failed
            (x.side, x.status) = (side, status)
            change(&x)
            return plain(Wording.orderDone(x, today: today))
        }
        let now = ISO8601DateFormatter().date(from: "2026-10-31T18:00:00Z")!
        let brt = TimeZone(identifier: "America/Sao_Paulo")!
        var part = failed
        (part.side, part.status, part.quantity, part.partial) = ("buy", "executed", 30, true)
        XCTAssertEqual(Wording.order(part, today: today), "Compra de 30 PETR4: liquida amanhã (só uma parte)")
        XCTAssertEqual(o(), "Comprado: 130 PETR4 por R$ 50,00.")
        XCTAssertEqual(o("sell"), "Vendido: 130 PETR4. O dinheiro, R$ 50,00, entra na conta amanhã.")
        XCTAssertEqual(o("sell", "settled"), "Vendido: 130 PETR4. O dinheiro, R$ 50,00, já está na conta.")
        XCTAssertEqual(o("sell") { ($0.quantity, $0.partial, $0.settlesOn) = (100, true, "2026-11-04") },
                       "Vendido: 100 PETR4. O dinheiro, R$ 50,00, entra na conta em 04/11. Só esta parte foi negociada; o resto continua na carteira.")
        XCTAssertTrue(o("buy", "processing").contains("O valor fica reservado") && o("buy", "processing").hasSuffix("Não peça de novo."))
        XCTAssertTrue(o("sell", "processing").contains("As ações ficam reservadas"))
        XCTAssertEqual(o("buy", "failed") { $0.failureReason = "refused" }, "A compra não foi feita. A corretora não aceitou o pedido. O valor voltou para o saldo.")
        XCTAssertEqual(o("sell", "failed"), "A venda não foi feita. As ações continuam na carteira.")

        let e = OrderEstimate(side: "buy", quantity: 150, gross: 577_500, fees: 174, total: 577_674, setAside: 589_224, settlesOn: "2026-11-04")
        var q = InstrumentQuote(ticker: "PETR4", name: "PETROBRAS PN", last: "38.50", at: "2026-10-31T17:32:00Z", marketOpen: true, estimate: e)
        func price() -> String { plain(Wording.lastPrice(q, now: now, zone: brt)) }
        XCTAssertEqual(price(), "R$ 38,50 (hoje às 14:32)")
        (q.last, q.at) = ("1234", "2026-10-30T20:00:00Z")
        XCTAssertEqual(price(), "R$ 1.234,00 (ontem às 17:00)")
        (q.last, q.at) = ("0.1235", "")
        XCTAssertEqual(price(), "R$ 0,1235")
        XCTAssertEqual(plain(Wording.sharePrice("38.5050")), "R$ 38,505")
        XCTAssertEqual(Wording.sharePrice("?"), "?")
        var sale = e
        (sale.side, sale.total, sale.setAside) = ("sell", 577_326, nil)
        XCTAssertEqual(plain(Wording.orderCost(e, today: today)), "Sai da conta: cerca de R$ 5.776,74")
        XCTAssertEqual(plain(Wording.orderCost(sale, today: today)), "Entra na conta: cerca de R$ 5.773,26, em 04/11")
        XCTAssertTrue(plain(Wording.orderTerms(q, e, now: now, zone: brt)).contains("R$ 5.892,24 ficam reservados"))
        XCTAssertEqual(Wording.orderTerms(q, sale, now: now, zone: brt), "A ordem é feita pelo preço do momento.")
        (q.marketOpen, q.opensAt) = (false, "2026-11-03T13:00:00Z")
        XCTAssertEqual(Wording.orderTerms(q, e, now: now, zone: brt), "A B3 está fechada. Ela abre em 03/11 às 10:00.")

        func calm(_ status: Int, _ detail: String, _ code: String) -> String { Wording.calm(status: status, detail: detail, zone: brt, code: code, now: now) }
        XCTAssertEqual(calm(409, "B3 is closed: it opens at 2026-11-01T13:00:00Z", "market_closed"), "A B3 está fechada. Nada foi pedido. Ela abre amanhã às 10:00.")
        XCTAssertEqual(calm(409, "B3 is closed", "market_closed"), "A B3 está fechada. Nada foi pedido. Tente no próximo pregão.")
        XCTAssertEqual(calm(422, "not listed at B3: XXXX3", "unlisted_instrument"), Wording.notATicker)
        XCTAssertTrue(calm(404, "no investor profile", "investor_profile_missing").hasPrefix("Falta o perfil de investidor."))
        XCTAssertTrue(calm(409, "the investor profile does not fit", "investor_profile_unsuitable").hasPrefix("Seu perfil é conservador"))
        XCTAssertTrue(calm(503, "no broker is configured", "not_configured").hasSuffix("Nada foi feito."))
        XCTAssertEqual(calm(422, "insufficient funds: 100 PETR4 held, 151 to sell", "insufficient_funds"), "Você não tem tantas na carteira. Nada foi vendido.")
        var held = Portfolio(positions: [], orders: [])
        XCTAssertEqual(Wording.shares(held, owner: true)?.hasPrefix("Sem ações"), true)
        held.positions = [Position(ticker: "PETR4", quantity: 1, cost: 1)]
        XCTAssertNil(Wording.shares(held, owner: true))
        XCTAssertEqual(Wording.shares(held, owner: false)?.hasSuffix("é no celular do dono."), true)
        held.available = false
        XCTAssertEqual(Wording.shares(held, owner: true), "A goonersPAY ainda não oferece a B3 na sua loja.")
        XCTAssertEqual(Wording.suitability.map(\.name), ["horizon", "tolerance", "experience"])
        XCTAssertTrue(Wording.suitability.allSatisfy { $0.words.count == 4 })
    }

    /// The tones of docs/06 §7: a terminal's success tone, two rising notes, one low note, one note twice; soft edges, no clipping.
    func testTones() {
        let rate = 8_000.0
        func crossings(_ s: ArraySlice<Float>) -> Int { zip(s, s.dropFirst()).filter { ($0 < 0) != ($1 < 0) }.count }
        let approved = Tone.approved.samples(sampleRate: rate)
        XCTAssertEqual(approved.count, Int(0.12 * rate) + Int(0.03 * rate) + Int(0.16 * rate))
        let first = approved[0..<Int(0.12 * rate)], second = approved[Int(0.15 * rate)...]
        // Zero crossings per second are twice the frequency: about 1047 Hz, then 1568 Hz.
        XCTAssertEqual(Double(crossings(first)) / 0.12 / 2, 1_046.5, accuracy: 60)
        XCTAssertEqual(Double(crossings(second)) / 0.16 / 2, 1_568, accuracy: 60)
        let read = Tone.cardRead.samples(sampleRate: rate)
        XCTAssertEqual(read.count, Int(rate / 2))
        XCTAssertEqual(Double(crossings(read[...])) / 0.5 / 2, 1_500, accuracy: 20)
        let declined = Tone.declined.samples(sampleRate: rate)
        XCTAssertEqual(Double(crossings(declined[...])) / 0.35 / 2, 220, accuracy: 20)
        let asked = Tone.asked.samples(sampleRate: rate), note = Int(0.12 * rate), again = Int(0.2 * rate)
        XCTAssertEqual(asked.count, Int(0.32 * rate))
        XCTAssertEqual(Double(crossings(asked[..<note])) / 0.12 / 2, 659.3, accuracy: 60)
        XCTAssertTrue(asked[note..<again].allSatisfy { $0 == 0 })
        XCTAssertEqual(Array(asked[..<note]), Array(asked[again...]))
        for t in Tone.allCases {
            let s = t.samples(sampleRate: rate)
            XCTAssertLessThanOrEqual(s.map(abs).max() ?? 1, 0.5, "\(t) clips")
            XCTAssertGreaterThan(s.map(abs).max() ?? 0, 0.2, "\(t) cannot be heard")
            XCTAssertLessThan(abs(s.first!) + abs(s.last!), 0.01, "\(t) clicks at its edges")
        }
    }

    func testTheLightsAreEveryTerminals() {
        XCTAssertEqual(CardLights.lit(sinceRead: nil), 1)
        XCTAssertEqual([0, 0.062, 0.063, 0.125, 0.188, 0.25, 0.999, 1, 60].map { CardLights.lit(sinceRead: $0) }, [1, 1, 2, 3, 4, 4, 4, 0, 0])
    }

    /// The app gives its test reader a customer who takes a moment, so that the waiting screen can be seen.
    func testATestReaderCanTakeItsTime() async throws {
        let reader = SandboxCardReader(devKey: Data(count: 32), tapAfter: .milliseconds(80))
        let start = ContinuousClock.now
        _ = try await reader.read(amount: Money(100), application: .credit, pin: false)
        XCTAssertGreaterThanOrEqual(ContinuousClock.now - start, .milliseconds(80))
        let left = Task { try await reader.read(amount: Money(100), application: .credit, pin: false) }
        left.cancel() // the cashier went back
        do {
            _ = try await left.value
            XCTFail("a card was read after the cashier had left")
        } catch {}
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
