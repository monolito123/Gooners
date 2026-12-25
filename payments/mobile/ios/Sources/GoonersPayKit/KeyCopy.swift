import Foundation

/// The shop's root key under a password of the owner's (NIP-49): unlike the paper, it can be kept where
/// somebody else may come across it (docs/03 §4.1).
public enum KeyCopy {
    public static let shortest = 12
    private static let start = Nip49.hrp + "1"
    /// A copy's length: 91 bytes in letters of 5 bits, and a checksum of 6.
    private static let letters = start.count + 146 + 6

    /// The password as it counts, without the spaces a keyboard leaves at its ends. One that is easy to guess, or mistyped, is refused in words.
    public static func password(_ typed: String, again: String) throws -> String {
        let password = typed.trimmingCharacters(in: .whitespacesAndNewlines)
        let letters = password.unicodeScalars
        guard letters.count >= shortest, Set(letters).count >= shortest / 2, !letters.allSatisfy({ ("0"..."9").contains($0) }) else { throw OwnerPhoneError.weakPassword }
        guard password == again.trimmingCharacters(in: .whitespacesAndNewlines) else { throw OwnerPhoneError.passwordsDiffer }
        return password
    }

    /// Takes a second or so, and 64 MiB.
    public static func make(_ root: NostrKeys, password: String) throws -> String { try Nip49.encrypt(root, password: password) }

    /// The copy in a text that was typed, pasted or read by the camera; nil when there is none in it.
    public static func find(_ text: String) -> String? {
        let all = String(text.filter { !$0.isWhitespace }).lowercased()
        return all.range(of: start).map { String(all[$0.lowerBound...].prefix(letters)) }
    }

    /// The key in a copy, this app's or another's. The caller wipes it.
    static func open(_ copy: String, password: String) throws -> NostrKeys {
        let plain = password.trimmingCharacters(in: .whitespacesAndNewlines)
        do {
            do {
                return try Nip49.decrypt(copy, password: plain)
            } catch Nip49.Failure.wrongPassword where plain != password {
                return try Nip49.decrypt(copy, password: password) // another app may have kept the space
            }
        } catch Nip49.Failure.wrongPassword {
            throw OwnerPhoneError.wrongPassword
        } catch {
            throw OwnerPhoneError.brokenCopy
        }
    }
}
