import Foundation
import XCTest
@testable import GoonersPayKit

/// The shop's key under a password (NIP-49), against the text's own example and copies nostr-tools made.
final class KeyCopyTests: XCTestCase {
    struct Vectors: Decodable {
        struct Case: Decodable { var about, password, ncryptsec: String }
        var secret: String
        var cases: [Case]
    }

    static let v: Vectors = {
        let data = try! Data(contentsOf: ConformanceTests.mobile.appendingPathComponent("conformance/ncryptsec.json"))
        return try! JSONDecoder().decode(Vectors.self, from: data)
    }()

    var v: Vectors { Self.v }
    var keys: NostrKeys { get throws { try NostrKeys(secret: Data(hex: v.secret)!) } }

    private func refused<T>(_ why: OwnerPhoneError, _ f: @autoclosure () throws -> T, _ note: String = "", line: UInt = #line) {
        XCTAssertThrowsError(try f(), note, line: line) { XCTAssertEqual($0 as? OwnerPhoneError, why, note, line: line) }
    }

    func testItOpensWhatOthersWrote() throws {
        XCTAssertEqual(v.cases.count, 4)
        for c in v.cases { XCTAssertEqual(try Nip49.decrypt(c.ncryptsec, password: c.password).exportSecret().hex, v.secret, c.about) }
    }

    /// With the salt and the nonce of a copy nostr-tools made, this app writes the same one.
    func testItWritesWhatOthersOpen() throws {
        let theirs = v.cases[3], raw = [UInt8](try Bech32.decode(hrp: Nip49.hrp, theirs.ncryptsec))
        XCTAssertEqual(try Nip49.encrypt(keys, password: theirs.password, logN: Int(raw[1]), salt: Data(raw[2..<18]), nonce: Data(raw[18..<42])), theirs.ncryptsec)
        let made = try (0..<2).map { _ in [UInt8](try Bech32.decode(hrp: Nip49.hrp, Nip49.encrypt(keys, password: "nostr", logN: 1))) }
        XCTAssertNotEqual(made[0][2..<18], made[1][2..<18])
        XCTAssertNotEqual(made[0][18..<42], made[1][18..<42])
    }

    /// scrypt's own examples (RFC 7914 §12), so that a fault in it cannot hide behind the cipher's.
    func testScryptIsTheStandards() {
        XCTAssertEqual(Scrypt.key(password: Data("password".utf8), salt: Data("NaCl".utf8), logN: 10, r: 8, p: 16, size: 64).hex,
            "fdbabe1c9d3472007856e7190d01e9fe7c6ad7cbc8237830e77376634b3731622eaf30d92e22a3886ff109279d9830dac727afb94a83ee6d8360cbdfa2cc0640")
        XCTAssertEqual(Scrypt.key(password: Data("pleaseletmein".utf8), salt: Data("SodiumChloride".utf8), logN: 14, r: 8, p: 1, size: 64).hex,
            "7023bdcb3afd7348461c06cd81fd38ebfda8fbba904f8e3ea9b543f6545da1f2d5432955613f0fcf62d49705242a9af9e61e85dc0d651e40dfcf017b45575887")
    }

    /// Whoever finds a copy guesses at leisure, so each guess has to cost them 64 MiB.
    func testACopyIsHardToGuess() throws {
        let raw = [UInt8](try Bech32.decode(hrp: Nip49.hrp, KeyCopy.make(keys, password: "quatro palavras bem soltas")))
        XCTAssertEqual(raw.prefix(2), [2, 16])
        XCTAssertEqual(raw[42], 2, "the app does not know whether the key was ever kept openly")
    }

    func testWhatIsNoCopyIsRefused() throws {
        let copy = v.cases[3], raw = try Bech32.decode(hrp: Nip49.hrp, copy.ncryptsec)
        func with(_ i: Int, _ b: UInt8) -> String {
            var changed = [UInt8](raw)
            changed[i] = b
            return Bech32.encode(hrp: Nip49.hrp, data: Data(changed))
        }
        for (bad, password) in [(copy.ncryptsec, "outra"), (with(42, 1), copy.password), (with(90, [UInt8](raw)[90] &+ 1), copy.password)] {
            XCTAssertThrowsError(try Nip49.decrypt(bad, password: password)) { XCTAssertEqual($0 as? Nip49.Failure, .wrongPassword) }
        }
        for bad in [with(0, 1), with(1, 0), with(1, 19), with(1, 255), Bech32.encode(hrp: Nip49.hrp, data: raw.prefix(90)), Bech32.encode(hrp: "nsec", data: raw), ""] {
            XCTAssertThrowsError(try Nip49.decrypt(bad, password: copy.password), bad) { XCTAssertEqual($0 as? Nip49.Failure, .notACopy, bad) }
        }
    }

    func testAPasswordThatIsEasyToGuessIsRefused() throws {
        for weak in ["", "padaria", "onze letras", "abababababababab", "111111111111", "27122026270819", "12.345.678/", String(repeating: "👍", count: 12)] {
            refused(.weakPassword, try KeyCopy.password(weak, again: weak), weak)
        }
        refused(.passwordsDiffer, try KeyCopy.password("doze letras a", again: "doze letras b"))
        XCTAssertEqual(try KeyCopy.password(" doze letrinha ", again: "doze letrinha"), "doze letrinha")
        XCTAssertEqual(try KeyCopy.password("Rua Augusta 9", again: "Rua Augusta 9\n"), "Rua Augusta 9")
    }

    /// It comes back out of an e-mail, a cloud drive or a camera.
    func testACopyIsFoundInWhatWasPasted() {
        let copy = v.cases[1].ncryptsec
        let lines = stride(from: 0, to: copy.count, by: 76).map { String(copy.dropFirst($0).prefix(76)) }
        for text in [copy, copy.uppercased(), Wording.keyCopy(shop: "Café Aurora", copy: copy), copy + "\nEnviado do meu celular", lines.joined(separator: "\r\n"),
                     "> \(copy.prefix(80))\n\(copy.dropFirst(80))  "] {
            XCTAssertEqual(KeyCopy.find(text), copy, text)
        }
        for text in ["", "nsec1", NostrKeys.generate().nsec(), "ncryptsec"] { XCTAssertNil(KeyCopy.find(text), text) }
        // Whoever finds it reads what it is, also when this phone no longer knows the shop's name.
        XCTAssertTrue(Wording.keyCopy(shop: "Café Aurora", copy: copy).hasPrefix("Cópia da chave da loja Café Aurora, do app goonersPAY. "))
        XCTAssertTrue(Wording.keyCopy(shop: "", copy: copy).hasPrefix("Cópia da chave da loja, do app goonersPAY. "))
    }

    func testANewPhoneTakesTheCopy() throws {
        let root = NostrKeys.generate(), password = "quatro palavras bem soltas"
        let copy = try KeyCopy.make(root, password: password)
        XCTAssertEqual(try WrittenRootKey.read(Wording.keyCopy(shop: "Café Aurora", copy: copy), rootNpub: root.npub, password: " \(password) ").publicKeyHex, root.publicKeyHex)
        refused(.wrongPassword, try WrittenRootKey.read(copy, rootNpub: root.npub, password: "Quatro palavras bem soltas"))
        refused(.anotherMerchantsKey, try WrittenRootKey.read(copy, rootNpub: NostrKeys.generate().npub, password: password))
        for broken in [String(copy.dropLast()), String(copy.dropLast()) + (copy.hasSuffix("q") ? "p" : "q"), "ncryptsec1"] {
            refused(.brokenCopy, try WrittenRootKey.read(broken, rootNpub: root.npub, password: password), broken)
        }
        let spaced = try Nip49.encrypt(root, password: "de outro app ", logN: 2)
        XCTAssertEqual(try KeyCopy.open(spaced, password: "de outro app ").publicKeyHex, root.publicKeyHex)
        refused(.wrongPassword, try KeyCopy.open(spaced, password: "de outro app"))
    }
}
