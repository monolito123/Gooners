import SwiftUI

@main
struct GoonersPayApp: App {
    @State private var model = AppModel()
    @Environment(\.scenePhase) private var phase

    private var relays: [String] { phase == .background ? [] : model.colleagues.wanted }

    var body: some Scene {
        WindowGroup {
            RootView()
                .environment(model)
                .modifier(SunlightTheme())
                // Amounts, QR codes and the root key backup stay out of the app switcher.
                .overlay {
                    if phase != .active {
                        Theme.canvas.ignoresSafeArea().overlay { Text("goonersPAY").font(.largeTitle.bold()) }
                    }
                }
                .task { model.resume() }
                .task(id: phase) { if phase == .active { await model.lookForPlatform() } }
                // The shop's other phones reach this one while its app is there, also under a system dialog.
                .task(id: relays) { await model.colleagues.stay(on: relays) }
        }
    }
}
