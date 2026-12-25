import Foundation
import XCTest
@testable import GoonersPayKit

/// A relay in memory: it may want to know who asks, passes on what comes, and can hang up or go quiet.
final class TestRelay: @unchecked Sendable {
    final class Socket: RelaySocket, @unchecked Sendable {
        private let relay: TestRelay
        private let (texts, says) = AsyncStream.makeStream(of: String.self)

        init(_ relay: TestRelay) { self.relay = relay }

        func say(_ text: String) { says.yield(text) }
        func over() { says.finish() }

        func send(_ text: String) { relay.hears(text, from: self) }
        func receive() async throws -> String {
            for await t in texts { return t }
            throw URLError(.networkConnectionLost)
        }
        func ping(_ answered: @escaping @Sendable () -> Void) { if !relay.quiet { answered() } }
        func close() {
            over()
            relay.left(self)
        }
    }

    let url: String
    private let asks: Bool
    private let lock = NSRecursiveLock()
    private var sockets: [Socket] = []
    private var known: Set<ObjectIdentifier> = []
    private var dialled = 0
    private var events: [NostrEvent] = []
    private var isDown = false
    private var isQuiet = false

    init(_ url: String, asks: Bool = true) {
        self.url = url
        self.asks = asks
    }

    /// How often it was dialled, and the connections to it now.
    var connections: Int { lock.withLock { dialled } }
    var open: Int { lock.withLock { sockets.count } }
    var got: [NostrEvent] { lock.withLock { events } }
    /// Nobody gets through.
    var down: Bool {
        get { lock.withLock { isDown } }
        set { lock.withLock { isDown = newValue } }
    }
    /// It gives no sign of life.
    var quiet: Bool {
        get { lock.withLock { isQuiet } }
        set { lock.withLock { isQuiet = newValue } }
    }

    func dial() -> RelaySocket {
        let s = Socket(self)
        lock.withLock {
            dialled += 1
            if isDown { return s.over() }
            sockets.append(s)
            if asks { s.say(#"["AUTH","challenge-\#(dialled)"]"#) } else { known.insert(ObjectIdentifier(s)) }
        }
        return s
    }

    private struct Said: Decodable {
        var verb: String
        var event: NostrEvent?

        init(from decoder: Decoder) throws {
            var c = try decoder.unkeyedContainer()
            verb = try c.decode(String.self)
            event = try? c.decode(NostrEvent.self)
        }
    }

    private func hears(_ text: String, from s: Socket) {
        lock.withLock {
            guard sockets.contains(where: { $0 === s }), let said = try? JSONDecoder().decode(Said.self, from: Data(text.utf8)) else { return }
            switch said.verb {
            case "AUTH":
                known.insert(ObjectIdentifier(s))
                s.say(#"["OK","\#(said.event?.id ?? "")",true,""]"#)
            case "REQ": s.say(known.contains(ObjectIdentifier(s)) ? #"["EOSE","shop"]"# : #"["CLOSED","shop","auth-required: "]"#)
            case "EVENT": events.append(said.event!)
            default: break
            }
        }
    }

    private func left(_ s: Socket) { lock.withLock { sockets.removeAll { $0 === s } } }

    func passes(_ e: NostrEvent) { lock.withLock { sockets.last?.say(#"["EVENT","shop",\#(e.json())]"#) } }
    func hangUp() {
        lock.withLock {
            sockets.last?.over()
            _ = sockets.popLast()
        }
    }
}

/// A phone's line to the shop's relays (docs/03 §4.6, §8.2).
final class RelaysTests: XCTestCase {
    private let me = NostrKeys.generate()

    private func wrapFor(_ k: NostrKeys, _ text: String = "oi") throws -> NostrEvent {
        let a = NostrKeys.generate()
        return try GiftWrap.wrap(NostrEvent(createdAt: 1, kind: 1, tags: [], content: text).signed(by: a), author: a, to: k.publicKeyHex)
    }

    func testARelayIsToldWhoAsksAndAskedAgain() throws {
        let url = "wss://relay.example/"
        var talk = RelayTalk(url: url, me: me) { 1_793_295_730 }
        XCTAssertEqual(##"["REQ","shop",{"kinds":[21059],"#p":["\##(me.publicKeyHex)"]}]"##, talk.hello)
        XCTAssertNil(talk.hear(#"["CLOSED","shop","auth-required: say who you are"]"#).answer)
        XCTAssertFalse(talk.listening)
        let auth = try XCTUnwrap(talk.hear(#"["AUTH","c-1"]"#).answer)
        XCTAssertTrue(auth.hasPrefix(#"["AUTH",{"#) && auth.hasSuffix("}]"))
        let who = try JSONDecoder().decode(NostrEvent.self, from: Data(auth.dropFirst(8).dropLast().utf8))
        XCTAssertTrue(who.verify())
        XCTAssertEqual([22242, 1_793_295_730], [Int64(who.kind), who.createdAt])
        XCTAssertEqual(me.publicKeyHex, who.pubkey)
        XCTAssertEqual([["relay", url], ["challenge", "c-1"]], who.tags)
        // Only the answer to that event, and only a yes, lets it ask again.
        XCTAssertNil(talk.hear(#"["OK","\#(String(repeating: "0", count: 64))",true,""]"#).answer)
        XCTAssertNil(talk.hear(#"["OK","\#(who.id)",false,"restricted: no"]"#).answer)
        XCTAssertEqual(talk.hello, talk.hear(#"["OK","\#(who.id)",true,""]"#).answer)
        XCTAssertFalse(talk.listening)
        _ = talk.hear(#"["EOSE","another"]"#)
        XCTAssertFalse(talk.listening)
        _ = talk.hear(#"["EOSE","shop"]"#)
        XCTAssertTrue(talk.listening)

        let wrap = try wrapFor(me)
        func brought(_ e: NostrEvent, _ sub: String = "shop") -> NostrEvent? { talk.hear(#"["EVENT","\#(sub)",\#(e.json())]"#).wrap }
        XCTAssertEqual(wrap, brought(wrap))
        XCTAssertNil(brought(wrap, "another"))
        XCTAssertNil(brought(try wrapFor(.generate())), "not for this phone")
        XCTAssertNil(brought(try NostrEvent(createdAt: 1, kind: 1, tags: wrap.tags, content: "").signed(by: me)), "not a wrap")
        var altered = wrap
        altered.content = "x"
        XCTAssertNil(brought(altered), "altered: another relay may bring the real one")
        for noise in ["", "{}", "[]", "[1]", #"["EVENT"]"#, #"["EVENT","shop",{}]"#, #"["AUTH"]"#, #"["NOTICE","hello"]"#, "not json"] {
            XCTAssertEqual(RelayTalk.Heard(), talk.hear(noise), noise)
            XCTAssertTrue(talk.listening, noise)
        }
        _ = talk.hear(#"["CLOSED","shop","error: shutting down"]"#)
        XCTAssertFalse(talk.listening)
    }

    @MainActor private final class Ear { var heard: [NostrEvent] = [] }

    @MainActor private func eventually(_ what: String, line: UInt = #line, _ yes: () -> Bool) async throws {
        for _ in 0..<4000 {
            if yes() { return }
            try await Task.sleep(for: .milliseconds(5))
        }
        XCTFail("waited in vain: \(what)", line: line)
    }

    @MainActor
    func testTheLineStaysUpWhileOneRelayDoes() async throws {
        let one = TestRelay("wss://one/"), two = TestRelay("wss://two/", asks: false)
        let line = RelayLine(me: me, dial: { $0.host == "one" ? one.dial() : two.dial() }, firstWait: .milliseconds(30), longestWait: .seconds(60), pingEvery: .milliseconds(200))
        var ups: [Bool] = []
        line.changed = { ups.append(line.up) }
        let ear = Ear()
        let listening = Task { for await e in line.heard { ear.heard.append(e) } }
        defer { listening.cancel() }
        XCTAssertFalse(line.up)
        line.send(try wrapFor(me)) // nobody to pass it on: nothing happens
        let staying = Task { await line.stay([one.url, two.url, one.url, "not an address", "https://relay.example/"]) }
        try await eventually("both listen") { line.up && one.open == 1 && two.open == 1 }
        try await Task.sleep(for: .milliseconds(100))
        XCTAssertEqual([1, 1], [one.connections, two.connections], "one connection to each relay")
        XCTAssertEqual([true], ups)

        // What both bring is heard once; what goes out goes to both.
        let wrap = try wrapFor(me), other = try wrapFor(me, "de novo")
        one.passes(wrap)
        two.passes(wrap)
        two.passes(other)
        try await eventually("two wraps") { ear.heard.count >= 2 }
        try await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual([wrap.id, other.id].sorted(), ear.heard.map(\.id).sorted())
        let mine = try wrapFor(.generate())
        line.send(mine)
        XCTAssertEqual([[mine], [mine]], [one.got, two.got])

        // One goes away: the other is enough, and the first is tried again.
        one.hangUp()
        try await eventually("the first again") { one.connections == 2 }
        XCTAssertTrue(line.up)
        try await eventually("it listens") { one.open == 1 }
        two.down = true
        two.hangUp()
        try await eventually("the second is tried") { two.connections >= 4 }
        XCTAssertTrue(line.up)
        one.down = true
        one.hangUp()
        try await eventually("nobody") { !line.up }
        XCTAssertEqual(ups.indices.map { $0 % 2 == 0 }, ups, "each change is told once")

        // Left alone it waits longer each time; somebody who waits has it try at once.
        try await eventually("tried again") { one.connections >= 5 }
        try await Task.sleep(for: .milliseconds(200))
        XCTAssertLessThan(one.connections, 12)
        one.down = false
        line.wake()
        try await eventually("back") { line.up }

        // A connection that gives no sign of life is given up, and another one made.
        let before = one.connections
        one.quiet = true
        try await eventually("the connection is over") { one.connections > before }
        one.quiet = false
        try await eventually("and another is there") { line.up }

        // The app leaves the screen: no connection stays behind.
        staying.cancel()
        try await eventually("nobody") { !line.up && one.open == 0 }
        let tried = one.connections
        try await Task.sleep(for: .milliseconds(200))
        XCTAssertEqual(tried, one.connections)
    }
}
