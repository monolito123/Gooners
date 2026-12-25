import GoonersPayKit
import SwiftUI
import UIKit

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
                case let .awaitingApproval(npub, tradeName, canTypeRoot, stopped, comesBack):
                    NavigationStack {
                        if comesBack { ComeBackView(stopped: stopped ?? "") } else {
                            AwaitingApprovalView(npub: npub, tradeName: tradeName, canTypeRoot: canTypeRoot, stopped: stopped)
                        }
                    }
                case let .keepDevices(tradeName, devices):
                    NavigationStack { KeepDevicesView(tradeName: tradeName, devices: devices) }
                case .home:
                    HomeView()
                }
            }
        }
        .overlay {
            if model.screen == .home, !model.stopped, let asked = model.colleagues.request { AskedCard(asked: asked).id(asked.payment) }
        }
        .overlay(alignment: .top) {
            if model.busy { ProgressView().padding(8) }
        }
        .onChange(of: model.staysOn, initial: true) { _, on in UIApplication.shared.isIdleTimerDisabled = on }
        .alert("goonersPAY", isPresented: $model.showingMessage) {
            Button("OK", role: .cancel) {}
        } message: {
            Text(model.message ?? "")
        }
    }
}

/// Another phone of the shop asks this one to take a card (docs/05 §2.11), over whatever is on the
/// screen. Only its two buttons answer.
private struct AskedCard: View {
    @Environment(AppModel.self) private var model
    let asked: Asked
    @State private var knocks = 0

    private var how: String { asked.installments > 1 ? "Crédito em \(asked.installments)×" : asked.method.label }

    var body: some View {
        ZStack {
            Color.black.opacity(0.5).ignoresSafeArea()
            VStack(spacing: Space.lg) {
                Text(Wording.asks(asked.from)).font(.title3.weight(.semibold)).multilineTextAlignment(.center)
                AmountText(amount: asked.amount)
                Text(how)
                if let display = asked.display { Text(display).font(.footnote).foregroundStyle(Theme.textSecondary).multilineTextAlignment(.center) }
                Button("Cobrar") { model.takeAsked() }.buttonStyle(.primary)
                Button("Agora não") { model.colleagues.refuse() }.quietAction()
            }
            .frame(maxWidth: .infinity)
            .card()
            .padding()
        }
        .accessibilityAddTraits(.isModal)
        .sensoryFeedback(.impact(weight: .heavy), trigger: knocks)
        .onAppear {
            knocks += 1
            model.statement = nil // what lies over this screen would hide it
            model.sounds.play(.asked)
            AccessibilityNotification.Announcement("\(Wording.asks(asked.from)): \(asked.amount.spoken()), \(how)").post()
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

/// The platform does not answer, or the phone has no session: what goes on, and the way back (docs/05 §2.5).
struct ConnectionCard: View {
    @Environment(AppModel.self) private var model
    let connection: Connection

    var body: some View {
        VStack(alignment: .leading, spacing: Space.sm) {
            Text(connection.words)
            if connection.canConnect { Button("Conectar") { model.connect() }.buttonStyle(.secondary).disabled(model.busy) }
        }
        .card()
        .onChange(of: connection.words, initial: true) { _, words in AccessibilityNotification.Announcement(words).post() }
    }
}

/// The card on top of a tab. On the keypad it stands among the open sales, and a sale under way is left alone.
private struct ConnectionOnTop: ViewModifier {
    @Environment(AppModel.self) private var model

    func body(content: Content) -> some View {
        content.safeAreaInset(edge: .top, spacing: 0) {
            if let c = model.connection { ConnectionCard(connection: c).padding(.horizontal).padding(.vertical, Space.sm).background(Theme.canvas) }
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
            NavigationStack { MoneyView().modifier(ConnectionOnTop()).navigationTitle("Dinheiro").sunlitBars() }
                .tabItem { Label("Dinheiro", systemImage: AppIcon.money) }
                .tag(HomeTab.money)
            NavigationStack { AssetsView().modifier(ConnectionOnTop()).navigationTitle("Ativos").sunlitBars() }
                .tabItem { Label("Ativos", systemImage: AppIcon.assets) }
                .tag(HomeTab.assets)
            NavigationStack { DevicesView().modifier(ConnectionOnTop()).navigationTitle("Aparelhos").sunlitBars() }
                .tabItem { Label("Aparelhos", systemImage: AppIcon.devices) }
                .badge(model.waitingPhones)
                .tag(HomeTab.devices)
            NavigationStack { SettingsView().modifier(ConnectionOnTop()).navigationTitle("Ajustes").sunlitBars() }
                .tabItem { Label("Ajustes", systemImage: AppIcon.settings) }
                .tag(HomeTab.settings)
        }
        .tint(Theme.actionText)
        .onChange(of: model.tab) { _, _ in
            model.leaveLink()
            model.leaveDay()
        }
    }
}
