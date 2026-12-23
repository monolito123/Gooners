import GoonersPayKit
import SwiftUI

struct SetupView: View {
    @Environment(AppModel.self) private var model
    @State private var code = ""
    @State private var url = AppModel.defaultAPIURL
    @State private var cardKey = ""

    var body: some View {
        Form {
            Section {
                Text("Peça ao seu parceiro (ou ao dono da loja, no app dele) um código de pareamento. Ele vale 15 minutos e só pode ser usado uma vez.")
                    .foregroundStyle(Theme.textSecondary)
                if !model.vault.deviceIsSecure {
                    Text(AppError.noScreenLock.errorDescription ?? "").foregroundStyle(Theme.critical)
                }
            }
            Section("Pareamento") {
                TextField("Código de pareamento", text: $code)
                    .textInputAutocapitalization(.characters)
                    .autocorrectionDisabled()
                TextField("Endereço da plataforma", text: $url)
                    .keyboardType(.URL)
                    .textInputAutocapitalization(.never)
                    .autocorrectionDisabled()
            }
            #if DEBUG
            Section {
                TextField("Chave de cartão do sandbox (opcional)", text: $cardKey)
                    .textInputAutocapitalization(.never)
                    .autocorrectionDisabled()
            } footer: {
                Text("Com a chave de desenvolvimento do sandbox, o app simula a leitura de cartões de teste.")
            }
            #endif
            Section {
                Button("Parear") { model.pair(apiURL: url, code: code, sandboxCardKey: cardKey) }
                    .buttonStyle(.primary)
                    .disabled(model.busy || code.trimmingCharacters(in: .whitespaces).isEmpty)
                    .listRowInsets(EdgeInsets())
            }
        }
        .navigationTitle("Parear este aparelho")
    }
}

struct BackupView: View {
    @Environment(AppModel.self) private var model
    let nsec: String
    @State private var confirmed = false

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 16) {
                Text("Esta é a chave raiz da loja. Só ela autoriza novos aparelhos. Anote no papel e guarde em lugar seguro: quem tiver esta chave controla os aparelhos da loja. Ninguém da goonersPAY vai pedi-la.")
                    .foregroundStyle(Theme.textSecondary)
                Text(stride(from: 0, to: nsec.count, by: 4).map { i in
                    String(nsec.dropFirst(i).prefix(4))
                }.joined(separator: " "))
                .font(.system(.title3, design: .monospaced))
                .textSelection(.disabled)
                .padding()
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(Theme.surface, in: RoundedRectangle(cornerRadius: 12))
                .accessibilityLabel("Chave raiz: " + nsec.map(String.init).joined(separator: " "))
                .privacySensitive()
                Toggle("Anotei a chave em lugar seguro", isOn: $confirmed)
                Button("Continuar") { model.backedUp() }
                    .buttonStyle(.primary)
                    .disabled(!confirmed || model.busy)
            }
            .padding()
        }
        .navigationTitle("Guarde a chave da loja")
    }
}

struct AwaitingApprovalView: View {
    @Environment(AppModel.self) private var model
    let npub: String
    let tradeName: String
    let canTypeRoot: Bool
    /// Why a phone that was in the shop no longer is.
    var stopped: String?

    var body: some View {
        ScrollView {
            VStack(spacing: 16) {
                if let stopped { Text(stopped).frame(maxWidth: .infinity, alignment: .leading) }
                Text("No celular do dono da \(tradeName), abra Aparelhos › Adicionar e informe este código. Depois toque em Continuar.")
                    .foregroundStyle(Theme.textSecondary)
                QRCodeView(text: npub, label: "Código deste aparelho")
                Text(npub).font(.system(.footnote, design: .monospaced)).textSelection(.enabled)
                ShareLink(item: npub) { Label("Compartilhar código", systemImage: "square.and.arrow.up") }
                Button("Continuar") { model.checkApproval() }
                    .buttonStyle(.primary)
                    .disabled(model.busy)
                if canTypeRoot {
                    NavigationLink("Sou o dono e perdi o outro celular") { TypeRootKeyView(tradeName: tradeName) }
                }
                if stopped == nil { Button("Cancelar pareamento", role: .destructive) { model.unpair() } } else { UnpairButton() }
            }
            .padding()
        }
        .navigationTitle(stopped == nil ? "Autorize este aparelho" : "Este aparelho parou")
    }
}

/// The owner's phone was stopped and found again: it still holds the root key, and a new code lets it use it.
struct ComeBackView: View {
    @Environment(AppModel.self) private var model
    let stopped: String
    @State private var code = ""

    var body: some View {
        Form {
            Section {
                Text(stopped)
                TextField("Código de pareamento", text: $code)
                    .textInputAutocapitalization(.characters)
                    .autocorrectionDisabled()
            }
            Section {
                Button("Voltar à loja") { model.comeBack(code) }
                    .buttonStyle(.primary)
                    .disabled(model.busy || code.trimmingCharacters(in: .whitespaces).isEmpty)
                    .listRowInsets(EdgeInsets())
            }
            Section { UnpairButton() }
        }
        .navigationTitle("Este aparelho parou")
    }
}

/// Erasing the phone's keys: asked twice, with what goes with them.
struct UnpairButton: View {
    @Environment(AppModel.self) private var model
    @State private var confirming = false

    var body: some View {
        Button("Desparear este aparelho", role: .destructive) { confirming = true }
            .disabled(model.busy)
            .confirmationDialog("Desparear este aparelho?", isPresented: $confirming, titleVisibility: .visible) {
                Button("Apagar chaves e desparear", role: .destructive) { model.unpair() }
            } message: {
                Text(model.unpairWarning)
            }
    }
}

/// The root key the owner wrote down, on the phone that replaces the one they lost.
struct TypeRootKeyView: View {
    @Environment(AppModel.self) private var model
    let tradeName: String
    @State private var key = ""

    var body: some View {
        Form {
            Section {
                Text("É a chave que você anotou no papel quando pareou o primeiro celular da \(tradeName). Ela começa com nsec1. Este aparelho passa a ser o do dono.")
                    .foregroundStyle(Theme.textSecondary)
                TextField("Chave da loja", text: $key, axis: .vertical)
                    .font(.system(.body, design: .monospaced))
                    .textInputAutocapitalization(.never)
                    .autocorrectionDisabled()
                    .privacySensitive()
            }
            Section {
                Button("Usar esta chave") { model.typeRoot(key) }
                    .buttonStyle(.primary)
                    .disabled(model.busy || key.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                    .listRowInsets(EdgeInsets())
            }
        }
        .navigationTitle("Digite a chave da loja")
    }
}

/// The owner's new phone: which of the merchant's phones stay on its list (docs/03 §4.4).
struct KeepDevicesView: View {
    @Environment(AppModel.self) private var model
    let tradeName: String
    let devices: [DeviceList.Entry]
    @State private var out: Set<String> = []

    var body: some View {
        List {
            Section {
                ForEach(devices, id: \.self) { d in
                    Toggle(isOn: Binding(get: { !out.contains(d.pubkeyHex) }, set: { stays in
                        if stays { out.remove(d.pubkeyHex) } else { out.insert(d.pubkeyHex) }
                    })) {
                        VStack(alignment: .leading) {
                            Text(d.label.isEmpty ? (d.platform == "ios" ? "iPhone" : "Android") : d.label)
                            Text("\(((try? Bech32.npub(d.pubkeyHex)) ?? "").prefix(16))…")
                                .font(.system(.footnote, design: .monospaced)).foregroundStyle(Theme.textSecondary)
                        }
                    }
                }
            } footer: {
                Text("Estes celulares vendem hoje pela \(tradeName). Desligue o que você perdeu ou não reconhece: ele para na hora.")
            }
            Section {
                Button("Continuar") { model.keepDevices(devices.filter { !out.contains($0.pubkeyHex) }) }
                    .buttonStyle(.primary)
                    .disabled(model.busy)
                    .listRowInsets(EdgeInsets())
                Button("Cancelar pareamento", role: .destructive) { model.cancelPairing() }.disabled(model.busy)
            }
        }
        .navigationTitle("Quais aparelhos continuam?")
    }
}
