#if canImport(Network)
import Foundation
import Network
import XCTest
@testable import GoonersPayKit

/// A relay on this Mac that passes every event on to everybody who asked for anything.
private final class LocalRelay: @unchecked Sendable {
    private let queue = DispatchQueue(label: "relay")
    private let listener: NWListener
    private var connections: [NWConnection] = []

    init() throws {
        let parameters = NWParameters.tcp
        parameters.requiredInterfaceType = .loopback
        let socket = NWProtocolWebSocket.Options()
        socket.autoReplyPing = true
        parameters.defaultProtocolStack.applicationProtocols.insert(socket, at: 0)
        listener = try NWListener(using: parameters)
    }

    /// Its address, once it listens.
    func start() async throws -> String {
        listener.newConnectionHandler = { [weak self] c in
            guard let self else { return c.cancel() }
            connections.append(c)
            c.start(queue: queue)
            hear(c)
        }
        let port: UInt16 = try await withCheckedThrowingContinuation { ready in
            listener.stateUpdateHandler = { [listener] state in
                switch state {
                case .ready:
                    listener.stateUpdateHandler = nil
                    ready.resume(returning: listener.port?.rawValue ?? 0)
                case let .failed(error):
                    listener.stateUpdateHandler = nil
                    ready.resume(throwing: error)
                default: break
                }
            }
            listener.start(queue: queue)
        }
        return "ws://127.0.0.1:\(port)/"
    }

    private func hear(_ c: NWConnection) {
        c.receiveMessage { [weak self] data, _, _, error in
            guard let self, error == nil, let data else { return }
            let text = String(decoding: data, as: UTF8.self)
            if text.hasPrefix(#"["REQ""#) { say(#"["EOSE","shop"]"#, to: c) }
            if text.hasPrefix(#"["EVENT","#) { connections.forEach { self.say(#"["EVENT","shop","# + text.dropFirst(9), to: $0) } }
            hear(c)
        }
    }

    private func say(_ text: String, to c: NWConnection) {
        let context = NWConnection.ContentContext(identifier: "text", metadata: [NWProtocolWebSocket.Metadata(opcode: .text)])
        c.send(content: Data(text.utf8), contentContext: context, isComplete: true, completion: .contentProcessed { _ in })
    }

    /// Ends every connection, as a relay that is started again.
    func hangUp() {
        queue.sync {
            connections.forEach { $0.cancel() }
            connections = []
        }
    }

    func stop() {
        hangUp()
        listener.cancel()
    }
}

/// The system's WebSocket under a phone's line: it reaches a relay, and comes back after one that went away.
final class RelaySocketTests: XCTestCase {
    @MainActor private final class Ear { var heard: [NostrEvent] = [] }

    @MainActor private func eventually(_ what: String, line: UInt = #line, _ yes: () -> Bool) async throws {
        for _ in 0..<3000 {
            if yes() { return }
            try await Task.sleep(for: .milliseconds(10))
        }
        XCTFail("waited in vain: \(what)", line: line)
    }

    @MainActor
    func testTwoPhonesReachEachOtherOverARelay() async throws {
        let relay = try LocalRelay()
        let url = try await relay.start()
        defer { relay.stop() }
        let here = NostrKeys.generate(), there = NostrKeys.generate(), ear = Ear()
        let one = RelayLine(me: here, firstWait: .milliseconds(50), pingEvery: .milliseconds(200)), two = RelayLine(me: there, firstWait: .milliseconds(50), pingEvery: .milliseconds(200))
        let staying = [one, two].map { line in Task { await line.stay([url]) } }
        let listening = Task { for await e in two.heard { ear.heard.append(e) } }
        defer { (staying + [listening]).forEach { $0.cancel() } }
        func wrap(_ text: String) throws -> NostrEvent {
            try GiftWrap.wrap(NostrEvent(createdAt: 1, kind: 1, tags: [], content: text).signed(by: here), author: here, to: there.publicKeyHex)
        }
        try await eventually("both listen") { one.up && two.up }
        let first = try wrap("oi")
        one.send(first)
        try await eventually("it arrives") { ear.heard == [first] }
        try await Task.sleep(for: .milliseconds(500)) // its pings are answered: the connections stay
        XCTAssertTrue(one.up && two.up)

        relay.hangUp()
        try await eventually("the connections are over") { !one.up || !two.up }
        try await eventually("both listen again") { one.up && two.up }
        let second = try wrap("de novo")
        one.send(second)
        try await eventually("it arrives as well") { ear.heard == [first, second] }

        staying.forEach { $0.cancel() }
        try await eventually("nobody") { !one.up && !two.up }
    }
}
#endif
