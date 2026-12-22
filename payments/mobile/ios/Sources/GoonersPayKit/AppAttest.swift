import Foundation

/// App Attest (docs/05 §3.6): Apple attests a key in this phone's Secure Enclave, and that key
/// signs every login and card sale, so a copied device key works on no other phone.
public enum AppAttest {
    static let header = "App-Attest-Assertion"

    /// Signs SHA-256 of a request's exact body with the attested key (DCAppAttestService).
    public typealias Signer = @Sendable (Data) async throws -> Data

    /// What Apple attests besides the key: this phone's device key and the platform's one-time challenge.
    public static func clientData(devicePubkeyHex: String, challenge: String) -> String {
        "goonerspay/v1/app-attest:\(devicePubkeyHex):\(challenge)"
    }

    /// The attested key is gone from this phone (the app was reinstalled or restored).
    public struct KeyLost: LocalizedError {
        public init() {}
        public var errorDescription: String? { Wording.attestationLost }
    }

    static func headers(_ signer: Signer?, over body: Data) async throws -> [String: String] {
        guard let signer else { return [:] }
        return [header: try await signer(sha256(body)).base64EncodedString()]
    }
}
