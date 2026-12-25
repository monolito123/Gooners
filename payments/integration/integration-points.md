# Integration points: every server, technology and API the system needs

This is the complete list of places where goonersPAY meets something outside this repository. It covers the servers it runs on, the counterparties' APIs, the hardware and SDKs, the phones' platform services, and the work people do with files. For each point it gives:

- what it is for;
- the exact place in the code where it plugs in;
- the settings;
- what exists here.

The sandbox runs every point on a simulator or a stand-in, which is why the whole system works end to end today. To make it work for real, each point needs the real counterparty.

`platform integrations` reads the settings and reports each point as live, simulated, partly configured or off. `-strict` exits 1 while a point production requires is not live. Production's startup check (`config.Validate`) refuses to run without each of those points. A test (`TestProductionRequiresWhatTheReportRequires`) keeps the report and the check from drifting apart.

**What exists here**, in the tables below:

| Mark | Meaning | What remains |
|------|---------|--------------|
| **Built** | The code speaks the provider's real API | Credentials, a contract with the provider, and a test against their sandbox |
| **Contract** | The platform speaks a small, documented JSON contract. Each provider's API differs, or is licensed | A thin translator: a service in front of the provider, or a Go type that implements the same interface |
| **Interface** | Only a Go interface (or Kotlin/Swift protocol) and a development implementation exist | The adapter |
| **Missing** | Specified in the docs, no code yet | Building it |
| **Manual** | People do it, with files | Optionally automating it |

## 1. At a glance

| # | Integration | For | Exists | Production |
|---|-------------|-----|--------|------------|
| 1 | PostgreSQL 16 | Ledger, payments, everything | Built | Required |
| 2 | Public HTTPS endpoint | Partners, console, apps | Built | Required |
| 3 | Terminal mTLS listener and terminal CA (AWS KMS key) | Card sales from terminals and, in production, phones | Built (platform and apps) | Required for card sales |
| 4 | Card scheme host (sponsor acquirer, then Visa, Mastercard) | Card authorizations | Built transport; dialect to transcribe | Required |
| 5 | Sponsor's settlement report and chargeback files | Card reconciliation, disputes | Manual (CSV import) | Required |
| 6 | Pix PSP (API Pix) and its webhook | Pix charges, refunds, daily reconciliation | Built | Required |
| 7 | Pix payouts (bank transfer API) | Paying merchants out | Contract | Required |
| 8 | Receivables registrar (CERC, Núclea, B3, TAG) | Registering receivables before advances | Contract | Required |
| 9 | KMS key-encryption key (AWS KMS, Google Cloud KMS) | The vault's data keys | Built | Required |
| 10 | Payment HSM (AWS Payment Cryptography) | Decrypting readers' DUKPT card data | Built; key ceremony with the reader vendor | Required |
| 11 | Signer service (`cmd/signer`) in an enclave or confidential VM | Receipt and transparency signatures | Built; to deploy | Required |
| 12 | Apple App Attest | Trusting iPhones | Built | Required |
| 13 | Android key attestation and Google's status list | Trusting Android phones | Built | Required |
| 14 | Play Integrity | A second Android signal | Built (platform and app) | Optional |
| 15 | Android card reading (licensed MPoC SDK) | Tap on Android | Built (the seam, and a DUKPT emulator for the sandbox); Contract (the vendor's SDK) | Required for cards on Android |
| 16 | iPhone card reading (Tap to Pay on iPhone, or a BLE PCI PTS reader) | Tap on iPhone | Built (the Tap to Pay adapter, not offered); Contract (Apple's entitlement, a provider) | Required for cards on iPhone |
| 17 | App release settings (API URL, pins, platform keys) and the stores | Shipping the apps | Built | Required |
| 18 | Nostr relays | Customer receipts and what changes them, merchant copies, the public root, what a shop's phones say to each other | Built (client, archive and delivery queue, and `relaysim` for the sandbox); production relays to run or contract | Required |
| 19 | Receipt claim page, payment links and NIP-05 file | Opening the receipt QR; paying a link | Built (served by the platform at `/c`, `/l` and `/.well-known/nostr.json`) | Required |
| 20 | Timestamp anchoring (RFC 3161: an ICP-Brasil TSA, DigiCert, Sectigo; OpenTimestamps) | Dating the daily roots independently | Built | Optional |
| 21 | Partners' webhook endpoints | Event delivery | Built | Per partner |
| 22 | Partner token service (`/oauth2/token`, mTLS) | Certificate-bound partner tokens | Built | Optional (API keys remain) |
| 23 | Prometheus and alerting, and a collector for traces (OpenTelemetry) | The runbook's alerts; following one sale through everything it went through | Built (metrics; traces over OTLP) | Operationally required; the collector optional |
| 24 | Operator identity (SSO: Google Workspace, Microsoft Entra ID, Okta, Keycloak) | Who ran each operator command | Built (OIDC for the commands and the back-office) | Required |
| 25 | KYB: CNPJ registry (BrasilAPI or a self-hosted minhareceita); KYC provider for individuals | Clearing merchants before they sell | Built (registry and checks); Missing (CPF identity, liveness, PEP) | Required |
| 26 | Crypto exchanges (Binance, Kraken, Coinbase) | Crypto payments, conversions, withdrawals | Built | With crypto |
| 27 | Sanctions lists (OFAC SDN, UN Security Council) and a screening provider | Merchants' names at KYB; with crypto, addresses, senders and names | Built (lists); Contract (provider) | Required |
| 28 | Chain data (Esplora, EVM JSON-RPC, Tron) or an analytics provider | Who sent each deposit | Built (nodes); Contract (provider) | With crypto |
| 29 | Travel-rule network | IVMS101 data with other providers | Contract | With crypto |
| 30 | DeCripto at the Receita Federal | The monthly crypto report | Manual (file built) | With crypto |
| 31 | Wise | Accounts abroad, international payouts | Built | With câmbio |
| 32 | A B3 broker, and brapi.dev quotes | Shares and positions | Contract (broker); Built (brapi) | With B3 |
| 33 | WORM storage for the audit trail (S3 Object Lock) | Keeping the audit trail ten years beyond the database's reach | Built | Required |
| 34 | Pre-dispute alerts (Mastercard Ethoca, Visa Verifi CDRN and RDR) | Refunding disputed sales before they become chargebacks | Contract (adapter to translate) | Recommended |
| 35 | Card-not-present: an EMVCo-certified 3DS server, network tokens (VTS, MDES), hosted fields and the vault's `/v1/payment-methods` | Online card payments and stored cards | Missing (contracts and certifications) | With online card payments |

## 2. Infrastructure

**1. PostgreSQL 16.** Set `DATABASE_URL`. `serve` runs the migrations in `internal/db/migrations/` at start. Plan backups and point-in-time recovery, since the ledger is the system of record.

Requests of partners run under a second database role, `goonerspay_partner`, for which row-level security hides everybody else's rows ([00 §6.2](../docs/00-executive-summary.md#62-tenancy-model)). Three things follow:

- **The database user** owns the tables and is no superuser. The migrations create the role, which needs `CREATEROLE`. Where the user may not have that, or another database on the server has the role already, an administrator runs `CREATE ROLE goonerspay_partner NOLOGIN;` (if it is missing) and `GRANT goonerspay_partner TO <user>;` first. The migration's error says which.
- **No transaction pooling.** Each connection remembers whom it works for, so a proxy such as PgBouncer must run in session mode. The platform has its own pool.
- **Restoring to another server** needs the role before the dump: create it as above.

**2. Public HTTPS endpoint.** Set `PUBLIC_API_URL` to the https base, because phones sign the exact URL in every NIP-98 login and DPoP proof. Terminate TLS in one of two ways:

- In the platform: `HTTP_ADDR`, `HTTP_TLS_CERT`, `HTTP_TLS_KEY`.
- In a proxy in front of it: set `TRUST_PROXY=true`, so rate limits use the client address that proxy appends.

The startup check refuses to run outside the sandbox without an https `PUBLIC_API_URL`.

**3. Terminal mTLS listener and terminal CA.** Set `TERMINAL_ADDR` and `TERMINAL_TLS_CERT/KEY/CA`. In production every card sale arrives here, presenting the terminal's client certificate; a phone's DPoP session or an API key alone is refused (`terminal_certificate_required`). The certificates come from one of two places:

- **The platform's terminal CA.** Create an AWS KMS key (`ECC_NIST_P256`, `SIGN_VERIFY`) and a CA certificate for it, then set `TERMINAL_CA_CERT` and `TERMINAL_CA_KMS_KEY_ID` (with `AWS_REGION`). Put the CA certificate in `TERMINAL_TLS_CA`; the platform refuses to start otherwise. Terminals then send a CSR: a smart POS through its merchant's `POST /v1/terminals`, a phone through `POST /v1/terminals/{id}/certificate` with its session. Renewal (30-day certificates) goes through the same route over the terminal's own connection. Grant the platform's role `kms:GetPublicKey` and `kms:Sign` on the key only; every certificate it signs is in CloudTrail.
- **An external terminal PKI.** Register each certificate's SHA-256 in `certificate_sha256`.

Set `PUBLIC_TERMINAL_URL` to the listener's `https://` address as phones reach it, with a server certificate phones trust. The apps are built for it: each generates its terminal key (Android Keystore with the terminal's attestation challenge, or the Secure Enclave), sends its CSR with its session, sells cards over mutual TLS at the `terminal_url` the response names, and renews there. Without `PUBLIC_TERMINAL_URL` phones sell cards only in the sandbox.

**23. Prometheus, and a collector for traces.** Set `METRICS_ADDR` on the internal network only. The alerts to configure are in [operations-runbook.md §3](operations-runbook.md#3-alerts). For traces, set `OTEL_EXPORTER_OTLP_ENDPOINT` on the platform and on the signer to anything that takes OTLP over HTTP: an OpenTelemetry collector, Jaeger, Grafana Tempo, or a supplier's address with its key in `OTEL_EXPORTER_OTLP_HEADERS`. They hold no card number and nothing a person typed, but do say who sold when ([04 §6](../docs/04-serverless-backend.md#6-observability-and-slos)): keep them where the logs are. Give each route a test sale too ([runbook §4.24](operations-runbook.md#424-a-test-sale-that-fails)).

**Network.** Every connection this document lists:

| Direction | Connection | Address |
|-----------|------------|---------|
| Inbound | Public API | `HTTP_ADDR`, default `:8080` |
| Inbound | Terminals | `TERMINAL_ADDR` |
| Inbound | The PSP's Pix webhook, mutual TLS | `PIX_WEBHOOK_ADDR` |
| Inbound | Metrics | `METRICS_ADDR`, internal only |
| Inbound | Back-office | `OPS_ADDR`, internal only (VPN or zero-trust proxy) |
| Outbound | Scheme hosts | `ROUTES_FILE` addresses |
| Outbound | PSP and payout bank | `PIX_BASE_URL`, `PIX_TOKEN_URL`, `PAYOUT_BASE_URL` |
| Outbound | Registrar | `REGISTRAR_URL` |
| Outbound | Operators' identity provider | `OPERATOR_OIDC_ISSUER`: discovery and keys, and the back-office's token exchange |
| Outbound | Google's attestation status list | `android.googleapis.com` |
| Outbound | Relays | `RELAYS` and `TRANSPARENCY_MIRRORS`, `wss://`; and the relays merchants name for their messages, anywhere public |
| Outbound | Partners' webhook URLs | Anywhere public; private addresses are refused |
| Outbound, with crypto | Exchanges | `api.binance.com`, `api.kraken.com`, `api.coinbase.com` |
| Outbound, with crypto | Chain nodes and lists | `*_ESPLORA_URL`, `*_RPC_URL`, `TRON_API_URL`, `SANCTIONS_LISTS` URLs, `SCREENING_URL`, `SENDER_LOOKUP_URL` |
| Outbound, with crypto | Travel-rule network | `TRAVEL_RULE_URL` |
| Outbound, with câmbio | Wise | `api.wise.com` (`WISE_BASE_URL`) |
| Outbound, with B3 | Broker and quotes | `BROKER_URL`, `brapi.dev` |

**Secrets.** Every secret above arrives as an environment variable. In production they come from a secret manager, never from files in the image. With the KMS, payment-HSM and signer adapters (§4), the software-key variables (`VAULT_KEK_HEX`, `CARDDATA_DEV_KEY_HEX`, `CARDDATA_BDK_HEX`, `RECEIPTS_SECRET_HEX`, `TRANSPARENCY_SECRET_HEX`, `INBOX_SECRET_HEX`) disappear, and production refuses them.

## 3. Money movement

**4. Card scheme host.**

- **Transport.** `ROUTES_FILE` is JSON in the shape of `deploy/routes.certification.example.json`. Each route names its addresses, TLS files and a dialect. The dialects are JSON field layouts in `dialects/`, read by `pkg/iso8583`.
- **Built.** Sessions (sign-on, echo, reconnect), the switch with timeout reversals and store-and-forward, and routing (`internal/scheme`, `internal/authswitch`).
- **To do.** Transcribe the sponsor's host specification into a dialect file. Visa and Mastercard ship as `*.template.json`, because their layouts are licensed.
- **Production.** Refuses a route without TLS or without a verified dialect file.
- **Guides.** [sponsor-acquirer.md](sponsor-acquirer.md), [visa.md](visa.md), [mastercard.md](mastercard.md).
- `ACQUIRER_ID` is the acquiring institution ID the sponsor assigns, sent in DE 32.

**5. Settlement reports and chargebacks.** Operators import the sponsor's files:

- `platform recon-card -file report.csv` reconciles settlement.
- `platform disputes-import -file chargebacks.csv` brings in chargebacks.

The CSV layouts are in the runbook. What remains is a converter from the sponsor's own report and chargeback formats to those CSVs, and optionally an automated pickup (SFTP or API) that runs the same commands.

**6. Pix PSP (API Pix).**

- **Code.** `pkg/apipix` speaks the Banco Central's standard API Pix:
  - OAuth2 client credentials over mutual TLS;
  - `PUT /cob/{txid}`, `GET /cob/{txid}`, `GET /pix`, `GET /pix/{e2eid}`;
  - `PUT /pix/{e2eid}/devolucao/{id}`;
  - `PUT /webhook/{chave}`.
- **Settings.** `PIX_BASE_URL` (including `/v2`), `PIX_TOKEN_URL`, `PIX_CLIENT_ID`, `PIX_CLIENT_SECRET`, `PIX_KEY`, `PIX_TLS_CERT/KEY/CA`.
- **Webhook.** The PSP's webhook arrives over mutual TLS on `PIX_WEBHOOK_ADDR` (`PIX_WEBHOOK_TLS_*`, with the PSP's CA). The platform registers `PIX_WEBHOOK_PUBLIC_URL` with the PSP at start. Every webhook is re-read with `GET /pix/{e2eid}` before crediting.
- **Production.** Requires the PSP and its webhook. A half-configured connection fails at start in every environment.
- **Guide.** [pix.md](pix.md).

**7. Pix payouts.** `internal/pixout.HTTPSender` speaks a generic contract:

```
POST {PAYOUT_BASE_URL}/pagamentos/pix   {"idempotencia","valor":"123.45","tipoChave","chave","descricao"}
     → 200/201 {"id","endToEndId","status","motivo"}
GET  {PAYOUT_BASE_URL}/pagamentos/pix/{id}
```

The same `idempotencia` never pays twice, and `id` in the `GET` is that key. A 4xx to the `POST` refuses the transfer, except 401, 403, 408, 409, 425 and 429; 404 to the `GET` says that the bank never received it ([pix.md](pix.md#payouts-sending-pix)).

It reuses the API Pix connection's OAuth token and mutual TLS (`pixClients` in `cmd/platform/main.go`). So it is never built without `PIX_BASE_URL`, and it assumes the PSP and the payout bank are the same institution.

What remains is to write a `pixout.Sender` for the bank's transfer API, which is one file. With a different bank, give it its own credentials.

Without a sender, `POST /v1/payouts` answers `disabled`, so production requires it.

**8. Receivables registrar.** `internal/registrar.Client` speaks:

```
POST {REGISTRAR_URL}/units              {"units":[…]}        → 204
POST {REGISTRAR_URL}/availability       {"keys":[…]}         → {"units":[…]}
POST {REGISTRAR_URL}/effects            Effect               → 201, or 409 when a unit is committed
POST {REGISTRAR_URL}/effects/cancel     {"id":"…"}           → 204
```

What remains is a translator to the registrar the platform joins (CERC, Núclea, B3 or TAG), plus participation in the arrangement. `PLATFORM_DOCUMENT` is the platform's CNPJ. Production requires both settings. See [07 §1.6](../docs/07-enhancements.md#16-registrar-interplay).

**35. Card-not-present.** Not built, and it cannot be finished here alone: every piece is a counterparty's.

- **3-D Secure.** An EMVCo-certified 3DS server, licensed from a vendor or used as a service, and its enrollment with the Visa and Mastercard directory servers through the sponsor. The API's `confirm` with a card answers `501` until it exists ([01 §4](../docs/01-acquiring-engine.md#4-emv-3-d-secure-card-not-present)).
- **Network tokens.** Token requestor onboarding with VTS and MDES, through the sponsor or as a member ([01 §5](../docs/01-acquiring-engine.md#5-tokenization-vts-and-mdes)).
- **Stored cards.** `/v1/payment-methods` on the vault host ([02 §4.7](../docs/02-api-reference.md#47-payment-methods-vault-cde)), with hosted fields so that card numbers never touch merchants' servers. It is only useful with the two above, so it is not routed (`404`). The vault it would write to is built: card-present sales already keep their card numbers there.
- **The sponsor's approval** for online sales, which brings its own risk rules and certification scripts.

## 4. Keys and card data

All three adapters are built and wired in `serve` (`cmd/platform/main.go`); the settings choose them. [hsm.md](hsm.md) describes each, with the key ceremony and the deployment.

| # | Interface | Development | Production adapter | Settings |
|---|-----------|-------------|--------------------|----------|
| 9 | `vault.KMS` (`internal/vault`): `Wrap` and `Unwrap` under the platform's key or a partner's, and `Create` and `Destroy` for a partner's | `vault.LocalKEK` (`VAULT_KEK_HEX`) | `vault.AWSKMS`, `vault.GCPKMS` | `KEK_PROVIDER`, `KEK_KEY_ID`, `AWS_REGION` |
| 10 | `carddata.Decryptor` (`internal/carddata`): `Decrypt(format, ksn, ciphertext)`; `carddata.PINTranslator`: `TranslatePIN(pin, pan)` | The phones' development format; TDES DUKPT with the BDK in memory (`CARDDATA_BDK_HEX`), PIN blocks translated to the network's PIN key in memory (`CARDDATA_PIN_KEY_HEX`) | `carddata.AWSPaymentCryptography` (TDES and AES-128 DUKPT: `DecryptData`, and `TranslatePinData` for online PIN) | `CARDDATA_HSM_KEY_ARN`, `CARDDATA_PIN_KEY_ARN`, `AWS_REGION` |
| 11 | `nostr.Author` (`pkg/nostr`): `SignEvent`, `SharedKey` | Keys in memory (`RECEIPTS_SECRET_HEX`, `TRANSPARENCY_SECRET_HEX`, `INBOX_SECRET_HEX`) | `signer.Remote`, over mutual TLS to `cmd/signer`, whose keys are sealed under the KMS key | `SIGNER_URL`, `SIGNER_TLS_CERT/KEY/CA` |

What remains is the counterparties' side:

- a KMS key, and the permission to make one for each partner beside it ([hsm.md](hsm.md#who-may-do-what-in-the-kms));
- the BDK imported into AWS Payment Cryptography through the key ceremony with the reader vendor;
- for online PIN, the acquirer's PIN key imported from the sponsor's key ceremony with the network ([hsm.md](hsm.md#online-pin));
- the signer deployed in a Nitro Enclave or confidential VM that alone may use its KMS key.

Production refuses the development settings and starts once the KMS key, the BDK and the signer are configured; without the PIN key, a card that asks for its PIN cannot finish. One piece is not built: an on-premises payShield adapter.

## 5. Phones and apps

**12. Apple App Attest.** `internal/attest` verifies attestations and the assertions on each login and card sale offline. It needs:

- `APPATTEST_ROOT_CA`: Apple's App Attestation Root CA, a PEM file;
- `APPATTEST_APP_ID`: `TEAMID.br.com.gooners.pay`;
- `APPATTEST_ENVIRONMENT=production` for TestFlight and App Store builds.

The app's entitlement `com.apple.developer.devicecheck.appattest-environment` lives in `mobile/ios/App/project.yml`.

**13. Android key attestation.** It needs:

- `ANDROID_ATTESTATION_ROOTS`: Google's hardware attestation roots;
- `ANDROID_SIGNING_DIGESTS`: the SHA-256 of the release signing certificate, from the Play Console;
- `ANDROID_PACKAGE`.

The platform fetches Google's revocation list from `ANDROID_ATTESTATION_STATUS` (default `https://android.googleapis.com/attestation/status`), and production refuses to turn that off.

**14. Play Integrity.** Built on the platform. Set `PLAY_INTEGRITY=on` with Google credentials for the app's Cloud project: `GOOGLE_APPLICATION_CREDENTIALS`, or the metadata server's identity (scope `playintegrity`). `ANDROID_SIGNING_DIGESTS` names the app's signing certificates. `PLAY_INTEGRITY_STRONG=on` asks for `MEETS_STRONG_INTEGRITY`.

Every card sale from an Android phone whose device attested with key attestation must carry `Play-Integrity-Token`. That is a standard integrity token requested with `requestHash` = the SHA-256 of the authorization's body in hex. The platform has Google decode it (`decodeIntegrityToken`) and checks five things: this app and package, this request, fresh (ten minutes), Play-recognized and signed with the platform's key, and a device meeting integrity. Otherwise `403 integrity_refused`. The Android app prepares a `StandardIntegrityTokenProvider` at login with the Cloud project number (`-Pgoonerspay.playCloudProject`, mobile README) and requests a token per sale. What remains is the Play Console: link the app to the Cloud project and enable the API there.

**15. Card reading on Android.** The seam is `MpocSdk` in `mobile/android/core/.../mpoc/Mpoc.kt`: read one card for an amount and application, return the SDK's blob and KSN, or a failure reason (each reason has the cashier's sentence). Its `product` names the SDK and version, which operations can stop from a distance (the [kill switch](../docs/02-api-reference.md#33-what-a-phone-runs-and-stopped-versions)). `MpocCardReader` turns it into the app's `CardReader` and forwards only blobs the platform decrypts (`dukpt-tdes-cbc-tlv-v1` with a 20-digit KSN, or `dukpt-aes128-cbc-tlv-v1` with a 24-digit one, in whole cipher blocks). The app finds the SDK through `MpocSdkProvider` (`ServiceLoader`) and prefers it over the sandbox's readers in `AppContainer.reader()` (`GoonersPayApp.kt`). For the sandbox, `EmulatedMpoc` encrypts test cards under TDES DUKPT with the sandbox's public BDK (`card_bdk` in the smoke stack's output), and the platform's `SoftwareDUKPT` decrypts them: the Kotlin sandbox test sells that way.

Online PIN goes through the same seam. On `pin_required` the checkout starts a new intent and asks the SDK for the PIN (`MpocRequest.pin`). The SDK returns the PIN block it encrypted under the transaction's DUKPT PIN key, and `MpocCardReader` forwards it only in the PIN format that matches the blob's (one cipher block, a valid KSN). An SDK that took the PIN because the card asked returns it without being asked. In the sandbox, `EmulatedMpoc` types PIN 1234, the platform translates it, and the simulated issuer checks it. What remains:

- The vendor's module: its SDK (EMV contactless kernels, PIN on glass) wrapped as an `MpocSdk` and registered as an `MpocSdkProvider` ([05 §2.2](../docs/05-mobile.md#22-module-graph)). The blob format is the one the vendor and the payment HSM (#10) agree on at the key ceremony.
- The SDK vendor's attestation-and-monitoring backend.

**16. Card reading on iPhone.** The seam is `CardReader` in `mobile/ios/Sources/GoonersPayKit/CardReading.swift`, chosen in `AppModel`. `TapToPayReader` (`mobile/ios/App/GoonersPay/Reader/TapToPayReader.swift`) is the Tap to Pay adapter, compiled by CI against the iOS SDK: it prepares a `PaymentCardReader` session with a reader token, links the merchant's account on first use, reads with `readPaymentCard`, cancels the read when the cashier goes back, and returns the provider's blob as `sred.format` `apple-ttp-v1` without a `ksn`. It is not offered yet. The checkout's online PIN retry (#15) works with any `CardReader`: the sandbox reader carries the PIN in its development blob, and a reader that encrypts the PIN on its own fills `EncryptedCard.pin`. What remains is one of two routes:

- **Tap to Pay on iPhone** through Apple's ProximityReader. It needs:
  - Apple's entitlement (`com.apple.developer.proximity-reader.payment.acceptance`);
  - a payment provider Apple has enabled, which issues the reader token the app passes to ProximityReader and decrypts the card data it returns;
  - a platform endpoint that hands the phone that token, and the matching `carddata.Decryptor` for `apple-ttp-v1`;
  - for a PIN the issuer asks for, the provider's PIN token, with which `capturePIN(using:cardReaderTransactionID:)` shows Apple's PIN sheet and returns the card data again with the PIN inside, without a second tap. Until then `TapToPayReader` declines a PIN request with a sentence that says so.
- **A BLE PCI PTS reader**, with its vendor SDK.

See [05 §3.2](../docs/05-mobile.md#32-acceptance-modes-and-fallback).

**17. App release settings.**

| Setting | Android (`-P…`) | iOS (`xcodebuild …=`) | Default |
|---------|-----------------|-----------------------|---------|
| API the pairing screen starts with | `goonerspay.apiUrl` | `GOONERSPAY_API_URL` | Release: `https://api.goonerspay.com.br`. Debug: the sandbox |
| SPKI pins of the API host's current and backup keys | `goonerspay.pins` | `GOONERSPAY_PINS` | None, so no pinning |
| Pinned host | `goonerspay.pinnedHost` | `GOONERSPAY_PINNED_HOST` | `api.goonerspay.com.br` |
| The platform's published receipts and transparency keys | `goonerspay.platformKeys` | `GOONERSPAY_PLATFORM_KEYS` | None, so statements are checked without them |
| The app's App Store ID, for the update screen's button | — (Play finds the app by its package) | `GOONERSPAY_APP_STORE_ID` | None: the screen says to update, without a button |

Release builds pair only over https. Shipping also needs:

- Android: a Play Console app with Play App Signing, whose certificate digest goes into `ANDROID_SIGNING_DIGESTS`.
- iOS: an Apple Developer team, whose Team ID goes into `APPATTEST_APP_ID`.

## 6. Receipts and transparency

**18. Nostr relays.** Set `RELAYS` (`wss://…`, comma-separated). The platform publishes to them:

- each sale's receipt, wrapped to the customer's QR code and to the merchant;
- a signed note, to the same keys, when money of the sale goes back ([03 §3.5](../docs/03-nostr-layer.md#35-what-changes-a-sale-kind-7712));
- the daily statements;
- the public root.

Each copy waits in a queue until two relays have accepted it, and is tried again for 72 hours ([03 §8.3](../docs/03-nostr-layer.md#83-durability-model)). `platform nostr-republish` sends a period again when a relay lost it.

The relays must:

- accept kind 1059;
- serve wraps only to a NIP-42-authenticated reader whose key the wrap names;
- take events of up to 64 KiB;
- honour NIP-40 expiration;
- on their public address, take kind 21059 from whoever authenticated, hand it to its recipient when that one is connected, and never store it. The shop's phones ask each other to take a card that way ([03 §4.6](../docs/03-nostr-layer.md#46-a-card-sale-on-another-phone-of-the-shop)). A relay without it costs only that: the phone that asks hears nothing and says so.

Run them yourself or contract them, at least two.

`TRANSPARENCY_MIRRORS` names public relays that somebody else runs. Only the daily root and the hourly head of the audit trail go there. Choose at least two whose operators agree to keep kinds 7715 and 7716: many public relays drop kinds they do not know, or old events.

Without relays the customer's receipt QR leads nowhere, so production requires them.

**19. Receipt claim page and payment links.** Built. Every sale shows `RECEIPT_CLAIM_BASE#k=<claim key>`, and the platform serves the page at `/c`. The page:

- reads `/.well-known/nostr.json` (NIP-05) on the same host;
- authenticates to a relay as the claim key and opens the wrap and the seal;
- checks every signature against `receipts@<host>`;
- renders the receipt, printable and downloadable.

See [03 §3.2](../docs/03-nostr-layer.md#32-claim-by-qr).

What remains: route a public host to the platform and set `RECEIPT_CLAIM_BASE` to `https://<host>/c`. Production refuses the `goonerspay.example` placeholder. When the platform publishes to relays through private addresses, `RELAYS_PUBLIC` lists the addresses that customers' browsers and the shop's phones use.

Payment links ([02 §4.8](../docs/02-api-reference.md#48-payment-links)) begin at `PAYMENT_LINK_BASE`, `https://<host>/l`: by default on the host of `PUBLIC_API_URL`, and better on a short one of its own that customers learn to know. Route everything under `/l/` there to the platform. The two pages may share a host, as long as `/c`, `/l/` and `/.well-known/nostr.json` reach the platform. Keep the host for good: the addresses are printed on paper. Outside the sandbox only `https` is accepted. The shops' Nostr addresses end in `NOSTR_HOST`, by default the host of `PUBLIC_API_URL`; the brand's own domain reads better (`cafe-aurora@goonerspay.com.br`) and only has to pass `/.well-known/nostr.json` on to the platform, with its query.

**20. Anchoring the daily roots.** Built, by two independent routes ([03 §6.6](../docs/03-nostr-layer.md#66-anchoring)). Set `TSA_URLS` to the authorities, comma-separated: an ICP-Brasil ACT for legal value (a contract with it), and public ones as extra witnesses (`http://timestamp.digicert.com`, `http://timestamp.sectigo.com`). Set `TSA_ROOTS` to their root certificates (PEM); without it, the system's roots are used. The periodic job stamps each root over its event ID with every authority and checks the token before keeping it: signature, imprint, nonce, an authority certificate for time stamping, and the chain. It asks again after a failure. The tokens are served with the root. The verifier (`internal/tsa`) was checked against real tokens from DigiCert, Sectigo and FreeTSA.

Bitcoin dates the same roots through OpenTimestamps, which needs no contract: set `OTS_CALENDARS` (`https://alice.btc.calendar.opentimestamps.org,https://bob.btc.calendar.opentimestamps.org,https://finney.calendar.eternitywall.com`) and `OTS_EXPLORER`, an Esplora API: your own node's, or `https://blockstream.info/api`. One calendar is enough for a proof; more keep it going when one closes. The client (`internal/ots`) was checked against the public calendars, real proofs and Bitcoin's own blocks, and the reference library reads its files.

## 7. Partners

**21. Partner webhooks.** Partners register endpoints (`POST /v1/webhook-endpoints`). Outside the sandbox they must be `https` on a public address. Delivery is signed, retried for 72 hours, and follows no redirects. The platform needs outbound internet access for it.

**22. Partner authentication.** API keys: scoped, expiring, issued with `platform apikey`. Or certificate-bound tokens: the operator registers the partner's certificate (`platform oauth-client`), and `POST /oauth2/token` issues five-minute tokens accepted only with that certificate (RFC 8705). What takes money out of a merchant also carries the partner's signature: the operator registers its public key, in the back-office or with `platform signing-key` ([runbook §4.5](operations-runbook.md#45-api-keys-signing-keys-and-webhook-secrets)). On the public listener set `HTTP_TLS_CLIENT_CERTS=request`; behind a TLS-terminating proxy, `CLIENT_CERT_HEADER` with `TRUST_PROXY`. [The integration guide](../docs/10-integration-guide.md) is the partners' side of everything here.

## 8. Operations

**24. Operator identity.** Built: every command that changes money or access writes who ran it to the hash-chained audit trail, as the company's identity provider says. Set it up like this:

1. Register an OpenID Connect client for the operators at the provider, allowing the device authorization grant.
2. Set `OPERATOR_OIDC_ISSUER` and `OPERATOR_OIDC_CLIENT_ID`. Set `OPERATOR_OIDC_CLIENT_SECRET` only for Google, whose device clients carry one.
3. Limit who may operate with `OPERATOR_OIDC_DOMAINS` (`goonerspay.com.br`) and/or `OPERATOR_OIDC_GROUP` (a `groups` claim).

An operator runs `platform login` (the provider's device login), and `platform whoami` shows the identity recorded. Each command verifies the stored ID token: the provider's keys (discovery and JWKS, RS256 or ES256), the client, expiry, and a verified e-mail inside the limits. The e-mail becomes the actor; `-actor` may only repeat it. Automation passes a workload identity token in `OPERATOR_ID_TOKEN`. Production requires all of this, and refuses commands without it.

**The back-office** is built too: a web screen for the daily queue, on its own listener inside `platform serve` (`internal/backoffice`). To turn it on:

1. Register a second client at the same provider: a web application with the authorization code grant and PKCE. Its redirect URI is `OPS_PUBLIC_URL` followed by `/ops/callback`.
2. Set `OPS_ADDR` (the listener), `OPS_PUBLIC_URL` (the `https` address operators open), `OPS_OIDC_CLIENT_ID` and `OPS_OIDC_CLIENT_SECRET` (production requires the secret). With `OPS_TLS_CERT` and `OPS_TLS_KEY` it serves TLS itself, and `OPS_TLS_CA` also asks for client certificates; without them, a proxy in front terminates TLS.
3. Keep it off the internet, behind the company's VPN or zero-trust proxy, like `METRICS_ADDR`.

The server runs the sign-in: the state, the nonce and the PKCE verifier are bound to a short-lived cookie. It verifies the ID token as the commands do, against the same domains and group. The browser gets only a session cookie (`__Host-`, `HttpOnly`, `SameSite=Strict`), and the database keeps only its SHA-256. A session ends after 8 hours, or after 30 minutes without use. Writes from other origins are refused.

The screens show a queue per partner: KYB in review, open compliance cases, fraud reviews and reconciliation exceptions. Operators decide each one there, stop phones, register partners' signing keys, revoke keys and terminals, and search and verify the audit trail. Each action calls the same method as its command and records the verified e-mail; sign-ins are audited too. What remains:

- the other commands (issuing keys, imports, manual postings) still need database credentials, so reach them through a bastion.

**25. KYB and KYC.** Built:

- **Registry.** `internal/kyb` reads each new merchant's CNPJ registration through the `kyb.Registry` contract. `KYB_REGISTRY=brasilapi` uses BrasilAPI's open Receita Federal data. Set `KYB_REGISTRY_URL` to a server with the same answer, such as a self-hosted [minhareceita](https://github.com/cuducos/minhareceita) loaded from the Receita's monthly open data. That is the production choice: no third party sees the merchants, and there is no rate limit. Before production, look up a company whose CNPJ has letters (the first was `00000000E08G12`) at the server you chose: BrasilAPI's documentation does not say that it takes them. `KYB_REGISTRY=sandbox` serves test companies.
- **The check.** The periodic job compares the registration with what was declared: status, legal name, city and representatives (name and the published CPF digits). It also flags companies opened less than 180 days ago and high-risk MCCs, and screens every name against `SANCTIONS_LISTS`.
- **Decisions.** The result is stored on the merchant: `approved`, `review` or `rejected`. With `KYB_AUTO_APPROVE=on`, `approved` activates the merchant; the rest go to people ([runbook §4.1](operations-runbook.md#41-kyb-approval)). A name on a list opens a compliance case.

Production requires `KYB_REGISTRY` and `SANCTIONS_LISTS`. Still missing, by provider:

- **Individuals (CPF).** There is no public registry. They go to review, so identity must be checked through Serpro's Datavalid or a bureau behind a new adapter.
- **Liveness.** It needs a vendor (Unico, idwall).
- **PEP.** The CGU's PEP list is not loaded. Loading it as a names list would join the screening.

The re-KYB that rebinds a merchant's root key follows the same path ([03](../docs/03-nostr-layer.md)).

**34. Pre-dispute alerts.** A contract. An adapter receives Ethoca's and Verifi's alerts, usually through the sponsor acquirer's enrollment. It translates each one to `{alert_id, provider, type, amount, rrn, auth_code, reason_code}` and posts it, signed with `DISPUTE_ALERTS_SECRET`, to `POST /v1/dispute-alerts/inbound`. The platform refunds the sale and answers with the outcome, which the adapter reports back to the provider before its deadline ([02 §5.0a](../docs/02-api-reference.md#50a-pre-dispute-alerts)). Every alert refunded is a chargeback that never comes.

**33. Audit copies in WORM storage.** Built. Create an S3 bucket with Object Lock enabled; it can only be enabled at creation. Then set `AUDIT_EXPORT_BUCKET`, `AWS_REGION` and optionally `AUDIT_EXPORT_PREFIX`; `AUDIT_EXPORT_ENDPOINT` is for an S3-compatible store with Object Lock.

Every hour the job writes the audit rows since the last copy to `audit/YYYY/MM/DD/<first row>-<last row>.jsonl`. They are locked ten years in compliance mode, with the SHA-256 checksum S3 verifies. Each copy is a contiguous stretch of the hash chain with the strings each hash covers, so it verifies without the database (runbook §6).

The platform's role needs only `s3:PutObject`, `s3:PutObjectRetention` and `s3:GetObject` (to recognize a copy it wrote but did not record). Production requires it.

## 9. Crypto, accounts abroad and B3

These run only when `EXCHANGES`, `FX_PROVIDER` or `BROKER_URL` are set. Production then also requires the authorizations: `CRYPTO_AUTHORIZATION` for crypto and `FX_AUTHORIZATION` for câmbio. These are regulatory, not technical; see [09 §6](../docs/09-digital-assets-international-b3.md).

**26. Exchanges.** Built:

- `internal/exchange.Binance`, `.Kraken` and `.Coinbase`, signed as each venue documents;
- a best-price router;
- what became of each order and withdrawal whose answer was lost ([09 §2.1](../docs/09-digital-assets-international-b3.md#21-when-a-venue-does-not-answer));
- balances for the nightly custody reconciliation.

They follow the exchanges' documents and were tested against fake servers, never against the exchanges. Before the first merchant, make one small purchase, sale and withdrawal at each venue and run `platform recon-custody` ([09 §8](../docs/09-digital-assets-international-b3.md#8-operations-and-what-is-left)).

The exchanges' settings:

- `EXCHANGES` names the venues;
- each venue's keys: `BINANCE_API_KEY/SECRET_KEY`, `KRAKEN_API_KEY/SECRET_KEY`, `KRAKEN_WITHDRAW_KEYS`, `COINBASE_KEY_NAME/PRIVATE_KEY`;
- Kraken withdraws only to addresses registered at the venue, each named in `KRAKEN_WITHDRAW_KEYS` (`address=key name;…`);
- Coinbase only trades here: nothing is deposited at it or withdrawn from it.

**27. Sanctions screening.**

- **Lists.** `SANCTIONS_LISTS` takes, refreshed every six hours:
  - OFAC's `SDN.CSV`, with names and crypto addresses;
  - the UN Security Council Consolidated List as XML (`https://scsanctions.un.org/resources/xml/en/consolidated.xml`), which Lei 13.810/2019 makes binding in Brazil. Its low-quality aliases are left out;
  - address lists.
- **Provider.** `SCREENING_URL` is a provider's contract: `GET {URL}?network=…&address=…` returns `{"sanctioned", "matches"}`.
- **What screens what.** The provider screens addresses only. Names are screened against the lists that hold names: merchants' companies, partners and representatives at KYB (#25), and with crypto the names in travel-rule data. So production requires `SANCTIONS_LISTS` with the SDN file and the UN list.
- **Possible matches.** A name resembling a listed one is a possible match, treated as a hit until compliance decides. Resembling means one edit apart, a transliteration, or a partial name. Closing the case clears that name and entry for the tenant ([09 §6.1](../docs/09-digital-assets-international-b3.md#61-crypto-the-central-banks-vasp-rules)).

**28. Who sent each deposit.**

- **Nodes.** Esplora (`BITCOIN_ESPLORA_URL`), EVM JSON-RPC (`ETHEREUM_RPC_URL`, `POLYGON_RPC_URL`) and Tron (`TRON_API_URL`, `TRON_API_KEY`). Several comma-separated URLs are independent sources asked together.
- **Provider.** `SENDER_LOOKUP_URL` is an analytics provider's contract: `GET {URL}?network&asset&txid&address`. It also covers Solana.
- **Production.** Requires every network covered.

**29. Travel-rule network.**

- **Outbound.** `internal/travelrule.Service` sends `POST {TRAVEL_RULE_URL}/transfers` (IVMS101.2023) and waits for the counterparty's answer.
- **Inbound.** Messages arrive at `POST /v1/travel-rule/inbound`, signed with `TRAVEL_RULE_INBOUND_SECRET`.
- **To do.** A translator to the network the platform joins.
- **Identity.** `PLATFORM_LEI` is the platform's own LEI.

**30. DeCripto.**

- **Settings.** `PLATFORM_DOCUMENT`, `REPORTING_NAME` and `REPORTING_URL`, the platform's CNPJ, name and website, fill record 0000 of the file.
- **Not an API.** `platform decripto` writes the month's file. Operations transmits it at the Coleta Nacional (e-CAC) with the company's e-CNPJ certificate, then records the receipt with `platform decripto-filed` ([runbook §4.10](operations-runbook.md)).

**31. Wise.** Built: `internal/fx.Wise`, against the Wise Platform API. It needs:

- `FX_PROVIDER=wise`;
- `WISE_TOKEN`, `WISE_PROFILE_ID`, `WISE_BASE_URL`;
- `FX_AUTHORIZATION`, the authorized câmbio institution that carries the operations.

**To settle with Wise first.** A personal API token of a Brazilian account can create quotes, recipients and transfers. It can neither fund a transfer nor read the balance statement ([Wise: personal API tokens](https://docs.wise.com/guides/developer/auth-and-security/personal-api-token)), and the platform needs both. For profiles registered outside a few countries, Wise also asks for strong customer authentication on those two calls ([Wise: SCA](https://docs.wise.com/guides/developer/auth-and-security/sca-and-2fa)), which the adapter does not answer. Agree in the partnership contract which credentials do both without a person, and which API version to use: Wise now documents `2026Q4`, and the adapter calls the `/v1` to `/v4` paths. Until then, use `FX_PROVIDER=sandbox`, or leave it off.

**32. B3.** `internal/brokerage.Client` speaks a contract:

```
GET  {BROKER_URL}/quotes/{ticker}  → Quote       (404 when B3 does not list it)
POST {BROKER_URL}/orders           → Execution   (the same client_id trades once; 422 refused)
GET  {BROKER_URL}/orders/{client_id} → Execution (404 never received, 409 still open, 422 refused)
```

The last one is what the platform asks when an answer was lost, so the translator has to tell "never received" from "still open" truthfully: `404` gives the merchant the money back.

- **To do.** A translator to the broker's API (B3 itself takes orders only from participants).
- **Settings.** `BROKER_TOKEN`, and `BROKER_NAME` as shown to merchants.
- **Quotes.** Come from brapi.dev (`BRAPI_TOKEN`) through `brokerage.Brapi`, which is built.

## 10. What to build, in order

The code to write for these connections, smallest first. Contracts and certifications run alongside ([README](README.md#recommended-order)). Features that connect to nothing outside are not in this list: [docs/11](../docs/11-status.md) has every one, built or not.

1. **Translators for the contracts.** Each is a translation from the generic contract the platform already speaks, built and tested against its simulator, to one counterparty's own API. That API's specification and test credentials come with the contract, so none is written ahead of it: a translator written against a guessed API would be wrong in the details certification checks. Each is one adapter file once the counterparty's API is in hand:
   - payout bank (#7);
   - registrar (#8);
   - with crypto: travel-rule network (#29), and the screening and analytics providers if used (#27, #28);
   - with B3: broker (#32);
   - the pre-dispute alerts adapter (#34), through the sponsor's Ethoca and Verifi enrollment.
2. ~~The receipt claim page and the NIP-05 file~~ (#19): built. What remains is two production relays (#18) and the public host for `/c`.
3. ~~The three key adapters~~ (#9–#11): built. What remains is the payment HSM's key ceremony with the reader vendors and deploying the signer.
4. **The card readers:**
   - ~~the MPoC seam on Android~~ (#15): built, with a DUKPT emulator the sandbox sells through. What remains is the vendor's SDK module, which needs its contract;
   - ~~the Tap to Pay adapter on iPhone~~ (#16): built, not offered. What remains is Apple's entitlement, a provider for reader tokens and blobs, the token endpoint and the provider's decryptor (or a BLE reader instead);
   - ~~online PIN for readers~~ (#10, #15): built, translated by the payment HSM and retried once by both apps. What remains is the acquirer's PIN key from the sponsor's key ceremony, and on iPhone the Tap to Pay provider's PIN token;
   - ~~the apps' terminal key, CSR and mutual-TLS client~~ (#3): built. What remains is the terminal host's public address (`PUBLIC_TERMINAL_URL`) with a certificate phones trust.
5. **The sponsor's dialect file** (#4) and the converter for its report and chargeback files (#5).
6. ~~Operator SSO in front of the commands~~ and ~~the back-office~~ (#24): built. ~~The KYB registry check~~ (#25): built. What remains is a provider for individuals' identity, liveness and PEP.
7. **Card-not-present** (#35): the 3DS server, network tokens, then stored cards. Each starts with a counterparty's contract or certification.
8. **Later.** These are built: ~~Play Integrity~~ (#14; linking the app to its Cloud project in the Play Console remains), ~~the partner token service~~ (#22), ~~the time stamps of the daily roots~~ (#20), and ~~the WORM audit copies~~ (#33).

`platform integrations -strict` passing in the production environment is the sign that everything the settings can show is in place; production's startup check enforces the same list.
