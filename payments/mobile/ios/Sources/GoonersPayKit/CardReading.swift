import Crypto
import Foundation

/// The EMV application the cashier chose (Brazilian combo cards carry both).
public enum EmvApplication: String, Sendable, CaseIterable {
    case credit, debit
}

/// Card data encrypted on the device for the platform's decryptor; the app never sees it in
/// the clear in production. ksn is empty when the format has none (a Tap to Pay provider's blob).
/// pin is the customer's PIN when the reader encrypts it apart from the card data (a development
/// blob, or a Tap to Pay provider's, carries it inside instead).
public struct EncryptedCard: Sendable, Equatable {
    public var format: String
    public var ksn: String
    public var ciphertext: Data
    public var pin: EncryptedPIN?

    public init(format: String, ksn: String, ciphertext: Data, pin: EncryptedPIN? = nil) {
        self.format = format
        self.ksn = ksn
        self.ciphertext = ciphertext
        self.pin = pin
    }
}

/// The customer's PIN as a reader encrypted it: an ISO 9564 PIN block under the reader's DUKPT
/// PIN key (format dukpt-tdes-iso0-v1 or dukpt-aes128-iso4-v1). Only the platform's payment HSM
/// translates it, to the card network's key; nobody sees the PIN.
public struct EncryptedPIN: Sendable, Equatable {
    public var format: String
    public var ksn: String
    public var block: Data

    public init(format: String, ksn: String, block: Data) {
        self.format = format
        self.ksn = ksn
        self.block = block
    }
}

/// Where card data comes from. In production this is ProximityReader (Tap to Pay on iPhone)
/// or a PCI PTS reader over Bluetooth: they encrypt inside their secure boundary and the app
/// only forwards the blob (docs/05 §3.2).
public protocol CardReader: Sendable {
    /// Shown on the waiting screen.
    var name: String { get }
    /// The reader's product and version ("proximityreader/18.2": a lowercase name, dotted
    /// numbers), which the platform's kill switch can stop (docs/05 §2.4).
    var product: String { get }
    /// Throws CardReadError when no card was read: nothing was sent, so nothing was charged.
    /// With pin the customer also types the card's PIN, because the bank asked for it
    /// (pin_required); the reader encrypts it inside its secure boundary.
    func read(amount: Money, application: EmvApplication, pin: Bool) async throws -> EncryptedCard
}

extension CardReader {
    /// A read without the PIN.
    public func read(amount: Money, application: EmvApplication) async throws -> EncryptedCard {
        try await read(amount: amount, application: application, pin: false)
    }
}

/// ISO 9564-1 PIN block format 0, as a reader builds it before encrypting it: the PIN field (0,
/// the PIN's length, the PIN, F fill) XOR the PAN field (0000, then the PAN's twelve rightmost
/// digits before its check digit). Only the sandbox's reader builds one here, with the sandbox's
/// test PIN; a real reader builds it inside its secure boundary, and the app never sees the PIN.
public enum PINBlock {
    /// The sandbox issuer's PIN for every test card (cmd/schemesim's -test-pin).
    public static let testPIN = "1234"

    public struct Invalid: Error, Equatable {}

    public static func format0(pin: String, pan: String) throws -> Data {
        func digits(_ s: String, _ range: ClosedRange<Int>) -> Bool { range.contains(s.count) && s.allSatisfy { "0123456789".contains($0) } }
        guard digits(pin, 4...12), digits(pan, 12...19) else { throw Invalid() }
        let pinField = "0" + String(pin.count, radix: 16, uppercase: true) + pin
        let last12 = String(pan.dropLast().suffix(12))
        guard let p = Data(hex: pinField + String(repeating: "F", count: 16 - pinField.count)),
              let a = Data(hex: "0000" + String(repeating: "0", count: 12 - last12.count) + last12) else { throw Invalid() }
        return Data(zip(p, a).map { $0 ^ $1 })
    }
}

/// No card data: the read timed out, the customer cancelled, the card is not supported, or this
/// phone has no reader. message is the cashier's sentence, in pt-BR, and says nothing was charged.
public struct CardReadError: LocalizedError, Sendable, Equatable {
    public let message: String

    public init(_ message: String) { self.message = message }

    public var errorDescription: String? { message }
}

/// Clear card data in the development format: fields and order match the platform's carddata.Card.
public struct DevCard: Sendable, Equatable, Decodable {
    public var pan: String
    public var expiry: String
    public var track2: String?
    public var panSequence: String?
    public var emv: String?
    public var aid: String?
    public var pinBlock: String?

    public init(pan: String, expiry: String, track2: String? = nil, panSequence: String? = nil, emv: String? = nil, aid: String? = nil, pinBlock: String? = nil) {
        self.pan = pan
        self.expiry = expiry
        self.track2 = track2
        self.panSequence = panSequence
        self.emv = emv
        self.aid = aid
        self.pinBlock = pinBlock
    }

    /// JSON in the platform's field order, absent fields left out.
    public func json() -> String {
        let fields: [(String, String?)] = [("pan", pan), ("expiry", expiry), ("track2", track2), ("pan_sequence", panSequence),
                                           ("emv", emv), ("aid", aid), ("pin_block", pinBlock)]
        return "{" + fields.compactMap { k, v in v.map { jsonString(k) + ":" + jsonString($0) } }.joined(separator: ",") + "}"
    }
}

/// carddata.DevFormat: nonce(12) ‖ AES-256-GCM(json(card)) ‖ tag, additional data = KSN.
public enum DevFormat {
    public static let name = "dev-aesgcm-v1"

    public static func encrypt(key: Data, ksn: String, card: DevCard, nonce: Data = .random(12)) throws -> Data {
        precondition(key.count == 32 && nonce.count == 12)
        let box = try AES.GCM.seal(Data(card.json().utf8), using: SymmetricKey(data: key), nonce: AES.GCM.Nonce(data: nonce), authenticating: Data(ksn.utf8))
        return nonce + box.ciphertext + box.tag
    }

    public static func decrypt(key: Data, ksn: String, blob: Data) throws -> DevCard {
        let box = try AES.GCM.SealedBox(combined: blob)
        let plain = try AES.GCM.open(box, using: SymmetricKey(data: key), authenticating: Data(ksn.utf8))
        return try GoonersPayAPI.decoder.decode(DevCard.self, from: plain)
    }
}

/// A sandbox reader: "taps" a scheme test card and encrypts it in the development format, so
/// the whole checkout runs against the sandbox without card hardware. The platform refuses
/// this format in production; the sandbox's key is public. The "customer" taps `tapAfter` after
/// being asked.
public final class SandboxCardReader: CardReader, @unchecked Sendable {
    public enum TestCard: String, CaseIterable, Sendable {
        case visaCredit, mastercard, elo

        public var pan: String {
            switch self {
            case .visaCredit: "4111111111111111"
            case .mastercard: "5555555555554444"
            case .elo: "6362970000457013"
            }
        }

        public var aid: String {
            switch self {
            case .visaCredit: "A0000000031010"
            case .mastercard: "A0000000041010"
            case .elo: "A0000004942010"
            }
        }

        public var label: String {
            switch self {
            case .visaCredit: "Visa crédito"
            case .mastercard: "Mastercard"
            case .elo: "Elo"
            }
        }
    }

    public let name = "Leitor de teste (sandbox)"
    public let product = "sandbox-reader/1"
    private let devKey: Data
    private let tapAfter: Duration
    private let lock = NSLock()
    private var counter = 0
    private var selected: TestCard
    private var typed = PINBlock.testPIN
    /// Each reader holds its own copy of each test card: the test card's BIN and last four
    /// digits around random middle digits, and its own transaction counter (ATC, EMV tag
    /// 9F36). The platform's card-level fraud rules (velocity, counter continuity) then see one
    /// customer's card, not a number every sandbox user shares.
    private var issued: [TestCard: (pan: String, atc: Int)] = [:]

    public init(devKey: Data, card: TestCard = .visaCredit, tapAfter: Duration = .zero) {
        self.devKey = devKey
        self.tapAfter = tapAfter
        selected = card
    }

    public var card: TestCard {
        get { lock.withLock { selected } }
        set { lock.withLock { selected = newValue } }
    }

    /// The PIN the "customer" types when the bank asks for one; the sandbox issuer takes PINBlock.testPIN.
    public var testPIN: String {
        get { lock.withLock { typed } }
        set { lock.withLock { typed = newValue } }
    }

    /// This reader's PAN for `c`.
    public func pan(of c: TestCard) -> String {
        lock.withLock { issue(c).pan }
    }

    private func issue(_ c: TestCard) -> (pan: String, atc: Int) {
        if let x = issued[c] { return x }
        let x = (Self.personalize(c.pan), 0)
        issued[c] = x
        return x
    }

    public func read(amount: Money, application: EmvApplication, pin: Bool) async throws -> EncryptedCard {
        if tapAfter > .zero { try await Task.sleep(for: tapAfter) }
        let (n, c, pan, atc, typedPIN) = lock.withLock {
            counter += 1
            let c = selected
            var x = issue(c)
            x.atc += 1
            issued[c] = x
            return (counter, c, x.pan, x.atc, typed)
        }
        let ksn = "FFFF9876543210E" + String(repeating: "0", count: max(0, 5 - String(n).count)) + String(n)
        // The development format carries the PIN as a clear format 0 block; the platform encrypts
        // it under the network's key, as the payment HSM translates a reader's.
        let pinBlock = pin ? try PINBlock.format0(pin: typedPIN, pan: pan).hex.uppercased() : nil
        let dev = DevCard(pan: pan, expiry: "2911", emv: "9F2608A1B2C3D4E5F607089F2701809F3704C0FFEE119F3602" + String(format: "%04X", atc & 0xFFFF) + "9A032610299C0100",
                          aid: c.aid, pinBlock: pinBlock)
        return EncryptedCard(format: DevFormat.name, ksn: ksn, ciphertext: try DevFormat.encrypt(key: devKey, ksn: ksn, card: dev))
    }

    /// Keeps `testPAN`'s first six and last four digits, randomizes the rest and fixes the Luhn digit.
    public static func personalize(_ testPAN: String) -> String {
        let middle = (0..<(testPAN.count - 11)).map { _ in String(Int.random(in: 0...9)) }.joined()
        return (0...9).map { String(testPAN.prefix(6)) + middle + String($0) + String(testPAN.suffix(4)) }.first(where: luhn)!
    }

    public static func luhn(_ pan: String) -> Bool {
        let sum = pan.reversed().enumerated().reduce(0) { acc, x in
            let d = Int(String(x.element))!
            return acc + (x.offset % 2 == 1 ? (d * 2 > 9 ? d * 2 - 9 : d * 2) : d)
        }
        return sum % 10 == 0
    }
}
