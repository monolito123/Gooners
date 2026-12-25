import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

/// How this phone and the shop's other phones reach each other while their apps are open.
@MainActor public protocol Line: AnyObject {
    /// Something sent now goes out.
    var up: Bool { get }
    /// Told each time `up` changes.
    var changed: (() -> Void)? { get set }
    /// The wraps that came for this phone's message key, each once, for one listener.
    var heard: AsyncStream<NostrEvent> { get }
    /// Passes a wrap on; nobody says whether it arrived, so whoever needs an answer asks again.
    func send(_ wrap: NostrEvent)
    /// Somebody is waiting: a connection that was lost is tried again now.
    func wake()
    /// Keeps the line up over `relays` until cancelled.
    func stay(_ relays: [String]) async
}

/// The WebSocket to a relay: the system's, or what a test puts in its place.
public protocol RelaySocket: AnyObject, Sendable {
    /// Goes out after what was sent before. A connection that is over says so in `receive`.
    func send(_ text: String)
    /// The next thing the relay says; throws once the connection is over.
    func receive() async throws -> String
    /// Asks the relay for a sign of life. `answered` is not called when there is none.
    func ping(_ answered: @escaping @Sendable () -> Void)
    func close()
}

/// The system's WebSocket.
public final class SystemSocket: RelaySocket {
    private let task: URLSessionWebSocketTask

    public init(_ url: URL, session: URLSession = .shared) {
        task = session.webSocketTask(with: url)
        task.resume()
    }

    public func send(_ text: String) { task.send(.string(text)) { _ in } }

    public func receive() async throws -> String {
        while true {
            if case let .string(text) = try await task.receive() { return text } // a relay says nothing in binary
        }
    }

    public func ping(_ answered: @escaping @Sendable () -> Void) {
        task.sendPing { error in if error == nil { answered() } }
    }

    public func close() { task.cancel(with: .goingAway, reason: nil) }
}

/// What a phone and one relay say to each other (NIP-01, NIP-42), without the socket between them. The
/// phone asks for the wraps to its message key; a relay that wants to know who asks is told, and asked again.
public struct RelayTalk: Sendable {
    private let url: String
    private let me: NostrKeys
    private let clock: @Sendable () -> Int64
    /// The relay passes on what comes for this phone.
    public private(set) var listening = false
    private var saidWhoIAm: String?

    public init(url: String, me: NostrKeys, clock: @escaping @Sendable () -> Int64 = { Int64(Date().timeIntervalSince1970) }) {
        self.url = url
        self.me = me
        self.clock = clock
    }

    private static let subscription = "shop"

    /// What to say once connected.
    public var hello: String {
        "[\"REQ\",\"\(Self.subscription)\",{\"kinds\":[\(GiftWrap.ephemeral)],\"#p\":[\"\(me.publicKeyHex)\"]}]"
    }

    /// ["EVENT", …] or ["AUTH", …], with the event exactly as it was signed.
    static func message(_ verb: String, _ e: NostrEvent) -> String { "[\"\(verb)\",\(e.json())]" }

    /// What to answer to something the relay said, and the wrap it brought.
    public struct Heard: Sendable, Equatable {
        public var answer: String?
        public var wrap: NostrEvent?
    }

    /// One part of what a relay says; whatever else it may be, it is nothing to this phone.
    private enum Part: Decodable {
        case word(String), yes(Bool), event(NostrEvent), other

        init(from decoder: Decoder) throws {
            let c = try decoder.singleValueContainer()
            self = if let s = try? c.decode(String.self) { .word(s) } else if let b = try? c.decode(Bool.self) { .yes(b) }
                else if let e = try? c.decode(NostrEvent.self) { .event(e) } else { .other }
        }
    }

    public mutating func hear(_ text: String) -> Heard {
        guard let said = try? JSONDecoder().decode([Part].self, from: Data(text.utf8)), case let .word(verb)? = said.first else { return Heard() }
        let about: String? = if said.count > 1, case let .word(w) = said[1] { w } else { nil }
        switch verb {
        case "AUTH":
            guard let challenge = about, let who = try? NostrEvent(createdAt: clock(), kind: 22242, tags: [["relay", url], ["challenge", challenge]], content: "").signed(by: me)
            else { return Heard() }
            saidWhoIAm = who.id
            return Heard(answer: Self.message("AUTH", who))
        case "OK":
            if about != nil, about == saidWhoIAm, said.count > 2, case .yes(true) = said[2] { return Heard(answer: hello) }
        case "EOSE" where about == Self.subscription: listening = true
        case "CLOSED" where about == Self.subscription: listening = false
        case "EVENT" where about == Self.subscription:
            // Its ID counts only once it is its own: another relay may bring the real one.
            guard said.count > 2, case let .event(wrap) = said[2], wrap.kind == GiftWrap.ephemeral, let to = wrap.tag("p"), to.count > 1, to[1] == me.publicKeyHex, wrap.verify()
            else { return Heard() }
            return Heard(wrap: wrap)
        default: break
        }
        return Heard()
    }
}

/// The line over the shop's relays (docs/03 §8.2): connected to all of them, so that one that is down is
/// not missed, for as long as the app is on screen.
@MainActor public final class RelayLine: Line {
    private let me: NostrKeys
    private let dial: @Sendable (URL) -> RelaySocket
    private let clock: @Sendable () -> Int64
    private let firstWait: Duration
    private let longestWait: Duration
    private let pingEvery: Duration
    private var listening: [String: RelaySocket] = [:]
    public private(set) var up = false
    public var changed: (() -> Void)?
    public let heard: AsyncStream<NostrEvent>
    private let passOn: AsyncStream<NostrEvent>.Continuation
    private var passed: [String] = []
    private var wakes = 0
    private var naps: [UUID: Task<Void, Never>] = [:]

    public init(me: NostrKeys, dial: @escaping @Sendable (URL) -> RelaySocket = { SystemSocket($0) }, clock: @escaping @Sendable () -> Int64 = { Int64(Date().timeIntervalSince1970) },
                firstWait: Duration = .seconds(1), longestWait: Duration = .seconds(30), pingEvery: Duration = .seconds(20)) {
        self.me = me
        self.dial = dial
        self.clock = clock
        self.firstWait = firstWait
        self.longestWait = longestWait
        self.pingEvery = pingEvery
        (heard, passOn) = AsyncStream.makeStream(of: NostrEvent.self, bufferingPolicy: .bufferingNewest(64))
    }

    deinit { passOn.finish() }

    public func send(_ wrap: NostrEvent) {
        let text = RelayTalk.message("EVENT", wrap)
        listening.values.forEach { $0.send(text) }
    }

    public func wake() {
        wakes += 1
        naps.values.forEach { $0.cancel() }
    }

    public func stay(_ relays: [String]) async {
        await withTaskGroup(of: Void.self) { group in
            for relay in Set(relays) { group.addTask { await self.hold(relay) } }
        }
    }

    private func hold(_ relay: String) async {
        var wait = firstWait
        while !Task.isCancelled {
            let woken = wakes
            if await connect(relay) { wait = firstWait }
            // Not all phones at the same moment, when a relay comes back.
            if wakes == woken { await nap(wait + wait * Double.random(in: 0...0.25)) }
            wait = min(wait * 2, longestWait)
        }
    }

    /// Waits, unless somebody wakes it.
    private func nap(_ time: Duration) async {
        let id = UUID()
        let sleep = Task { _ = try? await Task.sleep(for: time) }
        naps[id] = sleep
        await withTaskCancellationHandler { await sleep.value } onCancel: { sleep.cancel() }
        naps[id] = nil
    }

    /// One connection, for as long as it lasts; whether the relay ever listened. What a relay says is
    /// read off the main thread, however much it says.
    private nonisolated func connect(_ relay: String) async -> Bool {
        guard let url = URL(string: relay), let scheme = url.scheme, ["ws", "wss"].contains(scheme) else { return false } // not an address: the others may be
        let socket = dial(url)
        let listened = await withTaskCancellationHandler {
            await withTaskGroup(of: Void.self) { group in
                group.addTask { await self.watch(socket) }
                var talk = RelayTalk(url: relay, me: me, clock: clock)
                var listened = false
                socket.send(talk.hello)
                while let text = try? await socket.receive() {
                    let said = talk.hear(text)
                    if let answer = said.answer { socket.send(answer) }
                    await mark(relay, socket, talk.listening)
                    listened = listened || talk.listening
                    if let wrap = said.wrap { await pass(wrap) }
                }
                group.cancelAll()
                return listened
            }
        } onCancel: { socket.close() }
        socket.close()
        await mark(relay, socket, false)
        return listened
    }

    /// Notices a connection that died without a word, as they do when the phone changes networks.
    private nonisolated func watch(_ socket: RelaySocket) async {
        while true {
            let pong = Flag()
            socket.ping { pong.raise() }
            guard (try? await Task.sleep(for: pingEvery)) != nil else { return }
            if !pong.isUp { return socket.close() }
        }
    }

    private func mark(_ relay: String, _ socket: RelaySocket, _ listens: Bool) {
        if listens { listening[relay] = socket } else if listening[relay] === socket { listening[relay] = nil }
        guard up == listening.isEmpty else { return }
        up.toggle()
        changed?()
    }

    /// Several relays bring the same wrap: it is heard once.
    private func pass(_ wrap: NostrEvent) {
        guard !passed.contains(wrap.id) else { return }
        passed.append(wrap.id)
        if passed.count > Self.remembered { passed.removeFirst() }
        passOn.yield(wrap)
    }

    private static let remembered = 512
}

private final class Flag: @unchecked Sendable {
    private let lock = NSLock()
    private var up = false
    var isUp: Bool { lock.withLock { up } }
    func raise() { lock.withLock { up = true } }
}
