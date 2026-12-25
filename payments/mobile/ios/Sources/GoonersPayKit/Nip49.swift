import Crypto
import Foundation

/// A secret key under a password (NIP-49), which other Nostr apps read too. scrypt makes every guess of the
/// password cost 64 MiB of memory; XChaCha20-Poly1305 tells the right one from the wrong ones.
public enum Nip49 {
    /// `notACopy`: not a key under a password at all, or one this app cannot open.
    public enum Failure: Error, Equatable { case notACopy, wrongPassword }

    public static let hrp = "ncryptsec"
    private static let version: UInt8 = 2
    /// Another app's copy may cost four times ours; above that a phone has not the memory.
    private static let mostLogN = 18
    /// Whether the key was ever kept openly: this app does not follow what the owner did with the paper.
    private static let notTracked: UInt8 = 2
    private static let size = 2 + 16 + 24 + 1 + 32 + 16

    /// `salt`, `nonce` and another `logN` are given only in tests.
    public static func encrypt(_ keys: NostrKeys, password: String, logN: Int = 16, salt: Data = .random(16), nonce: Data = .random(24)) throws -> String {
        precondition(salt.count == 16 && nonce.count == 24)
        var secret = keys.exportSecret()
        defer { secret.resetBytes(in: 0..<secret.count) }
        let about = Data([notTracked])
        let box = try ChaChaPoly.seal(secret, using: key(password, salt, logN, nonce), nonce: own(nonce), authenticating: about)
        return Bech32.encode(hrp: hrp, data: Data([version, UInt8(logN)]) + salt + nonce + about + box.ciphertext + box.tag)
    }

    /// The key, which the caller wipes.
    public static func decrypt(_ copy: String, password: String) throws -> NostrKeys {
        guard let decoded = try? Bech32.decode(hrp: hrp, copy) else { throw Failure.notACopy }
        let raw = [UInt8](decoded)
        guard raw.count == size, raw[0] == version, (1...mostLogN).contains(Int(raw[1])) else { throw Failure.notACopy }
        let salt = Data(raw[2..<18]), nonce = Data(raw[18..<42]), about = Data(raw[42..<43])
        let box = try ChaChaPoly.SealedBox(nonce: own(nonce), ciphertext: Data(raw[43..<75]), tag: Data(raw[75..<91]))
        guard var secret = try? ChaChaPoly.open(box, using: key(password, salt, Int(raw[1]), nonce), authenticating: about) else { throw Failure.wrongPassword }
        defer { secret.resetBytes(in: 0..<secret.count) }
        guard let keys = try? NostrKeys(secret: secret) else { throw Failure.notACopy }
        return keys
    }

    /// XChaCha20-Poly1305 (draft-irtf-cfrg-xchacha) is ChaCha20-Poly1305 with a key made of the first 16 bytes of the nonce…
    private static func key(_ password: String, _ salt: Data, _ logN: Int, _ nonce: Data) -> SymmetricKey {
        var typed = Data(password.precomposedStringWithCompatibilityMapping.utf8) // NFKC
        var key = Scrypt.key(password: typed, salt: salt, logN: logN, r: 8, p: 1, size: 32)
        defer {
            typed.resetBytes(in: 0..<typed.count)
            key.resetBytes(in: 0..<key.count)
        }
        return SymmetricKey(data: ChaCha20.derive(key: key, nonce: nonce.prefix(16)))
    }

    /// …and a nonce made of the rest.
    private static func own(_ nonce: Data) throws -> ChaChaPoly.Nonce { try ChaChaPoly.Nonce(data: Data(count: 4) + nonce.suffix(8)) }
}

/// scrypt (RFC 7914), which CryptoKit does not offer. It goes through 64 MiB twice, so it works on plain memory.
enum Scrypt {
    private typealias Words = UnsafeMutablePointer<UInt32>

    static func key(password: Data, salt: Data, logN: Int, r: Int, p: Int, size: Int) -> Data {
        let part = 128 * r, words = 32 * r, n = 1 << logN
        var mixed = pbkdf2(password, salt, p * part)
        let kept = Words.allocate(capacity: words * n), room = Words.allocate(capacity: 2 * words)
        defer {
            kept.update(repeating: 0, count: words * n) // what is left in memory would lead to the key
            room.update(repeating: 0, count: 2 * words)
            kept.deallocate()
            room.deallocate()
        }
        for i in 0..<p {
            for j in 0..<words {
                let at = i * part + 4 * j
                room[j] = UInt32(mixed[at]) | UInt32(mixed[at + 1]) &<< 8 | UInt32(mixed[at + 2]) &<< 16 | UInt32(mixed[at + 3]) &<< 24
            }
            let x = mix(room, kept, n, r)
            for j in 0..<(4 * words) { mixed[i * part + j] = UInt8(truncatingIfNeeded: x[j &>> 2] &>> UInt32(8 * (j & 3))) }
        }
        return Data(pbkdf2(password, Data(mixed), size))
    }

    /// PBKDF2 with HMAC-SHA-256 and a single round.
    private static func pbkdf2(_ password: Data, _ salt: Data, _ size: Int) -> [UInt8] {
        var out = [UInt8]()
        for i: UInt32 in 1...UInt32((size + 31) / 32) {
            out += HMAC<SHA256>.authenticationCode(for: salt + withUnsafeBytes(of: i.bigEndian) { Data($0) }, using: SymmetricKey(data: password))
        }
        return Array(out.prefix(size))
    }

    /// ROMix (§5): fills `kept` with the block's states, then goes through them in an order only the password
    /// gives. `room` holds the block and as much again; the answer says in which half it ended.
    private static func mix(_ room: Words, _ kept: Words, _ n: Int, _ r: Int) -> Words {
        let words = 32 * r
        var x = room, y = room + words
        var i = 0
        while i < n {
            (kept + i * words).update(from: x, count: words)
            blocks(x, y, r)
            swap(&x, &y)
            i += 1
        }
        i = 0
        while i < n {
            let from = kept + Int(x[words - 16] & UInt32(n - 1)) * words
            var j = 0
            while j < words {
                x[j] ^= from[j]
                j += 1
            }
            blocks(x, y, r)
            swap(&x, &y)
            i += 1
        }
        return x
    }

    /// BlockMix (§4): each block of `x` goes through Salsa20/8 with the one before; the even ones come out first.
    private static func blocks(_ x: Words, _ y: Words, _ r: Int) {
        var before = x + 16 * (2 * r - 1)
        var i = 0
        while i < 2 * r {
            let to = y + 16 * (i / 2 + (i % 2 == 0 ? 0 : r))
            salsa(before, x + 16 * i, to)
            before = to
            i += 1
        }
    }

    /// Salsa20/8 of a ^ b. Spelled out, because the tests' build is not optimized.
    private static func salsa(_ a: Words, _ b: Words, _ out: Words) {
        let s0 = a[0] ^ b[0], s1 = a[1] ^ b[1], s2 = a[2] ^ b[2], s3 = a[3] ^ b[3]
        let s4 = a[4] ^ b[4], s5 = a[5] ^ b[5], s6 = a[6] ^ b[6], s7 = a[7] ^ b[7]
        let s8 = a[8] ^ b[8], s9 = a[9] ^ b[9], s10 = a[10] ^ b[10], s11 = a[11] ^ b[11]
        let s12 = a[12] ^ b[12], s13 = a[13] ^ b[13], s14 = a[14] ^ b[14], s15 = a[15] ^ b[15]
        var x0 = s0, x1 = s1, x2 = s2, x3 = s3, x4 = s4, x5 = s5, x6 = s6, x7 = s7
        var x8 = s8, x9 = s9, x10 = s10, x11 = s11, x12 = s12, x13 = s13, x14 = s14, x15 = s15
        var t: UInt32 = 0, i = 0
        while i < 4 {
            t = x0 &+ x12; x4 ^= t &<< 7 | t &>> 25; t = x4 &+ x0; x8 ^= t &<< 9 | t &>> 23
            t = x8 &+ x4; x12 ^= t &<< 13 | t &>> 19; t = x12 &+ x8; x0 ^= t &<< 18 | t &>> 14
            t = x5 &+ x1; x9 ^= t &<< 7 | t &>> 25; t = x9 &+ x5; x13 ^= t &<< 9 | t &>> 23
            t = x13 &+ x9; x1 ^= t &<< 13 | t &>> 19; t = x1 &+ x13; x5 ^= t &<< 18 | t &>> 14
            t = x10 &+ x6; x14 ^= t &<< 7 | t &>> 25; t = x14 &+ x10; x2 ^= t &<< 9 | t &>> 23
            t = x2 &+ x14; x6 ^= t &<< 13 | t &>> 19; t = x6 &+ x2; x10 ^= t &<< 18 | t &>> 14
            t = x15 &+ x11; x3 ^= t &<< 7 | t &>> 25; t = x3 &+ x15; x7 ^= t &<< 9 | t &>> 23
            t = x7 &+ x3; x11 ^= t &<< 13 | t &>> 19; t = x11 &+ x7; x15 ^= t &<< 18 | t &>> 14
            t = x0 &+ x3; x1 ^= t &<< 7 | t &>> 25; t = x1 &+ x0; x2 ^= t &<< 9 | t &>> 23
            t = x2 &+ x1; x3 ^= t &<< 13 | t &>> 19; t = x3 &+ x2; x0 ^= t &<< 18 | t &>> 14
            t = x5 &+ x4; x6 ^= t &<< 7 | t &>> 25; t = x6 &+ x5; x7 ^= t &<< 9 | t &>> 23
            t = x7 &+ x6; x4 ^= t &<< 13 | t &>> 19; t = x4 &+ x7; x5 ^= t &<< 18 | t &>> 14
            t = x10 &+ x9; x11 ^= t &<< 7 | t &>> 25; t = x11 &+ x10; x8 ^= t &<< 9 | t &>> 23
            t = x8 &+ x11; x9 ^= t &<< 13 | t &>> 19; t = x9 &+ x8; x10 ^= t &<< 18 | t &>> 14
            t = x15 &+ x14; x12 ^= t &<< 7 | t &>> 25; t = x12 &+ x15; x13 ^= t &<< 9 | t &>> 23
            t = x13 &+ x12; x14 ^= t &<< 13 | t &>> 19; t = x14 &+ x13; x15 ^= t &<< 18 | t &>> 14
            i += 1
        }
        out[0] = s0 &+ x0; out[1] = s1 &+ x1; out[2] = s2 &+ x2; out[3] = s3 &+ x3
        out[4] = s4 &+ x4; out[5] = s5 &+ x5; out[6] = s6 &+ x6; out[7] = s7 &+ x7
        out[8] = s8 &+ x8; out[9] = s9 &+ x9; out[10] = s10 &+ x10; out[11] = s11 &+ x11
        out[12] = s12 &+ x12; out[13] = s13 &+ x13; out[14] = s14 &+ x14; out[15] = s15 &+ x15
    }
}
