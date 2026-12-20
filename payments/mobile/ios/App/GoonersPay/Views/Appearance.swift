import GoonersPayKit
import Observation
import SwiftUI
import UIKit

/// The sunlight theme on this iPhone (docs/06 §3): off, or on until the merchant turns it off.
/// iOS gives apps no ambient-light reading, so it is a quick toggle on the checkout screen,
/// suggested once the screen has been at full brightness for 10 seconds, and a switch in Ajustes.
@MainActor @Observable
final class Appearance {
    static let shared = Appearance()
    private static let key = "sunlight"

    private(set) var sunlight = UserDefaults.standard.bool(forKey: Appearance.key)

    func set(sunlight on: Bool) {
        sunlight = on
        UserDefaults.standard.set(on, forKey: Self.key)
    }
}

private struct SunlightKey: EnvironmentKey {
    static let defaultValue = false
}

extension EnvironmentValues {
    /// Whether the sunlight theme is on, for the styles that draw its outlines.
    var sunlight: Bool {
        get { self[SunlightKey.self] }
        set { self[SunlightKey.self] = newValue }
    }
}

extension DynamicTypeSize {
    /// The next size up, if there is one.
    var oneStepLarger: DynamicTypeSize {
        let all = Self.allCases
        guard let i = all.firstIndex(of: self), all.index(after: i) < all.endIndex else { return self }
        return all[all.index(after: i)]
    }
}

/// What the sunlight theme changes under the root: the light appearance, type one Dynamic Type
/// step larger and heavier (as with Bold Text), and the `sunlight` value the styles read. The
/// colours come from `Theme`, which follows `Appearance`.
struct SunlightTheme: ViewModifier {
    func body(content: Content) -> some View {
        let on = Appearance.shared.sunlight
        content
            .environment(\.sunlight, on)
            .preferredColorScheme(on ? .light : nil)
            .transformEnvironment(\.legibilityWeight) { if on { $0 = .bold } }
            .transformEnvironment(\.dynamicTypeSize) { if on { $0 = $0.oneStepLarger } }
    }
}

/// The sunlight theme's 2 pt black outline around a control; nothing in the other themes.
struct SunlitOutline: ViewModifier {
    var cornerRadius: CGFloat
    @Environment(\.sunlight) private var sunlight

    func body(content: Content) -> some View {
        content.overlay {
            if sunlight { RoundedRectangle(cornerRadius: cornerRadius).strokeBorder(Theme.border, lineWidth: 2) }
        }
    }
}

/// A quiet action (Cancelar, Voltar): plain text, or in the sunlight theme an outlined button
/// as wide as the screen, since every control there has the black outline.
struct QuietAction: ViewModifier {
    @Environment(\.sunlight) private var sunlight

    @ViewBuilder
    func body(content: Content) -> some View {
        if sunlight {
            content.buttonStyle(.secondary)
        } else {
            content.frame(minHeight: Theme.touchMin)
        }
    }
}

/// A small choice (a quick amount, the parcelas): the system's bordered button, or in the
/// sunlight theme white with the black outline, mint when chosen; the system's tinted fill is
/// translucent, and its near-white would not show on white.
struct Choice: ViewModifier {
    var selected: Bool?
    @Environment(\.sunlight) private var sunlight

    @ViewBuilder
    func body(content: Content) -> some View {
        if sunlight {
            content.buttonStyle(SunlitChoiceStyle(selected: selected ?? false))
        } else if let selected {
            content.buttonStyle(.bordered).tint(selected ? Theme.actionText : Theme.textSecondary)
        } else {
            content.buttonStyle(.bordered)
        }
    }
}

private struct SunlitChoiceStyle: ButtonStyle {
    let selected: Bool

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .font(.subheadline.weight(.semibold))
            .padding(.horizontal, Space.md)
            .frame(minHeight: Theme.touchMin)
            .foregroundStyle(selected ? Theme.onAction : Theme.textPrimary)
            .background(selected ? Theme.action : Theme.surface, in: RoundedRectangle(cornerRadius: Radius.sm))
            .overlay(RoundedRectangle(cornerRadius: Radius.sm).strokeBorder(Theme.border, lineWidth: 2))
            .scaleEffect(configuration.isPressed ? 0.97 : 1)
    }
}

/// In the sunlight theme the tab and navigation bars are opaque white: nothing translucent.
struct SunlitBars: ViewModifier {
    @Environment(\.sunlight) private var sunlight

    func body(content: Content) -> some View {
        content
            .toolbarBackground(sunlight ? .visible : .automatic, for: .tabBar, .navigationBar)
            .toolbarBackground(sunlight ? AnyShapeStyle(Theme.surface) : AnyShapeStyle(Material.bar), for: .tabBar, .navigationBar)
    }
}

extension View {
    func sunlitOutline(cornerRadius: CGFloat = Radius.md) -> some View { modifier(SunlitOutline(cornerRadius: cornerRadius)) }
    func quietAction() -> some View { modifier(QuietAction()) }
    func choice(selected: Bool? = nil) -> some View { modifier(Choice(selected: selected)) }
    func sunlitBars() -> some View { modifier(SunlitBars()) }
}

/// The checkout screen's sun button, and the suggestion to use it once the screen has been at
/// full brightness for 10 seconds (BrightnessWatch). "Agora não" holds until the screen dims.
struct SunlightControl: View {
    @Environment(\.sunlight) private var sunlight
    @State private var fullLong = false
    @State private var dismissed = false

    var body: some View {
        VStack(alignment: .trailing, spacing: Space.sm) {
            Button {
                Appearance.shared.set(sunlight: !sunlight)
            } label: {
                Image(systemName: sunlight ? "sun.max.fill" : "sun.max")
                    .font(.title2)
                    .frame(width: Theme.touchMin, height: Theme.touchMin)
            }
            .foregroundStyle(Theme.textPrimary)
            .accessibilityLabel("Tema para sol forte")
            .accessibilityValue(sunlight ? "Ligado" : "Desligado")
            .accessibilityAddTraits(.isToggle)
            if fullLong, !sunlight, !dismissed {
                VStack(alignment: .leading, spacing: Space.sm) {
                    Text("Sol forte? O tema para sol deixa a tela branca, com letras pretas e maiores.")
                        .foregroundStyle(Theme.canvas)
                    HStack {
                        Spacer()
                        Button { dismissed = true } label: {
                            Text("Agora não").padding(.horizontal, Space.sm).frame(minHeight: Theme.touchMin).foregroundStyle(Theme.canvas)
                        }
                        Button { Appearance.shared.set(sunlight: true) } label: {
                            Text("Ligar").font(.headline).padding(.horizontal, Space.lg).frame(minHeight: Theme.touchMin)
                                .foregroundStyle(Theme.textPrimary)
                                .background(Theme.canvas, in: RoundedRectangle(cornerRadius: Radius.md))
                        }
                    }
                }
                .padding(Space.md)
                .frame(maxWidth: .infinity, alignment: .leading)
                // The theme's text colour as background: the strongest contrast it has.
                .background(Theme.textPrimary, in: RoundedRectangle(cornerRadius: Radius.md))
                .accessibilityElement(children: .contain)
            }
        }
        .frame(maxWidth: .infinity, alignment: .trailing)
        .task {
            var watch = BrightnessWatch()
            while !Task.isCancelled {
                let level = Double(screenBrightness())
                let full = watch.update(brightness: level, at: ProcessInfo.processInfo.systemUptime)
                if level < 0.99, dismissed { dismissed = false }
                if full != fullLong { fullLong = full }
                try? await Task.sleep(for: .seconds(1))
            }
        }
    }

    private func screenBrightness() -> CGFloat {
        UIApplication.shared.connectedScenes.lazy.compactMap { ($0 as? UIWindowScene)?.screen.brightness }.first ?? 0
    }
}
