import GoonersPayKit
import SwiftUI
import UIKit

struct DevicesView: View {
    @Environment(AppModel.self) private var model
    @State private var npub = ""
    @State private var label = ""
    @State private var platform = "android"
    @State private var scanning = false

    var body: some View {
        List {
            Section {
                ForEach(model.devices, id: \.self) { d in
                    let own = d.pubkeyHex == model.settings.devicePubkey
                    HStack {
                        VStack(alignment: .leading) {
                            Text(d.label + (own ? " (este aparelho)" : ""))
                            Text("\(d.platform) · \(((try? Bech32.npub(d.pubkeyHex)) ?? "").prefix(16))…")
                                .font(.footnote).foregroundStyle(Theme.textSecondary)
                        }
                        Spacer()
                        if !own {
                            Button("Remover", role: .destructive) { model.removeDevice(d.pubkeyHex) }.disabled(model.busy)
                        }
                    }
                }
            } header: {
                Text("Aparelhos autorizados")
            } footer: {
                Text("A chave raiz da loja assina esta lista. Quem sai da lista perde o acesso na hora.")
            }
            Section {
                Button("Gerar código de pareamento") { model.newEnrollmentCode() }.disabled(model.busy)
                if QRScannerView.isAvailable {
                    Button { scanning = true } label: { Label("Ler o código do novo aparelho", systemImage: "qrcode.viewfinder") }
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
            } header: {
                Text("Adicionar aparelho")
            } footer: {
                Text("No novo aparelho, use um código de pareamento. Ele mostra um código npub: leia-o com a câmera ou cole-o aqui.")
            }
        }
        .sheet(isPresented: $scanning) {
            QRScannerView { code in
                let c = code.trimmingCharacters(in: .whitespacesAndNewlines)
                if c.hasPrefix("npub1") { npub = c }
                scanning = false
            }
            .ignoresSafeArea()
        }
    }
}

struct SettingsView: View {
    @Environment(AppModel.self) private var model
    @State private var confirming = false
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
            Section {
                Button("Desparear este aparelho", role: .destructive) { confirming = true }
            }
            Section {
                Text("goonersPAY \(Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "")")
                    .foregroundStyle(Theme.textSecondary)
            }
        }
        .onAppear {
            crypto = model.settings.acceptsCrypto
            tone = model.settings.approvalTone
        }
        .onChange(of: tone) { _, on in model.settings.approvalTone = on }
        .onChange(of: crypto) { _, on in if on != model.settings.acceptsCrypto { model.setAcceptsCrypto(on) } }
        .confirmationDialog("Desparear este aparelho?", isPresented: $confirming, titleVisibility: .visible) {
            Button("Apagar chaves e desparear", role: .destructive) { model.unpair() }
        } message: {
            Text(model.unpairWarning)
        }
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
