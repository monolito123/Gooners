import CryptoKit
import Foundation
import GoonersPayKit
import Security

/// The terminal's mutual-TLS certificate on this iPhone (docs/05 §2.4). The key is a P-256 key
/// in the Secure Enclave, kept as a keychain item so the TLS stack can sign with it. The
/// certificate the platform issues for it joins it in the keychain, and the two make the
/// identity URLSession presents to the terminal host. Card sales then go there over mutual TLS.
/// The first certificate is asked for with the session; later ones are renewals over the
/// mutual-TLS connection, once a third of the 30 days is left.
///
/// Unlike Android's, the key comes without an attestation: Apple attests no key outside App
/// Attest and managed devices. The App Attest assertion on every sale is what ties the sale to
/// the genuine app. The simulator has no Secure Enclave: there the key is a software keychain
/// key, which is only acceptable for development.
final class TerminalCertificates: @unchecked Sendable {
    private static let tag = Data("br.com.gooners.pay.terminal".utf8)
    private static let label = "br.com.gooners.pay.terminal"

    private enum Keys {
        // Public facts only: the key and the certificate's identity live in the keychain.
        static let keyTerminal = "terminal_key_for", terminal = "terminal_cert_for", certificate = "terminal_certificate",
                   url = "terminal_url", expires = "terminal_cert_expires"
        static let all = [keyTerminal, terminal, certificate, url, expires]
    }

    private let defaults: UserDefaults
    private let lock = NSLock()
    private var cached: TerminalLink?
    private var inflight: Task<Void, Error>?

    init(defaults: UserDefaults = .standard) { self.defaults = defaults }

    /// The terminal host, while this phone holds a valid certificate the platform said where to use.
    func link() -> TerminalLink? {
        lock.withLock {
            // An expired certificate is no link: the next renewal then asks with the session.
            guard let expires = defaults.object(forKey: Keys.expires) as? Date, expires > Date() else { return nil }
            if let cached { return cached }
            guard let url = defaults.string(forKey: Keys.url), !url.isEmpty, let der = defaults.data(forKey: Keys.certificate),
                  let identity = Self.identity(certificate: der) else { return nil }
            let link = TerminalLink.mutualTLS(url: url, identity: identity)
            cached = link
            return link
        }
    }

    /// Makes sure the terminal holds a certificate with time left. Errors are the caller's: a
    /// platform without a terminal CA answers 501, and its sandbox takes sales with the session.
    func ensure(api: GoonersPayAPI, authed: GoonersPayAPI.Authed) async throws {
        let task: Task<Void, Error> = lock.withLock {
            if let inflight { return inflight }
            let task = Task { try await self.refresh(api: api, authed: authed) }
            inflight = task
            return task
        }
        defer { lock.withLock { inflight = nil } }
        try await task.value
    }

    private func refresh(api: GoonersPayAPI, authed: GoonersPayAPI.Authed) async throws {
        guard let terminalID = await authed.session.terminalId else { return }
        let (sameTerminal, expires) = lock.withLock {
            (defaults.string(forKey: Keys.terminal) == terminalID, defaults.object(forKey: Keys.expires) as? Date)
        }
        if sameTerminal, let expires, expires.timeIntervalSinceNow > TerminalCertificate.renewWithin { return }
        let current = sameTerminal ? link() : nil
        let request = try Self.request(key(for: terminalID), terminalID: terminalID)
        let issued = if let current {
            try await api.renewTerminal(current, terminalID: terminalID, request)
        } else {
            try await authed.certifyTerminal(request)
        }
        guard let der = issued.certificate.flatMap({ TerminalCertificate.certificates(pem: $0).first }),
              let until = issued.certificateExpiresAt.flatMap({ ISO8601DateFormatter().date(from: $0) }) else {
            throw VaultError.crypto("A plataforma não emitiu o certificado do terminal.")
        }
        try Self.store(certificate: der)
        lock.withLock {
            defaults.set(terminalID, forKey: Keys.terminal)
            defaults.set(der, forKey: Keys.certificate)
            defaults.set(issued.terminalUrl ?? "", forKey: Keys.url) // none: the platform names no terminal host, sales keep the session
            defaults.set(until, forKey: Keys.expires)
            cached = nil
        }
    }

    /// This terminal's key, made for it when missing or made for another terminal.
    private func key(for terminalID: String) throws -> SecKey {
        if lock.withLock({ defaults.string(forKey: Keys.keyTerminal) }) == terminalID, let key = Self.storedKey() { return key }
        forget()
        let key = try Self.generate()
        lock.withLock { defaults.set(terminalID, forKey: Keys.keyTerminal) }
        return key
    }

    /// Forgets the key and the certificate: unpairing this phone.
    func forget() {
        lock.withLock {
            cached = nil
            Keys.all.forEach(defaults.removeObject(forKey:))
        }
        SecItemDelete([kSecClass as String: kSecClassKey, kSecAttrApplicationTag as String: Self.tag] as CFDictionary)
        SecItemDelete([kSecClass as String: kSecClassCertificate, kSecAttrLabel as String: Self.label] as CFDictionary)
    }

    // MARK: keychain

    /// A CSR for `key`, signed in the Secure Enclave.
    private static func request(_ key: SecKey, terminalID: String) throws -> CertificateRequest {
        var error: Unmanaged<CFError>?
        guard let pub = SecKeyCopyPublicKey(key), let x963 = SecKeyCopyExternalRepresentation(pub, &error) as Data? else {
            throw VaultError.crypto(error?.takeRetainedValue().localizedDescription ?? "terminal key")
        }
        let csr = try TerminalCertificate.csr(terminalID: terminalID, publicKey: P256.Signing.PublicKey(x963Representation: x963)) { info in
            guard let signature = SecKeyCreateSignature(key, .ecdsaSignatureMessageX962SHA256, info as CFData, &error) as Data? else {
                throw VaultError.crypto(error?.takeRetainedValue().localizedDescription ?? "terminal key")
            }
            return signature
        }
        return CertificateRequest(csr: csr)
    }

    private static func generate() throws -> SecKey {
        var error: Unmanaged<CFError>?
        var attributes: [String: Any] = [
            kSecAttrKeyType as String: kSecAttrKeyTypeECSECPrimeRandom,
            kSecAttrKeySizeInBits as String: 256,
        ]
        var privateAttributes: [String: Any] = [
            kSecAttrIsPermanent as String: true,
            kSecAttrApplicationTag as String: tag,
            kSecAttrLabel as String: label,
        ]
        #if targetEnvironment(simulator)
        privateAttributes[kSecAttrAccessible as String] = kSecAttrAccessibleWhenUnlockedThisDeviceOnly
        #else
        // Signing needs no Face ID: the TLS handshake of every sale uses the key.
        guard let access = SecAccessControlCreateWithFlags(nil, kSecAttrAccessibleWhenUnlockedThisDeviceOnly, .privateKeyUsage, &error) else {
            throw VaultError.crypto(error?.takeRetainedValue().localizedDescription ?? "access control")
        }
        attributes[kSecAttrTokenID as String] = kSecAttrTokenIDSecureEnclave
        privateAttributes[kSecAttrAccessControl as String] = access
        #endif
        attributes[kSecPrivateKeyAttrs as String] = privateAttributes
        guard let key = SecKeyCreateRandomKey(attributes as CFDictionary, &error) else {
            throw VaultError.crypto(error?.takeRetainedValue().localizedDescription ?? "Secure Enclave")
        }
        return key
    }

    private static func storedKey() -> SecKey? {
        var item: CFTypeRef?
        let status = SecItemCopyMatching([
            kSecClass as String: kSecClassKey,
            kSecAttrApplicationTag as String: tag,
            kSecAttrKeyType as String: kSecAttrKeyTypeECSECPrimeRandom,
            kSecReturnRef as String: true,
        ] as CFDictionary, &item)
        guard status == errSecSuccess, let item, CFGetTypeID(item) == SecKeyGetTypeID() else { return nil }
        return (item as! SecKey)
    }

    /// Replaces the terminal's certificate in the keychain, where it pairs with its key.
    private static func store(certificate der: Data) throws {
        guard let certificate = SecCertificateCreateWithData(nil, der as CFData) else { throw VaultError.crypto("Certificado do terminal inválido.") }
        SecItemDelete([kSecClass as String: kSecClassCertificate, kSecAttrLabel as String: label] as CFDictionary)
        let status = SecItemAdd([
            kSecClass as String: kSecClassCertificate,
            kSecValueRef as String: certificate,
            kSecAttrLabel as String: label,
            kSecAttrAccessible as String: kSecAttrAccessibleWhenUnlockedThisDeviceOnly,
        ] as CFDictionary, nil)
        guard status == errSecSuccess else { throw VaultError.keychain(status) }
    }

    /// The keychain identity whose certificate is `der`: the certificate with its key.
    private static func identity(certificate der: Data) -> SecIdentity? {
        var items: CFTypeRef?
        let status = SecItemCopyMatching([
            kSecClass as String: kSecClassIdentity,
            kSecReturnRef as String: true,
            kSecMatchLimit as String: kSecMatchLimitAll,
        ] as CFDictionary, &items)
        guard status == errSecSuccess, let identities = items as? [SecIdentity] else { return nil }
        return identities.first { identity in
            var certificate: SecCertificate?
            return SecIdentityCopyCertificate(identity, &certificate) == errSecSuccess
                && certificate.map { SecCertificateCopyData($0) as Data } == der
        }
    }
}
