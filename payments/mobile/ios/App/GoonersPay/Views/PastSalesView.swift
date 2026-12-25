import GoonersPayKit
import SwiftUI

// The sales and statements the phone keeps (docs/03 §7.2): they open without a connection, and say from when they are.

/// A day's sales, the newest first, and the way to the days beside it.
struct DaySalesView: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        if let p = model.day { list(p) }
    }

    private func list(_ p: DayPage) -> some View {
        let today = Wording.today(), last = Wording.isoDay()
        let missing = p.day?.unlisted ?? [:], shown = p.sales.shown
        return List {
            Section {
                Text(Wording.sold(p.sales.count, p.sales.gross)).font(.title3.weight(.semibold)).monospacedDigit()
                if !p.sales.returned.isZero { Text("Devolvido a clientes: \(p.sales.returned.format())") }
                if !missing.isEmpty { Text(Wording.unlisted(Array(missing.values), today: today)).foregroundStyle(Theme.critical) }
                if !p.fresh && !model.busy {
                    Text(Wording.kept(p.day, zone: brasilia)).font(.footnote).foregroundStyle(Theme.textSecondary)
                    Button("Atualizar") { model.openDay(p.date, ask: true) }.choice()
                }
                HStack {
                    Button("‹ Dia anterior") { model.openDay(Records.day(p.date, plus: -1)) }.choice().disabled(p.date <= Records.day(last, plus: 1 - Records.span))
                    Spacer()
                    Button("Dia seguinte ›") { model.openDay(Records.day(p.date, plus: 1)) }.choice().disabled(p.date >= last)
                }
            }
            Section {
                ForEach(shown) { s in
                    NavigationLink { SaleView(sale: s, missing: missing[s.id] != nil).sunlitBars() } label: { row(s, missing: missing[s.id] != nil) }
                }
                if shown.isEmpty && !model.busy { Text("Nenhuma venda aqui.") }
            } footer: {
                Text(Wording.cashApart(p.cash.count, Money(p.cash.reduce(0) { $0 + $1.amount.centavos })))
            }
        }
        .navigationTitle("Vendas de \(Wording.day(p.date, today: today))")
    }

    private func row(_ s: PaymentIntent, missing: Bool) -> some View {
        HStack(spacing: Space.md) {
            Text(timeOfDay(iso: s.createdAt) ?? "").font(.subheadline).monospacedDigit()
            VStack(alignment: .leading, spacing: 2) {
                Text(Wording.paidBy(s)).font(.subheadline)
                if let what = s.description { Text(what).font(.caption).foregroundStyle(Theme.textSecondary) }
                if missing { Text(Wording.unlisted).font(.caption).foregroundStyle(Theme.critical) }
            }
            Spacer()
            VStack(alignment: .trailing, spacing: 2) {
                Text(Money(s.amount).format()).monospacedDigit()
                StatusChip(status: s.status)
            }
        }
        .accessibilityElement(children: .combine)
    }
}

/// One sale: what became of it, and its receipt again for a customer who comes back.
private struct SaleView: View {
    let sale: PaymentIntent
    let missing: Bool

    var body: some View {
        List {
            Section {
                StatusChip(status: sale.status)
                if missing { Text(Wording.unlisted).foregroundStyle(Theme.critical) }
                Text(Wording.paidBy(sale))
                if let what = sale.description { Text(what) }
                if let at = sale.createdAt.flatMap({ Wording.moment($0, now: Date(), zone: brasilia) }) { Text(at).foregroundStyle(Theme.textSecondary) }
                if let back = sale.amountRefunded, back > 0 { Text("Devolvido ao cliente: \(Money(back).format())") }
                if sale.status == "failed", let why = sale.latestAttempt?.customerMessage { Text(why) }
            }
            if let url = sale.receipt?.claimUrl {
                Section {
                    QRCodeView(text: url, label: "QR Code do recibo").frame(maxWidth: .infinity)
                } footer: {
                    Text("Recibo para o cliente: ele aponta a câmera para o código.")
                }
            }
            Section("Número da venda, para o suporte") {
                Text(sale.id).font(.system(.footnote, design: .monospaced)).textSelection(.enabled)
            }
        }
        .navigationTitle(Money(sale.amount).format())
    }
}

/// What the phone found wrong in the statements, right under the balance.
struct RecordWarnings: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        let failed = model.recorded.filter { $0.statement?.ok == false }.map(\.date)
        let missing = model.recorded.filter { !$0.unlisted.isEmpty }
        if !failed.isEmpty || !missing.isEmpty {
            let today = Wording.today()
            Section {
                WordChip(label: "Confira", tone: .alert)
                if !failed.isEmpty { Text(Wording.failedStatements(failed, today: today)) }
                if let first = missing.last {
                    Text(Wording.unlisted(missing.flatMap(\.unlisted.values), today: today))
                    Button("Ver essas vendas") { model.openDay(first.date) }
                }
            }
        }
    }
}

/// The way to the sales of today and of the days before.
struct PastSalesSection: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        Section {
            Button("Ver vendas de hoje") { model.openDay(Wording.isoDay()) }
        } header: {
            Text("Vendas por dia")
        } footer: {
            Text(Wording.recordsAbout)
        }
    }
}

/// The daily statements that are here, the newest first.
struct StatementsSection: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        let today = Wording.today(), out = model.recorded.filter { $0.statement != nil }
        Section {
            if out.isEmpty {
                Text("O extrato de um dia sai depois da 1h do dia seguinte.").font(.footnote).foregroundStyle(Theme.textSecondary)
            }
            ForEach(out) { d in
                if let s = d.statement { row(d.date, s, today) }
            }
        } header: {
            Text("Extratos diários")
        } footer: {
            Text("Assinados pela goonersPAY e conferidos neste aparelho contra a raiz pública do dia.")
        }
    }

    private func row(_ date: String, _ s: RecordedStatement, _ today: DateComponents) -> some View {
        Button { model.openStatement(date) } label: {
            HStack {
                VStack(alignment: .leading) {
                    Text(Wording.day(date, today: today).capitalizedFirst)
                    if s.ok {
                        Text((s.sales == 1 ? "1 venda" : "\(s.sales) vendas") + " · conferido ›").font(.footnote).foregroundStyle(Theme.textSecondary)
                    } else {
                        Text("Não conferiu ›").font(.footnote).foregroundStyle(Theme.critical)
                    }
                }
                Spacer()
                Text(Money(s.net).format()).monospacedDigit().bold()
            }
        }
        .foregroundStyle(Theme.textPrimary)
    }
}
