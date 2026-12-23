import Foundation

/// How long one look at Face ID unlocks the shop's keys: 30 seconds (docs/05 §2.6).
///
/// The system asks for the face on an LAContext, and from then on that context unlocks the keys for
/// as long as it lives (kSecUseAuthenticationContext). So it is thrown away when its time is over,
/// and the next use of a key asks again.
public final class UnlockWindow<Context: AnyObject>: @unchecked Sendable {
    private let lock = NSLock()
    private let lasts: Duration
    private let now: @Sendable () -> ContinuousClock.Instant
    private let make: @Sendable () -> Context
    private let discard: @Sendable (Context) -> Void
    private var context: Context
    /// When the face was seen; nil while it has not been asked for.
    private var opened: ContinuousClock.Instant?

    public init(lasts: Duration = .seconds(30), now: @escaping @Sendable () -> ContinuousClock.Instant = { .now },
                make: @escaping @Sendable () -> Context, discard: @escaping @Sendable (Context) -> Void = { _ in }) {
        self.lasts = lasts
        self.now = now
        self.make = make
        self.discard = discard
        context = make()
    }

    /// Uses a key. It worked, so the face was seen: from the first time with a context, its time runs.
    public func use<T>(_ key: (Context) throws -> T) throws -> T {
        let c = lock.withLock {
            if let opened, opened.duration(to: now()) >= lasts { replace(make(), nil) }
            return context
        }
        let out = try key(c)
        lock.withLock { if opened == nil, context === c { opened = now() } }
        return out
    }

    /// The person was just asked on this context, whatever was open before.
    public func open(_ c: Context) { lock.withLock { replace(c, now()) } }

    public func close() { lock.withLock { replace(make(), nil) } }

    private func replace(_ c: Context, _ at: ContinuousClock.Instant?) {
        discard(context)
        context = c
        opened = at
    }
}
