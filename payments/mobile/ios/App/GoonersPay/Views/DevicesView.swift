import GoonersPayKit
import SwiftUI
import UIKit

/// The shop's phones, on every one of them (docs/02 §8.10): any can stop a lost one, and the owner
/// decides who is in.
struct DevicesView: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        let owner = model.isOwner
        List {
            Section {
                if model.phones.isEmpty { Text("A lista aparece quando a goonersPAY responder.").foregroundStyle(Theme.textSecondary) }
                if owner && model.phones.contains(where: \.stopped) { Text(Wording.ownerAnswers) }
                ForEach(model.phones) { PhoneRow(phone: $0, owner: owner) }
            } header: {
                Text("Aparelhos da loja")
            } footer: {
                Text(owner ? "A chave raiz da loja, neste aparelho, assina a lista de quem vende." : "Perdeu um celular da loja? Pare-o aqui, na hora.")
            }
            Section {
                Button("Gerar código de pareamento") { model.newEnrollmentCode() }.disabled(model.busy)
                if owner { AddPhone() }
            } header: {
                Text("Adicionar aparelho")
            } footer: {
                Text(owner ? "No novo aparelho, use um código de pareamento. Ele mostra um código npub: leia-o com a câmera ou cole-o aqui."
                    : "O código entra no aparelho novo; quem o autoriza é o dono, no celular dele.")
            }
        }
        .refreshable { model.refreshPhones() }
        .onAppear { model.refreshPhones() }
    }
}

/// One phone of the shop, and what can be done with it. This one leaves the shop in Ajustes.
private struct PhoneRow: View {
    @Environment(AppModel.self) private var model
    let phone: ShopPhone
    let owner: Bool
    @State private var asking = false
    @State private var reason = Wording.stopReasons[0]

    var body: some View {
        VStack(alignment: .leading, spacing: Space.sm) {
            Text(phone.name + (phone.own ? " (este aparelho)" : ""))
            Text(phone.line).font(.footnote).foregroundStyle(Theme.textSecondary)
            if !phone.own, phone.deviceID != nil { actions }
        }
    }

    @ViewBuilder private var actions: some View {
        if phone.stopped && !owner {
            Text("Espera o dono confirmar, no celular dele.").font(.footnote).foregroundStyle(Theme.textSecondary)
        } else if phone.stopped {
            HStack(spacing: Space.sm) {
                Button("Confirmar") { model.confirmStop(phone) }
                Button("Devolver") { model.giveBack(phone) }
            }
            .buttonStyle(.secondary)
            .disabled(model.busy)
        } else if !asking {
            Button("Parar") { asking = true }.buttonStyle(.secondary).disabled(model.busy)
        } else {
            Text(Wording.stopPhone(owner: owner))
            if !owner {
                Picker("Motivo", selection: $reason) {
                    ForEach(Wording.stopReasons, id: \.self) { Text($0.prefix(1).uppercased() + $0.dropFirst()).tag($0) }
                }
            }
            Button("Parar \(phone.name)", role: .destructive) {
                asking = false
                model.stopPhone(phone, reason: reason)
            }
            .buttonStyle(.secondary)
            .disabled(model.busy)
            Button("Cancelar") { asking = false }.quietAction()
        }
    }
}

/// The owner takes a new phone in by the code it shows, its npub.
private struct AddPhone: View {
    @Environment(AppModel.self) private var model
    @State private var npub = ""
    @State private var label = ""
    @State private var platform = "android"
    @State private var scanning = false

    var body: some View {
        if QRScannerView.isAvailable {
            Button { scanning = true } label: { Label("Ler o código do novo aparelho", systemImage: "qrcode.viewfinder") }
                .sheet(isPresented: $scanning) {
                    QRScannerView { code in
                        let c = code.trimmingCharacters(in: .whitespacesAndNewlines)
                        if c.hasPrefix("npub1") { npub = c }
                        scanning = false
                    }
                    .ignoresSafeArea()
                }
                .onChange(of: model.colleagues.request) { _, asked in if asked != nil { scanning = false } } // a customer waits
        }
        TextField("Código do aparelho (npub…)", text: $npub)
            .textInputAutocapitalization(.never)
            .autocorrectionDisabled()
            .font(.system(.body, design: .monospaced))
        TextField("Nome (ex.: Caixa 2)", text: $label)
        Picker("Sistema", selection: $platform) {
            Text("Android").tag("android")
            Text("iPhone").tag("ios")
        }
        .pickerStyle(.segmented)
        Button("Autorizar aparelho") {
            model.addDevice(npub: npub, platform: platform, label: label)
            npub = ""
            label = ""
        }
        .buttonStyle(.primary)
        .disabled(model.busy || !npub.trimmingCharacters(in: .whitespaces).hasPrefix("npub1"))
    }
}

struct SettingsView: View {
    @Environment(AppModel.self) private var model
    @State private var crypto = false
    @State private var tone = false

    var body: some View {
        List {
            Section(model.settings.tradeName.isEmpty ? "goonersPAY" : model.settings.tradeName) {
                LabeledContent("Loja", value: model.settings.merchantID)
                LabeledContent("Aparelho", value: model.settings.deviceID)
                LabeledContent("Plataforma", value: model.settings.apiURL)
                if let npub = model.ownNpub {
                    Text(npub).font(.system(.footnote, design: .monospaced)).textSelection(.enabled)
                }
            }
            Section {
                Toggle(isOn: $crypto) {
                    VStack(alignment: .leading) {
                        Text("Aceitar cripto")
                        Text("O cliente paga em USDT na rede Tron; você recebe em reais, com tarifa de 1,5%.")
                            .font(.footnote).foregroundStyle(Theme.textSecondary)
                    }
                }
                Toggle(isOn: $tone) {
                    VStack(alignment: .leading) {
                        Text("Som de aprovação sempre ligado")
                        Text("Toca mesmo no silencioso: útil num balcão movimentado.")
                            .font(.footnote).foregroundStyle(Theme.textSecondary)
                    }
                }
                Toggle(isOn: Binding(get: { Appearance.shared.sunlight }, set: { Appearance.shared.set(sunlight: $0) })) {
                    VStack(alignment: .leading) {
                        Text("Tema para sol forte")
                        Text("Tela branca, letras pretas e maiores e botões contornados. Liga e desliga também pelo sol na tela de cobrança.")
                            .font(.footnote).foregroundStyle(Theme.textSecondary)
                    }
                }
            } footer: {
                Text("Aprovação e recusa têm som e vibração diferentes, para o caixa sentir o resultado sem olhar. Os sons seguem a chave de silêncio.")
            }
            if let code = model.settings.pixCode { CounterCode(code: code, shop: model.settings.tradeName) }
            if model.isOwner {
                PublicSections()
                Section {
                    NavigationLink("Cópia da chave com senha") { KeyCopyView() }
                } footer: {
                    Text(Wording.keyCopy)
                }
            }
            Section { UnpairButton() }
            Section {
                Text("goonersPAY \(Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "")")
                    .foregroundStyle(Theme.textSecondary)
            }
        }
        .onAppear {
            crypto = model.settings.acceptsCrypto
            tone = model.settings.approvalTone
            model.refreshProfile()
        }
        .onChange(of: tone) { _, on in model.settings.approvalTone = on }
        .onChange(of: crypto) { _, on in if on != model.settings.acceptsCrypto { model.setAcceptsCrypto(on) } }
    }
}

/// The code for the shop's counter, to print: any customer pays it, and types the amount.
private struct CounterCode: View {
    let code: PixCode
    let shop: String

    var body: some View {
        Section {
            QRCodeView(text: code.brCode, label: "QR Code Pix da loja, sem valor", size: 200).frame(maxWidth: .infinity)
            ShareLink("Compartilhar para imprimir", item: CounterPoster(shop: shop.isEmpty ? code.merchantName : shop, brCode: code.brCode),
                      preview: SharePreview("Código Pix do balcão"))
                .buttonStyle(.secondary)
            Button("Copiar Pix copia e cola") { UIPasteboard.general.string = code.brCode }
        } header: {
            Text("Código Pix do balcão")
        } footer: {
            Text(Wording.counterCode)
        }
    }
}
