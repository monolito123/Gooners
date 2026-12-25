import Foundation

/// The four lights of a contactless reader as every terminal shows them (EMV Contactless Book A,
/// chapter 9): the first is on while the reader waits for a card. Once it has read one, all four come
/// on one after another, stay and go out, and the card can be taken away (docs/05 §2.7).
public enum CardLights {
    public static let count = 4
    /// Seconds from the read until all of them are out again.
    public static let read = 1.0
    /// Seconds until the last one is on.
    public static let run = 0.25

    /// How many are on, `sinceRead` seconds after the card was read; nil while the reader waits.
    public static func lit(sinceRead: Double?) -> Int {
        guard let t = sinceRead else { return 1 }
        return t >= read ? 0 : min(count, 1 + Int(max(0, t) * Double(count) / run))
    }
}
