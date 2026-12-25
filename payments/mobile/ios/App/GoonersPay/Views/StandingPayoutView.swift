import GoonersPayKit
import SwiftUI

/// The shop's standing payout (docs/02 §7.3): what it does and what became of its last date. Only
/// the owner's phone sets one up; any phone sees it and stops it.
struct StandingPayoutSection: View {
    @Environment(AppModel.self) private var model
    /// The payout the form was opened on, "" for none: once another is set up, the form is closed.
    @State private var editing: String?
    @State private var asking = false

    var body: some View {
        let p = model.standing, active = p?.active == true, why = Wording.standingEnd(p)
        if active || (model.isOwner && model.standingKnown) {
            Section {
                if let p, active {
                    Text(sentence(p.terms))
                    Text(Wording.standingNext(p))
                }
                if let why { Text(why).foregroundStyle(Theme.critical) }
                if let last = p?.lastRun, active || why != nil { Text(Wording.standingRun(last)).font(.footnote).foregroundStyle(Theme.textSecondary) }
                if editing == (p?.id ?? "") {
                    StandingForm(now: active ? p?.terms : nil, last: model.destination) { editing = nil }
                } else if active {
                    if model.isOwner { Button("Mudar") { editing = p?.id ?? "" }.disabled(model.busy) }
                    Button("Parar", role: .destructive) { asking = true }
                        .disabled(model.busy)
                        .confirmationDialog(Wording.standingStop, isPresented: $asking, titleVisibility: .visible) {
                            Button("Parar", role: .destructive) { model.stopStandingPayout() }
                            Button("Manter", role: .cancel) {}
                        }
                } else {
                    Button("Programar") { editing = p?.id ?? "" }.disabled(model.busy)
                }
            } header: {
                Text("Saque programado")
            } footer: {
                if !active { Text(Wording.standingIntro) }
            }
        }
    }
}

private func sentence(_ t: PayoutTerms) -> String { Wording.standing(t).capitalizedFirst + "." }

/// When, how much stays and where it goes; then the whole in one sentence, and the owner's face.
private struct StandingForm: View {
    @Environment(AppModel.self) private var model
    private let minimum: Int64
    private let close: () -> Void
    @State private var frequency: String
    @State private var weekday: Int
    @State private var day: String
    @State private var time: Date
    @State private var keep: String
    @State private var keyType: String
    @State private var key: String
    @State private var problem: String?
    @State private var terms: PayoutTerms?

    private static let weekdays = ["Segunda-feira", "Terça-feira", "Quarta-feira", "Quinta-feira", "Sexta-feira", "Sábado", "Domingo"]

    init(now: PayoutTerms?, last: PixDestination?, close: @escaping () -> Void) {
        let to = now?.destination ?? last
        let at = (now?.time ?? "18:00").split(separator: ":").compactMap { Int($0) }
        minimum = now?.minimum ?? PayoutTerms.least
        self.close = close
        _frequency = State(initialValue: now?.frequency ?? "daily")
        _weekday = State(initialValue: now?.weekday ?? 5)
        _day = State(initialValue: String(now?.day ?? 1))
        // Only its hour and minute count, on a day no clock was put forward or back.
        _time = State(initialValue: Calendar.current.date(from: DateComponents(year: 2026, month: 1, day: 1, hour: at.first, minute: at.last)) ?? Date())
        _keep = State(initialValue: (now?.keep).flatMap { $0 > 0 ? Money($0).decimal().replacingOccurrences(of: ".", with: ",") : nil } ?? "")
        _keyType = State(initialValue: to?.keyType ?? "cpf")
        _key = State(initialValue: to?.key ?? "")
    }

    var body: some View {
        if let terms {
            Text(sentence(terms)).bold()
            Text(Wording.standingLasts).font(.footnote).foregroundStyle(Theme.textSecondary)
            Button("Confirmar") { model.schedulePayouts(terms) }.buttonStyle(.primary).disabled(model.busy)
            Button("Voltar", role: .cancel) { self.terms = nil }
        } else {
            Picker("Quando", selection: $frequency) {
                Text("Todo dia").tag("daily")
                Text("Toda semana").tag("weekly")
                Text("Todo mês").tag("monthly")
            }
            if frequency == "weekly" {
                Picker("Dia da semana", selection: $weekday) {
                    ForEach(1...7, id: \.self) { Text(Self.weekdays[$0 - 1]).tag($0) }
                }
            }
            if frequency == "monthly" { TextField("Dia do mês", text: $day).keyboardType(.numberPad) }
            DatePicker("Hora de Brasília", selection: $time, displayedComponents: .hourAndMinute)
            TextField("Deixar no saldo (ex.: 200,00)", text: $keep).keyboardType(.decimalPad)
            PixKeyFields(type: $keyType, key: $key)
            if let problem { Text(problem).font(.footnote).foregroundStyle(Theme.critical) }
            Button("Conferir") { check() }.buttonStyle(.primary).disabled(model.busy)
            Button("Fechar", role: .cancel) { close() }
        }
    }

    private func check() {
        let at = Calendar.current.dateComponents([.hour, .minute], from: time)
        do {
            terms = try PayoutTerms.typed(frequency: frequency, weekday: weekday, day: day, hour: at.hour ?? 0, minute: at.minute ?? 0, keep: keep, keyType: keyType, key: key, minimum: minimum)
            problem = nil
        } catch { problem = error.localizedDescription }
    }
}

/// Where a payout goes.
struct PixKeyFields: View {
    @Binding var type: String
    @Binding var key: String

    var body: some View {
        Picker("Tipo de chave", selection: $type) {
            Text("CPF").tag("cpf")
            Text("CNPJ").tag("cnpj")
            Text("E-mail").tag("email")
            Text("Telefone").tag("phone")
            Text("Aleatória").tag("evp")
        }
        TextField("Chave Pix", text: $key)
            .textInputAutocapitalization(.never)
            .autocorrectionDisabled()
            .keyboardType(type == "email" ? .emailAddress : type == "phone" ? .phonePad : .default)
    }
}
