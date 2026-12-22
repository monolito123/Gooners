import GoonersPayKit
import SwiftUI

struct RootView: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        @Bindable var model = model
        return Group {
            switch model.screen {
            case .loading:
                ProgressView()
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
