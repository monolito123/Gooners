import GoonersPayKit
import SwiftUI

struct RootView: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        @Bindable var model = model
        return Group {
            if model.stopped {
                NavigationStack { UpdateView() }
            } else {
                switch model.screen {
                case .loading:
                    // A start that failed (no connection) waits here to be tried again.
                    if model.busy { ProgressView() } else { Button("Tentar de novo") { model.resume() }.buttonStyle(.primary).padding() }
                case .setup:
                    NavigationStack { SetupView() }
                case let .backup(nsec):
                    NavigationStack { BackupView(nsec: nsec) }
                case let .awaitingApproval(npub, tradeName, canTypeRoot):
                    NavigationStack { AwaitingApprovalView(npub: npub, tradeName: tradeName, canTypeRoot: canTypeRoot) }
                case let .keepDevices(tradeName, devices):
                    NavigationStack { KeepDevicesView(tradeName: tradeName, devices: devices) }
                case .home:
                    HomeView()
                }
            }
        }
        .overlay(alignment: .top) {
            if model.busy { ProgressView().padding(8) }
        }
        .alert("goonersPAY", isPresented: $model.showingMessage) {
            Button("OK", role: .cancel) {}
        } message: {
            Text(model.message ?? "")
        }
    }
}

/// Operations stopped this version of the app: nothing goes on here until it is updated (docs/05 §2.4).
private struct UpdateView: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 16) {
                Text(Wording.update)
                UpdateLink().buttonStyle(.primary)
                Button("Tentar de novo") { model.askAgain() }.quietAction().disabled(model.busy)
            }
            .padding()
        }
        .background(Theme.canvas)
        .navigationTitle("Atualize o app")
    }
}

/// Opens the app's page in the App Store; before the app is published it only says where to look.
struct UpdateLink: View {
    @Environment(\.openURL) private var openURL

    var body: some View {
        if let url = AppModel.storeURL {
            Button("Atualizar o app") { openURL(url) }
        } else {
            Text("Abra a App Store, toque na sua foto e atualize o goonersPAY.").foregroundStyle(Theme.textSecondary)
        }
    }
}

struct HomeView: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        @Bindable var model = model
        return TabView(selection: $model.tab) {
            ChargeView()
                .sunlitBars()
                .tabItem { Label("Cobrar", systemImage: AppIcon.charge) }
                .tag(HomeTab.charge)
            NavigationStack { MoneyView().navigationTitle("Dinheiro").sunlitBars() }
                .tabItem { Label("Dinheiro", systemImage: AppIcon.money) }
                .tag(HomeTab.money)
            NavigationStack { AssetsView().navigationTitle("Ativos").sunlitBars() }
                .tabItem { Label("Ativos", systemImage: AppIcon.assets) }
                .tag(HomeTab.assets)
            if model.isOwner {
                NavigationStack { DevicesView().navigationTitle("Aparelhos").sunlitBars() }
                    .tabItem { Label("Aparelhos", systemImage: AppIcon.devices) }
                    .tag(HomeTab.devices)
            }
            NavigationStack { SettingsView().navigationTitle("Ajustes").sunlitBars() }
                .tabItem { Label("Ajustes", systemImage: AppIcon.settings) }
                .tag(HomeTab.settings)
        }
        .tint(Theme.actionText)
    }
}
