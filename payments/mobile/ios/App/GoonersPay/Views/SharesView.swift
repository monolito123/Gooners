import GoonersPayKit
import SwiftUI

/// The order somebody is writing; a position's "Vender" fills it in.
struct OrderForm: Equatable {
    var side = "buy"
    var ticker = ""
    var quantity = ""

    var empty: Bool { [ticker, quantity].contains { $0.trimmingCharacters(in: .whitespaces).isEmpty } }
}

/// B3 (docs/05 §2.9): what the merchant holds and its orders. The owner's phone also buys and
/// sells: the questions first, then a price, then the owner's face, then what became of it.
struct SharesSections: View {
    @Binding var form: OrderForm
    let list: ScrollViewProxy
    @Environment(AppModel.self) private var model
    @State private var answers: [Int?] = [nil, nil, nil]

    /// The card's first row, for the list to scroll to.
    private static let top = "b3"

    var body: some View {
        let b3 = model.investments, today = Wording.today()
        let ordering = model.isOwner && b3.portfolio.map { $0.available != false } == true && (b3.questions || b3.profile != nil)
        Section("Investimentos B3") {
            if let words = b3.portfolio.flatMap({ Wording.shares($0, owner: model.isOwner) }) { Text(words).foregroundStyle(Theme.textSecondary) }
            if ordering {
                if let d = b3.draft {
                    priced(d, today)
                } else if let p = b3.profile, !b3.questions {
                    order(p)
                } else {
                    questions(b3.profile)
                }
                if let r = b3.result {
                    let words = Wording.orderDone(r, today: today)
                    Text(words).foregroundStyle(["executed", "settled"].contains(r.status) ? Theme.positive : Theme.textPrimary)
                        .onChange(of: words, initial: true) { _, words in AccessibilityNotification.Announcement(words).post() }
                }
            }
        }
        if let held = b3.portfolio?.positions, !held.isEmpty {
            Section("Carteira") {
                ForEach(held) { position($0, sellable: ordering && b3.draft == nil && !b3.questions) }
            }
        }
        // Orders under way, and for a few days those that were not executed.
        let orders = (b3.portfolio?.orders ?? []).filter { $0.status != "settled" && ($0.status != "failed" || Wording.upcoming($0.settlesOn, today: today)) }
        if !orders.isEmpty {
            Section("Ordens") {
                ForEach(orders) { Text(Wording.order($0, today: today)).font(.footnote).foregroundStyle(Theme.textSecondary) }
            }
        }
    }

    /// The three suitability questions, which come before any order (Resolução CVM 30).
    @ViewBuilder private func questions(_ profile: InvestorProfile?) -> some View {
        Text("Seu perfil de investidor").font(.headline).id(Self.top)
        Text("Três perguntas antes de investir, como manda a CVM. O perfil é da loja, e você pode mudar as respostas quando quiser.")
            .font(.footnote).foregroundStyle(Theme.textSecondary)
        ForEach(Array(Wording.suitability.enumerated()), id: \.offset) { n, question in
            Picker(question.words[0], selection: $answers[n]) {
                ForEach(0..<3, id: \.self) { Text(question.words[$0 + 1]).tag(Int?.some($0)) }
            }
            .pickerStyle(.inline)
        }
        Button("Salvar respostas") {
            guard let h = answers[0], let t = answers[1], let e = answers[2] else { return }
            model.answerSuitability(SuitabilityAnswers(horizon: h, tolerance: t, experience: e))
        }
        .buttonStyle(.primary)
        .disabled(model.busy || answers.contains(nil))
        if profile != nil { Button("Voltar") { model.reviewSuitability(false) }.quietAction() }
    }

    @ViewBuilder private func order(_ profile: InvestorProfile) -> some View {
        Text("Comprar ou vender na B3").font(.headline).id(Self.top)
        if profile.buys {
            Picker("Operação", selection: $form.side) {
                Text("Comprar").tag("buy")
                Text("Vender").tag("sell")
            }
            .pickerStyle(.segmented)
        } else {
            Text(Wording.conservative).font(.footnote).foregroundStyle(Theme.textSecondary)
        }
        TextField("Código (ex.: PETR4, BOVA11)", text: $form.ticker).textInputAutocapitalization(.characters).autocorrectionDisabled()
        TextField(profile.buys && form.side == "buy" ? "Quantas comprar" : "Quantas vender", text: $form.quantity).keyboardType(.numberPad)
        Button("Ver preço") { model.quoteShares(side: profile.buys ? form.side : "sell", ticker: form.ticker, quantity: form.quantity) }
            .buttonStyle(.primary)
            .disabled(model.busy || form.empty)
        Button("Seu perfil: \(profile.profile). Rever respostas") {
            answers = [profile.answers.horizon, profile.answers.tolerance, profile.answers.experience]
            model.reviewSuitability(true)
        }
        .quietAction()
    }

    /// What the order comes to, before anybody commits to it.
    @ViewBuilder private func priced(_ d: Investments.Draft, _ today: DateComponents) -> some View {
        let q = d.quote, e = d.estimate, verb = e.side == "buy" ? "Comprar" : "Vender"
        VStack(alignment: .leading) {
            Text("\(verb) \(e.quantity) \(q.ticker)").font(.headline)
            if q.name != q.ticker { Text(q.name).font(.footnote).foregroundStyle(Theme.textSecondary) }
        }
        .id(Self.top)
        LabeledContent("Preço", value: Wording.lastPrice(q))
        LabeledContent("Valor", value: Money(e.gross).format())
        LabeledContent("Taxas da B3", value: Money(e.fees).format())
        Text(Wording.orderCost(e, today: today)).bold()
        Text(Wording.orderTerms(q, e)).font(.footnote).foregroundStyle(Theme.textSecondary)
        if let words = Wording.standing(d.standing) {
            Text(words).bold().onChange(of: words, initial: true) { _, words in AccessibilityNotification.Announcement(words).post() }
        }
        if q.marketOpen {
            Button(d.standing == .unanswered ? "Confirmar de novo" : verb) { model.confirmOrder() }.buttonStyle(.primary).disabled(model.busy)
        }
        Button(q.marketOpen ? "Desistir" : "Voltar", role: .cancel) { model.dismissOrder() }
    }

    private func position(_ p: Position, sellable: Bool) -> some View {
        HStack {
            VStack(alignment: .leading) {
                Text("\(p.ticker) · \(p.quantity)").bold()
                Text(p.name ?? "").font(.footnote).foregroundStyle(Theme.textSecondary)
            }
            Spacer()
            VStack(alignment: .trailing) {
                Text(p.value.map { Money($0).format() } ?? "—").monospacedDigit()
                if let r = p.result {
                    Text((r >= 0 ? "+" : "") + Money(r).format()).font(.footnote).monospacedDigit()
                        .foregroundStyle(r >= 0 ? Theme.positive : Theme.critical)
                }
            }
            if sellable {
                Button("Vender") {
                    form = OrderForm(side: "sell", ticker: p.ticker, quantity: String(p.quantity))
                    withAnimation { list.scrollTo(Self.top, anchor: .top) }
                }
                .choice()
                .accessibilityLabel("Vender \(p.ticker)")
            }
        }
    }
}
