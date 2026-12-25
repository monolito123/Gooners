import SwiftUI
import UIKit

// The app's theme, built from the generated tokens (DesignTokens.swift, from payments/design/tokens.json).
extension Color {
    init(hex: UInt32) {
        self.init(.sRGB, red: Double(hex >> 16 & 0xff) / 255, green: Double(hex >> 8 & 0xff) / 255, blue: Double(hex & 0xff) / 255)
    }

    /// A color for each appearance, as the semantic tokens define it.
    init(light: UInt32, dark: UInt32) {
        let l = Self.uiColor(light), d = Self.uiColor(dark)
        self.init(uiColor: UIColor { $0.userInterfaceStyle == .dark ? d : l })
    }

    /// A semantic role, light and dark, from the generated themes.
    init(role: KeyPath<SemanticPalette, UInt32>) {
        self.init(light: Themes.light[keyPath: role], dark: Themes.dark[keyPath: role])
    }

    private static func uiColor(_ h: UInt32) -> UIColor {
        UIColor(red: CGFloat(h >> 16 & 0xff) / 255, green: CGFloat(h >> 8 & 0xff) / 255, blue: CGFloat(h & 0xff) / 255, alpha: 1)
    }
}

/// The colours of the theme in use: light or dark as the system says, or the sunlight theme
/// (docs/06 §3) while `Appearance` has it on. A view that reads one is redrawn when it changes.
@MainActor
enum Theme {
    static var canvas: Color { pick(Base.canvas, \.canvas) }
    static var surface: Color { pick(Base.surface, \.surface) }
    static var surfaceRaised: Color { pick(Base.surfaceRaised, \.surfaceRaised) }
    static var border: Color { pick(Base.border, \.border) }
    static var textPrimary: Color { pick(Base.textPrimary, \.textPrimary) }
    static var textSecondary: Color { pick(Base.textSecondary, \.textSecondary) }
    /// The fill of the one primary action (mint in every theme).
    static var action: Color { pick(Base.action, \.actionFill) }
    static var onAction: Color { pick(Base.onAction, \.onAction) }
    /// The action colour as text, outline or tint: the shade that reads on the background.
    static var actionText: Color { pick(Base.actionText, \.actionBorder) }
    static var positive: Color { pick(Base.positive, \.successText) }
    static var critical: Color { pick(Base.critical, \.alertText) }
    static var warning: Color { pick(Base.warning, \.attentionText) }
    static var info: Color { pick(Base.info, \.infoText) }

    /// The series a chart is about, what it is compared with, and the hairline grid.
    static var chartFocus: Color { pick(Base.chartFocus, \.chartFocus) }
    static var chartCompare: Color { pick(Base.chartCompare, \.chartCompare) }
    static var chartGrid: Color { pick(Base.chartGrid, \.chartGrid) }

    /// Payment methods in charts and lists.
    static func method(_ m: String) -> Color {
        let role: KeyPath<SemanticPalette, UInt32> = switch m {
        case "credit": \.chartCredit
        case "debit": \.chartDebit
        case "pix": \.chartPix
        case "crypto": \.chartCrypto
        default: \.chartOther
        }
        return Appearance.shared.sunlight ? Color(hex: Themes.sunlight[keyPath: role]) : Color(role: role)
    }

    static let touchMin = Sizes.touchMin
    static let keypadKey = Sizes.keypadKey
    /// The primary action's height, in the bottom quarter of the screen (docs/06 §4).
    static let ctaHeight = Sizes.ctaHeight

    private static func pick(_ base: Color, _ role: KeyPath<SemanticPalette, UInt32>) -> Color {
        Appearance.shared.sunlight ? Color(hex: Themes.sunlight[keyPath: role]) : base
    }

    /// The light and dark colours, made once.
    private enum Base {
        static let canvas = Color(role: \.canvas)
        static let surface = Color(role: \.surface)
        static let surfaceRaised = Color(role: \.surfaceRaised)
        static let border = Color(role: \.border)
        static let textPrimary = Color(role: \.textPrimary)
        static let textSecondary = Color(role: \.textSecondary)
        static let action = Color(role: \.actionFill)
        static let onAction = Color(role: \.onAction)
        static let actionText = Color(light: Themes.light.actionBorder, dark: Themes.dark.actionFill)
        static let positive = Color(role: \.successText)
        static let critical = Color(role: \.alertText)
        static let warning = Color(role: \.attentionText)
        static let info = Color(role: \.infoText)
        static let chartFocus = Color(role: \.chartFocus)
        static let chartCompare = Color(role: \.chartCompare)
        static let chartGrid = Color(role: \.chartGrid)
    }
}

extension Font {
    /// A style of the type scale at its base size (hero figures; body text keeps Dynamic Type
    /// styles), one step (15%) larger in the sunlight theme.
    @MainActor
    static func scale(_ t: TypeStyle) -> Font {
        let f = Font.system(size: t.size * (Appearance.shared.sunlight ? 1.15 : 1), weight: t.weight)
        return t.tabular ? f.monospacedDigit() : f
    }
}

/// The full-width primary action.
struct PrimaryButtonStyle: ButtonStyle {
    @Environment(\.isEnabled) private var enabled

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .font(.headline)
            .frame(maxWidth: .infinity, minHeight: Theme.touchMin)
            .foregroundStyle(Theme.onAction)
            .background(Theme.action.opacity(enabled ? (configuration.isPressed ? 0.8 : 1) : 0.4), in: RoundedRectangle(cornerRadius: Radius.md))
            .sunlitOutline()
    }
}

extension ButtonStyle where Self == PrimaryButtonStyle {
    static var primary: PrimaryButtonStyle { PrimaryButtonStyle() }
}

/// A full-width second choice: outlined, so only one button per screen is filled. A destructive
/// one is drawn in the alert colour; the sunlight theme's outline is 2 pt.
struct SecondaryButtonStyle: ButtonStyle {
    @Environment(\.isEnabled) private var enabled
    @Environment(\.sunlight) private var sunlight

    func makeBody(configuration: Configuration) -> some View {
        let tint = configuration.role == .destructive ? Theme.critical : Theme.actionText
        return configuration.label
            .font(.headline)
            .frame(maxWidth: .infinity, minHeight: Theme.touchMin)
            .foregroundStyle(tint.opacity(enabled ? 1 : 0.4))
            .background(Theme.surface.opacity(configuration.isPressed ? 0.6 : 1), in: RoundedRectangle(cornerRadius: Radius.md))
            .overlay(RoundedRectangle(cornerRadius: Radius.md).strokeBorder(tint.opacity(enabled ? 1 : 0.4), lineWidth: sunlight ? 2 : 1.5))
    }
}

extension ButtonStyle where Self == SecondaryButtonStyle {
    static var secondary: SecondaryButtonStyle { SecondaryButtonStyle() }
}

/// A grouped surface: the card every section of a screen sits on.
struct CardModifier: ViewModifier {
    var padding: CGFloat = Space.lg
    @Environment(\.sunlight) private var sunlight

    func body(content: Content) -> some View {
        content
            .padding(padding)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(Theme.surface, in: RoundedRectangle(cornerRadius: Radius.lg))
            .overlay(RoundedRectangle(cornerRadius: Radius.lg).stroke(Theme.border.opacity(sunlight ? 1 : 0.6), lineWidth: 1))
    }
}

extension View {
    /// Puts the view on a card (docs/06 §6: one action per card).
    func card(padding: CGFloat = Space.lg) -> some View { modifier(CardModifier(padding: padding)) }
}
