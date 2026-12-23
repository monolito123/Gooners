import Foundation
import Observation

/// Whether the platform answered the last request at all: the app says so while it does not (docs/05 §2.5).
@MainActor @Observable
public final class Reach {
    public private(set) var answered = true
    public init() {}

    func heard(_ there: Bool) { if answered != there { answered = there } }
}

/// What the app says while the platform does not answer, or while it has no session: what goes on
/// without them, and the way back (docs/05 §2.5).
public struct Connection: Sendable, Equatable {
    public var words: String
    public var canConnect: Bool

    /// Nil while all is well. pix: this phone can make Pix codes itself.
    public static func of(session: Bool, reached: Bool, pix: Bool) -> Connection? {
        if session, reached { return nil }
        if reached { return Connection(words: Wording.backOnline, canConnect: true) }
        return Connection(words: Wording.offline(pix: pix), canConnect: !session)
    }

    /// While the platform does not answer, asks now and then whether it does again; runs until it is canceled.
    @MainActor public static func watch(_ reach: Reach, every: Duration = .seconds(15), api: () -> GoonersPayAPI) async {
        while !Task.isCancelled {
            if !reach.answered { _ = await api().reachable() }
            try? await Task.sleep(for: every)
        }
    }
}
