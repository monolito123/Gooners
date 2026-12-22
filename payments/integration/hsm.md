# Key custody: the KMS, the payment HSM and the signer

In `sandbox` and `certification` the platform can run with software keys, so the whole flow works without hardware. In `production`, `internal/config` refuses them and requires the three adapters below, which are built and tested. `platform integrations` reports each one: KEK (KMS), Payment HSM (card data), Payment HSM (online PIN), and Signer.

| Interface | Development | Production adapter | Settings |
|-----------|-------------|--------------------|----------|
| `vault.KEK`: wrap and unwrap data keys | `vault.LocalKEK` (`VAULT_KEK_HEX`) | `vault.AWSKMS` (KMS `Encrypt` / `Decrypt` with an encryption context) or `vault.GCPKMS` (Cloud KMS `encrypt` / `decrypt` with additional authenticated data) | `KEK_PROVIDER` (`aws-kms`, `gcp-kms`), `KEK_KEY_ID`, `AWS_REGION` |
| `carddata.Decryptor`: a reader's blob → card data | `carddata.DevDecryptor` (the phones' `dev-aesgcm-v1`); `carddata.SoftwareDUKPT` (TDES DUKPT with the BDK in memory, `CARDDATA_BDK_HEX`) | `carddata.AWSPaymentCryptography`: `DecryptData` with DUKPT attributes, TDES or AES-128 | `CARDDATA_HSM_KEY_ARN`, `AWS_REGION` |
| `carddata.PINTranslator`: a reader's PIN block → the network's | `carddata.SoftwareDUKPT` with the network's PIN key in memory (`CARDDATA_PIN_KEY_HEX`) | `carddata.AWSPaymentCryptography`: `TranslatePinData`, DUKPT in, format 0 out under the acquirer's PIN key | `CARDDATA_PIN_KEY_ARN` (with `CARDDATA_HSM_KEY_ARN`) |
| `nostr.Author`: sign events, derive NIP-44 keys | `nostr.Keys` (`RECEIPTS_SECRET_HEX`, `TRANSPARENCY_SECRET_HEX`, `INBOX_SECRET_HEX`) | `signer.Remote`, a client of the `signer` service | `SIGNER_URL`, `SIGNER_TLS_CERT/KEY/CA` |

No SDK is involved:

- AWS requests are signed by `internal/awsauth`, tested against AWS's published Signature Version 4 examples. It finds credentials as the SDKs do: environment keys, EKS web identity, the ECS or EKS Pod Identity agent, or EC2 IMDSv2.
- Google tokens come from `internal/gcpauth`: a service-account key, or the metadata server.

## The KEK

One symmetric key in the KMS wraps every 32-byte data key the vault uses: card numbers, webhook secrets and travel-rule data. It never leaves the KMS's HSMs, and every use appears in CloudTrail or Cloud Audit Logs. Each wrap binds a context (`purpose=goonerspay-vault`), so a blob made for another purpose cannot be unwrapped here.

Rows record the KEK that wrapped them (`kek_id`). A deployment that starts in production with a KMS key has no rows wrapped by the software key. Migrating sandbox data is not supported.

`VAULT_FINGERPRINT_KEY_HEX`, the HMAC key behind card fingerprints, still comes from the environment. Inject it from the secret manager.

## The payment HSM

Readers send the card's EMV data objects encrypted under the transaction's DUKPT key:

| Format | Standard | KSN |
|--------|----------|-----|
| `dukpt-tdes-cbc-tlv-v1` | TDES DUKPT, ANSI X9.24-1:2009 | 20 hex digits |
| `dukpt-aes128-cbc-tlv-v1` | AES DUKPT, X9.24-3:2017 | 24 hex digits |

`carddata.FromTLV` then reads the card's fields. Only the objects DE 55 may carry stay as EMV data, so account data never travels in it.

The software implementation is tested against the standard's Annex A examples: the IPEK, the transaction and PIN keys, and the encrypted PIN blocks for PIN 1234. It also decrypts what `tapsim -bdk` sends, which the smoke test runs.

**Key ceremony.** The reader vendor (the MPoC SDK, the Tap to Pay provider or the PTS reader's) and the platform agree the base derivation key. Import it into AWS Payment Cryptography under TR-34 or TR-31, and set its ARN in `CARDDATA_HSM_KEY_ARN`. The BDK then never exists outside the two HSMs.

### Online PIN

Contactless with CDCVM, or below the CVM limit, needs no PIN. When the card's kernel or the issuer asks for one (`pin_required`), the reader takes the PIN on its PIN pad and encrypts an ISO 9564-1 PIN block under the same transaction's DUKPT PIN key ([02 §4.5](../docs/02-api-reference.md#45-post-v1terminalauthorizations-card-present-cde)):

| Format | PIN block | KSN |
|--------|-----------|-----|
| `dukpt-tdes-iso0-v1` | Format 0, TDES-ECB under the PIN-encryption variant (X9.24-1:2009) | 20 hex digits |
| `dukpt-aes128-iso4-v1` | Format 4, under AES DUKPT (X9.24-3:2017) | 24 hex digits |

`TranslatePinData` decrypts the block under the BDK, checks it against the card's PAN, and encrypts it again as a format 0 block under the PIN key the acquirer shares with the network. The clear PIN never leaves the HSM. The platform checks the answer's length and puts the block in DE 52; the issuer verifies the PIN.

**Key ceremony.** The acquirer's PIN key (a PEK; the network may call it a zone PIN key or acquirer working key) comes from the sponsor's key ceremony with the network. Import it under TR-31 or TR-34 and set its ARN in `CARDDATA_PIN_KEY_ARN`. Without it the platform still starts: `platform integrations` shows online PIN as off, and a card that asks for its PIN cannot finish.

The software path translates TDES blocks with the BDK and the PIN key in memory. The sandbox's simulated issuer decrypts DE 52 with the same key and accepts PIN 1234 for every test card. Production refuses `CARDDATA_PIN_KEY_HEX`. The tests cover the standard's Annex A PIN blocks, blocks built for another card or under another key (refused, `422`), and the request sent to `TranslatePinData`.

**Not built:** an adapter for an on-premises payShield, whose host command reference is licensed to its customers. It would implement the same `Decryptor` and `PINTranslator`.

## The signer

`cmd/signer` holds the receipts key, the transparency key and the inbox key, which writes to merchants ([03 §5](../docs/03-nostr-layer.md#5-merchant-notifications)). Without an inbox key the platform writes to no merchant, and everything else works.

- **Keys at rest.** They are sealed under the KMS key (`signer seal -generate receipts,transparency,inbox -out keys.json`) and decrypted only in the signer's memory at start. `signer seal -add -generate inbox -out keys.json` adds a key to a file that has others; without `-add` the command refuses to write over one.
- **Access.** It answers over mutual TLS only. `SIGNER_CLIENT_CA` is the platform's client CA, and `SIGNER_ALLOWED_CLIENTS` is an optional list of certificate fingerprints.
- **What it signs.** Each key signs only its kinds:
  - the receipts key: 7711, 7712, 13 and 7713;
  - the transparency key: 7715 and 7716;
  - the inbox key: 0 (its profile), 13 and 22242 (logging in to a relay that asks).
  With a list of your own in `SIGNER_KINDS`, add the kinds a new version signs: they are named here and in the default.
- **Times.** It refuses times more than 72 hours old or 10 minutes ahead, and logs every signature.
- **Client checks.** `signer.Remote` checks that what comes back is the event it sent, signed by that key.

Deploy the signer where only it can use the KMS key: a Nitro Enclave or a confidential VM whose role alone has `kms:Decrypt` on that key. With a Nitro Enclave, condition the key policy on the enclave's measurements (`kms:RecipientAttestation:ImageSha256`). A compromised platform host can then ask for signatures of the allowed kinds, which the signer logs, but can never take the keys.

## Rules that do not change with the adapter

- PANs are at rest only as `card_vault` ciphertext. The switch and the reversal queue store vault tokens, never PANs.
- `Message.Dump` is the only way messages are logged. It masks DE 2, 14, 35, 36, 45, 52 and 55, plus any field marked `sensitive` in the dialect.
- API keys are stored hashed. Webhook secrets are sealed under the vault's KEK and rotate with an overlap ([02 §10.1](../docs/02-api-reference.md#101-delivery-format)).
