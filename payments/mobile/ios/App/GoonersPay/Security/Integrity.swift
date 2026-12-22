import CryptoKit
import DeviceCheck
import Foundation
import GoonersPayKit

/// Evidence that this is the genuine app on a genuine iPhone, sent at enrollment or with the
/// first login (docs/05 §3.6). App Attest attests a key over the device's Nostr key and the
/// platform's one-time challenge; the platform verifies it against Apple's root, and the
/// sandbox records it without verifying. The same key then signs every login and card sale
/// (an assertion), so the platform knows each came from this app on this iPhone.
protocol IntegrityProvider: Sendable {
    func evidence(devicePubkeyHex: String, challenge: String) async -> [String: String]
    /// Signs with the attested key; nil before any attestation.
    func signer() -> AppAttest.Signer?
}

struct AppAttestIntegrity: IntegrityProvider {
    /// The attested key's identifier (not a secret: the key stays in the Secure Enclave).
    private static let keyIDDefault = "goonerspay.appAttestKeyID"

    func signer() -> AppAttest.Signer? {
        guard DCAppAttestService.shared.isSupported, let keyID = UserDefaults.standard.string(forKey: Self.keyIDDefault) else { return nil }
        return { hash in
            do {
                return try await DCAppAttestService.shared.generateAssertion(keyID, clientDataHash: hash)
            } catch let e as DCError where e.code == .invalidKey {
                throw AppAttest.KeyLost()
            }
        }
    }

    func evidence(devicePubkeyHex: String, challenge: String) async -> [String: String] {
        let service = DCAppAttestService.shared
        guard service.isSupported else { return ["type": "none", "nonce": devicePubkeyHex] }
        do {
            let keyID = try await service.generateKey()
            let clientData = AppAttest.clientData(devicePubkeyHex: devicePubkeyHex, challenge: challenge)
            let attestation = try await service.attestKey(keyID, clientDataHash: Data(SHA256.hash(data: Data(clientData.utf8))))
            UserDefaults.standard.set(keyID, forKey: Self.keyIDDefault)
            return ["type": "app_attest", "key_id": keyID, "attestation": attestation.base64EncodedString(), "client_data": clientData]
        } catch {
            return ["type": "none", "nonce": devicePubkeyHex, "error": String((error as NSError).code)]
        }
    }
}
