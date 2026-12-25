# goonersPAY platform: reference implementation

Go 1.26 implementation of the specification in [`../docs`](../docs). It contains everything needed to connect to a card host (sponsor acquirer, then Visa and Mastercard directly) and to a bank for Pix, plus simulators of both counterparties so the full flow runs locally and in CI before any contract is signed.

> **Status.** The integration layer (ISO 8583, scheme sessions, reversals, ledger, Pix, webhooks, receipts) is built to production standards and tested end to end. Three things need a counterparty or hardware before production, and the code leaves typed seams for each: the licensed field tables for each card host, an HSM / payment-HSM / enclave for keys, and the bank's payout API. The platform refuses to start in `production` until those are wired ([`../integration/hsm.md`](../integration/hsm.md)).

## What is here

| Package | What it does | Spec |
|---------|--------------|------|
| `pkg/iso8583` | Dialect-driven ISO 8583 codec: ASCII, BCD, EBCDIC, binary; LL/LLL prefixes; primary and secondary bitmaps; headers; TCP framing; masked dumps. Fuzzed | [01 §3](../docs/01-acquiring-engine.md#3-authorization-switch-and-iso-8583) |
| `dialects/` | `generic-1987-ascii` (verified reference dialect) and Visa / Mastercard **structural templates** marked `template-unverified` | [integration/visa.md](../integration/visa.md) |
| `pkg/emv` | BER-TLV for DE 55, with the forwarded-tag allow-list (the PAN tag is never forwarded) | [01 §3.6](../docs/01-acquiring-engine.md#36-emv-data-de-55) |
| `internal/scheme` | Persistent sessions: sign-on, idle echo, host-initiated echo, response correlation, timeouts, reconnect with backoff, route health breaker | [01 §2.2](../docs/01-acquiring-engine.md#22-session-management) |
| `internal/authswitch` | Canonical authorization → ISO 8583; response-code policy with Visa categories and Mastercard advice codes; timeout → reversal with store-and-forward (0400, then 0420 advices); partial reversals (DE 95); idempotent replays; expected-margin routing with cascade only when nothing reached the network | [01 §3–§6](../docs/01-acquiring-engine.md#6-smart-transaction-routing) |
| `internal/ledger` | Serializable, idempotent double-entry posting in any asset (one currency per journal); shards for hot accounts; no-negative rule; outbox; the invariants L1–L6. With L7–L9, which hold it against the sales (`internal/payments/books.go`), they are checked every minute and every night | [04 §3](../docs/04-serverless-backend.md#3-ledger) |
| `pkg/brcode` | Pix BR Code encoder/decoder with CRC16, checked against the Banco Central's published examples | [02 §4.4](../docs/02-api-reference.md#44-pix) |
| `pkg/apipix` | Client for the Banco Central **API Pix** standard (v2): OAuth2 client credentials over mutual TLS, `cob`, `pix` (including the paged `GET /pix` list), `devolucao`, `webhook`; mTLS webhook handler | [integration/pix.md](../integration/pix.md) |
| `internal/pixout` | Seam for outgoing Pix (not covered by API Pix), with a generic partner-bank adapter | [integration/pix.md](../integration/pix.md) |
| `pkg/httpsig` | HTTP Message Signatures (RFC 9421) with Ed25519 and ECDSA P-256 over a Content-Digest (RFC 9530): how partners' servers sign what takes money out of a merchant. A partner's Go server can import it | [02 §1.7](../docs/02-api-reference.md#17-signed-requests) |
| `pkg/nostr`, `internal/receipts` | NIP-01 / BIP-340 / NIP-44 v2 / NIP-59, reproducing the JavaScript examples byte for byte; receipts and the signed notes on them, and the relay publisher (`internal/payments/nostr.go` archives, queues and retries) | [03](../docs/03-nostr-layer.md) |
| `internal/vault` | PANs, secrets and documents under per-record AES-256-GCM data keys, wrapped by the partner's own key in the KMS; HMAC fingerprints | [04 §4.2](../docs/04-serverless-backend.md#42-key-management) |
| `internal/carddata` | Seam for terminal data decryption (payment HSM), plus a development format | [04 §4.3](../docs/04-serverless-backend.md#43-end-to-end-encryption) |
| `internal/pricing` | MDR, cost estimates, ANBIMA national holidays, DU/252 advance fees | [07 §1.3](../docs/07-enhancements.md#13-pricing-an-advance) |
| `internal/payments`, `internal/api` | Business flows and the HTTP API: API keys with scopes, terminal certificates, idempotency keys, Problem Details | [02](../docs/02-api-reference.md) |
| `internal/payments` (operations) | Merchant lifecycle, terminal and API key revocation with an audit trail; chargebacks (intake, evidence, outcomes, deadlines, shortfall recovery); settlement-report and daily Pix reconciliation with true-ups, suspense and an exception queue; MED returns; periodic jobs under a lease | [runbook](../integration/operations-runbook.md) |
| `internal/transparency`, `internal/tsa`, `internal/ots` | Daily statements (kind 7713): RFC 6962 trees over receipt IDs, salted commitments, the padded daily log sorted by hash, and the chain of signed kind 7715 roots; reproduces the spec's statement and roots byte for byte. Independent dates for the roots: RFC 3161 tokens, and OpenTimestamps proofs checked against Bitcoin's block headers | [03 §6](../docs/03-nostr-layer.md#6-verifiable-settlement-transparency-log) |
| `internal/payments` (root keys) | Replacing a merchant's lost or compromised root key: two operators, one enrollment code, a new key born on the owner's phone, and money held for a day; payouts, transfers, payments abroad and crypto withdrawals share one gate | [03 §4.4](../docs/03-nostr-layer.md#44-recovery-compromise-and-rebinding) |
| `internal/payments` (versions) | The kill switch: what each phone runs, and the app or card SDK versions operations stopped, checked on sessions, on the terminal's mutual TLS and against Play's own build number | [02 §3.3](../docs/02-api-reference.md#33-what-a-phone-runs-and-stopped-versions) |
| `internal/payments` (journal) | The devices' hash-chained terminal journals (kind 7714): signature, merchant and chain checks, gaps reported back, forks kept as proof and the terminal frozen | [03 §7](../docs/03-nostr-layer.md#7-terminal-journal-and-offline-first-logging) |
| `internal/attest` | Offline verification of Apple App Attest and Android hardware key attestation against configured roots; `attest/attesttest` builds evidence under a throwaway CA for tests | [05 §2.4](../docs/05-mobile.md#24-attestation-and-device-integrity) |
| `internal/registrar` | Receivable units and contract effects at a receivables registrar: the interface, an in-memory registrar (sandbox, tests) and a generic JSON contract an adapter to CERC, Núclea, B3 or TAG translates | [07 §1.6](../docs/07-enhancements.md#16-registrar-interplay) |
| `internal/risk`, `internal/payments` (risk) | The fraud shield's server half: features from the platform's own history (card velocity across terminals and partners, card testing on a terminal, ATC replay and regression per physical card, merchant baseline), the phone's score recomputed from its signal codes, the decision policy, held receivables, frozen terminals and analyst reviews; `RISK_MODE=shadow` records without acting | [07 §3](../docs/07-enhancements.md#3-autonomous-fraud-shield) |
| `internal/pricing`, `internal/payments` (advances, monitoring) | What the platform advances: MDR, advance fees, each risk tier's exposure limit and 90-day rolling reserve, receivables claimed before their money moves; daily dispute ratios against the schemes' monitoring programmes, fraud spikes, ticket shifts and CNPJ changes that lower a merchant's tier until an operator looks | [07 §1](../docs/07-enhancements.md#1-instant-liquidity-engine) |
| `internal/mobileauth` | NIP-98 login verification, DPoP proofs (RFC 9449) and JWK thumbprints, kind 17710 device lists; checked against the spec's signed examples | [02 §3.2](../docs/02-api-reference.md#32-post-v1authnostr-merchant-apps) |
| `internal/metrics` | Prometheus text exposition: request, authorization and dispute counters; backlog, exception, safeguarding-headroom and shortfall gauges; histograms for the service objectives | [runbook §3](../integration/operations-runbook.md#3-alerts) |
| `internal/trace`, `internal/pan` | Traces of what each request, job and test sale went through, sent to an OpenTelemetry collector over OTLP/HTTP; card numbers taken out of traces and logs. `internal/tracetest` is a strict collector for tests | [04 §6](../docs/04-serverless-backend.md#6-observability-and-slos) |
| `internal/payments` (test sales) | A test card through every site of every route each minute, undone through the same site, with its outcome and age as metrics | [04 §5.3](../docs/04-serverless-backend.md#53-proving-it) |
| `internal/webhooks` | Standard Webhooks, signed with a shared secret or a private key (matches the specification's vectors): a lane for each endpoint, retries, replay | [02 §10](../docs/02-api-reference.md#10-webhooks) |
| `internal/assets`, `internal/exchange`, `internal/payments` (crypto) | The asset registry (decimals, networks, exact conversions); Binance, Kraken and Coinbase adapters with a best-price router and an in-memory venue; crypto payments settled in reais, holdings, conversions with a slippage guard, withdrawals | [09 §3](../docs/09-digital-assets-international-b3.md#3-crypto) |
| `internal/fx`, `internal/payments` (international) | Wise Platform adapter and an in-memory provider; USD, EUR and GBP balances, bank details and references, credits by reference, conversions with IOF, payments abroad (IBAN, ABA, sort code) | [09 §4](../docs/09-digital-assets-international-b3.md#4-accounts-abroad) |
| `internal/brokerage`, `internal/payments` (investments) | B3 rules (tickers, lots and the fractional market, the session as it follows US daylight time, D+2, fees), suitability (CVM 30), a broker contract, brapi.dev prices and an in-memory broker | [09 §5](../docs/09-digital-assets-international-b3.md#5-b3) |
| `internal/screening` | Sanctions screening of withdrawal addresses: OFAC's `SDN.CSV` or address lists (files or URLs, refreshed, refused when stale), a screening provider's contract, and a set that fails closed | [09 §6.1](../docs/09-digital-assets-international-b3.md#61-crypto-the-central-banks-vasp-rules) |
| `internal/decripto`, `internal/payments` (decripto, custody) | The DeCripto file in the national-provider layout of ADE COPES 2/2025 (reproduces the manual's examples byte for byte), built monthly from payments, conversions and withdrawals; the nightly reconciliation of each exchange's balances against the ledger's custody | [09 §6.3, §8](../docs/09-digital-assets-international-b3.md#63-reporting-crypto-to-the-receita-federal) |
| `internal/chain`, `internal/payments` (compliance) | Who sent each crypto deposit, read from the chain (Esplora, Ethereum and Polygon JSON-RPC with ERC-20 logs, a Tron node, or a provider's contract); senders screened before the deposit settles, held in `liability.compliance_hold` on a hit or an error, re-screened, and compliance cases released, blocked or closed with a note | [09 §6.5, §6.7](../docs/09-digital-assets-international-b3.md#65-screening-who-sends-each-deposit) |
| `internal/travelrule`, `internal/payments` (travelrule) | The travel rule: IVMS101.2023 with its constraints C1–C11 (LEI check digits, GLEIF codes, ISO countries), sent through a travel-rule network before a withdrawal to another provider (refused without an acceptance), the owner's declaration for self-hosted wallets, and signed inbound messages matched to deposits | [09 §6.6](../docs/09-digital-assets-international-b3.md#66-the-travel-rule) |
| `internal/console` | The web console at `/console/`: every API function in the browser, statements checked client-side; static, embedded, strict CSP | below |
| `internal/backoffice` | The operators' back-office on its own listener (`OPS_ADDR`). The server signs in at the company's identity provider (authorization code with PKCE and a nonce) and stores only a session cookie's hash. A queue per partner, KYB, compliance, fraud reviews, reconciliation exceptions, partners' signing keys, key and terminal revocation and the audit trail, through the operator commands' own methods; static, embedded, the console's CSP | [runbook](../integration/operations-runbook.md) |
| `internal/schemesim`, `internal/pixsim` | Simulators of the card host (network + issuer) and of a Pix PSP | below |

Binaries (`cmd/`): `platform` (serve, migrate, apikey, integrations, verify-ledger, release-due, settle, and the operator commands below), `signer` (holds the receipts and transparency keys and signs for the platform over mutual TLS, [integration/hsm.md](../integration/hsm.md)), `relaysim` (the sandbox's Nostr relay: gift wraps read only by their NIP-42-authenticated recipient), `schemesim`, `pixsim`, `devpki`, `tapsim` (terminal emulator; `-bdk` sends a certified reader's DUKPT format), `smoke` (runs all of them together) and `conformance` (writes the merchant apps' test vectors, [`../mobile/conformance/vectors.json`](../mobile/conformance/vectors.json)).

## Quick start

```bash
cd payments/platform
go test -race ./...         # unit, integration and end-to-end tests; starts a throwaway PostgreSQL if one is installed
docker compose up --build   # sandbox stack on http://localhost:8080
```

`docker build .` makes the release image: `platform` and `signer`, without the simulators, on a base image pinned by digest. `node ../tools/sbom.mjs platform Dockerfile <binaries>` lists what is in it ([05 §4.1](../docs/05-mobile.md#41-what-a-release-is-made-of)).

With PostgreSQL installed and no Docker, `DATABASE_URL=postgres://… go run ./cmd/smoke` builds every binary, starts them as separate processes with a fresh dev PKI, and drives a tap, a decline, a Pix payment over the PSP's mTLS webhook, and a payout. It then checks the ledger. With `-serve FILE` it keeps the whole stack running after the checks and writes the API URL, a partner API key, a merchant and the sandbox's card key to `FILE`, for the mobile apps' integration tests ([`../mobile`](../mobile)).

Talking to the sandbox:

```bash
docker compose exec platform platform apikey -tenant 00000000-0000-4000-8000-000000000001   # prints sk_test_…
export KEY=sk_test_…
curl -s localhost:8080/v1/merchants -H "Authorization: Bearer $KEY" -H "Idempotency-Key: $(uuidgen)" -d '{
  "legal": {"document": {"type": "cnpj", "number": "12345678000195"}, "legal_name": "Cafe Aurora Ltda",
            "trade_name": "Café Aurora", "mcc": "5812", "address": {"city": "São Paulo"}},
  "settlement": {"default_speed": "instant"}}'
curl -s localhost:8080/v1/terminals -H "Authorization: Bearer $KEY" -H "Idempotency-Key: $(uuidgen)" -d '{"merchant_id": "mer_…"}'
go run ./cmd/tapsim -key $KEY -merchant mer_… -terminal T… -amount 12990 \
  -dev-key 6361726464617461206465762d6b657920666f722073616e64626f78206f6e6c
```

## The simulators

**`schemesim`** plays the card network and the issuer, driven by the cents of the amount, the way scheme test scripts use magic amounts:

| Amount ends in | Response |
|----------------|----------|
| `05` `51` `54` `55` `57` `59` `61` `65` `91` `96` | That response code (65 comes with a Mastercard-style merchant advice code) |
| `98` | No answer: the switch times out and reverses |
| `99` | Answers after `-late-delay`: a late response after the timeout |
| anything else | `00` approved, 6-character authorization code, network transaction ID, issuer data in DE 55 |

A refund is approved whatever its cents, except `57` (refused) and `98` (no answer), so that part of any sale can be given back. It answers 0800 sign-on and echo, sends host-initiated echoes on request, and refuses financial messages before sign-on (`-require-sign-on`).

**`pixsim`** implements the PSP side of API Pix (OAuth2, `PUT/GET/PATCH /cob/{txid}`, `GET /pix` with paging, `GET /pix/{e2eid}`, `PUT/GET /pix/{e2eid}/devolucao/{id}`, `PUT/GET /webhook/{chave}`) with mutual TLS, the generic transfer contract of `internal/pixout`, and these control endpoints: `POST /sim/pagar/{txid}` (a payer pays; `?tarde=true` pays a charge that was removed, expired or paid already), `POST /sim/devolucao/{e2eid}/{id}/liquidar` and `/recusar` (a refund settles, or the payer's bank refuses it), `POST /sim/med/{e2eid}` (the payer's PSP returns the Pix under the MED), `POST /sim/perder/{method}/{n}` (the next *n* API requests with this HTTP method are carried out, but their answers are lost) and `POST /sim/parar/{method}/{n}` (the next *n* are answered `503`, and nothing happens). The first four send the webhook to `{webhookUrl}/pix` over mutual TLS; with `?webhook=false` it is lost.

## Configuration

All configuration is environment variables plus a routes file (`deploy/routes.*.json`).

| Variable | Meaning |
|----------|---------|
| `PLATFORM_ENV` | `sandbox`, `certification` or `production` (guards below) |
| `DATABASE_URL` | PostgreSQL 16. Migrations run at start. Its user owns the tables and may create, or already has, the role `goonerspay_partner`; no transaction pooling in between ([integration points #1](../integration/integration-points.md#2-infrastructure)) |
| `ROUTES_FILE` | Card host routes: dialect (embedded name or licensed `dialect_file`), addresses per site, TLS files, acquirer ID, brands, fees, approval prior, and `test_sale`: the test card tried through each site every minute ([runbook §4.24](../integration/operations-runbook.md#424-a-test-sale-that-fails)). With a card number in it, the file is a secret |
| `ACQUIRER_ID`, `CARD_PRESENT_TIMEOUT` | DE 32 and T_resp (default 10 s) |
| `HTTP_ADDR`, `HTTP_TLS_*` | Partner and merchant API |
| `TERMINAL_ADDR`, `TERMINAL_TLS_CA/CERT/KEY` | Mutual-TLS listener for terminals (CA = terminal CA) |
| `PUBLIC_TERMINAL_URL` | That listener's `https://` address as terminals reach it, returned as `terminal_url` with every certificate issued; the apps send card sales there. Unset: the apps keep selling with their session, which only the sandbox accepts. Not set in `docker-compose.yml`: its development CA is not one a phone trusts |
| `TERMINAL_CA_CERT`, `TERMINAL_CA_KMS_KEY_ID` (or `TERMINAL_CA_KEY` outside production) | The terminal CA that signs terminals' CSRs (`POST /v1/terminals`, renewal at `POST /v1/terminals/{id}/certificate`): its certificate, which `TERMINAL_TLS_CA` must hold, and its key in AWS KMS (an `ECC_NIST_P256` signing key; `AWS_REGION`) or a PEM file. Unset: certificates come from an external terminal PKI, registered by SHA-256 |
| `KYB_REGISTRY`, `KYB_REGISTRY_URL`, `KYB_AUTO_APPROVE` | New merchants' KYB (docs/04 §2.5): `brasilapi` reads each CNPJ's registration at the Receita Federal through BrasilAPI, or through `KYB_REGISTRY_URL` (a self-hosted minhareceita); `sandbox` serves test companies (12345678000195 clears, 11222333000181 is closed, 12ABC34501DE35 has letters). `on` activates merchants whose check comes back approved. Required in production |
| `OPERATOR_OIDC_ISSUER`, `OPERATOR_OIDC_CLIENT_ID`, `OPERATOR_OIDC_DOMAINS`, `OPERATOR_OIDC_GROUP` (`OPERATOR_OIDC_CLIENT_SECRET` for Google) | Operator SSO: `platform login` signs in at the company's identity provider (device grant), and every operator command records the verified e-mail as its actor; `OPERATOR_ID_TOKEN` passes a token from automation. Required in production, with a domain or a group limiting who operates |
| `OPS_ADDR`, `OPS_PUBLIC_URL`, `OPS_OIDC_CLIENT_ID`, `OPS_OIDC_CLIENT_SECRET`; `OPS_TLS_CERT`, `OPS_TLS_KEY` (`OPS_TLS_CA` to require client certificates) | The back-office: its listener, the `https` address operators open, and its own web client at the operators' provider, whose redirect URI is the address followed by `/ops/callback`. It uses the issuer, domains and group above. Off without `OPS_ADDR`; production requires the client secret. Without the TLS files a proxy in front terminates TLS. Keep it off the public network |
| `PLAY_INTEGRITY`, `PLAY_INTEGRITY_STRONG` | `on`: every card sale from a key-attested Android phone carries a Play Integrity token over its body (`Play-Integrity-Token`), decoded by Google with the environment's Google credentials and checked against `ANDROID_PACKAGE` and `ANDROID_SIGNING_DIGESTS`; `PLAY_INTEGRITY_STRONG=on` asks for `MEETS_STRONG_INTEGRITY` |
| `DISPUTE_ALERTS_SECRET` | The shared secret (`whsec_…`) of the pre-dispute alerts adapter (Ethoca, Verifi) posting to `POST /v1/dispute-alerts/inbound`; without it the route answers `503` |
| `TSA_URLS`, `TSA_ROOTS` | RFC 3161 time-stamping authorities that date each daily transparency root (an ICP-Brasil ACT; `http://timestamp.digicert.com`), and their roots (PEM; default the system's). The tokens are served with the root at `GET /v1/transparency/{date}` |
| `OTS_CALENDARS`, `OTS_EXPLORER` | OpenTimestamps calendars that date the same roots in Bitcoin (`https://alice.btc.calendar.opentimestamps.org`; the calendars themselves, not a pool), and the Esplora API to read blocks from: your own node's, or a public one (`https://blockstream.info/api`). Served with the root as `opentimestamps` |
| `AUDIT_EXPORT_BUCKET`, `AUDIT_EXPORT_PREFIX`, `AUDIT_EXPORT_ENDPOINT` | The audit trail's hourly copies in an S3 bucket with Object Lock (compliance mode, ten years), with `AWS_REGION`. Required in production |
| `PIX_BASE_URL`, `PIX_TOKEN_URL`, `PIX_CLIENT_ID`, `PIX_CLIENT_SECRET`, `PIX_KEY`, `PIX_TLS_CA/CERT/KEY` | The PSP's API Pix (base URL includes `/v2`) |
| `PIX_WEBHOOK_ADDR`, `PIX_WEBHOOK_TLS_CA/CERT/KEY`, `PIX_WEBHOOK_PUBLIC_URL` | Listener for the PSP's webhooks (CA = the PSP's client CA). The public URL is registered with `PUT /webhook/{chave}` at start |
| `PAYOUT_BASE_URL` | Partner bank transfer API (generic adapter) |
| `KEK_PROVIDER`, `KEK_KEY_ID`, `AWS_REGION` | The vault's KMS and the platform's own key in it, beside which the platform makes one for each partner ([permissions](../integration/hsm.md#who-may-do-what-in-the-kms)): `aws-kms` or `gcp-kms` (production), or `local` with `VAULT_KEK_HEX` (**sandbox and certification only**) |
| `VAULT_FINGERPRINT_KEY_HEX` | The HMAC key of card fingerprints (from the secret manager) |
| `CARDDATA_HSM_KEY_ARN` | Readers' DUKPT card data decrypted in AWS Payment Cryptography (production) |
| `CARDDATA_DEV_KEY_HEX`, `CARDDATA_BDK_HEX` | The phones' development format and TDES DUKPT with the BDK in memory: **sandbox and certification only** |
| `HTTP_TLS_CLIENT_CERTS`, `CLIENT_CERT_HEADER` | `request`: the public TLS listener asks for client certificates, so partners can get certificate-bound tokens (`POST /oauth2/token`); behind a TLS-terminating proxy (`TRUST_PROXY`), the header carrying the client's certificate as URL-encoded PEM |
| `SIGNER_URL`, `SIGNER_TLS_CERT/KEY/CA` | The signer service that holds the receipts, transparency and inbox keys (production); without it, `RECEIPTS_SECRET_HEX`, `TRANSPARENCY_SECRET_HEX` and `INBOX_SECRET_HEX` in memory (sandbox) |
| `RECEIPTS_SECRET_HEX`, `RELAYS`, `RELAYS_PUBLIC`, `RECEIPT_CLAIM_BASE` | Receipt signing key (the signer in production), the relays receipts are published to (and, when different, the addresses browsers and the shop's phones use), and the claim page's address: `https://<host>/c`, served by the platform with `/.well-known/nostr.json` ([03 §3.2](../docs/03-nostr-layer.md#32-claim-by-qr)) |
| `PAYMENT_LINK_BASE` | Where payment links begin ([02 §4.8](../docs/02-api-reference.md#48-payment-links)): `https://<host>/l` for a public host routed to the platform (default: `/l` on `PUBLIC_API_URL`). Outside the sandbox it must be https. Without either, or without Pix, `POST /v1/payment-links` answers `503` |
| `NOSTR_HOST` | What follows the `@` of the shops' and the platform's Nostr addresses ([03 §4.5](../docs/03-nostr-layer.md#45-a-shops-public-name-links-and-profile)): a host whose `/.well-known/nostr.json` reaches the platform, better the brand's than the API's (default: the host of `PUBLIC_API_URL`). Without either there are no public profiles |
| `INBOX_SECRET_HEX` | The key that writes private messages to merchants at the Nostr address they choose ([03 §5](../docs/03-nostr-layer.md#5-merchant-notifications)); in production the signer holds it. Without it, or without `RELAYS`, `PUT /v1/merchants/{id}/nostr-notices` answers `503` and everything else works |
| `TRANSPARENCY_MIRRORS` | Public relays that somebody else runs, which get the daily root and the audit trail's hourly head too ([03 §6.6](../docs/03-nostr-layer.md#66-anchoring)) |
| `TRANSPARENCY_SECRET_HEX`, `TRANSPARENCY_PAD_TO` | Signs the daily public roots and the audit trail's hourly head (enclave in production); log padding (default 4096 leaves). With the receipts key, turns on daily statements |
| `TRANSPARENCY_FORMER_KEYS` | The public keys (npub or hex, comma-separated) that signed roots and heads before the transparency key was changed, for `audit-verify` and the nightly check |
| `APPATTEST_ROOT_CA`, `APPATTEST_APP_ID`, `APPATTEST_ENVIRONMENT` | Apple App Attestation Root CA (PEM file), `TEAMID.bundle`, `production` or development |
| `ANDROID_ATTESTATION_STATUS` | Google's attestation certificate status list (default its URL; a file or a mirror also work), refreshed hourly; attestations are refused while it is missing or older than three days. `off` skips it, outside production only |
| `ANDROID_ATTESTATION_ROOTS`, `ANDROID_PACKAGE`, `ANDROID_SIGNING_DIGESTS` | Google's hardware attestation roots (PEM file), application ID, SHA-256 of the signing certificates (comma-separated). Either set of roots makes attestation strict |
| `REGISTRAR_URL`, `PLATFORM_DOCUMENT` | Receivables registrar adapter and the platform's CNPJ (the beneficiary of its assignments). The sandbox uses an in-memory registrar without them |
| `RISK_MODE` | The fraud shield: `enforce` (default), `shadow` (assess and record, act on nothing) or `off` (refused in production) |
| `ADVANCE_LIMITS`, `RESERVE_DAYS` | What is advanced to each risk tier, as `tier:days of sales:reserve bps:starting limit in centavos` (default `A:30:0:5000000,B:15:0:2000000,C:3:1000:200000`; a tier left out gets nothing), and how long the reserve is held (default 90 days) |
| `ROOT_REBIND_HOLD` | How long money may not leave a merchant after operations replaced its root key ([03 §4.4](../docs/03-nostr-layer.md#44-recovery-compromise-and-rebinding)): `1h` to `168h`, default `24h` |
| `DISPUTE_THRESHOLDS` | The schemes' monitoring programmes, as `brand:ratio bps:disputes a month` (default `visa:150:1500,mastercard:150:100`; `elo` too) |
| `BOOTSTRAP_TENANT`, `BOOTSTRAP_CAPITAL` | Create a tenant's accounts at start; opening capital in the sandbox only |
| `METRICS_ADDR` | Internal listener for `GET /metrics` (Prometheus). Keep it off the public network |
| `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_HEADERS`, `TRACES_SHARE` | Where traces go: a collector's address for OTLP over HTTP (`http://collector:4318`; `/v1/traces` is added), what it asks for (`name=value,name=value`, values percent-encoded), and the share of the traces without a failure that is kept (default `0.05`). The signer has the same three. Unset: no traces |
| `RATE_LIMIT_PER_SECOND`, `RATE_LIMIT_BURST`, `AUTH_FAILURES_PER_MINUTE` | Per-replica limits (defaults 50/s, 100, 30/min); the edge enforces the global ones |
| `TRUST_PROXY` | `true` behind the edge: the client address is the last `X-Forwarded-For` entry |
| `PUBLIC_API_URL` | The API's external base URL. App logins and DPoP proofs sign the exact URL; required (https) outside the sandbox |
| `MAX_PAYMENT_AMOUNT` | Ceiling per payment intent in centavos (default 100000000, R$ 1.000.000,00) |
| `EXCHANGES`, `BINANCE_*`, `KRAKEN_*`, `COINBASE_*`, `CRYPTO_AUTHORIZATION`, `CRYPTO_FEE_BPS`, `CRYPTO_SPREAD_BPS` | Crypto venues and pricing ([09 §7](../docs/09-digital-assets-international-b3.md#7-configuration)) |
| `FX_PROVIDER`, `WISE_*`, `FX_AUTHORIZATION`, `FX_FEE_BPS`, `FX_SPREAD_BPS`, `IOF_FX_OUT_BPS`, `IOF_FX_IN_BPS` | Accounts abroad, câmbio pricing and IOF |
| `BROKER_URL`, `BROKER_TOKEN`, `BROKER_NAME`, `BRAPI_TOKEN` | The B3 broker and display prices |
| `SANCTIONS_LISTS`, `SCREENING_URL`, `SCREENING_TOKEN` | Sanctions screening: merchants' names at KYB and, with crypto, withdrawal addresses, deposit senders and travel-rule names ([09 §6.1](../docs/09-digital-assets-international-b3.md#61-crypto-the-central-banks-vasp-rules)). Lists are OFAC's `SDN.CSV`, the UN Security Council Consolidated List (XML) and address lists; a provider's contract screens addresses only. Production requires `SANCTIONS_LISTS` with the SDN file and the UN list; the sandbox uses its own test names and addresses without them |
| `REPORTING_NAME`, `REPORTING_URL` | The platform's name and URL in the DeCripto, beside `PLATFORM_DOCUMENT` |
| `BITCOIN_ESPLORA_URL`, `ETHEREUM_RPC_URL`, `POLYGON_RPC_URL`, `TRON_API_URL`, `TRON_API_KEY`, `SENDER_LOOKUP_URL`, `SENDER_LOOKUP_TOKEN` | Where the senders of deposits are read ([09 §6.5](../docs/09-digital-assets-international-b3.md#65-screening-who-sends-each-deposit)); comma-separated URLs are independent sources asked together; the sandbox's exchange answers for its own deposits |
| `TRAVEL_RULE_URL`, `TRAVEL_RULE_TOKEN`, `TRAVEL_RULE_INBOUND_SECRET`, `TRAVEL_RULE_THRESHOLD_BRL`, `TRAVEL_RULE_REVIEW_BRL`, `TRAVEL_RULE_RETENTION_YEARS`, `PLATFORM_LEI` | The travel-rule network and its values ([09 §6.6](../docs/09-digital-assets-international-b3.md#66-the-travel-rule)); the sandbox uses an in-memory network |

| Guard | sandbox | certification | production |
|-------|:-------:|:-------------:|:----------:|
| Plain TCP to a card host | allowed | refused | refused |
| `template-unverified` dialects | allowed | refused | refused |
| Opening capital | allowed | refused | refused |
| Software KEK, development decryptor, in-process receipts and transparency keys | allowed | allowed (test cards only) | refused |
| No receivables registrar, no attestation roots | allowed (in-memory registrar, attestation recorded) | allowed | refused |
| A partner's server takes money out of a merchant without a signature | allowed until it has a signing key | allowed until it has a signing key | refused |
| In-memory exchange, FX provider and broker | allowed (the default) | allowed | refused |
| Crypto or câmbio without `CRYPTO_AUTHORIZATION` / `FX_AUTHORIZATION` | allowed | allowed | refused |
| Crypto without sanctions screening sources, or without the DeCripto's CNPJ and URL | allowed (sandbox test list) | allowed | refused |
| Crypto without a sender lookup for every network, or without a travel-rule network and its inbound secret | allowed (the sandbox exchange and travel-rule network) | allowed | refused |

## Implemented API surface

Every operation of the [contract](../api/openapi.yaml) that is not marked *planned* is built. CI records what the end-to-end tests ask and what the API answers, and fails if one of them was never called or if a request or an answer is not what the contract says. The [endpoint index](../docs/02-api-reference.md#13-endpoint-index) lists them.

Every response carries `Api-Version`, `Request-Id` and, on keyed routes, `RateLimit` and `RateLimit-Policy`. The web console is served at `/console/`: sign in with an API key and every function above has a screen. `platform close-day -date` closes a business day by hand; `serve` does it every night after 01:00 in Brasília. The request examples in [02-api-reference.md](../docs/02-api-reference.md) are posted as written in `internal/e2e/spec_examples_test.go`.

Specified but not built yet, as far as the API shows it ([docs/11](../docs/11-status.md) lists every feature, built or not). The API answers these explicitly rather than half-working:

| Spec feature | Today | Needs |
|--------------|-------|-------|
| Card-not-present (`confirm` with a card) | `501` | EMVCo-certified 3DS server, network tokens ([01 §4–§5](../docs/01-acquiring-engine.md#4-emv-3-d-secure-card-not-present)) |
| Arbitration | Handled by operations at the sponsor | The sponsor's arbitration interface |
| `/v1/payment-methods` (card vault for card-not-present) | Not routed (`404`) | The card-not-present stack above |
| `/v1/accounts` (sub-ledgers whose holders are not merchants) | Every merchant has its account; transfers move money between them | Holders' KYB and payout rules ([02 §6.1](../docs/02-api-reference.md#61-post-v1accounts)) |

## Verification

`go test -race ./...` covers:

- the codec against known bytes, all three dialect encodings, fuzzing, and masking;
- scheme sessions against the simulator: sign-on, 200 concurrent correlated requests, timeouts, late responses, reconnect, and host echo;
- the switch: declines, timeout → SAF reversal with a correct DE 90, partial reversal DE 95, replay, cascade, and the routing example from the spec;
- the ledger on PostgreSQL: the spec's posting catalogue, idempotency conflicts, 40 concurrent payouts against one wallet (exactly 10 approved), shard sums, and the outbox;
- Pix over mutual TLS both ways: charge, payment, webhook, confirmation, idempotent devolução, its settlement webhook, transfers and problem details;
- Nostr cross-vectors with the JavaScript implementation;
- webhooks: both signature schemes against their vectors, a slow receiver beside a fast one, one that falls behind, one that is away and comes back, leases, two replicas, an orderly stop, replays to a new endpoint;
- configuration guards;
- the full API flow, with verified webhook signatures. Like every end-to-end test, it ends with the ledger's nine invariants;
- the ledger's own watch: each invariant violated on purpose, found and counted at the right moment, by one replica, and never by a check that sees only part of the ledger;
- crypto, accounts abroad and B3 end to end: a USDT payment settled in reais, unique amounts, conversions both ways, a withdrawal, a credit from abroad by reference, IOF, a payment abroad, suitability, lots and the fractional market, D+2 settlement; the exchange adapters' signatures and balances against fake venues;
- compliance for crypto: sanctions screening (a hit refused before anything moves, every attempt recorded, fail closed without a source or when one errors), the custody reconciliation (balanced after the flows, an unmatched deposit found at a quiet time, a coin that leaves without a journal), and the DeCripto (records from real operations, filing, no rewrite after filing, December's balances), whose encoder reproduces the manual's examples;
- deposit senders and the travel rule: a sanctioned sender's payment held, booked to the compliance hold, kept out of the custody difference and blocked; a lookup outage held, re-screened and released by the job; a frozen deposit nobody can match; withdrawals refused without a provider, on a rejection and without an answer, and accepted with IVMS101 that carries the merchant's CNPJ and the platform's LEI; inbound messages signed, idempotent, refused for invalid data or a foreign address, matched before and after the coins, a beneficiary that is not the merchant reviewed, a payer's declaration, and a missing originator's review closed when the data arrives; payloads and declarations sealed at rest, kept out of lists, read only with `travel_rule:read` and redacted after the retention period; names screened against the SDN list (a listed beneficiary refused, a listed payer or originator held, a late name reviewed);
- keys and secrets: an expired API key refused, webhook secrets and key pairs rotated with an overlap in which both signatures verify, and at once;
- partners kept apart by the database too: every table has its row-level policy or no rights for a partner's request, a statement without a tenant reaches only the caller's rows, connections change hands between partners under load, and what is one thing for all partners (a card's use, a company's receivables, crypto amounts) still counts them all;
- the audit trail: hash-chained and append-only, its head signed and published every hour and in the day's root; an edited row, a recomputed chain, a forged head and heads deleted from the database all caught, against what the relays hold; no head signed over an altered trail; the hourly copies verified without the database;
- operations: merchant lifecycle and revocations with their audit rows, a chargeback larger than the balance (booked as owed, recovered after the win), merchant acceptance and deadline expiry, a settlement report with true-ups, suspense, duplicate and replay protection, a lost Pix webhook healed by reconciliation, a MED return applied once, the jobs lease and the metrics.

- the integration surface: the lists with their filters and cursors, the period summary against the period before, a disabled webhook endpoint that queues nothing, the sandbox Pix payment, and the versioning and rate-limit headers; with `GOONERSPAY_RECORD=FILE` the end-to-end tests record every request and response, and `tools/check-responses.mjs FILE --strict` checks each against the OpenAPI contract and fails when an operation was never exercised;

- security: tenant isolation on every route, scopes, input hardening, headers, rate limits, webhook SSRF and redirects, sealed webhook secrets, card data in no log or clear column, and STAN reuse ([security assessment](../integration/security-assessment.md)).

CI (`.github/workflows/payments-platform.yml`) adds the contract check of every recorded response, staticcheck, gosec, short fuzzing, the multi-process smoke test (which also runs the operator commands and scrapes `/metrics`), govulncheck, and the Docker image build.

## Operations

Operators run the platform with subcommands of the same binary, in the same environment as `serve`. Commands that change access or money take `-actor` (the operator's SSO identity) and `-reason`, recorded in `ops_audit`. [The runbook](../integration/operations-runbook.md) has the daily schedule, the import formats, the alerts and the procedures.

| Command | Does |
|---------|------|
| `merchant-status` | KYB approval or rejection, restriction, reactivation, closure |
| `terminal-revoke`, `apikey-list`, `apikey-revoke` | Lost devices and leaked keys |
| `app-versions`, `app-block`, `app-unblock` | What the merchants' phones run; stop a compromised version of the app or of a card SDK, and lift it ([runbook §4.16](../integration/operations-runbook.md#416-stopping-a-compromised-version)) |
| `disputes-import`, `disputes-list`, `dispute-show`, `dispute-filed` | Chargeback notices from the sponsor; the answers to file with it, each with its evidence; noting one as filed ([runbook §4.6](../integration/operations-runbook.md#46-chargebacks)) |
| `payout-schedules`, `payout-schedule-stop` | A partner's standing payouts, with who set each one up; end one the merchant does not know ([runbook §4.5](../integration/operations-runbook.md#45-api-keys-signing-keys-and-webhook-secrets)) |
| `public-name`, `public-name-withdraw` | Whose the name in a payment link's address is; take away one that passes for somebody else ([runbook §4.22](../integration/operations-runbook.md#422-a-public-name-that-passes-for-somebody-else)) |
| `partner-keys`, `partner-key-create`, `partner-key-destroy`, `partner-key-decide`, `partner-key-restore` | The key each partner's data is sealed under. When a partner leaves: what is in the way, one operator who asks for the key's destruction, another who decides, and how to take it back ([runbook §4.23](../integration/operations-runbook.md#423-when-a-partner-leaves)) |
| `write-off` | What a closed merchant could not repay |
| `recon-card`, `recon-pix`, `recon-exceptions`, `recon-allocate`, `recon-resolve` | Settlement-report and daily Pix reconciliation, and the exception queue |
| `recon-custody` | The balances at each exchange and at the currency provider against the ledger's custody, now (the job runs it every night) |
| `outcomes`, `outcome-decide` | Payouts, conversions, withdrawals, payments abroad, sales of crypto payments and orders at B3 whose outcome nobody knows; settle one from the records of the bank or the venue ([runbook §4.19](../integration/operations-runbook.md#419-something-without-an-outcome)) |
| `deposit-decide`, `credit-decide` | Coins no charge matches, and money from abroad without a merchant's reference: returned to the sender, or credited to the merchant it was meant for |
| `pix-decide` | A Pix that names no charge and no shop: returned to its payer, credited to the merchant it was meant for, or the platform's own ([runbook §4.18](../integration/operations-runbook.md#418-pix-that-no-sale-was-waiting-for)) |
| `decripto`, `decripto-filed` | Write a month's DeCripto for filing; record the Coleta Nacional's receipt |
| `audit-verify`, `audit-accept` | Walk the audit trail's hash chain and compare it with every head the platform published, in the database and on the relays; exit 1 when it was altered. Record why it lacks some after a restored backup ([runbook §6](../integration/operations-runbook.md#6-audit-trail)) |
| `oauth-client`, `oauth-client-list`, `oauth-client-revoke` | Partners' OAuth clients for certificate-bound tokens (`POST /oauth2/token`): registered by their certificates' thumbprints, revoked with their live tokens; audited |
| `integrations` | Which external APIs are live, simulated or off, and what production still needs; `-strict` exits 1 while one it requires is not live ([integration kit](../integration/README.md#which-connections-are-live)) |
| `compliance-cases`, `compliance-decide` | List held deposits and travel-rule reviews; release, block or close one with a note ([runbook §4.12](../integration/operations-runbook.md#412-a-held-crypto-deposit)) |

The daily queue also has a web back-office (`OPS_ADDR`, `internal/backoffice`): KYB decisions with the registry's data and every finding, compliance cases, fraud reviews, reconciliation exceptions, key and terminal revocation, and the audit trail with its chain check. Operators sign in with the company's SSO. It calls the same methods as the commands above and records the verified e-mail as the actor, so this work needs no database credentials. Issuing keys, imports and manual postings stay in the commands.

`serve` runs the periodic jobs every minute on one replica at a time (scheduled releases, standing payouts, payout outcomes, dispute deadlines, shortfall recovery, the previous day's Pix reconciliation after 06:00 Brasília time, crypto deposits and expiries, trades and transfers without an outcome, credits from abroad, B3 settlement, the custody reconciliation after 02:00, and last month's DeCripto on the first days of the month).
