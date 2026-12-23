import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
import XCTest
@testable import GoonersPayKit

/// What the phone did, in order.
private final class Diary: @unchecked Sendable {
    private let lock = NSLock()
    private var lines: [String] = []
    private var count = 0
    func write(_ s: String) { lock.withLock { lines.append(s) } }
    func next() -> Int { lock.withLock { count += 1; return count } }
    var entries: [String] { lock.withLock { lines } }
}

/// Answers the platform's requests from a closure instead of the network.
private final class Platform: URLProtocol {
    nonisolated(unsafe) static var answer: (@Sendable (URLRequest) -> (Int, String))?

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() {
        let (status, json) = Self.answer!(request)
        client?.urlProtocol(self, didReceive: HTTPURLResponse(url: request.url!, statusCode: status, httpVersion: "HTTP/1.1", headerFields: nil)!, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: Data(json.utf8))
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() {}

    static func session() -> URLSession {
        let c = URLSessionConfiguration.ephemeral
        c.protocolClasses = [Platform.self]
        return URLSession(configuration: c)
    }
}

final class AppAttestTests: XCTestCase {
    private static let login = #"{"session_token":"t2","token_type":"DPoP","expires_in":900,"merchant_id":"m_1","device_id":"d_1","terminal_id":"T0000001","account_id":"acc_1"}"#
    private static let old = Session(sessionToken: "t1", tokenType: "DPoP", expiresIn: 0, merchantId: "m_1", deviceId: "d_1", terminalId: "T0000001", accountId: "acc_1")

    /// The attested key's counter only goes up: a login and a card sale at the same moment reach
    /// the platform one after the other, in the order they were signed.
    func testSignedRequestsNeverOvertakeEachOther() async throws {
        let diary = Diary()
        Platform.answer = { req in
            guard req.url!.path == "/v1/auth/nostr" else { return (200, #"{"account_id":"acc_1","currency":"BRL","available":0,"pending":0}"#) }
            let n = req.value(forHTTPHeaderField: "App-Attest-Assertion").flatMap { Data(base64Encoded: $0) }.map { String(decoding: $0, as: UTF8.self) }
            Thread.sleep(forTimeInterval: 0.05)
            diary.write("arrived \(n ?? "unsigned")")
            return (200, Self.login)
        }
        let link = TerminalLink(url: "https://terminal.goonerspay.example") { req in
            let n = String(decoding: Data(base64Encoded: req.value(forHTTPHeaderField: "App-Attest-Assertion") ?? "") ?? Data(), as: UTF8.self)
            try await Task.sleep(nanoseconds: 50_000_000)
            diary.write("arrived \(n)")
            return (Data(#"{"status":"approved","payment_intent_id":"pi_1"}"#.utf8), HTTPURLResponse(url: req.url!, statusCode: 200, httpVersion: nil, headerFields: nil)!)
        }
        let authed = GoonersPayAPI(baseURL: "https://api.goonerspay.example", session: Platform.session()).authed(
            deviceKey: { NostrKeys.generate() }, dpop: SoftwareP256Signer(), session: Self.old,
            signer: { _ in
                let n = diary.next()
                diary.write("signed \(n)")
                return Data("\(n)".utf8)
            }, terminal: { link })
        let sale = TerminalAuthorization(paymentIntentId: "pi_1", terminalId: "T0000001", stan: "000001", emvApplication: "credit",
                                         localTime: "2026-12-22T12:00:00Z", sred: Sred(format: "tr31", ksn: "ffff", ciphertext: "AA=="))
        async let a = authed.authorize(sale)
        async let b = authed.entries() // the session is over: this one logs in first
        async let c = authed.authorize(sale)
        _ = try await (a, c)
        _ = try? await b
        XCTAssertEqual(diary.entries, ["signed 1", "arrived 1", "signed 2", "arrived 2", "signed 3", "arrived 3"])
    }

    /// An iPhone whose attested key is gone is told so, not that its password or network failed.
    func testAnUnsignedLoginIsRefusedForWhatItIs() async throws {
        Platform.answer = { _ in (403, #"{"status":403,"code":"assertion_invalid","detail":"app attest assertion: required"}"#) }
        let api = GoonersPayAPI(baseURL: "https://api.goonerspay.example", session: Platform.session())
        do {
            _ = try await api.login(device: NostrKeys.generate(), dpop: SoftwareP256Signer())
            XCTFail("the platform refused the login")
        } catch let e as APIError {
            XCTAssertTrue(e.attestationLost)
            XCTAssertFalse(e.deviceNotListed)
        }
        XCTAssertEqual(AppAttest.KeyLost().localizedDescription, Wording.attestationLost)
        XCTAssertTrue(Wording.attestationLost(owner: true).hasSuffix("digite um código de pareamento, feito em outro aparelho da loja ou pelo atendimento."))
        XCTAssertTrue(Wording.attestationLost(owner: false).hasPrefix(Wording.attestationLost + " Peça ao dono"))
    }

    /// A refused first login brings the challenge the evidence has to cover.
    func testTheChallengeComesWithTheRefusal() async throws {
        Platform.answer = { _ in (401, #"{"status":401,"code":"unauthorized","detail":"unauthorized: attestation_required: this device has not attested yet","attestation_challenge":"c0ffee"}"#) }
        let api = GoonersPayAPI(baseURL: "https://api.goonerspay.example", session: Platform.session())
        do {
            _ = try await api.login(device: NostrKeys.generate(), dpop: SoftwareP256Signer())
            XCTFail("the platform refused the login")
        } catch let e as APIError where e.attestationRequired {
            XCTAssertEqual(e.problem?.attestationChallenge, "c0ffee")
        }
    }
}
