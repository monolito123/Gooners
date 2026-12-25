import Crypto
import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
#if canImport(Security)
import Security
#endif

/// The terminal's mutual-TLS certificate (docs/05 §2.4). The phone generates the terminal key in
/// its Secure Enclave and sends a CSR for it. The platform answers with a 30-day client
/// certificate for the phone's terminal ID. Card sales then go to the terminal host over mutual
/// TLS with that key, each still signed by App Attest. Only the request's format and the TLS link
/// live here: the key and its keychain identity are the app's, and a software key serves the
/// tests.
public enum TerminalCertificate {
    /// Renew once a third of the 30 days is left, as the platform expects (docs/02 §8).
    public static let renewWithin: TimeInterval = 10 * 24 * 3600

    public enum Failure: Error, Sendable {
        /// The session's device has no terminal: it cannot take card sales.
        case noTerminal
    }

    /// A PKCS #10 request (PEM) for `publicKey`. `sign` signs it with the private key and returns
    /// a DER ECDSA signature over SHA-256 of what it is given (ecdsa-with-SHA256). The platform
    /// names the certificate after the terminal; the request's subject only says which.
    public static func csr(terminalID: String, publicKey: P256.Signing.PublicKey, sign: (Data) throws -> Data) rethrows -> String {
        let name = der(0x30, der(0x31, der(0x30, commonName + der(0x0C, Data(terminalID.utf8)))))
        let info = der(0x30, der(0x02, Data([0])) + name + publicKey.derRepresentation + der(0xA0, Data()))
        let request = der(0x30, info + der(0x30, ecdsaWithSHA256) + der(0x03, Data([0]) + (try sign(info))))
        return pem("CERTIFICATE REQUEST", request)
    }

    /// The DER certificates of a PEM text, in order.
    public static func certificates(pem: String) -> [Data] {
        pem.components(separatedBy: "-----BEGIN CERTIFICATE-----").dropFirst().compactMap { block in
            guard let body = block.components(separatedBy: "-----END CERTIFICATE-----").first else { return nil }
            return Data(base64Encoded: String(body.filter { !$0.isWhitespace }))
        }
    }

    // DER-encoded OIDs: id-at-commonName (2.5.4.3) and ecdsa-with-SHA256 (1.2.840.10045.4.3.2).
    private static let commonName = Data([0x06, 0x03, 0x55, 0x04, 0x03])
    private static let ecdsaWithSHA256 = Data([0x06, 0x08, 0x2A, 0x86, 0x48, 0xCE, 0x3D, 0x04, 0x03, 0x02])

    private static func pem(_ type: String, _ der: Data) -> String {
        let b64 = Array(der.base64EncodedString())
        let lines = stride(from: 0, to: b64.count, by: 64).map { String(b64[$0..<min($0 + 64, b64.count)]) }
        return "-----BEGIN \(type)-----\n" + lines.joined(separator: "\n") + "\n-----END \(type)-----\n"
    }
}

/// How a request reaches a host and what comes back.
public typealias HTTPTransport = @Sendable (URLRequest) async throws -> (Data, URLResponse)

/// The terminal host (docs/05 §2.4): where card sales go over mutual TLS, and the transport
/// that presents the terminal's certificate. In production a card sale needs it; the sandbox
/// also takes one sent with the session.
public struct TerminalLink: Sendable {
    public let url: String
    let transport: HTTPTransport

    public init(url: String, transport: @escaping HTTPTransport) {
        var u = url
        while u.hasSuffix("/") { u.removeLast() }
        self.url = u
        self.transport = transport
    }

    /// A link over `session`, whose delegate presents the terminal's certificate when asked.
    public init(url: String, session: URLSession) {
        self.init(url: url) { try await session.data(for: $0) }
    }
}

#if canImport(Security)
extension TerminalLink {
    /// A link that presents `identity` (the terminal key and its certificate) to the terminal
    /// host, whose own certificate the system's roots vouch for.
    public static func mutualTLS(url: String, identity: SecIdentity) -> TerminalLink {
        let config = URLSessionConfiguration.ephemeral // no cookies, no cache on disk
        config.timeoutIntervalForRequest = 30 // a card authorization may take the host's full timeout
        config.httpShouldSetCookies = false
        config.urlCache = nil
        config.tlsMinimumSupportedProtocolVersion = .TLSv13 // what the terminal host accepts
        let delegate = TerminalTLSDelegate(identity: identity)
        return TerminalLink(url: url, session: URLSession(configuration: config, delegate: delegate, delegateQueue: nil))
    }
}

/// Answers the terminal host's request for a client certificate with the terminal's identity,
/// and refuses redirects.
private final class TerminalTLSDelegate: NSObject, URLSessionTaskDelegate, @unchecked Sendable {
    private let identity: SecIdentity

    init(identity: SecIdentity) { self.identity = identity }

    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping @Sendable (URLRequest?) -> Void) {
        completionHandler(nil)
    }

    func urlSession(_ session: URLSession, didReceive challenge: URLAuthenticationChallenge,
                    completionHandler: @escaping @Sendable (URLSession.AuthChallengeDisposition, URLCredential?) -> Void) {
        guard challenge.protectionSpace.authenticationMethod == NSURLAuthenticationMethodClientCertificate else {
            return completionHandler(.performDefaultHandling, nil)
        }
        completionHandler(.useCredential, URLCredential(identity: identity, certificates: nil, persistence: .forSession))
    }
}
#endif
