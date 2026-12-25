import Foundation
import Observation

/// What this phone runs, stated in every request, and what the platform answered about it:
/// operations can stop a version of the app, or of the card reader inside it (docs/05 §2.4).
@MainActor @Observable
public final class AppVersion {
    nonisolated static let header = "GoonersPay-App"

    /// The app's build and then its reader's product ("ios/57 proximityreader/18.2").
    @ObservationIgnored let running: @MainActor () -> String

    /// This version was stopped: until the app is updated it may only finish the sale it is in.
    public private(set) var mustUpdate = false

    /// Card sales are off in this version; Pix and everything else go on.
    public private(set) var cardsOff = false

    public init(running: @escaping @MainActor () -> String) { self.running = running }

    /// Each login says anew what this version may not do.
    func loggedIn(_ session: Session) {
        mustUpdate = false
        cardsOff = session.restrictions?.contains("no_card") == true
    }

    func refused(_ e: APIError) {
        if e.updateRequired { mustUpdate = true }
        if e.cardsOff { cardsOff = true }
    }

    /// The cashier tries again: the platform's next answer decides.
    public func askAgain() { mustUpdate = false }
}
