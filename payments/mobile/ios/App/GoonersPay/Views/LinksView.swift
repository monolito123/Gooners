import GoonersPayKit
import SwiftUI
import UIKit

/// The payment link somebody is writing, or the one that is open (docs/05 §2.10).
struct LinkPage: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        if let form = model.linkForm { NewLink(amount: form.amount) } else if let l = model.links.shown { OneLink(l: l) }
    }
}

/// On the keypad's tab nothing else leads back.
private struct LeaveLink: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        if model.tab == .charge { Button("Voltar", role: .cancel) { model.leaveLink() }.quietAction() }
    }
}

/// A new link. From the keypad it comes with its amount, and one customer pays it.
private struct NewLink: View {
    @Environment(AppModel.self) private var model
    @State private var title: String
    @State private var amount: String
    @State private var once: Bool
    @State private var days: Int?

    init(amount: Money?) {
        _title = State(initialValue: amount == nil ? "" : "Compra")
        _amount = State(initialValue: amount.map { $0.decimal().replacingOccurrences(of: ".", with: ",") } ?? "")
        _once = State(initialValue: amount != nil)
        _days = State(initialValue: amount == nil ? nil : 7)
    }

    var body: some View {
        List {
            Section {
                TextField("O que está sendo pago", text: $title)
                TextField("Valor (ex.: 45,00)", text: $amount).keyboardType(.decimalPad)
                Picker("Quem paga", selection: $once) {
                    Text("Qualquer cliente").tag(false)
                    Text("Um cliente só, uma vez").tag(true)
                }
                Picker("Vale por quanto tempo", selection: $days) {
                    if !once { Text("Sem prazo").tag(Int?.none) }
                    Text("Só hoje").tag(Int?.some(0))
                    Text("7 dias").tag(Int?.some(7))
                    Text("30 dias").tag(Int?.some(30))
                }
                Button("Criar link") { model.createLink(title: title, amount: amount, singleUse: once, days: days) }.buttonStyle(.primary).disabled(model.busy)
                LeaveLink()
            } footer: {
                Text(Wording.linkAbout)
            }
        }
        .onChange(of: once) { _, once in if once && days == nil { days = 7 } } // what one customer owes always has an end
        .navigationTitle("Novo link")
    }
}

/// One link: the code and the address to give to customers, and how to end it.
private struct OneLink: View {
    @Environment(AppModel.self) private var model
    let l: PaymentLink
    @State private var asking = false

    var body: some View {
        let price = Money(l.amount), shop = model.settings.tradeName
        ScrollView {
            VStack(spacing: 16) {
                AmountText(amount: price)
                if l.status == "paid" { // it may have been waited for with this page open
                    Text(Wording.link(l)).font(.largeTitle.bold()).foregroundStyle(Theme.positive)
                } else {
                    HStack(spacing: Space.sm) {
                        LinkChip(l: l)
                        if let paid = Wording.linkPaid(l) { Text(paid).foregroundStyle(Theme.textSecondary) }
                    }
                }
                if l.open {
                    if let until = Wording.linkUntil(l) { Text(until).foregroundStyle(Theme.textSecondary) }
                    QRCodeView(text: l.url, label: "QR Code do link, \(price.spoken())")
                    Text(Wording.linkScan).foregroundStyle(Theme.textSecondary).multilineTextAlignment(.center)
                    Text(l.url).font(.system(.footnote, design: .monospaced)).textSelection(.enabled).multilineTextAlignment(.center)
                    if l.singleUse { Text(Wording.linkSecret).font(.footnote).foregroundStyle(Theme.textSecondary).multilineTextAlignment(.center) }
                    ShareLink("Mandar ao cliente", item: Wording.linkMessage(shop, l)).buttonStyle(.primary)
                    ShareLink("Compartilhar para imprimir", item: LinkPoster(shop: shop, title: l.title, price: price.format(), url: l.url), preview: SharePreview(l.title)).buttonStyle(.secondary)
                    Button("Copiar endereço") { UIPasteboard.general.string = l.url }.quietAction()
                    Button("Encerrar", role: .destructive) { asking = true }
                        .quietAction()
                        .disabled(model.busy)
                        .confirmationDialog(Wording.closeLink(l), isPresented: $asking, titleVisibility: .visible) {
                            Button("Encerrar", role: .destructive) { model.closeLink() }
                            Button("Manter", role: .cancel) {}
                        }
                } else if l.status == "closed" {
                    Text(Wording.linkClosed).foregroundStyle(Theme.textSecondary).multilineTextAlignment(.center)
                }
                LeaveLink()
            }
            .padding()
        }
        .background(Theme.canvas)
        .navigationTitle(l.title)
        .onChange(of: l.status) { _, _ in AccessibilityNotification.Announcement(Wording.link(l)).post() }
    }
}

private struct LinkChip: View {
    let l: PaymentLink

    var body: some View {
        WordChip(label: Wording.link(l), tone: l.open && l.singleUse ? .attention : l.open || l.status == "paid" ? .positive : .neutral)
    }
}

/// The shop's links, the newest first, with what came in through them.
struct LinksSection: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        let links = model.links.links ?? []
        Section {
            ForEach(links) { l in
                Button { model.openLink(l) } label: {
                    HStack {
                        VStack(alignment: .leading) {
                            Text(l.title)
                            Text([Money(l.amount).format(), Wording.linkPaid(l)].compactMap { $0 }.joined(separator: " · ")).font(.footnote).foregroundStyle(Theme.textSecondary)
                        }
                        Spacer()
                        LinkChip(l: l)
                    }
                }
                .foregroundStyle(Theme.textPrimary)
            }
            if model.links.next != nil { Button("Mostrar mais") { model.moreLinks() }.disabled(model.busy) }
            Button("Novo link") { model.writeLink() }.disabled(model.busy)
        } header: {
            Text("Links de pagamento")
        } footer: {
            if links.isEmpty { Text(Wording.linkAbout) }
        }
    }
}

/// The shop's public name, and the profile its root key signs: on the owner's phone (docs/02 §8.11).
struct PublicSections: View {
    @Environment(AppModel.self) private var model
    @State private var name = ""
    /// The profile that was out when the owner opened the new one to sign it, "" for none: once it is signed, it is closed.
    @State private var reading: String?
    @State private var asking = false

    var body: some View {
        if let p = model.links.profile {
            Section {
                TextField("minha-loja", text: $name).textInputAutocapitalization(.never).autocorrectionDisabled().keyboardType(.asciiCapable)
                    .onChange(of: p.name, initial: true) { _, now in name = now ?? "" }
                let typed = name.trimmingCharacters(in: .whitespaces)
                Button(p.name == nil ? "Escolher nome" : "Mudar nome") { model.renameShop(typed) }.disabled(model.busy || typed.isEmpty || typed == p.name)
            } header: {
                Text("Nome público")
            } footer: {
                Text(Wording.publicName(p))
            }
            if p.profile != nil || p.published != nil { profile(p) }
        }
    }

    @ViewBuilder private func profile(_ p: PublicProfile) -> some View {
        let out = p.published, new = out?.current == true ? nil : p.profile
        Section {
            if let address = p.profile?.nip05 { Text(address).font(.system(.footnote, design: .monospaced)).textSelection(.enabled) }
            if let new, reading == (out?.eventId ?? "") {
                ForEach(Wording.profile(new), id: \.what) { line in // everything the root key is about to say in public
                    VStack(alignment: .leading) {
                        Text(line.what).font(.footnote).foregroundStyle(Theme.textSecondary)
                        Text(line.says)
                    }
                }
                Button("Assinar e publicar") { model.publishProfile(new) }.buttonStyle(.primary).disabled(model.busy)
                Button("Voltar", role: .cancel) { reading = nil }
            } else {
                if new != nil { Button("Conferir e assinar") { reading = out?.eventId ?? "" }.disabled(model.busy) }
                if out != nil {
                    Button("Tirar do ar", role: .destructive) { asking = true }
                        .disabled(model.busy)
                        .confirmationDialog(Wording.profileWithdraw, isPresented: $asking, titleVisibility: .visible) {
                            Button("Tirar do ar", role: .destructive) { model.withdrawProfile() }
                            Button("Manter", role: .cancel) {}
                        }
                }
            }
        } header: {
            Text("Perfil no Nostr")
        } footer: {
            Text(out == nil ? Wording.profileAbout : out?.current == true ? Wording.profileOut : Wording.profileOld)
        }
    }
}
