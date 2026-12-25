import GoonersPayKit
import SwiftUI

/// The owner's: the shop's key under a password, to keep where the paper would be at risk (docs/03 §4.1).
struct KeyCopyView: View {
    @Environment(AppModel.self) private var model
    @State private var password = ""
    @State private var again = ""
    @State private var shown = false

    var body: some View {
        Form {
            if let copy = model.keyCopy {
                Section {
                    QRCodeView(text: copy, label: "QR Code da cópia da chave").frame(maxWidth: .infinity)
                    ShareLink("Guardar o código", item: Wording.keyCopy(shop: model.settings.tradeName, copy: copy)).buttonStyle(.primary)
                    ShareLink("Imprimir a folha", item: KeyCopyPoster(shop: model.settings.tradeName, copy: copy), preview: SharePreview("Cópia da chave da loja"))
                        .buttonStyle(.secondary)
                } footer: {
                    Text(Wording.keyCopyMade)
                }
            } else {
                Section {
                    PasswordField(label: "Senha da cópia", text: $password, shown: shown)
                    PasswordField(label: "A mesma senha, de novo", text: $again, shown: shown)
                    Toggle("Mostrar a senha", isOn: $shown)
                } footer: {
                    Text(Wording.keyCopyPassword)
                }
                Section {
                    Button("Fazer a cópia") { model.copyRootKey(password: password, again: again) }
                        .buttonStyle(.primary)
                        .disabled(model.busy || password.isEmpty || again.isEmpty)
                        .listRowInsets(EdgeInsets())
                }
            }
        }
        .navigationTitle("Cópia da chave")
        .onChange(of: model.keyCopy) { password = ""; again = "" }
        .onDisappear { model.keyCopy = nil }
    }
}

/// The root key on the phone that replaces the one the owner lost: from the paper, or from a copy and its password.
struct TypeRootKeyView: View {
    @Environment(AppModel.self) private var model
    @State private var key = ""
    @State private var password = ""
    @State private var shown = false
    @State private var scanning = false

    var body: some View {
        let copy = KeyCopy.find(key) != nil
        Form {
            Section {
                TextField("Chave da loja", text: $key, axis: .vertical)
                    .font(.system(.body, design: .monospaced))
                    .textInputAutocapitalization(.never)
                    .autocorrectionDisabled()
                    .privacySensitive()
                if copy {
                    PasswordField(label: "Senha da cópia", text: $password, shown: shown)
                    Toggle("Mostrar a senha", isOn: $shown)
                } else if QRScannerView.isAvailable {
                    Button { scanning = true } label: { Label("Ler o código da cópia", systemImage: "qrcode.viewfinder") }
                }
            } footer: {
                Text(Wording.typeRoot)
            }
            Section {
                Button("Usar esta chave") { model.typeRoot(key, password: password) }
                    .buttonStyle(.primary)
                    .disabled(model.busy || key.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || copy && password.isEmpty)
                    .listRowInsets(EdgeInsets())
            }
        }
        .navigationTitle("Digite a chave da loja")
        .sheet(isPresented: $scanning) {
            QRScannerView { code in
                key = code
                scanning = false
            }
            .ignoresSafeArea()
        }
    }
}

/// The iPhone's own password field, or the letters when the owner wants to see them.
private struct PasswordField: View {
    let label: String
    @Binding var text: String
    let shown: Bool

    var body: some View {
        Group {
            if shown { TextField(label, text: $text) } else { SecureField(label, text: $text) }
        }
        .textInputAutocapitalization(.never)
        .autocorrectionDisabled()
        .privacySensitive()
    }
}
