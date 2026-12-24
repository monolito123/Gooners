import GoonersPayKit
import SwiftUI

/// The card's two moments, laid out alike: where to hold it, and then that it was read and can go
/// (docs/05 §2.7). Every iPhone has its antenna at the top edge, so the circle comes first.
struct CardScreen: View {
    let amount: Money
    /// The reader's name, and whether it takes the card's PIN too; nil once the card was read.
    let waiting: (reader: String, pin: Bool)?
    let cancel: @MainActor () -> Void

    var body: some View {
        if waiting == nil { ProgressView().controlSize(.large).frame(width: 140, height: 140) } else { TapTarget() }
        Lights(read: waiting == nil)
        AmountText(amount: amount)
        if let waiting {
            Text(waiting.pin ? "Aproxime de novo e digite a senha" : "Aproxime o cartão").font(.title2).multilineTextAlignment(.center)
            if waiting.pin {
                Text("O banco do cliente pediu a senha do cartão. Nada foi cobrado ainda.")
                    .foregroundStyle(Theme.textSecondary).multilineTextAlignment(.center)
            }
            Text("Encoste o cartão no topo do iPhone.").foregroundStyle(Theme.textSecondary).multilineTextAlignment(.center)
            Text(waiting.reader).foregroundStyle(Theme.textSecondary)
            Spacer()
            Button("Cancelar") { cancel() }.quietAction()
        } else {
            Text("Autorizando…").font(.title2)
            Text("Cartão lido: já pode retirar.").foregroundStyle(Theme.textSecondary).multilineTextAlignment(.center)
            Spacer()
            CardRead()
        }
    }
}

/// Where to tap the card, pulsing unless the system asks for less motion.
private struct TapTarget: View {
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @Environment(\.sunlight) private var sunlight
    @State private var pulse = false

    var body: some View {
        Circle()
            .stroke(Theme.actionText, lineWidth: 4)
            .frame(width: 140, height: 140)
            .overlay(Text("Aproxime\naqui").multilineTextAlignment(.center).font(.headline).foregroundStyle(Theme.actionText))
            .scaleEffect(pulse && !reduceMotion ? 1.12 : 1)
            .animation(reduceMotion ? nil : .easeInOut(duration: sunlight ? 0.45 : 0.9).repeatForever(autoreverses: true), value: pulse)
            .onAppear { pulse = true }
            .accessibilityLabel("Área do cartão")
    }
}

/// A reader's four lights. They repeat what the words say, so VoiceOver passes over them.
private struct Lights: View {
    let read: Bool
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @State private var start = Date()

    var body: some View {
        TimelineView(.animation(paused: !read)) { t in
            // All at once for those who asked for less motion.
            let since = read ? t.date.timeIntervalSince(start) + (reduceMotion ? CardLights.run : 0) : nil
            let lit = CardLights.lit(sinceRead: since)
            HStack(spacing: 16) {
                ForEach(0..<CardLights.count, id: \.self) { i in
                    if i < lit { Circle().fill(Theme.actionText) } else { Circle().strokeBorder(Theme.border, lineWidth: 2) }
                }
            }
            .frame(width: 4 * 14 + 3 * 16, height: 14)
        }
        .accessibilityHidden(true)
    }
}

/// The success tone and a light tick, once, when the card has been read.
private struct CardRead: View {
    @Environment(AppModel.self) private var model
    @State private var read = false

    var body: some View {
        Color.clear.frame(height: 0)
            .sensoryFeedback(.impact(weight: .light), trigger: read)
            .onAppear {
                read = true
                model.sounds.play(.cardRead)
            }
            .accessibilityHidden(true)
    }
}
