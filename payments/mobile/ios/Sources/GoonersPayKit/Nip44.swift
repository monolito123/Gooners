import Crypto
import Foundation

/// NIP-44 v2: a text that only the holders of two keys can read or have written. The shared vectors
/// hold this one to the platform's and to nostr-tools'.
public enum Nip44 {
    /// What the other key did not write, or what cannot be written.
    public struct Refused: Error, Equatable {}

    private static let version: UInt8 = 2
    private static let macBytes = 32
    private static let maxText = 65_535

    /// The key two people share: each makes it of the own secret and the other's public key.
    public static func conversationKey(_ mine: NostrKeys, _ theirs: String) throws -> Data {
        var x = try mine.sharedX(theirs)
        defer { x.resetBytes(in: 0..<x.count) }
        return hmac(Data("nip44-v2".utf8), x) // HKDF-Extract
    }

    /// `nonce` is fixed only in tests: used twice with a key, it gives both texts away.
    public static func encrypt(_ text: String, key: Data, nonce: Data = .random(32)) throws -> String {
        let plain = Data(text.utf8)
        guard (1...maxText).contains(plain.count), nonce.count == 32 else { throw Refused() }
        let padding = Data(count: paddedLength(plain.count) - plain.count)
        let padded = Data([UInt8(plain.count >> 8), UInt8(plain.count & 0xff)]) + plain + padding
        let keys = try MessageKeys(key, nonce)
        let hidden = ChaCha20.xor(key: keys.cipherKey, nonce: keys.cipherNonce, padded)
        return (Data([version]) + nonce + hidden + hmac(keys.macKey, nonce + hidden)).base64EncodedString()
    }

    public static func decrypt(_ payload: String, key: Data) throws -> String {
        guard (132...87_472).contains(payload.utf8.count), let decoded = Data(base64Encoded: payload) else { throw Refused() }
        let raw = [UInt8](decoded)
        guard (99...65_603).contains(raw.count), raw[0] == version else { throw Refused() }
        let nonce = Data(raw[1..<33]), hidden = Data(raw[33..<(raw.count - macBytes)])
        let keys = try MessageKeys(key, nonce)
        guard HMAC<SHA256>.isValidAuthenticationCode(Data(raw.suffix(macBytes)), authenticating: nonce + hidden, using: SymmetricKey(data: keys.macKey)) else { throw Refused() }
        let padded = [UInt8](ChaCha20.xor(key: keys.cipherKey, nonce: keys.cipherNonce, hidden))
        let size = Int(padded[0]) << 8 | Int(padded[1])
        guard size > 0, padded.count == 2 + paddedLength(size), let text = String(bytes: padded[2..<(2 + size)], encoding: .utf8) else { throw Refused() }
        return text
    }

    /// A text's length shows only in steps: 32 bytes at first, then an eighth of the next power of two.
    static func paddedLength(_ size: Int) -> Int {
        if size <= 32 { return 32 }
        let next = 1 << (Int.bitWidth - (size - 1).leadingZeroBitCount)
        let step = next <= 256 ? 32 : next / 8
        return step * ((size - 1) / step + 1)
    }

    /// One message's keys (HKDF-Expand, 76 bytes with the nonce as its info).
    private struct MessageKeys {
        let cipherKey, cipherNonce, macKey: Data

        init(_ key: Data, _ nonce: Data) throws {
            guard key.count == 32 else { throw Refused() }
            var out = [UInt8](), block = Data()
            for i: UInt8 in 1...3 {
                block = hmac(key, block + nonce + [i])
                out += block
            }
            (cipherKey, cipherNonce, macKey) = (Data(out[0..<32]), Data(out[32..<44]), Data(out[44..<76]))
        }
    }

    private static func hmac(_ key: Data, _ data: Data) -> Data { Data(HMAC<SHA256>.authenticationCode(for: data, using: SymmetricKey(data: key))) }
}

/// ChaCha20 (RFC 8439 §2.4), as on Android: the system has it only together with Poly1305, which
/// NIP-44 does not use.
enum ChaCha20 {
    static func xor(key: Data, nonce: Data, _ data: Data, counter: UInt32 = 0) -> Data {
        precondition(key.count == 32 && nonce.count == 12)
        var start = begin + words(key) + [counter] + words(nonce)
        var out = [UInt8](data)
        for block in 0..<((out.count + 63) / 64) {
            start[12] = counter &+ UInt32(block)
            var s = start
            rounds(&s)
            for i in (block * 64)..<min(block * 64 + 64, out.count) {
                let w = (i & 63) >> 2
                out[i] ^= UInt8(truncatingIfNeeded: (s[w] &+ start[w]) >> UInt32(8 * (i & 3)))
            }
        }
        return Data(out)
    }

    /// HChaCha20: a key of its own for each nonce of 16 bytes, which is how XChaCha20 gets by with random ones.
    static func derive(key: Data, nonce: Data) -> Data {
        precondition(key.count == 32 && nonce.count == 16)
        var s = begin + words(key) + words(nonce)
        rounds(&s)
        var out = Data()
        for w in s[0..<4] + s[12..<16] { withUnsafeBytes(of: w.littleEndian) { out.append(contentsOf: $0) } }
        return out
    }

    /// "expand 32-byte k"
    private static let begin: [UInt32] = [0x6170_7865, 0x3320_646e, 0x7962_2d32, 0x6b20_6574]

    private static func words(_ data: Data) -> [UInt32] {
        let b = [UInt8](data)
        func word(_ i: Int) -> UInt32 { UInt32(b[i]) | UInt32(b[i + 1]) << 8 | UInt32(b[i + 2]) << 16 | UInt32(b[i + 3]) << 24 }
        return stride(from: 0, to: b.count, by: 4).map(word)
    }

    private static func rounds(_ s: inout [UInt32]) {
        for _ in 0..<10 {
            quarter(&s, 0, 4, 8, 12); quarter(&s, 1, 5, 9, 13); quarter(&s, 2, 6, 10, 14); quarter(&s, 3, 7, 11, 15)
            quarter(&s, 0, 5, 10, 15); quarter(&s, 1, 6, 11, 12); quarter(&s, 2, 7, 8, 13); quarter(&s, 3, 4, 9, 14)
        }
    }

    private static func quarter(_ s: inout [UInt32], _ a: Int, _ b: Int, _ c: Int, _ d: Int) {
        func turn(_ x: UInt32, _ n: UInt32) -> UInt32 { x << n | x >> (32 - n) }
        s[a] = s[a] &+ s[b]; s[d] = turn(s[d] ^ s[a], 16)
        s[c] = s[c] &+ s[d]; s[b] = turn(s[b] ^ s[c], 12)
        s[a] = s[a] &+ s[b]; s[d] = turn(s[d] ^ s[a], 8)
        s[c] = s[c] &+ s[d]; s[b] = turn(s[b] ^ s[c], 7)
    }
}
