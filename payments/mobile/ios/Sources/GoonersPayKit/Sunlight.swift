import Foundation

/// When to suggest the sunlight theme on an iPhone (docs/06 §3). iOS gives apps no ambient light
/// reading, so the cue is the screen kept at full brightness for 10 seconds, as people do in the
/// sun. Feed it the screen's brightness every second.
public struct BrightnessWatch: Sendable {
    public let hold: TimeInterval
    private var fullSince: TimeInterval?

    public init(hold: TimeInterval = 10) { self.hold = hold }

    /// Takes the screen's brightness (0 to 1) at a monotonic time in seconds; true once it has
    /// been full for `hold`.
    public mutating func update(brightness: Double, at t: TimeInterval) -> Bool {
        guard brightness >= 0.99 else {
            fullSince = nil
            return false
        }
        let since = fullSince ?? t
        fullSince = since
        return t - since >= hold
    }
}
