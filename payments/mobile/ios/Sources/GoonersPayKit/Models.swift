import Foundation

// The subset of payments/api/openapi.yaml the merchant app uses. Property names are the
// camelCase form of the API's snake_case fields (GoonersPayAPI converts between them).

public struct Problem: Codable, Sendable, Equatable {
    public var type: String?
    public var title: String?
    public var status: Int?
    public var code: String?
    public var detail: String?
    /// With attestation_required: what App Attest must cover in the next login (AppAttest).
    public var attestationChallenge: String?
    /// With the refused login of a phone that was stopped: when, and by whom (Device.revokedBy).
    public var revokedAt: String?
    public var revokedBy: String?
}

public struct Enrollment: Codable, Sendable, Equatable {
    public var merchantId: String
    public var tradeName: String
    /// Nil when this phone creates the merchant's root key: the first one, or a lost one's replacement.
    public var rootNpub: String?
    public var expiresAt: String
    /// What App Attest must cover, with this phone's key, when it enrolls (AppAttest).
    public var attestationChallenge: String?
    /// The merchant's phones now: an owner's new phone signs a list that keeps the ones they still have.
    public var devices: [EnrolledDevice]?
}

/// A phone as the merchant's device list names it.
public struct EnrolledDevice: Codable, Sendable, Equatable {
    public var deviceNpub: String
    public var platform: String
    public var label: String?
}

public struct DeviceCreate: Codable, Sendable, Equatable {
    public var deviceNpub: String
    public var platform: String
    public var model: String?
    public var attestation: [String: String]?
    public var authorizationEvent: NostrEvent

    public init(deviceNpub: String, platform: String, model: String? = nil, attestation: [String: String]? = nil, authorizationEvent: NostrEvent) {
        self.deviceNpub = deviceNpub
        self.platform = platform
        self.model = model
        self.attestation = attestation
        self.authorizationEvent = authorizationEvent
    }
}

public struct Device: Codable, Sendable, Equatable {
    public var id: String
    public var merchantId: String
    public var deviceNpub: String
    public var platform: String?
    public var label: String?
    public var model: String?
    public var status: String
    public var capabilities: [String]?
    public var terminalId: String?
    /// Its last login.
    public var lastSeenAt: String?
    /// Whether the owner's device list names it: stopped and still listed, it waits for the owner's answer.
    public var listed: Bool?
    public var revokedAt: String?
    /// root_key, device, partner or operator; and the phone that asked, itself when it was unpaired.
    public var revokedBy: String?
    public var revokedByDevice: String?
    /// What its app reads the messages of the shop's other phones with, while its device key vouches for it (docs/03 §4.6).
    public var messageKey: MessageKey?

    /// Its device key, in hex.
    public var pubkey: String? { (try? Bech32.decode(hrp: "npub", deviceNpub))?.hex }
}

struct Devices: Codable, Sendable {
    var data: [Device]
}

struct StopRequest: Codable, Sendable {
    var reason: String
}

struct LoginBody: Codable, Sendable {
    var dpopJwk: JWK
    var deviceId: String?
    /// Sent with a first login when the platform asks for it (attestation_required).
    var attestation: [String: String]?
    /// So that the shop's other phones can say something to this one while its app is open.
    var messageKey: MessageKey?
}

public struct Session: Codable, Sendable, Equatable {
    public var sessionToken: String
    public var tokenType: String
    public var expiresIn: Int64
    public var merchantId: String
    public var deviceId: String
    public var terminalId: String?
    public var accountId: String
    /// The merchant's root key now: it changes when operations replace a lost or stolen one.
    public var rootNpub: String?
    public var scopes: [String]?
    /// What this version of the app may not do (AppVersion): no_card.
    public var restrictions: [String]?
    /// Where the shop's phones reach each other (docs/03 §4.6).
    public var relays: [String]?
}

public struct Merchant: Codable, Sendable, Equatable {
    public var id: String
    public var accountId: String
    public var tradeName: String
    public var status: String
    public var rootNpub: String?
}

public struct IntentCreate: Codable, Sendable, Equatable {
    public var amount: Int64
    public var channel: String?
    public var paymentMethodTypes: [String]?
    public var description: String?
    /// Credit in parcelas; one payment when nil (docs/06 §5).
    public var installments: Installments?

    public init(amount: Int64, channel: String? = nil, paymentMethodTypes: [String]? = nil, description: String? = nil, installments: Installments? = nil) {
        self.amount = amount
        self.channel = channel
        self.paymentMethodTypes = paymentMethodTypes
        self.description = description
        self.installments = installments
    }
}

/// Parcelas the merchant finances ("parcelado lojista").
public struct Installments: Codable, Sendable, Equatable {
    public var count: Int
    public var type: String = "merchant"

    public init(count: Int, type: String = "merchant") {
        self.count = count
        self.type = type
    }
}

public struct NextAction: Codable, Sendable, Equatable {
    public var type: String
    public var txid: String?
    public var brCode: String?
    // crypto_transfer: send exactly amount of asset on network to address (docs/09)
    public var asset: String?
    public var network: String?
    public var address: String?
    public var memo: String?
    public var amount: String?
    public var price: String?
    public var uri: String?
    public var expiresAt: String?
}

struct CryptoConfirm: Codable, Sendable {
    var paymentMethodType = "crypto"
    var asset: String
    var network: String
}

/// A refund of whatever was not refunded yet.
struct RefundCreate: Codable, Sendable {
    var paymentIntentId: String
}

public struct Refund: Codable, Sendable, Equatable {
    public var id: String
    public var status: String
    public var amount: Int64
}

public struct PaymentIntent: Codable, Sendable, Equatable, Identifiable {
    public var id: String
    public var status: String
    public var amount: Int64
    public var merchantId: String
    public var channel: String?
    public var nextAction: NextAction?
    public var receipt: ReceiptView?
    public var latestAttempt: Attempt?
    public var amountCaptured: Int64?
    public var amountRefunded: Int64?
    public var installments: Installments?
    /// What it was for; the title of the link it was paid by.
    public var description: String?
    public var createdAt: String?

    /// How it was paid, as the summaries name it: credit, debit, prepaid, card, pix or crypto.
    public var method: String {
        if let channel, channel != "card_present" { return channel }
        return latestAttempt?.card?.funding.flatMap { $0.isEmpty ? nil : $0 } ?? "card"
    }

    /// The customer paid, even if money went back since. A sale canceled on its day is none.
    public var sold: Bool { ["captured", "partially_refunded", "refunded"].contains(status) }
}

/// A page of payments, the newest first.
struct PaymentIntents: Codable, Sendable {
    var data: [PaymentIntent]
    var hasMore: Bool?
}

/// What a shop's static Pix codes are made of, and the one for its counter (docs/02 §8.9). The
/// phone keeps it, to sell while the platform cannot be reached.
public struct PixCode: Codable, Sendable, Equatable {
    /// The Pix key of every code, the platform's.
    public var key: String
    /// What tells the payer which shop it is.
    public var description: String?
    public var merchantName: String
    public var merchantCity: String
    /// The txid of the counter's code, and the start of the txid of a code for one sale.
    public var txidPrefix: String
    /// The most one payment may be, in centavos.
    public var maxAmount: Int64
    /// The code for the counter: the customer types the amount.
    public var brCode: String
}

/// The card of a payment and, when it failed, why.
public struct Attempt: Codable, Sendable, Equatable {
    /// Crypto only: where the payment stands (docs/02 §11.1).
    public var status: String?
    public var card: CardView?
    public var declineCode: String?
    public var customerMessage: String?
}

public struct Sred: Codable, Sendable, Equatable {
    public var format: String
    /// The DUKPT key serial number; nil for a format without one (a Tap to Pay provider's blob).
    public var ksn: String?
    public var ciphertext: String
}

/// The customer's PIN as the reader encrypted it (base64 PIN block); only the payment HSM translates it.
public struct OnlinePIN: Codable, Sendable, Equatable {
    public var format: String
    public var ksn: String
    public var ciphertext: String
}

public struct TerminalAuthorization: Codable, Sendable, Equatable {
    public var paymentIntentId: String
    public var terminalId: String
    public var stan: String
    public var emvApplication: String
    public var localTime: String
    public var sred: Sred
    /// The device's tap_started journal entry; the receipt links to it (docs/03 §3.3).
    public var journalEventId: String?
    /// The phone's own risk score (docs/07 §3).
    public var deviceRisk: DeviceRisk? = nil
    /// The PIN, when the customer typed one on a reader that encrypts it apart from the card data.
    public var pin: OnlinePIN? = nil
}

public struct DeviceRisk: Codable, Sendable, Equatable {
    public var score: Double
    public var model: String
    public var signals: [String]
}

struct JournalUpload: Codable, Sendable {
    var entries: [NostrEvent]
}

public struct CardView: Codable, Sendable, Equatable {
    public var brand: String?
    public var last4: String?
    public var funding: String?
}

public struct ReceiptView: Codable, Sendable, Equatable {
    public var nostrEventId: String?
    public var claimQr: String?
    public var claimUrl: String?
}

public struct SettlementView: Codable, Sendable, Equatable {
    public var mode: String?
    public var merchantDiscount: Int64?
    public var advanceFee: Int64?
    public var netAvailable: Int64?
    public var settlesOn: String?
    /// The sale waits for a risk review before it settles (docs/07 §3.6).
    public var held: Bool?
    /// What the platform keeps in the rolling reserve out of this advance (docs/07 §1.4).
    public var reserve: Int64?
    /// The advance limit is in use: the sale settles on its date instead of now.
    public var limited: Bool?
}

/// A CSR for the terminal's key (PEM). An Android phone adds its key's attestation chain; a
/// Secure Enclave key has none to give.
public struct CertificateRequest: Codable, Sendable, Equatable {
    public var csr: String

    public init(csr: String) { self.csr = csr }
}

/// A terminal, with the certificate the platform just issued for it (docs/02 §8).
public struct Terminal: Codable, Sendable, Equatable {
    public var terminalId: String
    public var merchantId: String
    public var status: String
    /// The client certificate (PEM), returned only when issued.
    public var certificate: String?
    public var certificateSha256: String?
    /// RFC 3339.
    public var certificateExpiresAt: String?
    public var keySecurityLevel: String?
    /// Where card sales go over mutual TLS with that certificate.
    public var terminalUrl: String?
}

public struct TerminalResult: Codable, Sendable, Equatable {
    public var status: String
    public var paymentIntentId: String
    public var responseCode: String?
    public var authorizationCode: String?
    public var declineCode: String?
    public var customerMessage: String?
    public var card: CardView?
    public var receipt: ReceiptView?
    public var settlement: SettlementView?
}

public struct PendingDay: Codable, Sendable, Equatable, Hashable {
    public var date: String
    public var amount: Int64
}

public struct Balance: Codable, Sendable, Equatable {
    public var accountId: String
    public var available: Int64
    /// What the next credits pay before anything is `available`: a chargeback larger than the balance was (docs/02 §6.2).
    public var owed: Int64?
    public var pending: Int64
    public var reserved: Int64?
    public var instantEligible: Int64?
    /// Receivables a fraud shield review holds; not in `pending` (docs/07 §3.6).
    public var held: Int64?
    public var pendingByDate: [PendingDay]?
    /// When `reserved` comes back to `available` (docs/07 §1.4).
    public var reservedByDate: [PendingDay]?
}

public struct Entry: Codable, Sendable, Equatable, Hashable {
    public var journalId: String
    public var direction: String
    public var amount: Int64
    public var type: String
    public var reference: String?
    public var postedAt: String
}

public struct Entries: Codable, Sendable, Equatable {
    public var data: [Entry]
    public var hasMore: Bool?
}

public struct PixDestination: Codable, Sendable, Equatable {
    public var type = "pix"
    public var keyType: String
    public var key: String

    public init(keyType: String, key: String) {
        self.keyType = keyType
        self.key = key
    }

    /// A key as people type it: a CPF or CNPJ with its punctuation, a Brazilian phone without +55.
    public static func typed(_ type: String, _ key: String) -> PixDestination {
        let trimmed = key.trimmingCharacters(in: .whitespacesAndNewlines)
        let digits = key.filter { ("0"..."9").contains($0) }
        let read = switch type {
        case "cpf", "cnpj": key.uppercased().filter { ("0"..."9").contains($0) || ("A"..."Z").contains($0) }
        case "phone": digits.isEmpty ? "" : (trimmed.hasPrefix("+") || digits.count > 11 ? "+" : "+55") + digits
        default: trimmed
        }
        return PixDestination(keyType: type, key: read)
    }
}

struct QuoteRequest: Codable, Sendable {
    var accountId: String
    var amount: Int64
    var speed = "instant"
    var destination: PixDestination
}

public struct Quote: Codable, Sendable, Equatable {
    public var id: String
    public var amount: Int64
    public var feeTotal: Int64
    public var netToDestination: Int64
    public var expiresAt: String
    public var funding: QuoteFunding?
}

/// Where a payout's money comes from; `reserved` stays in the rolling reserve (docs/07 §1.4).
public struct QuoteFunding: Codable, Sendable, Equatable {
    public var fromAvailable: Int64?
    public var advanced: Int64?
    public var reserved: Int64?
}

struct PayoutRequest: Codable, Sendable {
    var quoteId: String
}

public struct Payout: Codable, Sendable, Equatable {
    public var id: String
    public var status: String
    public var amount: Int64
    public var endToEndId: String?
    /// What the bank said about one it refused, in its own words.
    public var failureDetail: String?

    public init(id: String, status: String, amount: Int64, endToEndId: String? = nil, failureDetail: String? = nil) {
        self.id = id
        self.status = status
        self.amount = amount
        self.endToEndId = endToEndId
        self.failureDetail = failureDetail
    }
}

/// What a standing payout does (docs/02 §7.3): on each of its dates, all that the balance has above `keep` goes to one Pix key.
public struct PayoutTerms: Codable, Sendable, Equatable {
    /// The least a standing payout sends unless it says otherwise.
    public static let least: Int64 = 100

    /// daily, weekly or monthly.
    public var frequency: String
    /// Weekly: 1 is Monday, 7 Sunday.
    public var weekday: Int?
    /// Monthly: a day of the month, or the last one of a shorter month.
    public var day: Int?
    /// HH:MM, in Brasília.
    public var time: String
    public var keep: Int64
    public var minimum: Int64
    public var destination: PixDestination
    var accountId: String?

    /// What somebody filled in, as the platform takes it. Throws the words for what is missing.
    public static func typed(frequency: String, weekday: Int, day: String, hour: Int, minute: Int, keep: String, keyType: String, key: String, minimum: Int64 = least) throws -> PayoutTerms {
        let stays = keep.trimmingCharacters(in: .whitespaces).isEmpty ? Money(0) : Money.parseReais(keep)
        guard let stays else { throw NotTyped(message: Wording.notReais) }
        let on = Int(day.trimmingCharacters(in: .whitespaces)).flatMap { (1...31).contains($0) ? $0 : nil }
        if frequency == "monthly" && on == nil { throw NotTyped(message: Wording.notADay) }
        let to = PixDestination.typed(keyType, key)
        if to.key.isEmpty { throw NotTyped(message: Wording.noKey) }
        return PayoutTerms(frequency: frequency, weekday: frequency == "weekly" ? weekday : nil, day: frequency == "monthly" ? on : nil, time: String(format: "%02d:%02d", hour, minute),
                           keep: stays.centavos, minimum: minimum, destination: to)
    }
}

/// Something in a form is missing, or is not what it asks for; the message says what to type.
public struct NotTyped: LocalizedError, Equatable {
    public let message: String
    public var errorDescription: String? { message }
}

/// A merchant's standing payout, as the platform keeps it.
public struct PayoutSchedule: Codable, Sendable, Equatable {
    public var id: String
    public var status: String
    public var frequency: String
    public var weekday: Int?
    public var day: Int?
    public var time: String
    public var keep: Int64
    public var minimum: Int64
    public var destination: PixDestination
    public var nextPayoutAt: String?
    public var lastRun: PayoutRun?
    public var endedReason: String?

    public var active: Bool { status == "active" }
    public var terms: PayoutTerms {
        PayoutTerms(frequency: frequency, weekday: weekday, day: day, time: time, keep: keep, minimum: minimum, destination: destination)
    }
}

/// What became of a standing payout's last date: the payout's status, or skipped and the reason.
public struct PayoutRun: Codable, Sendable, Equatable {
    public var at: String
    public var result: String
    public var reason: String?
    public var amount: Int64?
}

/// An address a customer pays at (docs/02 §4.8), as somebody asks for it.
public struct LinkCreate: Codable, Sendable, Equatable {
    /// The platform takes a title of so many characters.
    public static let longest = 80

    public var title: String
    public var amount: Int64
    public var singleUse: Bool
    public var expiresAt: String?

    public init(title: String, amount: Int64, singleUse: Bool = false, expiresAt: String? = nil) {
        self.title = title
        self.amount = amount
        self.singleUse = singleUse
        self.expiresAt = expiresAt
    }

    /// What somebody typed; throws the words for why it is no link. It ends with the last minute of the day `days` from now, in Brasília; nil sets no end.
    public static func typed(title: String, amount: String, singleUse: Bool, days: Int?, now: Date = Date()) throws -> LinkCreate {
        let words = title.unicodeScalars.split { $0.properties.isWhitespace }.map(String.init).joined(separator: " ") // as the platform writes it
        guard !words.isEmpty, words.unicodeScalars.count <= longest else { throw NotTyped(message: Wording.noTitle) }
        guard let price = Money.parseReais(amount), price.centavos > 0 else { throw NotTyped(message: Wording.notReais) }
        return LinkCreate(title: words, amount: price.centavos, singleUse: singleUse, expiresAt: days.map { Wording.dayAfter($0, now) + "T23:59:59-03:00" })
    }
}

public struct PaymentLink: Codable, Sendable, Equatable, Identifiable {
    public var id: String
    /// open, paid (one that is paid once), expired or closed.
    public var status: String
    public var url: String
    public var title: String
    public var amount: Int64
    public var currency: String
    /// What one customer owes: it is paid once, and its address cannot be guessed.
    public var singleUse: Bool
    public var expiresAt: String?
    public var payments: LinkPayments

    public var open: Bool { status == "open" }
}

/// What was paid through a link.
public struct LinkPayments: Codable, Sendable, Equatable {
    public var count: Int
    public var amount: Int64
}

public struct PaymentLinks: Codable, Sendable {
    public var data: [PaymentLink]
    public var nextCursor: String?
}

/// What a shop shows of itself to everybody (docs/02 §8.11).
public struct PublicProfile: Codable, Sendable, Equatable {
    /// Its public name, with which the addresses of its links begin; its first link gives it one.
    public var name: String?
    public var linksUrl: String?
    /// What the root key signs to publish the profile; nil while there is nothing to publish.
    public var profile: ProfileContent?
    public var published: PublishedProfile?
}

public struct ProfileContent: Codable, Sendable, Equatable {
    public var v: Int
    public var displayName: String
    /// The shop's address in Nostr apps.
    public var nip05: String
    public var cnpj: String?
    public var city: String
    public var methods: [String]
    public var receipts: ProfileReceipts
}

/// Who signs the shop's receipts, and where they are.
public struct ProfileReceipts: Codable, Sendable, Equatable {
    public var relays: [String]
    public var signer: String
}

/// The profile that is out. Not `current` when something in it has changed since.
public struct PublishedProfile: Codable, Sendable, Equatable {
    public var eventId: String
    public var at: String
    public var current: Bool
}

struct PublicProfileUpdate: Codable, Sendable {
    var name: String?
    var event: NostrEvent?
}

struct PayoutSchedules: Codable, Sendable {
    var data: [PayoutSchedule]
}

public struct EnrollmentCode: Codable, Sendable, Equatable {
    public var code: String
    public var merchantId: String
    public var expiresAt: String
}

public struct Settlement: Codable, Sendable, Equatable, Identifiable {
    public var id: String
    public var merchantId: String?
    public var date: String
    public var currency: String?
    public var gross: Int64?
    public var fees: Int64?
    public var refunds: Int64?
    public var chargebacks: Int64?
    public var net: Int64?
    public var transactionCount: Int?
}

public struct Settlements: Codable, Sendable, Equatable {
    public var data: [Settlement]
    public var hasMore: Bool?
}

public struct MerklePath: Codable, Sendable, Equatable {
    public var leafIndex: Int64
    public var treeSize: Int64
    public var auditPath: [String]
    public var root: String?
}

public struct InclusionProof: Codable, Sendable, Equatable {
    public var receiptEventId: String
    public var statementInclusion: MerklePath
    public var transparencyInclusion: MerklePath?
}

public struct TransparencyRoot: Codable, Sendable, Equatable {
    public var date: String
    public var treeSize: Int64
    public var root: String
    public var event: NostrEvent
}


// MARK: - Digital assets, international accounts and B3 (docs/09)

public struct Holding: Codable, Sendable, Equatable, Identifiable {
    public var asset: String
    public var kind: String
    public var units: Int64
    public var amount: String
    /// At the best price to sell now; nil when no venue quotes it.
    public var valueBrl: Int64?
    public var id: String { asset }
}

public struct Holdings: Codable, Sendable, Equatable {
    public var data: [Holding]
}

public struct ReceiveDetails: Codable, Sendable, Equatable {
    public var currency: String?
    public var holder: String
    public var bank: String
    public var iban: String?
    public var bic: String?
    public var accountNumber: String?
    public var routingNumber: String?
    public var sortCode: String?
    public var reference: String
}

public struct InternationalAccount: Codable, Sendable, Equatable, Identifiable {
    public var currency: String
    public var units: Int64
    public var amount: String
    public var receive: ReceiveDetails
    public var id: String { currency }
}

public struct InternationalAccounts: Codable, Sendable, Equatable {
    public var data: [InternationalAccount]
}

public struct Position: Codable, Sendable, Equatable, Identifiable {
    public var ticker: String
    public var name: String?
    public var quantity: Int64
    public var cost: Int64
    public var last: String?
    public var value: Int64?
    public var result: Int64?
    public var id: String { ticker }
}

public struct InvestmentOrder: Codable, Sendable, Equatable, Identifiable {
    public var id: String
    public var ticker: String
    public var side: String
    public var quantity: Int64
    public var total: Int64
    /// processing while the broker has not said what became of it, executed, settled or failed (docs/09 §5).
    public var status: String
    public var settlesOn: String?
    /// Only this part was traded; the rest is back with the merchant.
    public var partial: Bool?
    public var failureReason: String?
}

public struct Portfolio: Codable, Sendable, Equatable {
    public var positions: [Position]
    public var orders: [InvestmentOrder]
    /// Whether orders can be placed: the platform has a broker. One from before it could say does not tell.
    public var available: Bool?
}

/// The last price of a share, unit or BDR, and what an order for so many would come to.
public struct InstrumentQuote: Codable, Sendable, Equatable {
    public var ticker: String
    public var name: String
    public var last: String
    public var at: String
    public var marketOpen: Bool
    public var opensAt: String?
    public var estimate: OrderEstimate?
}

/// An order's amounts at the last price. It trades at the market, so they can differ.
public struct OrderEstimate: Codable, Sendable, Equatable {
    public var side: String
    public var quantity: Int64
    public var gross: Int64
    public var fees: Int64
    public var total: Int64
    /// What a purchase takes from the wallet until the broker answers.
    public var setAside: Int64?
    public var settlesOn: String
}

public struct InvestmentRequest: Codable, Sendable, Equatable {
    public var ticker: String
    public var side: String
    public var quantity: Int64
}

/// The answers to the suitability questions, each 0 to 2, as Wording.suitability lists them.
public struct SuitabilityAnswers: Codable, Sendable, Equatable {
    public var horizon: Int
    public var tolerance: Int
    public var experience: Int

    public init(horizon: Int, tolerance: Int, experience: Int) {
        self.horizon = horizon
        self.tolerance = tolerance
        self.experience = experience
    }
}

struct ProfileUpdate: Codable, Sendable, Equatable {
    var answers: SuitabilityAnswers
}

public struct InvestorProfile: Codable, Sendable, Equatable {
    public var profile: String
    public var answers: SuitabilityAnswers

    /// All that trades at B3 here is variable income, which does not fit a conservative profile.
    public var buys: Bool { profile != "conservador" }
}

public struct ConversionRequest: Codable, Sendable, Equatable {
    public var side: String
    public var asset: String
    public var brlAmount: Int64?
    public var amount: String?

    public init(side: String, asset: String, brlAmount: Int64? = nil, amount: String? = nil) {
        self.side = side
        self.asset = asset
        self.brlAmount = brlAmount
        self.amount = amount
    }
}

public struct Conversion: Codable, Sendable, Equatable, Identifiable {
    public var id: String
    public var side: String
    public var asset: String
    public var amount: String
    public var brlUnits: Int64
    public var fee: Int64
    public var tax: Int64?
    public var total: Int64
    public var price: String
    public var venue: String?
    /// quoted, processing while the venue has not said what became of it, executed, expired or failed (docs/09 §2.1).
    public var status: String
    /// Only this part was traded; the rest is back with the merchant.
    public var partial: Bool?
    public var expiresAt: String
}

/// A merchant's day at a glance, in Brasília time (GET /v1/merchants/{id}/summary, docs/02 §8.5).
public struct DaySummary: Codable, Sendable, Equatable {
    public var date: String
    public var sales: Int64
    public var gross: Int64
    public var refunded: Int64
    public var fees: Int64
    public var net: Int64
    public var averageTicket: Int64
    public var byMethod: [MethodTotal]
    /// What the shop's phones wrote down as sold for cash; no other total counts it.
    public var cash: CashTotal?
    /// The gross captured in each hour, 0 to 23.
    public var hourly: [Int64]
    public var lastWeek: LastWeek?
    public var waiting: WaitingTotal
    public var recent: [RecentPayment]
}

public struct MethodTotal: Codable, Sendable, Equatable, Hashable {
    public var method: String
    public var sales: Int64
    public var gross: Int64
}

/// Sales paid in cash, without those taken back.
public struct CashTotal: Codable, Sendable, Equatable {
    public var sales: Int64
    public var gross: Int64

    public init(sales: Int64 = 0, gross: Int64 = 0) {
        self.sales = sales
        self.gross = gross
    }

    public static func + (a: CashTotal, b: CashTotal) -> CashTotal { CashTotal(sales: a.sales + b.sales, gross: a.gross + b.gross) }
}

public struct LastWeek: Codable, Sendable, Equatable {
    public var date: String
    public var sales: Int64
    public var gross: Int64
    /// Nil when last week sold nothing: there is nothing to compare with.
    public var changePct: Double?
    /// That whole day by hour, for the comparison line.
    public var hourly: [Int64]?
}

public struct WaitingTotal: Codable, Sendable, Equatable {
    public var count: Int64
    public var amount: Int64
}

public struct RecentPayment: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var amount: Int64
    public var method: String
    public var status: String
    /// Brand and last four digits, for a card.
    public var card: String?
    public var createdAt: String
}

/// A merchant's sales by day over a period (GET /v1/merchants/{id}/summary/period, docs/02 §8.6).
public struct PeriodSummary: Codable, Sendable, Equatable {
    public var from: String
    public var to: String
    public var days: Int
    public var sales: Int64
    public var gross: Int64
    public var refunded: Int64
    public var fees: Int64
    public var net: Int64
    public var averageTicket: Int64
    public var byMethod: [MethodTotal]
    public var cash: CashTotal?
    public var daily: [DayTotal]
    public var previous: PreviousPeriod
}

public struct DayTotal: Codable, Sendable, Equatable, Hashable {
    public var date: String
    public var sales: Int64
    public var gross: Int64
}

public struct PreviousPeriod: Codable, Sendable, Equatable {
    public var from: String
    public var to: String
    public var sales: Int64
    public var gross: Int64
    public var changePct: Double?
    /// Gross by day, aligned with the period's days.
    public var daily: [Int64]
}
