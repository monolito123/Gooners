import Crypto
import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
import XCTest
@testable import GoonersPayKit

/// The children of a DER element's value, each as (tag, the whole element, its value).
private func children(_ der: Data) -> [(tag: UInt8, element: Data, value: Data)] {
    let b = [UInt8](der)
    var out: [(UInt8, Data, Data)] = []
    var i = 0
    while i + 1 < b.count {
        var len = Int(b[i + 1]), head = 2
        if len & 0x80 != 0 {
            let n = len & 0x7F
            len = b[(i + 2)..<(i + 2 + n)].reduce(0) { $0 << 8 | Int($1) }
            head += n
        }
        out.append((b[i], Data(b[i..<(i + head + len)]), Data(b[(i + head)..<(i + head + len)])))
        i += head + len
    }
    return out
}

private final class Recorded: @unchecked Sendable {
    private let lock = NSLock()
    private var all: [URLRequest] = []
    func add(_ r: URLRequest) { lock.withLock { all.append(r) } }
    var requests: [URLRequest] { lock.withLock { all } }
}

final class TerminalCertificateTests: XCTestCase {
    /// The request the platform's terminal CA reads (docs/05 §2.4): PKCS #10, signed with the key
    /// it names. The Go platform parses this same request in the sandbox test.
    func testTheCSRIsAPKCS10RequestSignedByTheKeyItNames() throws {
        let key = P256.Signing.PrivateKey()
        let pem = try TerminalCertificate.csr(terminalID: "T0000001", publicKey: key.publicKey) { try key.signature(for: $0).derRepresentation }
        let lines = pem.split(separator: "\n")
        XCTAssertEqual(lines.first, "-----BEGIN CERTIFICATE REQUEST-----")
        XCTAssertEqual(lines.last, "-----END CERTIFICATE REQUEST-----")
        XCTAssertTrue(lines.allSatisfy { $0.count <= 64 })
        let der = try XCTUnwrap(Data(base64Encoded: lines.dropFirst().dropLast().joined()))

        let request = children(der)
        XCTAssertEqual(request.count, 1)
        let parts = children(request[0].value)
        XCTAssertEqual(parts.count, 3)
        let (info, algorithm, signature) = (parts[0], parts[1], parts[2])
        XCTAssertEqual(algorithm.element.hex, "300a06082a8648ce3d040302") // ecdsa-with-SHA256
        XCTAssertEqual(signature.tag, 0x03)
        XCTAssertEqual(signature.value.first, 0) // no unused bits
        let sig = try P256.Signing.ECDSASignature(derRepresentation: signature.value.dropFirst())
        XCTAssertTrue(key.publicKey.isValidSignature(sig, for: info.element))

        let fields = children(info.value)
        XCTAssertEqual(fields.count, 4)
        XCTAssertEqual(fields[0].element.hex, "020100") // version 1
        XCTAssertTrue(fields[1].element.hex.contains("0603550403" + "0c08" + Data("T0000001".utf8).hex)) // CN, UTF8String
        XCTAssertEqual(fields[2].element, key.publicKey.derRepresentation)
        XCTAssertEqual(fields[3].element.hex, "a000") // no attributes
    }

    func testCertificatesComeOutOfPEMInOrder() {
        let first = Data((0..<100).map { UInt8($0) }), second = Data([0x30, 0x03, 0x02, 0x01, 0x05])
        func block(_ d: Data) -> String {
            let b64 = Array(d.base64EncodedString())
            let lines = stride(from: 0, to: b64.count, by: 64).map { String(b64[$0..<min($0 + 64, b64.count)]) }
            return "-----BEGIN CERTIFICATE-----\r\n" + lines.joined(separator: "\r\n") + "\r\n-----END CERTIFICATE-----\r\n"
        }
        XCTAssertEqual(TerminalCertificate.certificates(pem: block(first) + block(second)), [first, second])
        XCTAssertEqual(TerminalCertificate.certificates(pem: "nothing here"), [])
    }

    /// With its certificate the terminal speaks for itself: card sales and renewals go to the
    /// terminal host without the session, and each sale still carries its App Attest assertion.
    func testCardSalesAndRenewalsGoToTheTerminalHost() async throws {
        let seen = Recorded()
        let link = TerminalLink(url: "https://terminal.goonerspay.example/") { req in
            seen.add(req)
            let json = req.url?.path == "/v1/terminal/authorizations"
                ? #"{"status":"approved","payment_intent_id":"pi_1","authorization_code":"A1B2C3"}"#
                : #"{"terminal_id":"T0000001","merchant_id":"m_1","status":"active","certificate":"PEM","certificate_sha256":"ab","terminal_url":"https://terminal.goonerspay.example"}"#
            return (Data(json.utf8), HTTPURLResponse(url: req.url!, statusCode: 200, httpVersion: nil, headerFields: nil)!)
        }
        let api = GoonersPayAPI(baseURL: "https://api.goonerspay.example")
        let session = Session(sessionToken: "token", tokenType: "DPoP", expiresIn: 3600, merchantId: "m_1", deviceId: "d_1",
                              terminalId: "T0000001", accountId: "acc_1")
        let authed = api.authed(deviceKey: { throw URLError(.userAuthenticationRequired) }, dpop: SoftwareP256Signer(), session: session,
                                terminal: { link })
        await authed.signAuthorizations { Data("assertion over ".utf8) + $0 }

        let sale = TerminalAuthorization(paymentIntentId: "pi_1", terminalId: "T0000001", stan: "000001", emvApplication: "A0000000041010",
                                         localTime: "2026-12-20T12:00:00Z", sred: Sred(format: "tr31", ksn: "ffff", ciphertext: "AA=="))
        let result = try await authed.authorize(sale)
        XCTAssertEqual(result.status, "approved")
        XCTAssertEqual(result.authorizationCode, "A1B2C3")
        let renewed = try await api.renewTerminal(link, terminalID: "T0000001", CertificateRequest(csr: "CSR"))
        XCTAssertEqual(renewed.terminalUrl, "https://terminal.goonerspay.example")

        let sent = seen.requests
        XCTAssertEqual(sent.map { $0.url?.absoluteString }, ["https://terminal.goonerspay.example/v1/terminal/authorizations",
                                                             "https://terminal.goonerspay.example/v1/terminals/T0000001/certificate"])
        for r in sent {
            XCTAssertNil(r.value(forHTTPHeaderField: "Authorization"))
            XCTAssertNil(r.value(forHTTPHeaderField: "DPoP"))
            XCTAssertNotNil(r.value(forHTTPHeaderField: "Idempotency-Key"))
        }
        let body = try XCTUnwrap(sent[0].httpBody)
        XCTAssertEqual(try GoonersPayAPI.decoder.decode(TerminalAuthorization.self, from: body), sale)
        XCTAssertEqual(sent[0].value(forHTTPHeaderField: "App-Attest-Assertion"), (Data("assertion over ".utf8) + sha256(body)).base64EncodedString())
        XCTAssertEqual(sent[1].httpBody, Data(#"{"csr":"CSR"}"#.utf8))
    }

    func testOnlyADeviceWithATerminalAsksForACertificate() async throws {
        let api = GoonersPayAPI(baseURL: "https://api.goonerspay.example")
        let session = Session(sessionToken: "token", tokenType: "DPoP", expiresIn: 3600, merchantId: "m_1", deviceId: "d_1", accountId: "acc_1")
        let authed = api.authed(deviceKey: { throw URLError(.userAuthenticationRequired) }, dpop: SoftwareP256Signer(), session: session)
        do {
            _ = try await authed.certifyTerminal(CertificateRequest(csr: "CSR"))
            XCTFail("a device without a terminal asked for a certificate")
        } catch TerminalCertificate.Failure.noTerminal {}
    }
}
