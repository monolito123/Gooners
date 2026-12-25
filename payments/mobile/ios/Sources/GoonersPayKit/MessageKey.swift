import Foundation
import P256K

/// What a running app signs and reads the messages of the shop's other phones with (docs/03 §4.6). The
/// phone's device key, which a face unlocks at login, says whose it is, for a day at most: another
/// phone checks that by itself, against the shop's device keys, without asking the platform.
public struct MessageKey: Codable, Sendable, Equatable {
    public var pubkey: String
    public var expiresAt: String
    public var sig: String

    public init(pubkey: String, expiresAt: String, sig: String) {
        self.pubkey = pubkey
        self.expiresAt = expiresAt
        self.sig = sig
    }

    /// How long a device key vouches for a message key: a day's work.
    public static let life: Int64 = 24 * 3600
    /// How far apart two phones' clocks may be: the platform refuses the login of one a minute off its own.
    static let skew: Int64 = 120

    /// Whether the device key `device` vouches for this one now.
    public func vouched(by device: String, now: Int64) -> Bool {
        // Written as the platform writes it, and no other way: the text is what was signed.
        guard let until = Self.time.date(from: expiresAt).map({ Int64($0.timeIntervalSince1970) }), Self.text(until) == expiresAt else { return false }
        guard now < until, until <= now + Self.life + Self.skew else { return false } // both phones' clocks may be off, each its own way
        guard Self.isHex(pubkey, 64), Self.isHex(device, 64), Self.isHex(sig, 128), let key = Data(hex: device), let s = Data(hex: sig),
              let signature = try? P256K.Schnorr.SchnorrSignature(dataRepresentation: s) else { return false }
        var message = [UInt8](Self.digest(device, pubkey, expiresAt))
        return P256K.Schnorr.XonlyKey(dataRepresentation: key).isValid(signature, for: &message)
    }

    /// `device` vouches for `pubkey` until `until`; `aux` is fixed only in tests.
    public static func sign(_ device: NostrKeys, pubkey: String, until: Int64, aux: Data? = nil) throws -> MessageKey {
        let expiresAt = text(until)
        return try MessageKey(pubkey: pubkey, expiresAt: expiresAt, sig: device.signSchnorr(digest(device.publicKeyHex, pubkey, expiresAt), aux: aux ?? .random(32)).hex)
    }

    // No event's ID can be taken for it: that is the hash of a JSON array.
    private static func digest(_ device: String, _ pubkey: String, _ expiresAt: String) -> Data { sha256("goonerspay/v1/message-key:\(device):\(pubkey):\(expiresAt)") }

    private static func isHex(_ s: String, _ length: Int) -> Bool { s.utf8.count == length && s.utf8.allSatisfy { (48...57).contains($0) || (97...102).contains($0) } }

    private static var time: ISO8601DateFormatter {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime]
        return f
    }

    private static func text(_ at: Int64) -> String { time.string(from: Date(timeIntervalSince1970: TimeInterval(at))) }
}

/// This app among the shop's phones: a message key made when it starts, kept in memory and never written
/// down, and the word of the phone's device key for it, renewed at each login.
public final class MessageIdentity: @unchecked Sendable {
    public struct Vouched: Sendable, Equatable {
        public var device: String
        public var key: MessageKey

        public init(device: String, key: MessageKey) {
            self.device = device
            self.key = key
        }
    }

    public let keys: NostrKeys
    private let lock = NSLock()
    private var word: Vouched?

    public init(keys: NostrKeys = .generate()) { self.keys = keys }

    /// Nil until the phone has logged in.
    public var vouched: Vouched? { lock.withLock { word } }

    /// What the login sends, while the device key is unlocked.
    public func vouch(_ device: NostrKeys, now: Int64) throws -> Vouched {
        try Vouched(device: device.publicKeyHex, key: MessageKey.sign(device, pubkey: keys.publicKeyHex, until: now + MessageKey.life))
    }

    /// The platform took it: the shop's other phones see it from now on.
    public func accepted(_ v: Vouched) { lock.withLock { word = v } }

    /// The phone left the shop.
    public func forget() { lock.withLock { word = nil } }
}
