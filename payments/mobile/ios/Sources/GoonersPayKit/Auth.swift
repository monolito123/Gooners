import Crypto
import Foundation

/// NIP-98 (kind 27235): the device signs the exact URL, method and body of its login, and of each
/// request that somebody has to confirm on the phone (docs/02 §3.2). That one is tied to the
/// request's Idempotency-Key, so sending it again repeats nothing.
public enum NIP98 {
    public static let kind = 27235

    public static func event(keys: NostrKeys, method: String, url: String, body: Data, createdAt: Int64, aux: Data? = nil,
                             idempotencyKey: String? = nil) throws -> NostrEvent {
        var tags = [["u", url], ["method", method], ["payload", sha256(body).hex]]
        if let idempotencyKey { tags.append(["idempotency-key", idempotencyKey]) }
        return try NostrEvent(createdAt: createdAt, kind: kind, tags: tags, content: "").signed(by: keys, aux: aux)
    }

    /// The value of the Authorization header, or of Step-Up: "Nostr " + base64(event JSON).
    public static func header(_ event: NostrEvent) -> String { "Nostr " + Data(event.json().utf8).base64EncodedString() }
}

/// A P-256 public key as a JSON Web Key.
public struct JWK: Codable, Sendable, Equatable {
    public var kty = "EC"
    public var crv = "P-256"
    public var x: String
    public var y: String

    public init(x: String, y: String) {
        self.x = x
        self.y = y
    }

    /// From an uncompressed point (0x04 ‖ X ‖ Y), what CryptoKit's x963Representation returns.
    public init(x963: Data) {
        precondition(x963.count == 65 && x963.first == 4)
        x = x963.subdata(in: 1..<33).base64URL
        y = x963.subdata(in: 33..<65).base64URL
    }

    /// RFC 7638 thumbprint: SHA-256 of the required members in lexicographic order.
    public func thumbprint() -> String { sha256("{\"crv\":\"\(crv)\",\"kty\":\"\(kty)\",\"x\":\"\(x)\",\"y\":\"\(y)\"}").base64URL }
}

/// Signs with a P-256 key that should never leave secure hardware (the Secure Enclave).
/// `sign` returns the raw 64-byte r‖s signature of SHA-256(data).
public protocol P256Signer: Sendable {
    var publicJWK: JWK { get }
    func sign(_ data: Data) throws -> Data
}

/// A software P-256 key: tests and the simulator, which has no Secure Enclave.
public struct SoftwareP256Signer: P256Signer {
    private let key: P256.Signing.PrivateKey
    public let publicJWK: JWK

    public init(key: P256.Signing.PrivateKey = .init()) {
        self.key = key
        publicJWK = JWK(x963: key.publicKey.x963Representation)
    }

    public func sign(_ data: Data) throws -> Data { try key.signature(for: data).rawRepresentation }
}

/// DPoP proofs (RFC 9449) that bind every request to the device's hardware key.
public enum DPoP {
    public static func proof(signer: P256Signer, method: String, url: String, accessToken: String?, now: Int64,
                             jti: String = Data.random(16).base64URL) throws -> String {
        let j = signer.publicJWK
        let header = "{\"typ\":\"dpop+jwt\",\"alg\":\"ES256\",\"jwk\":{\"kty\":\(jsonString(j.kty)),\"crv\":\(jsonString(j.crv)),\"x\":\(jsonString(j.x)),\"y\":\(jsonString(j.y))}}"
        var claims = "{\"jti\":\(jsonString(jti)),\"htm\":\(jsonString(method)),\"htu\":\(jsonString(htu(url))),\"iat\":\(now)"
        if let t = accessToken { claims += ",\"ath\":" + jsonString(sha256(t).base64URL) }
        claims += "}"
        let input = Data(header.utf8).base64URL + "." + Data(claims.utf8).base64URL
        return input + "." + (try signer.sign(Data(input.utf8))).base64URL
    }

    /// The URL a proof names: no query and no fragment (RFC 9449 §4.2).
    public static func htu(_ url: String) -> String {
        String(url.split(separator: "#", maxSplits: 1, omittingEmptySubsequences: false)[0]
            .split(separator: "?", maxSplits: 1, omittingEmptySubsequences: false)[0])
    }
}

/// The merchant root key's device authorization list (kind 17710, docs/03 §4.2).
public enum DeviceList {
    public static let kind = 17710
    public static let max = 20

    public struct Entry: Codable, Sendable, Equatable, Hashable {
        public var pubkeyHex: String
        public var platform: String
        public var label: String

        public init(pubkeyHex: String, platform: String, label: String) {
            self.pubkeyHex = pubkeyHex
            self.platform = platform
            self.label = label
        }
    }

    /// A phone the platform lists, as an entry of the next list.
    public static func entry(_ d: EnrolledDevice) throws -> Entry {
        Entry(pubkeyHex: try Bech32.decode(hrp: "npub", d.deviceNpub).hex, platform: d.platform, label: d.label ?? "")
    }

    /// The first list a phone signs as the owner's: itself, then the phones the owner still has (docs/03 §4.4).
    public static func first(own: Entry, stay: [Entry]) throws -> [Entry] {
        let list = [own] + stay.filter { $0.pubkeyHex != own.pubkeyHex }
        guard list.count <= max else { throw OwnerPhoneError.tooManyPhones }
        return list
    }

    public static func event(root: NostrKeys, merchantID: String, devices: [Entry], createdAt: Int64, aux: Data? = nil) throws -> NostrEvent {
        precondition((1...max).contains(devices.count), "a device list holds 1 to \(max) devices")
        var tags = [["v", "1"], ["merchant", merchantID]]
        for d in devices { tags.append(["device", d.pubkeyHex, d.platform, String(d.label.prefix(40)), String(createdAt)]) }
        return try NostrEvent(createdAt: createdAt, kind: kind, tags: tags, content: "").signed(by: root, aux: aux)
    }
}

/// Why a new phone cannot become the owner's yet, in words for the owner.
public enum OwnerPhoneError: LocalizedError, Equatable {
    case tooManyPhones, unreadableKey, anotherMerchantsKey, otherShopsCode, rootReplaced
    /// A copy with a password (KeyCopy).
    case weakPassword, passwordsDiffer, wrongPassword, brokenCopy

    public var errorDescription: String? {
        switch self {
        case .tooManyPhones: "Uma loja tem até \(DeviceList.max) aparelhos. Desmarque pelo menos um."
        case .unreadableKey: "A chave digitada não confere. Ela começa com nsec1: compare letra por letra com o papel."
        case .anotherMerchantsKey: "Esta não é a chave desta loja. Confira se é o papel ou a cópia certa."
        case .otherShopsCode: Wording.otherShop
        case .rootReplaced: Wording.otherRoot
        case .weakPassword: Wording.weakPassword
        case .passwordsDiffer: Wording.passwordsDiffer
        case .wrongPassword: Wording.wrongPassword
        case .brokenCopy: Wording.brokenCopy
        }
    }
}

/// The merchant's root key on a new phone: typed from the paper the owner wrote it on, or from a copy with a password (docs/03 §4.4).
public enum WrittenRootKey {
    /// The key, once its checksum and the merchant's npub match; `password` opens a copy. The caller wipes it.
    public static func read(_ typed: String, rootNpub: String, password: String = "") throws -> NostrKeys {
        let key: NostrKeys
        if let copy = KeyCopy.find(typed) {
            key = try KeyCopy.open(copy, password: password)
        } else {
            let letters = String(typed.filter { !$0.isWhitespace })
            guard let secret = try? Bech32.decode(hrp: "nsec", letters), let written = try? NostrKeys(secret: secret) else { throw OwnerPhoneError.unreadableKey }
            key = written
        }
        guard key.npub == rootNpub else {
            key.wipe()
            throw OwnerPhoneError.anotherMerchantsKey
        }
        return key
    }
}
