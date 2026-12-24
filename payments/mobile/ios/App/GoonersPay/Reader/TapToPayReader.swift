#if canImport(ProximityReader)
import Foundation
import GoonersPayKit
@preconcurrency import ProximityReader

/// Tap to Pay on iPhone, through ProximityReader (docs/05 §3.2). The iPhone reads the card and
/// encrypts it inside Apple's secure element for the payment service provider (PSP) that issued
/// the reader token; the app forwards the PSP's blob and never sees card data.
///
/// Not offered yet. Tap to Pay needs Apple's entitlement
/// (com.apple.developer.proximity-reader.payment.acceptance), a PSP that issues reader tokens
/// and decrypts its blobs, and a platform endpoint that hands the phone those tokens; the
/// platform refuses this format until that PSP's decryptor exists. This adapter is the seam they
/// plug into, and CI compiles it against the iOS SDK.
///
/// Apple's sheet covers the app's screen, shows where to hold the card and signals that it was
/// read: with this reader CardScreen must not sound its own success tone and tick.
final class TapToPayReader: CardReader, @unchecked Sendable {
    /// The PSP's blob (PaymentCardReadResult.paymentCardData), as sred.format names it. It
    /// carries no KSN.
    static let format = "apple-ttp-v1"

    /// Whether this iPhone can take cards (an iPhone XS or later).
    static var isSupported: Bool { PaymentCardReader.isSupported }

    let name = "Tap to Pay no iPhone"
    /// ProximityReader ships with iOS: its version is the system's.
    let product: String = {
        let v = ProcessInfo.processInfo.operatingSystemVersion
        return "proximityreader/\(v.majorVersion).\(v.minorVersion).\(v.patchVersion)"
    }()
    private let reader = PaymentCardReader()
    private let token: @Sendable () async throws -> String
    private let lock = NSLock()
    private var session: PaymentCardReaderSession?

    /// token fetches a fresh reader token from the PSP, through the platform.
    init(token: @escaping @Sendable () async throws -> String) {
        self.token = token
    }

    func read(amount: Money, application: EmvApplication, pin: Bool) async throws -> EncryptedCard {
        // Tap to Pay takes a PIN the issuer asks for without a second tap: with the PSP's PIN
        // token for the declined read, PaymentCardReaderSession.capturePIN(using:cardReaderTransactionID:)
        // shows Apple's PIN sheet and returns the card data again, the PIN inside. That token
        // comes with the PSP's integration (above), which does not exist yet.
        if pin { throw CardReadError(Self.noPIN) }
        // The application (credit or debit) goes with the sale; the reader reads the card the same way.
        let session = try await prepared()
        let request = PaymentCardTransactionRequest(amount: amount.reais, currencyCode: "BRL")
        let result: PaymentCardReadResult
        do {
            result = try await withTaskCancellationHandler {
                try await session.readPaymentCard(request)
            } onCancel: {
                // The cashier went back: Apple's sheet closes.
                Task { _ = try? await session.cancelRead() }
            }
        } catch let e as PaymentCardReaderSession.ReadError {
            throw CardReadError(Self.message(e))
        } catch let e as PaymentCardReaderError {
            forget()
            throw CardReadError(Self.message(e))
        }
        guard let blob = result.paymentCardData, !blob.isEmpty else { throw CardReadError(Self.unread) }
        return EncryptedCard(format: Self.format, ksn: "", ciphertext: Data(blob.utf8))
    }

    /// The session, prepared once and kept: preparing configures the reader (slow the first
    /// time), and the first use links the merchant's account (Apple's terms, shown by iOS).
    private func prepared() async throws -> PaymentCardReaderSession {
        if let s = lock.withLock({ session }) { return s }
        do {
            let t = PaymentCardReader.Token(rawValue: try await token())
            let linked = try await reader.isAccountLinked(using: t)
            if !linked { try await reader.linkAccount(using: t) }
            let s = try await reader.prepare(using: t)
            lock.withLock { session = s }
            return s
        } catch let e as PaymentCardReaderError {
            throw CardReadError(Self.message(e))
        }
    }

    private func forget() {
        lock.withLock { session = nil }
    }

    static let unread = "Não deu para ler o cartão. Nenhum valor foi cobrado. Tente de novo."
    static let noPIN = "O banco pediu a senha, que o Tap to Pay no iPhone ainda não pede aqui. Nenhum valor foi cobrado. Use Pix."

    static func message(_ e: PaymentCardReaderSession.ReadError) -> String {
        switch e {
        case .readCancelled: "Leitura cancelada. Nenhum valor foi cobrado."
        case .cardReadFailed: "Não deu para ler o cartão. Nenhum valor foi cobrado. Aproxime de novo e segure até o sinal."
        case .paymentCardDeclined: "O cartão recusou a compra. Nenhum valor foi cobrado. Use outro cartão ou Pix."
        case .nfcDisabled: "A leitura por aproximação está desligada neste iPhone. Nenhum valor foi cobrado. Use Pix."
        case .passcodeDisabled: "Configure um código no iPhone para aceitar cartões. Nenhum valor foi cobrado."
        case .readNotAllowedDuringCall: "Não dá para ler cartões durante uma ligação. Nenhum valor foi cobrado. Encerre a ligação e tente de novo."
        case .pinCancelled: "A senha não foi digitada. Nenhum valor foi cobrado. Tente de novo."
        case .pinEntryTimeout: "O tempo para digitar a senha acabou. Nenhum valor foi cobrado. Tente de novo."
        default: unread
        }
    }

    static func message(_ e: PaymentCardReaderError) -> String {
        switch e {
        case .accountLinkingCancelled: "Aceite os termos do Tap to Pay no iPhone para aceitar cartões. Nenhum valor foi cobrado."
        case .passcodeDisabled: "Configure um código no iPhone para aceitar cartões. Nenhum valor foi cobrado."
        case .modelNotSupported, .osVersionNotSupported, .unsupported: "Este iPhone não aceita cartões por aproximação. Nenhum valor foi cobrado. Use Pix."
        case .networkError, .networkAuthenticationError, .serviceConnectionError:
            "Sem conexão com o Tap to Pay. Nenhum valor foi cobrado. Confira a internet e tente de novo."
        case .tokenExpired, .prepareExpired, .invalidReaderToken: "O leitor precisa ser preparado de novo. Nenhum valor foi cobrado. Tente de novo."
        case .invalidMerchant, .merchantBlocked, .accountDeactivated, .deviceBanned, .notAllowed:
            "O Tap to Pay não está liberado para esta loja ou este iPhone. Nenhum valor foi cobrado. Use Pix e fale com o suporte."
        default: "O leitor do iPhone não está disponível agora. Nenhum valor foi cobrado. Use Pix."
        }
    }
}
#endif
