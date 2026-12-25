# Module 2b: Merchant and BaaS REST API, mTLS and Webhooks

The REST API is how merchants' apps, BaaS partners and the platform's own clients reach the acquiring engine ([01](01-acquiring-engine.md)) and the ledger ([04 §3](04-serverless-backend.md#3-ledger)). The machine-readable contract is [`api/openapi.yaml`](../api/openapi.yaml) (OpenAPI 3.1). This document explains it and shows full request and response payloads.

---

## 1. Conventions

### 1.1 Hosts

| Host | Purpose | PCI scope | Client authentication |
|------|---------|-----------|-----------------------|
| `api.goonerspay.example` | Every non-card endpoint | Out of scope | OAuth 2.0 access token bound to an mTLS certificate (partners), or a DPoP-bound session from Nostr login (merchant apps) |
| `vault.goonerspay.example` | Accepts PANs (hosted fields, server-to-server tokenization) | **CDE** | Publishable key (browser) or mTLS + token (PCI-compliant partners) |
| `terminal.goonerspay.example` | Card-present authorizations from terminals (MPoC apps, BLE reader bridges) | **CDE** | Terminal mTLS certificate + attestation token |
| `*.sandbox.goonerspay.example` | Sandbox with scheme simulators, test cards and simulated relays | None | Same as production, with sandbox credentials |

The PAN never transits `api.` hosts. Hosted fields and SDKs post card data straight to `vault.`, so a merchant integrating through them stays in SAQ A scope.

### 1.2 Authentication

| Client | Mechanism | Standard |
|--------|-----------|----------|
| BaaS partner servers | An API key with scopes (`Authorization: Bearer sk_test_…` in the sandbox, `sk_live_…` in production), issued by the operator and expiring; or, without a long-lived secret, the `client_credentials` grant with mTLS client authentication, the access token (5 min) bound to the client's certificate ([§3.1](#31-post-oauth2token-partners)) | RFC 6750; RFC 6749 §4.4 with RFC 8705, aligned with the FAPI 2.0 security profile |
| Merchant apps | A Nostr HTTP Auth event (NIP-98, kind 27235) signed by an authorized device key is exchanged for a 15-minute session token bound to a DPoP key. Sending money out, or stopping another phone, takes one more signature, made with somebody at the phone (`Step-Up`, [§3.2](#32-post-v1authnostr-merchant-apps)) | NIP-98, RFC 9449 ([03 §4](03-nostr-layer.md#4-merchant-identity-and-authentication)) |
| Terminals | Device certificate issued after attestation + per-request attestation token | [05 §2.4](05-mobile.md#24-attestation-and-device-integrity) |
| What takes money out of a merchant, from a partner's server | The same, and signed with a key only the partner has, over the method, the address, the body's digest and the `Idempotency-Key` ([§1.7](#17-signed-requests)) | RFC 9421, RFC 9530 |

### 1.3 Versioning

A request names the contract it was written against in `Api-Version: 2026-10-01`; without it the current version applies, and every response says which version answered it in its own `Api-Version` header. A version the platform does not answer is `400 unsupported_api_version`. Breaking changes ship as a new date. Each version is supported for at least 24 months after its successor ships.

### 1.4 Idempotency

Every `POST` takes an `Idempotency-Key` header (a UUID or ULID). The platform keeps `(tenant, key) → (request hash, response)` for 24 hours; after that the key counts as new:

| Situation | Response |
|-----------|----------|
| First request | Processed normally; the response is stored |
| Same key, same body, request finished | The stored response, with `Idempotent-Replayed: true` |
| Same key, same body, request still running | `409 Conflict`, `type: .../idempotency-in-progress`, `Retry-After: 1` |
| Same key, different body | `422`, `type: .../idempotency-key-reused` |

A request runs for one minute at most. If a server stopped before answering one, the same key runs it again after two minutes. An answer that shows a secret once (a webhook's signing secret, an enrollment code) is replayed like any other, but kept sealed.

The stored answer is the first one, also when it said `processing`: a conversion, a withdrawal, a payment abroad or an order at B3 whose venue had not answered yet ([§11](#11-crypto-accounts-abroad-and-b3)). Asking again with the key repeats that answer. Read the object with its `GET`, or wait for its webhook, to see how it ended.

A request that changes something runs to its end even when its client disconnects halfway, because the bank or the network it already asked will answer anyway. Ask again with the same key for the answer. A card sale is the exception: nobody saw that it was approved, so it is undone ([§4.5](#45-post-v1terminalauthorizations-card-present-cde)).

### 1.5 Errors

Errors use Problem Details (RFC 9457) with a stable `code`:

```json
{
  "type": "https://docs.goonerspay.example/errors/card-declined",
  "title": "The card was declined",
  "status": 402,
  "code": "card_declined",
  "decline_code": "insufficient_funds",
  "detail": "The issuer declined the authorization.",
  "instance": "/v1/payment-intents/pi_01JBK3T2W8C9M4N5P6Q7R8S9TA/confirm",
  "request_id": "req_01JBK3V0B7Q2C3D4E5F6G7H8J9",
  "retryable": false,
  "customer_message": "Pagamento recusado. Tente outro cartão."
}
```

### 1.6 Common formats

- **Money** is always an integer in minor units plus an ISO 4217 code: `"amount": 12990, "currency": "BRL"` is R$ 129,90. Floats never appear.
- **IDs** are prefixed ULIDs (`pi_`, `pm_`, `acc_`, `po_`, `dp_`, `mer_`, `dev_`, `st_`), sortable by creation time.
- **Times** are RFC 3339 UTC.
- **Lists** use cursor pagination: `?limit=50&starting_after=pi_…`, returning `{ "data": [...], "has_more": true, "next_cursor": "…" }`.
- **Rate limits** are sent on every authenticated response as `RateLimit-Policy: "per-key";q=<quota>;w=<seconds>` and `RateLimit: "per-key";r=<remaining>;t=<seconds until full>` (draft-ietf-httpapi-ratelimit-headers). `429` comes with `Retry-After`.
- **Request IDs**: every response carries `Request-Id`, and every error repeats it as `request_id`. Quote it to support.

### 1.7 Signed requests

An API key is a secret that travels with every request, and such secrets leak: into a log, a repository, somebody's laptop. So what a partner's server does with a merchant's money also carries a signature, made with a key that never leaves the partner:

| Request | Why |
|---------|-----|
| `POST /v1/payouts`, `POST /v1/crypto/withdrawals`, `POST /v1/international/payouts` | The money leaves the platform |
| `POST /v1/payout-schedules` | It says where the money goes from then on |
| `POST /v1/transfers` | It goes to another merchant |
| `POST /v1/merchants/{id}/enrollment-codes` | The code lets in a phone, which can send money too |

It is an HTTP Message Signature (RFC 9421) over the method, the address, the body's digest (`Content-Digest`, RFC 9530) and the `Idempotency-Key`:

```http
POST /v1/payouts HTTP/1.1
Host: api.goonerspay.example
Authorization: Bearer sk_live_…
Idempotency-Key: 0b9f6f0e-3a51-4c7e-8d24-91f5b6a7c3d2
Content-Type: application/json
Content-Digest: sha-256=:BvKIrqXZccNH5p1kN4RT5947pPDTRUiZ4+KtlabsPL4=:
Signature-Input: sig1=("@method" "@authority" "@path" "content-digest" "idempotency-key");created=1793295968;keyid="sig_34571606cb7a0d71be377e671ddcccae"
Signature: sig1=:qzYIZRRF/+icGQ/b5FThctLzxA7N1JcddO4hmZOrHHhH0z4yp2IzteNgt+OW8KUMaf5oUM205SAb8zwRqvCPDg==:

{"quote_id":"pq_01JBK7F6G7H8J9K0M1M2N3P4Q5"}
```

What is signed is this text, its lines joined by a single line feed and none after the last:

```text
"@method": POST
"@authority": api.goonerspay.example
"@path": /v1/payouts
"content-digest": sha-256=:BvKIrqXZccNH5p1kN4RT5947pPDTRUiZ4+KtlabsPL4=:
"idempotency-key": 0b9f6f0e-3a51-4c7e-8d24-91f5b6a7c3d2
"@signature-params": ("@method" "@authority" "@path" "content-digest" "idempotency-key");created=1793295968;keyid="sig_34571606cb7a0d71be377e671ddcccae"
```

The key here is the one RFC 9421 prints for tests (B.1.4). An Ed25519 key gives one signature for each text, so your code can be tested against this example. [10 §5](10-integration-guide.md#5-signing-what-sends-money-out) has a signer in JavaScript, and a server in Go can import `platform/pkg/httpsig`.

**The key** is Ed25519 or ECDSA P-256. The partner makes the pair, keeps the private half in its secret manager or HSM, and sends operations the public one:

```bash
openssl genpkey -algorithm ed25519 -out signing.pem
openssl pkey -in signing.pem -pubout -out signing.pub.pem
echo "sig_$(openssl pkey -pubin -in signing.pub.pem -outform DER | sha256sum | cut -c1-32)"   # its ID
```

The ID is the key's fingerprint, so both sides compute it. Before operations register a key, they call the partner at a number they already had and have the ID read to them: a key can be swapped on its way. The webhook `signing_key.registered` then tells the partner, and `GET /v1/signing-keys` lists the keys with any of the partner's API keys. To replace a key, have the new one registered, sign with it, and ask operations to revoke the old one.

**When it is needed.** In production, always. In the sandbox, from the moment the partner has a signing key, so an integration can start without one (`signature_required` in `GET /v1/signing-keys` says which). A signature that is sent is checked in both.

**What the platform refuses**, with `403 signature_required` and the header `Accept-Signature`, which names what to cover:

- a signature that leaves one of those five parts out, or the query string of an address that has one (`@query`);
- one whose `created` is more than 5 minutes away from the platform's clock;
- one by a key that is not registered, or was revoked;
- a `Content-Digest` that is not the body's: take it over the exact bytes you send;
- one that does not verify. The answer then has the text it should have signed in `signature_base`. Compare it with yours byte by byte.

A refused request did nothing, and its answer is not kept under the `Idempotency-Key`. Sign a retry anew, with the same key and a new `created`: it gets the first answer again ([§1.4](#14-idempotency)). So does a copy of a signed request that somebody else sends, which moves nothing a second time.

**What stays.** The audit trail keeps, with each payout, standing payout, withdrawal, payment abroad, transfer and enrollment code, who ordered it, the text that was signed and the signature. The text has the body's digest and not the body, which can name people: keep your requests if you may have to show later what you ordered. For a phone it keeps the signed confirmation ([§3.2](#32-post-v1authnostr-merchant-apps)).

The web console signs too, with a key it makes in the browser (*Chaves de assinatura*). Nobody can read its private half, not even the page. The browser forgets it when the site's data are erased; then make another and have it registered.

---

## 2. Transport security: TLS 1.3 with mutual authentication

### 2.1 Handshake

```mermaid
sequenceDiagram
  autonumber
  participant C as Client (partner server / terminal)
  participant S as Platform edge
  C->>S: ClientHello (TLS 1.3, key_share X25519MLKEM768 + X25519,<br/>signature_algorithms, SNI, ALPN h2)
  S->>C: ServerHello (selected key share)
  Note over C,S: Handshake keys derived (HKDF from the hybrid shared secret)
  S->>C: {EncryptedExtensions}
  S->>C: {CertificateRequest} (acceptable CAs: Partner CA / Terminal CA)
  S->>C: {Certificate} (ECDSA P-256 chain)
  S->>C: {CertificateVerify} (signature over the transcript)
  S->>C: {Finished}
  C->>C: Verify server chain + SPKI pin
  C->>S: {Certificate} (client chain)
  C->>S: {CertificateVerify} (proves possession of the client key)
  C->>S: {Finished}
  Note over C,S: Application keys. 0-RTT is refused.
  C->>S: POST /oauth2/token (client_assertion not needed: the mTLS cert authenticates)
  S-->>C: access_token with cnf.x5t#S256 = SHA-256(client cert)
  C->>S: API calls with Authorization: Bearer (same TLS client cert)
  S->>S: Compare token cnf with the presented certificate thumbprint
```

### 2.2 Profile

| Parameter | Value | Rationale |
|-----------|-------|-----------|
| Protocol | TLS 1.3 only on mTLS hosts. TLS 1.2 (ECDHE + AEAD) accepted on the public `api.` host for browsers until 2027-06-30. | 1.3 removes static RSA, renegotiation and weak suites |
| Cipher suites | `TLS_AES_128_GCM_SHA256`, `TLS_AES_256_GCM_SHA384`, `TLS_CHACHA20_POLY1305_SHA256` | All AEAD. ChaCha20 for phones without AES acceleration |
| Key exchange groups | `X25519MLKEM768` (preferred), `X25519`, `secp256r1` | Hybrid post-quantum key agreement against harvest-now-decrypt-later, with a classical fallback. The same stance as the SMA messenger ([`messenger/docs/02-crypto-protocol.md`](../../messenger/docs/02-crypto-protocol.md)) |
| Certificates | ECDSA P-256. Partner client certificates last 90 days; terminal certificates 30 days; internal workload certificates (SPIFFE) 24 hours | Short lifetimes make revocation mostly unnecessary |
| Issuance | Partner CA per tenant (intermediate under an offline root kept in an HSM). Terminal CA issues only after attestation ([05 §2.4](05-mobile.md#24-attestation-and-device-integrity)) | Compromising one tenant's CA cannot reach another |
| Revocation | CRL for partner certificates, propagated to the edge in ≤ 5 min. Terminals: deny-list by serial number | |
| Resumption | PSK with (EC)DHE (`psk_dhe_ke`) only. **0-RTT disabled.** | 0-RTT data can be replayed, which is unacceptable for payment requests |
| Pinning | Apps pin the SPKI of two intermediates (current + next). Partners are advised to pin the root | Survives a rotation without an app update |
| Token binding | Access tokens carry `cnf.x5t#S256` and are rejected over any other certificate | A stolen token is useless without the private key |

### 2.3 Edge enforcement

The edge (Cloudflare API Shield with the platform's own CA) validates the client chain. A Worker then reads the verified certificate fingerprint from the request metadata and compares it with the token's `cnf` before forwarding over an authenticated origin tunnel to the core. A request whose certificate is unverified, revoked, or does not match its token is rejected with `401` and never reaches the origin.

---

## 3. Authentication endpoints

### 3.1 `POST /oauth2/token` (partners)

Partners authenticate with an API key (§1.2), or, without a long-lived secret, with this exchange: the OAuth 2.0 client-credentials grant over mutual TLS (RFC 8705).

The operator registers the client with the SHA-256 thumbprint of the partner's certificate (`platform oauth-client -tenant … -name … -scopes … -cert partner.pem`). The partner then asks for a token over a TLS connection that presents that certificate.

The token is opaque, works for 300 seconds, and carries the scopes granted: all the client's, or the subset asked for in `scope`. It is accepted only on connections presenting the same certificate; any other connection gets `401 token_binding`. Revoking the client (`platform oauth-client-revoke`) ends its tokens at once.

```http
POST /oauth2/token HTTP/2
Host: api.goonerspay.example
Content-Type: application/x-www-form-urlencoded

grant_type=client_credentials&client_id=cli_01JB7Y3Q&scope=payments%3Awrite%20payments%3Aread
```

```json
{
  "access_token": "at_q0ZtW6m3T2bSx4Fv8Hk1LpYd9Rr5Nc7Ue2Ja6Gi0Bo4",
  "token_type": "Bearer",
  "expires_in": 300,
  "scope": "payments:write payments:read"
}
```

Errors follow RFC 6749 §5.2:

| Status | `error` | When |
|--------|---------|------|
| `400` | `unsupported_grant_type` | Any grant but `client_credentials` |
| `400` | `invalid_scope` | A scope the client may not have |
| `401` | `invalid_client` | No certificate, an unknown or revoked client, or not its certificate |

When the platform runs behind a TLS-terminating proxy, the proxy passes the client's certificate in a header: `CLIENT_CERT_HEADER` with `TRUST_PROXY`, as URL-encoded PEM.

Scopes: `payments:read`, `payments:write`, `refunds:write`, `disputes:write`, `accounts:read`, `accounts:write`, `payouts:write`, `merchants:write`, `webhooks:write`, `settlements:read`, `risk:read`, `risk:write`, `assets:read`, `assets:write`, `compliance:read`, `compliance:write`, `travel_rule:read`. A key with `*` holds every scope except `compliance:write` and `travel_rule:read`, which the platform grants by name to its compliance officers' keys: releasing or blocking funds a sanctions screening held is its decision, not a partner's, and the names and documents in travel-rule messages are read only by those who need them.

API keys expire: `platform apikey` issues them for a year by default (`-expires`, `0` for a key that lasts until revoked), and a request with an expired key answers `401 key_expired`. Issue the replacement, deploy it, then let the old one lapse or revoke it; `goonerspay_api_keys_expiring_14d` warns two weeks ahead.

### 3.2 `POST /v1/auth/nostr` (merchant apps)

The app signs a NIP-98 event for this exact URL and method, with the SHA-256 of the body in a `payload` tag. The body carries the DPoP public key that the session will be bound to.

```http
POST /v1/auth/nostr HTTP/2
Host: api.goonerspay.example
Authorization: Nostr eyJpZCI6ImQxNTY2ZmE3MTllNDYxMzgzZjAzZGQ2OTVlYWUwY2UzNjcwYTg5YTg0ZjdhMDgyYjVmMWNhYjM3ZWMwMjk1OWUiLCJwdWJrZXkiOiI2YTIyZTQzY2M5YmRiZWZhZDdmNDdjZmEzMWQyYjRkYWE0YTE3NjI0NDViNjQ0MzA1YjhkOWE5MGZiN2VkZmUyIiwiY3JlYXRlZF9hdCI6MTc5MzI5NTEzMCwia2luZCI6MjcyMzUsInRhZ3MiOltbInUiLCJodHRwczovL2FwaS5nb29uZXJzcGF5LmV4YW1wbGUvdjEvYXV0aC9ub3N0ciJdLFsibWV0aG9kIiwiUE9TVCJdLFsicGF5bG9hZCIsIjk1YjVjMWJhMzI4MzgxMzM0MjA1MjRkNDFjYjM2NzI0NTI5M2E0MWIwMzRiYTc4MmMyNDAwZTljYzBhNGQxOGUiXV0sImNvbnRlbnQiOiIiLCJzaWciOiIwYjNlN2U0NWIzYmM1ZDIwMDJjNjA0OTQ3NTgxNjNlNDVjOWZlYjhlNDk5OTU4MThlYjQzZDlhNTYxNjhkNjc2YTRlOWFkYzIxNWY0ZmNjNTE0MGU2ZGQ5NzgyZTJiMDQ2MGM0OTQxZDU0N2Q2YWY2NmJkMzgzODMwMmZkZjg1MiJ9
Content-Type: application/json
```

```json
{
  "dpop_jwk": { "kty": "EC", "crv": "P-256", "x": "f83OJ3D2xF1Bg8vub9tLe1gHMzV76e8Tus9uPHvRVEU", "y": "x_FEzRu9m36HLN_tue659LNpXW6pCyStikYjKIWI5a0" },
  "device_id": "dev_01JB9A2B3C4D5E6F7G8H9J0K1M",
  "message_key": {
    "pubkey": "767ca94eb295d4e60d2cd21b408051b2cac6a0bc532666557f420f8c281a5731",
    "expires_at": "2026-10-30T10:22:10Z",
    "sig": "6fedfb9e30da6c222c24bcea7f9e0327ee27a33ebb9a65574bb770af90f70b8cdf754474ba3d3e0cbfd02b77dac4f546d0b0e0ef7983eab26f83cf011bdb497f"
  }
}
```

The body goes on the wire in compact form, and the event's `payload` tag is the SHA-256 of exactly those bytes. The full signed event, the compact body and the complete header are in [`nostr/examples/27235-nip98-login.json`](../nostr/examples/27235-nip98-login.json).

`message_key` is what the shop's other phones reach this app with, to have a card read on it ([03 §4.6](03-nostr-layer.md#46-a-card-sale-on-another-phone-of-the-shop)). Its `sig` is the device key's, so a login with a key the device key does not vouch for, or vouches for longer than a day, is refused with `422`. Leave it out, and the others cannot reach this phone.

```json
{
  "session_token": "sess_live_9QzH2gYb6wN4dK1pX7vR3mT8cL5sJ0aE",
  "token_type": "DPoP",
  "expires_in": 900,
  "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P",
  "device_id": "dev_01JB9A2B3C4D5E6F7G8H9J0K1M",
  "scopes": ["payments:write", "payments:read", "accounts:read", "settlements:read", "payouts:write"],
  "relays": ["wss://relay.goonerspay.example", "wss://relay2.goonerspay.example"]
}
```

`relays` are the ones the shop's phones reach each other over. A platform without relays names none, and then no phone offers another.

When the platform verifies attestation and the device has not attested yet (a phone the owner added by its npub), the login is refused with `attestation_required`, and the app logs in again with its evidence in an `attestation` member next to `dpop_jwk`. From then on a copied device key opens no session on another phone:

- **Android** sends the Keystore attestation of its DPoP key, generated with a challenge bound to the device key. Its sessions are then pinned to that key.
- **An iPhone** attests a Secure Enclave key with App Attest over its device key and the one-time `attestation_challenge` that came with the refusal, good for one login within five minutes. That key then signs the exact body of every later login, DPoP key included, in `App-Attest-Assertion`; without it the login gets `403 assertion_invalid`.

```json
{ "type": "https://docs.goonerspay.example/errors/unauthorized", "title": "Login refused", "status": 401, "code": "unauthorized",
  "detail": "unauthorized: attestation_required: this device has not attested yet; send its attestation with the login",
  "attestation_challenge": "8f3a1c5e7b9d2f4a6c8e0b1d3f5a7c9e2b4d6f8a0c1e3f5b7d9a2c4e6f8b0d1f" }
```

Every later request carries `Authorization: DPoP <session_token>` and a `DPoP` header: a proof JWT (RFC 9449) signed by the key of `dpop_jwk`, for the request's method and URL, with `ath` = SHA-256 of the token and a `jti` used once. The DPoP key is generated in the phone's secure hardware (Android Keystore, Secure Enclave) and never leaves it, so a stolen token is useless on its own. A phone has one session: a login ends the one before within a minute. A session can call only the app routes (payment intents, terminal authorizations from its own terminal, its balance and entries, payouts, its devices and enrollment codes), and only for its own merchant. A phone that is taken off the device list or stopped ([§8.10](#810-stopping-a-phone)) loses its sessions at once, and its next login says when and by whom:

```json
{ "type": "https://docs.goonerspay.example/errors/unauthorized", "title": "Login refused", "status": 401, "code": "unauthorized",
  "detail": "unauthorized: the signing key is not an active device: it was revoked on 2026-10-29T17:52:10Z",
  "revoked_at": "2026-10-29T17:52:10Z", "revoked_by": "device" }
```

The server checks, in order: the event signature; `kind == 27235`; `created_at` within ±60 s; the `u` and `method` tags against the request; the `payload` hash against the body; that the event ID has not been seen before (a 120 s replay cache); and that the signing key is in the merchant's current device authorization list ([03 §4.2](03-nostr-layer.md#42-device-authorization)).

**Somebody at the phone.** A session proves which phone is asking, not that anybody is there: a phone snatched while it was unlocked has one. So whatever sends money out of the merchant (`POST /v1/payouts`, `/v1/payout-schedules`, `/v1/crypto/withdrawals` and `/v1/international/payouts`), and stopping another phone, also carries `Step-Up`: a NIP-98 event over this very request, as at login, with one more tag that names its `Idempotency-Key`. The device key signs it, and the phone unwraps that key only behind a finger, a face or the screen lock.

```http
POST /v1/payouts HTTP/2
Host: api.goonerspay.example
Authorization: DPoP sess_live_9QzH2gYb6wN4dK1pX7vR3mT8cL5sJ0aE
DPoP: eyJ0eXAiOiJkcG9wK2p3dCIsImFsZyI6IkVTMjU2IiwiandrIjp7Imt0eSI6IkVDIn19…
Idempotency-Key: 5e1c9b0a-7f42-4d3e-9a86-2b7d1f0c4e58
Step-Up: Nostr eyJpZCI6ImM2NThkYzQ1NzlhNjFkNzlkN2JlZWJkZTQyYjdhOTc4ZjEyNWUwMWFiNWRmZjA4NjA0YjI1MzAwYjhiYTMzOTQiLCJwdWJrZXkiOiI2YTIyZTQzY2M5YmRiZWZhZDdmNDdjZmEzMWQyYjRkYWE0YTE3NjI0NDViNjQ0MzA1YjhkOWE5MGZiN2VkZmUyIiwiY3JlYXRlZF9hdCI6MTc5MzI5NTk2OCwia2luZCI6MjcyMzUsInRhZ3MiOltbInUiLCJodHRwczovL2FwaS5nb29uZXJzcGF5LmV4YW1wbGUvdjEvcGF5b3V0cyJdLFsibWV0aG9kIiwiUE9TVCJdLFsicGF5bG9hZCIsIjA2ZjI4OGFlYTVkOTcxYzM0N2U2OWQ2NDM3ODQ1M2U3ZGUzYmE0ZjBkMzQ1NDg5OWUzZTJhZDk1YTZlYzNjYmUiXSxbImlkZW1wb3RlbmN5LWtleSIsIjVlMWM5YjBhLTdmNDItNGQzZS05YTg2LTJiN2QxZjBjNGU1OCJdXSwiY29udGVudCI6IiIsInNpZyI6ImU3YjcxMWI5ZDNmNWY2MzhhOTNmODdmNWJhNWQzZTg5YWE5NGY4M2VlYjViMjQ2MzA4MDVjMDNjMmE2ZGRkOTVmYjcyZjhmMjUxZTQxYmIwNDgxOWU2YmM2Y2I4YjdlNmRkZDc4YjAxZTcyNzIxMGFlMWI5ZmI4NmM5ZWZhNWJmIn0=
Content-Type: application/json

{"quote_id":"pq_01JBK7F6G7H8J9K0M1M2N3P4Q5"}
```

The event is in [`nostr/examples/27235-step-up.json`](../nostr/examples/27235-step-up.json). It is good for 60 seconds, for one request: sent again with the same key it repeats the answer, and nothing else. An app that asks again later signs again, under the same `Idempotency-Key`.

| Answer | Meaning |
|--------|---------|
| `403 step_up_required` | The signature is missing, too old, or covers another request. Nothing was done, and the key can be used again |
| `403 device_in_doubt` | The phone signed two different journals ([03 §7.1](03-nostr-layer.md#71-hash-chained-journal)), so its key may have been copied. It confirms nothing until it is paired again, with a new key |

A partner's server has nobody to ask, and never sends the header.

### 3.3 What a phone runs, and stopped versions

The apps say what they run in `GoonersPay-App`, with every request: the app and its build number, then each card SDK in it.

```http
GoonersPay-App: android/142 acme-mpoc/2.3.1
```

When a version turns out to be compromised, operations stop it ([runbook §4.16](../integration/operations-runbook.md#416-stopping-a-compromised-version)), in one of two ways:

| Block | The phone | The API |
|-------|-----------|---------|
| No card | Takes no card sales; Pix, refunds and the rest go on. The app says so on the payment method sheet | `POST /v1/terminal/authorizations` answers `403 card_version_blocked`; a login returns `"restrictions": ["no_card"]` |
| Update required | Shows only the update screen, with a button to the store | Everything answers `403 app_update_required`, except reading and canceling a payment intent (a sale under way ends properly) and the terminal's journal |

A block is in force on every server within 15 seconds, over a session and over the terminal's mutual TLS alike. A phone that does not say what it runs, or not in this format, counts as older than every version. Partners' servers and card machines that are not a phone's never need the header.

The header stops honest apps. A modified one can claim any version: App Attest and Play Integrity are what refuse it, and where Play Integrity is on, the build number Play itself reports is checked too.

---

## 4. Payments

### 4.1 Payment intent lifecycle

```mermaid
stateDiagram-v2
  [*] --> requires_payment_method
  requires_payment_method --> requires_confirmation: payment method attached
  requires_confirmation --> requires_action: 3DS challenge / Pix QR shown / tap pending
  requires_confirmation --> processing: confirm
  requires_action --> processing: action completed
  requires_action --> captured: Pix received
  requires_action --> canceled: cancel, or nobody paid in time
  processing --> authorized: approved, capture_method = manual
  processing --> captured: approved, capture_method = automatic
  processing --> failed: declined, authentication failed, or given up (4.5)
  authorized --> captured: capture
  authorized --> canceled: cancel (reversal)
  captured --> canceled: cancel on the day of the sale (reversal)
  captured --> partially_refunded
  partially_refunded --> refunded
  captured --> refunded
  captured --> disputed
  failed --> requires_payment_method: retry with another method
```

### 4.2 `POST /v1/payment-intents`

```http
POST /v1/payment-intents HTTP/2
Host: api.goonerspay.example
Authorization: Bearer eyJ…
Api-Version: 2026-10-01
Idempotency-Key: 01JBK3T2W8C9M4N5P6Q7R8S9TB
Content-Type: application/json
```

```json
{
  "amount": 12990,
  "currency": "BRL",
  "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P",
  "channel": "ecommerce",
  "payment_method_types": ["card", "pix"],
  "capture_method": "automatic",
  "installments": { "count": 3, "type": "merchant" },
  "statement_descriptor": "CAFE AURORA",
  "description": "Pedido #8812",
  "customer": { "email": "cliente@example.com", "document": { "type": "cpf", "number": "12345678909" } },
  "splits": [
    { "account_id": "acc_01JB9SE77ER000000000000001", "amount": 10990, "bears_fees": true },
    { "account_id": "acc_01JB9MKTP00000000000000001", "amount": 2000, "bears_fees": false }
  ],
  "receipt": { "nostr": true, "recipient_npub": null },
  "metadata": { "order_id": "8812" }
}
```

Response `201 Created`:

```json
{
  "id": "pi_01JBK3T2W8C9M4N5P6Q7R8S9TA",
  "object": "payment_intent",
  "status": "requires_payment_method",
  "amount": 12990,
  "amount_capturable": 0,
  "amount_captured": 0,
  "amount_refunded": 0,
  "currency": "BRL",
  "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P",
  "channel": "ecommerce",
  "payment_method_types": ["card", "pix"],
  "capture_method": "automatic",
  "installments": { "count": 3, "type": "merchant" },
  "client_secret": "pi_01JBK3T2W8C9M4N5P6Q7R8S9TA_secret_x7Gm2QpLw9",
  "splits": [
    { "account_id": "acc_01JB9SE77ER000000000000001", "amount": 10990, "bears_fees": true },
    { "account_id": "acc_01JB9MKTP00000000000000001", "amount": 2000, "bears_fees": false }
  ],
  "latest_attempt": null,
  "receipt": null,
  "created_at": "2026-10-29T17:41:52Z",
  "updated_at": "2026-10-29T17:41:52Z",
  "metadata": { "order_id": "8812" }
}
```

`installments.type` is `none`, `merchant` (*parcelado lojista*: the merchant receives per installment and the customer pays no interest), or `issuer` (*parcelado emissor*: the issuer finances the customer and the merchant receives as a single payment).

### 4.3 `POST /v1/payment-intents/{id}/confirm` (card, card-not-present)

```json
{
  "payment_method": "pm_card_01JBK2Q7N4M1V8C6X3Z9B5M2K0",
  "three_ds": {
    "mode": "automatic",
    "return_url": "https://loja.example/checkout/return",
    "browser": {
      "accept_header": "text/html,application/xhtml+xml",
      "user_agent": "Mozilla/5.0 (Linux; Android 15) AppleWebKit/537.36 Chrome/141.0 Mobile Safari/537.36",
      "language": "pt-BR",
      "color_depth": 24,
      "screen_height": 915,
      "screen_width": 412,
      "time_zone_offset_minutes": 180,
      "java_enabled": false,
      "javascript_enabled": true,
      "ip": "203.0.113.24"
    }
  }
}
```

When the issuer wants a challenge, the response is `200` with `status: requires_action`:

```json
{
  "id": "pi_01JBK3T2W8C9M4N5P6Q7R8S9TA",
  "object": "payment_intent",
  "status": "requires_action",
  "amount": 12990,
  "currency": "BRL",
  "next_action": {
    "type": "three_ds_challenge",
    "three_ds_session": "3ds_01JBK3VW1X2Y3Z4A5B6C7D8E9F",
    "acs_url": "https://acs.issuer.example/challenge",
    "creq": "eyJ0aHJlZURTU2VydmVyVHJhbnNJRCI6IjhhODgwZGMwLWQyZDItNDA2Ny1iY2IxLWIwOGQxNjkwYjI2ZSIsIm1lc3NhZ2VUeXBlIjoiQ1JlcSIsIm1lc3NhZ2VWZXJzaW9uIjoiMi4yLjAiLCJjaGFsbGVuZ2VXaW5kb3dTaXplIjoiMDUifQ",
    "message_version": "2.2.0",
    "expires_at": "2026-10-29T17:52:08Z"
  },
  "latest_attempt": {
    "type": "card",
    "three_ds": { "status": "challenge_required", "trans_status": "C" }
  }
}
```

After the challenge the SDK calls `GET /v1/payment-intents/{id}`. The platform has already received the RReq from the directory server and authorized:

```json
{
  "id": "pi_01JBK3T2W8C9M4N5P6Q7R8S9TA",
  "object": "payment_intent",
  "status": "captured",
  "amount": 12990,
  "amount_captured": 12990,
  "currency": "BRL",
  "latest_attempt": {
    "type": "card",
    "card": { "brand": "visa", "last4": "1111", "funding": "credit", "network_token_used": true, "issuer_country": "BR" },
    "three_ds": { "status": "authenticated", "trans_status": "Y", "eci": "05", "version": "2.2.0" },
    "authorization": {
      "code": "A1B2C3",
      "response_code": "00",
      "rrn": "630217004211",
      "network_transaction_id": "386302175513210",
      "route": "visa_direct",
      "approved_at": "2026-10-29T17:42:10Z"
    }
  },
  "receipt": {
    "claim_url": "https://r.goonerspay.example/c#k=5f0c3e9a17b2d4c86e1f7a9b0c2d4e6f8a1b3c5d7e9f0a2b4c6d8e0f1a3b5c7d"
  }
}
```

### 4.4 Pix

Confirming with `"payment_method_type": "pix"` returns a dynamic BR Code. Its payload URL resolves to the signed charge (JWS) defined by the Pix rules:

```json
{
  "id": "pi_01JBK4A1B2C3D4E5F6G7H8J9K0",
  "object": "payment_intent",
  "status": "requires_action",
  "amount": 12990,
  "currency": "BRL",
  "next_action": {
    "type": "pix_qr",
    "txid": "9d36b84fc70b478fb95c12729b90ca25",
    "br_code": "00020101021226830014br.gov.bcb.pix2561pix.goonerspay.example/qr/v2/9d36b84fc70b478fb95c12729b90ca255204000053039865406129.905802BR5911CAFE AURORA6009SAO PAULO62070503***6304EC1C",
    "expires_at": "2026-10-29T18:11:52Z"
  }
}
```

The `br_code` above has a valid CRC16 (checked by `npm run check`, §12). Payment arrives as a Pix settlement notification and moves the intent to `captured`. When a notification is lost, the platform finds the Pix in the bank's own list, usually within two minutes.

**How a charge ends without a sale.** The bank decides whether a charge was paid, so the platform ends it there first:

- *Nobody pays by `expires_at`*: within about a minute the payment is `canceled`, with `cancellation_reason: "expired"`. A customer who paid at the last second is not turned away: the payment is `captured` instead.
- *The merchant cancels* (§4.6): the charge can no longer be paid. If the customer had just paid, the answer is `409 already_paid` and the payment is `captured`. If the bank does not answer within five seconds, the payment is canceled all the same, and the charge is ended at the bank as soon as it answers.

**A Pix that arrives after the end** (its payment was under way when the charge was canceled, or the customer paid twice) never reaches the merchant's wallet. The platform sends it back to whoever paid, by itself. The payment shows it, and `payment_intent.late_payment` tells you when it arrives:

```json
{
  "late_payments": [
    { "end_to_end_id": "E18236120202610291812s0a7f3c9b21", "amount": 12990, "cause": "canceled", "status": "returned", "received_at": "2026-10-29T18:12:03Z" }
  ]
}
```

`cause` is `canceled` or `paid_twice`. `status` is `pending`, `returned` or `failed`. Do not refund it again: the money is already on its way. If the bank cannot return it, for instance because the payer's account was closed, operations settles it with you.

**A Pix to a static code makes its own payment.** A shop can also be paid to a *static code*, which is made without the bank: printed for its counter, or drawn by a phone that has no connection ([§8.9](#89-get-v1merchantsidpix-code)). No payment intent exists until a customer pays the code. Then the platform creates one, `captured` from the start, and sends `payment_intent.captured`. **So expect events about payments you did not create.** Such a payment costs, settles, is refunded and appears in lists, summaries and statements like any other Pix:

```json
{
  "id": "pi_01JBK4Z7N8P9Q0R1S2T3V4W5X6",
  "object": "payment_intent",
  "status": "captured",
  "amount": 4500,
  "amount_captured": 4500,
  "currency": "BRL",
  "merchant_id": "mer_01M69K0V3GC8TSECSX0HV48PR3",
  "channel": "pix",
  "latest_attempt": {
    "type": "pix",
    "txid": "GPA43WG9TM7C7K3M9QZ2AB",
    "static_code": true,
    "end_to_end_id": "E18236120202610291902s1b8c4d0e73"
  }
}
```

- **Check the amount before handing over the goods.** The payer types it when the code names none, and anybody can make another code with the same `txid`. So the platform credits every Pix to a shop's code, whatever its amount, and never sends one back by itself. To give the money back, refund the payment.
- **To follow a code**, read `GET /v1/payment-intents?txid=…`. An empty list means that nothing has arrived yet.
- **A Pix that names no shop** (sent to the platform's key without a code, or with one somebody made up) waits for operations, as does one above the most a payment may be. They send it back, or give it to the merchant it was meant for, as a payment like the one above.

### 4.5 `POST /v1/terminal/authorizations` (card-present, CDE)

Sent by the MPoC SDK inside the merchant app to `terminal.goonerspay.example` over the terminal's mTLS certificate. Card data and PIN are encrypted on the device under DUKPT keys and are opaque to the app itself.

```json
{
  "payment_intent_id": "pi_01JBK3Z9Y8X7W6V5T4S3R2Q1P0",
  "terminal_id": "TP000418",
  "stan": "004211",
  "local_time": "2026-10-29T14:42:08-03:00",
  "emv_application": "credit",
  "sred": {
    "format": "dukpt-tdes-cbc-tlv-v1",
    "ksn": "FFFF9876543210E00011",
    "ciphertext": "U59arBpUamQeR6jNq75kUGTgPrk/7HZijzVD8dCIPsBhZTga+QASAhUJ6Sy7RJK9AiGOd6GV8AOeRhbb96gSZ+x9WpBmrAl67Dnq6/J/bE2Ihx++SeV0bxxxvenx15rRMByPtnJmH38="
  },
  "pin": null,
  "device_risk": {
    "score": 0.1,
    "model": "gp-device-1",
    "signals": ["developer_options"]
  },
  "attestation": {
    "verdict_token": "eyJhbGciOiJFUzI1NiJ9.eyJ2ZXJkaWN0IjoicGFzcyJ9.sig",
    "obtained_at": "2026-10-29T17:40:01Z"
  },
  "journal_event_id": "a14d60ce8cf49c2c466a55a184869f29ef6954e6383144abe702bbec4c74e02b"
}
```

```json
{
  "status": "approved",
  "payment_intent_id": "pi_01JBK3Z9Y8X7W6V5T4S3R2Q1P0",
  "response_code": "00",
  "authorization_code": "B7K2Q9",
  "rrn": "630217004211",
  "card": { "brand": "visa", "last4": "0119", "application_label": "VISA CREDITO", "aid": "A0000000031010" },
  "cvm": "no_cvm",
  "issuer_response": { "arpc_and_scripts": "910A1A2B3C4D5E6F70800000" },
  "receipt": {
    "nostr_event_id": "18c003bb828009aa68df274084fb0bcca8de200d8b6c3908fa4bf2aeed447bd8",
    "claim_qr": "https://r.goonerspay.example/c#k=ada9e69e2445b65e0739afcfe36455f0f2157c9c6edf9fbd3250f48f5408d163"
  },
  "settlement": { "mode": "instant", "merchant_discount": 414, "advance_fee": 0, "net_available": 12576, "settles_on": "2026-11-28" }
}
```

`status` is `approved`, `declined` (with `decline_code`), `pin_required` (re-present with PIN on glass), or `timeout` (the platform has already queued a reversal; the app asks for another tap).

**A terminal that leaves before the answer.** When the terminal's connection closes before the platform answers, nobody at the counter saw an approval. The platform then gives the payment up: an approval is reversed at the network, and the payment fails with `decline_code: "connection_lost"`. What a stopped server left halfway ends the same way within three minutes, with `processing_error`. A sale that was already captured stands.

So after a lost answer, or an error, read the payment intent before anybody taps again:

| `status` | What became of the tap |
|---|---|
| `captured` | A sale. The receipt is in the payment |
| `failed` | Nothing was taken from the customer. `latest_attempt` has the `decline_code` and the same `customer_message` the lost answer had |
| `processing` | Not decided yet: read it again |
| `requires_payment_method` | The tap never arrived. Cancel the payment, so that a request still on its way cannot charge anybody |

Both apps do this ([05 §2.3](05-mobile.md#23-checkout-state-machine)). Whatever proxies the platform must close or reset its own request at once when the client disconnects; otherwise a sale nobody saw stands until someone cancels it.

**Card data formats.** `sred.format` says how the reader encrypted the card:

| Format | What it is | Who decrypts it |
|---|---|---|
| `dukpt-tdes-cbc-tlv-v1` | The card's EMV data objects (BER-TLV), zero-padded, TDES-CBC with a zero IV under the transaction's DUKPT data key (ANSI X9.24-1:2009); `ksn` has 20 hex digits | The payment HSM; in the sandbox, the BDK in memory (`CARDDATA_BDK_HEX`) |
| `dukpt-aes128-cbc-tlv-v1` | The same under AES DUKPT (ANSI X9.24-3:2017); `ksn` has 24 hex digits | The payment HSM only |
| `dev-aesgcm-v1` | The sandbox's development format | The sandbox only; production refuses it |

The example's blob is real: under the ANSI X9.24-1 test BDK `0123456789ABCDEFFEDCBA9876543210` it decrypts to a Visa test card ending in 0119 (AID A0000000031010) and the sale's EMV data. A format the platform has no decryptor for is refused with `422`, and the payment intent fails; a Tap to Pay on iPhone blob, which has no `ksn`, needs its payment service provider's decryptor first.

**Online PIN.** When the card's kernel or the issuer asks for the PIN (`pin_required`), the app starts a new payment intent and the reader takes the card again, with the PIN entered on its PIN pad. It asks once: a second `pin_required` after a PIN ends the sale. The PIN pad encrypts an ISO 9564-1 PIN block under the same transaction's DUKPT PIN key, and the app sends it as `pin`, beside `sred`:

```json
{
  "pin": { "format": "dukpt-tdes-iso0-v1", "ksn": "FFFF9876543210E00011", "ciphertext": "lGxcutze8Xs=" }
}
```

| Format | What it is | Who translates it |
|---|---|---|
| `dukpt-tdes-iso0-v1` | A format 0 PIN block, TDES-ECB under the transaction's DUKPT PIN-encryption key (ANSI X9.24-1:2009); `ksn` has 20 hex digits | The payment HSM; in the sandbox, the BDK and the network's PIN key in memory (`CARDDATA_PIN_KEY_HEX`) |
| `dukpt-aes128-iso4-v1` | A format 4 PIN block under AES DUKPT (ANSI X9.24-3:2017); `ksn` has 24 hex digits | The payment HSM only |

The payment HSM translates the block to a format 0 block under the PIN key the acquirer shares with the network (`CARDDATA_PIN_KEY_ARN`, a PEK imported in the sponsor's key ceremony). The translation is bound to the card's PAN, and the clear PIN never leaves the HSM. The translated block travels in DE 52.

- A block the HSM refuses, such as one built for another card or under another key, gets `422`, and the payment intent fails.
- An incorrect PIN is the issuer's to refuse: `declined` with `incorrect_pin`.
- A sale approved with the PIN answers `cvm: "online_pin"`, and its receipt says so too.
- Where no PIN key is configured, a `pin` is refused with `422` rather than dropped.

The example's block is real: PIN 1234 for the Visa test card ending in 0119, under the ANSI test BDK. The sandbox's issuer accepts PIN 1234 for every test card. The development format carries its PIN inside `sred`, as a clear format 0 block.

**App Attest assertion.** An iPhone attested with App Attest sends here, as with every login (§3.2), `App-Attest-Assertion`, the assertion its attested Secure Enclave key makes over SHA-256 of the exact request body, with a counter that only goes up. Without it, from another key, over another body, or with a counter already used, the request gets `403` (`assertion-invalid`) before anything reaches the card network. Android needs no assertion: its sessions are pinned to the hardware key it attested, which signs every DPoP proof.

**Fraud shield** ([07 §3](07-enhancements.md#3-autonomous-fraud-shield)). Before the issuer sees a tap, the platform scores it from its own history and weighs `device_risk`, the phone's score from model `gp-device-1` with at most five signal codes ([07 §3.9](07-enhancements.md#39-what-the-reference-implementation-builds)); unknown codes are dropped and the score is recomputed from the codes. The decision can be `declined` with `decline_code: "risk_declined"` (nothing reached the issuer), `pin_required` with `decline_code: "authentication_required"` (the card needs its PIN), or `approved` with `settlement.held: true`: the sale stands, but its money waits for a review (§5.1) instead of being released or advanced. A frozen terminal answers `409` until its review is resolved.

### 4.6 Capture, cancel, refund

| Endpoint | Body | Effect |
|----------|------|--------|
| `POST /v1/payment-intents/{id}/capture` | `{ "amount": 11990 }` (≤ authorized; optional) | Queues the clearing record. The uncaptured remainder is released by a partial reversal |
| `POST /v1/payment-intents/{id}/cancel` | `{ "reason": "requested_by_customer" }` | On the day of the sale, in Brasília: a full reversal (0400), and what the sale already paid the merchant leaves the wallet again. From the next day on the network has cleared it: `409 cancel_window_closed`, refund it instead. A payment nobody paid yet is given up; a Pix charge that was just paid answers `409 already_paid` (§4.4) |
| `POST /v1/refunds` | below | Online refund authorization + credit clearing record (card) or a Pix return (*devolução*) |

```json
{
  "payment_intent_id": "pi_01JBK3T2W8C9M4N5P6Q7R8S9TA",
  "amount": 4990,
  "reason": "requested_by_customer",
  "metadata": { "rma": "RMA-2231" }
}
```

```json
{
  "id": "re_01JBK5C3D4E5F6G7H8J9K0M1M2",
  "object": "refund",
  "payment_intent_id": "pi_01JBK3T2W8C9M4N5P6Q7R8S9TA",
  "amount": 4990,
  "currency": "BRL",
  "status": "succeeded",
  "method": "card_credit",
  "reason": "requested_by_customer",
  "metadata": { "rma": "RMA-2231" },
  "created_at": "2026-10-29T18:03:44Z"
}
```

A refund takes the money from the merchant first and gives it to the customer second:

1. The wallet is debited, with the other recipients' shares of a split sale ([§6.4](#64-split-payments)), and the refund is on record as `pending`. With too little in the wallet the answer is `422 insufficient_funds`: nobody is asked to pay, and the platform never fronts the money.
2. The card network (an online refund authorization) or the Pix PSP (a *devolução*) is asked. When it accepts, the refund is `succeeded`, usually in the same answer.
3. When it refuses, every centavo goes back to the wallets it came from, and the answer is `422 refund_failed`. The refund stays on record as `failed`, with its `failure_reason`.
4. Without an answer the refund stays `pending`. The platform asks again every minute about the same refund, so the customer is paid once, and `refund.succeeded` or `refund.failed` says how it ended.

Without `amount`, everything that is left is refunded: what was captured, less earlier refunds, less what the payer's bank took back under the MED, less a chargeback that was accepted or lost. While a dispute is open a refund answers `409`, because the chargeback already returns the money. `reason` is `requested_by_customer`, `duplicate`, `fraudulent` or `product_not_received`. A cancellation's `reason` is optional: `requested_by_customer`, `duplicate`, `fraudulent` or `abandoned`, shown on the payment as `cancellation_reason`.

Every refund, same-day cancellation, MED return, chargeback and won chargeback is also signed by the platform as a note on the sale's receipt, which the customer sees behind the same QR code ([03 §3.5](03-nostr-layer.md#35-what-changes-a-sale-kind-7712)). `GET /v1/payment-intents/{id}/receipt` returns the signed receipt and those notes.

### 4.7 Payment methods (vault, CDE)

**Not built: it belongs to card-not-present.** A stored card is only ever charged without the card in hand, so this endpoint comes with the card-not-present stack and not before it: an EMVCo-certified 3DS server and the directory servers' enrollment through the sponsor ([01 §4](01-acquiring-engine.md#4-emv-3-d-secure-card-not-present)), network-token requestor onboarding with Visa (VTS) and Mastercard (MDES) ([01 §5](01-acquiring-engine.md#5-tokenization-vts-and-mdes)), hosted fields that keep card numbers off merchants' servers, and the sponsor's approval for online sales. Each is a contract or a certification with a counterparty, not code this repository can finish alone. Until then the vault host does not route it (`404`) and `confirm` with a card answers `501`. The vault itself is built and in use: card-present sales store their card numbers in it, encrypted with data keys the KMS key wraps, for refunds and the fraud shield's card fingerprints.

`POST https://vault.goonerspay.example/v1/payment-methods` (from hosted fields or a PCI-compliant partner):

```json
{
  "type": "card",
  "card": { "number": "4111111111111111", "exp_month": 11, "exp_year": 2029, "cvc": "123", "holder_name": "MARIA SILVA" },
  "customer_reference": "cus_8812",
  "network_token": "request"
}
```

```json
{
  "id": "pm_card_01JBK2Q7N4M1V8C6X3Z9B5M2K0",
  "object": "payment_method",
  "type": "card",
  "card": {
    "brand": "visa",
    "last4": "1111",
    "exp_month": 11,
    "exp_year": 2029,
    "funding": "credit",
    "issuer_country": "BR",
    "fingerprint": "fp_Zq9Lw2Hx7Tc4",
    "par": "V0010013026302917746820117931",
    "network_token": { "status": "active", "updated_at": "2026-10-29T17:40:13Z" }
  },
  "created_at": "2026-10-29T17:40:12Z"
}
```

The CVC is used for one verification and never stored (PCI DSS v4.0.1 requirement 3.3.1.2).

### 4.8 Payment links

An address the shop sends to a customer, or prints. Who opens it sees the shop, what is paid for and the amount, and pays with Pix. Nobody signs in, and nothing has to be installed.

`POST /v1/payment-links` makes one (`payments:write`, or a phone of the merchant's):

```json
{
  "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P",
  "title": "Assinatura de dezembro",
  "amount": 4500
}
```

```json
{
  "id": "plink_01JBK9V2X4Z6B8D0F2H4K6M8P0",
  "object": "payment_link",
  "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P",
  "status": "open",
  "url": "https://pay.goonerspay.example/l/cafe-aurora/assinatura-de-dezembro",
  "title": "Assinatura de dezembro",
  "amount": 4500,
  "currency": "BRL",
  "single_use": false,
  "payments": { "count": 0, "amount": 0 },
  "created_by": "device:dev_01JB9C4D5E6F7G8H9J0K1M2N3P",
  "created_at": "2026-10-29T17:41:33Z"
}
```

There are two kinds:

| | A link | `"single_use": true` |
|---|--------|----------------------|
| Stands for | Something with a price | What one customer owes |
| Is paid | By any number of customers, each with a charge of their own | Once: whoever opens it gets the same charge |
| Its address | Made from the title (`…/assinatura-de-dezembro`, then `-2`) | Ten random characters, so that nobody finds it by trying |
| Ends | When it is closed, or at `expires_at` | After seven days, or at `expires_at` |

- **`status`** is `open`, `paid` (one that is paid once), `expired` or `closed`. `payments` adds up what was paid; money that went back later is not taken off.
- **Each payment is a payment intent** with `payment_link_id`, `channel` `pix` and the link's title as its `description`. It ends, is refunded and has a receipt like any other Pix charge ([§4.4](#44-pix)), and its code can be paid for 30 minutes. You get `payment_intent.captured`, and `payment_link.paid` with the link's `id`, the `payment_intent_id` and the `amount`. The merchant gets a message too ([§8.8](#88-put-v1merchantsidnostr-notices)).
- **Closing.** `POST /v1/payment-links/{id}/close` ends a link. Who already has a code may still pay it. The open charge of a link that is paid once is taken back at the bank; if the customer had just paid it, the answer is `409` and the link is `paid`.
- **A price cannot be changed.** A customer may be looking at it. Close the link and make another.
- **At most 300 customers pay one link at a time,** and one address of the internet begins few payments (`429` on the page, which then says to try again in a minute). So nobody can fill a link by pressing its button.
- `GET /v1/payment-links` lists them ([§8.7](#87-lists)), `GET /v1/payment-links/{id}` is one.

**The page.** `/l/{shop}/{link}` on the platform, in Portuguese, under the address in `PAYMENT_LINK_BASE`. Reading it opens no charge, because programs that show a preview of an address read it too; the button *Pagar com Pix* does. It shows what the shop itself made public: its trade name, CNPJ and city. It names who appears as the receiver in the customer's bank, warns that it never asks for a password, tells search engines to leave it out, and links to the signed receipt once the payment arrives. What it asks for (`POST …/payments`, `GET …/payments/{id}`) is not part of this API: a customer's payment can be read by who has its ID and nobody else.

**Signed by a phone.** `PUT /v1/payment-links/{id}/event` takes the link as an event the phone's own key signed: kind 37710 for a link, which goes to the relays so that Nostr apps can show it, and kind 7710 for one that is paid once, which is on no relay ([03 §4.5](03-nostr-layer.md#45-a-shops-public-name-links-and-profile)). Either is at the link's address with `/event` behind it. A link works without it.

---

## 5. Disputes

`GET /v1/disputes/{id}`:

```json
{
  "id": "dp_01JBP7D8E9F0G1H2J3K4M5M6N7",
  "object": "dispute",
  "payment_intent_id": "pi_01JBK3Z9Y8X7W6V5T4S3R2Q1P0",
  "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P",
  "scheme": "visa",
  "network_case_id": "VCR-2026-11-0458812",
  "reason_code": "10.3",
  "category": "fraud",
  "amount": 12990,
  "currency": "BRL",
  "status": "evidence_required",
  "evidence_due_at": "2026-11-18T23:59:59Z",
  "ledger": { "held_from_account": "acc_01JB9SE77ER000000000000001", "amount": 12990, "from_balance": 12990, "owed_by_merchant": 0 },
  "auto_evidence": {
    "card_present": {
      "authorized_at": "2026-10-29T17:42:10Z",
      "entry_mode": "071",
      "cvm": "no_cvm",
      "aid": "A0000000031010",
      "atc": 57,
      "cryptogram": "A1B2C3D4E5F60708",
      "chip_data": { "4F": "A0000000031010", "9F26": "A1B2C3D4E5F60708", "9F27": "80", "9F36": "0039", "9F37": "C0FFEE11", "9A": "261029" },
      "terminal_id": "TP000418",
      "rrn": "630217004211",
      "authorization_code": "B7K2Q9",
      "network_transaction_id": "386302175513210",
      "statement_name": "Café Aurora"
    },
    "device": { "platform": "android", "model": "Pixel 9", "integrity": { "verdict": "verified", "method": "android_key_attestation", "security_level": "strongbox" }, "risk_level": "low" },
    "journal": [{ "type": "auth_result", "at": "2026-10-29T17:42:11Z", "event_id": "a14d60ce8cf49c2c466a55a184869f29ef6954e6383144abe702bbec4c74e02b" }],
    "nostr_receipt": { "event_id": "18c003bb828009aa68df274084fb0bcca8de200d8b6c3908fa4bf2aeed447bd8", "sent_at": "2026-10-29T17:42:11Z", "opened_at": "2026-10-29T17:42:35Z" },
    "earlier_sales": { "count": 3, "first_at": "2026-09-02T12:10:44Z", "last_at": "2026-10-21T18:03:09Z" }
  },
  "recommendation": "represent",
  "files": [],
  "created_at": "2026-11-08T12:00:03Z"
}
```

Each part of `auto_evidence` is there when there is something to say: `refunds` (with `already_returned`, how much of the disputed amount the customer had got back before) and `other_disputes` of the same sale too. The parts, and what they are good for, are in [01 §7.2](01-acquiring-engine.md#72-automated-evidence).

`POST /v1/disputes/{id}/files` adds a document. Its bytes are the body (not a form): a PDF, a JPEG or a PNG of up to 4 MiB. A dispute takes five:

```bash
curl https://api.sandbox.goonerspay.example/v1/disputes/dp_01JBP7D8E9F0G1H2J3K4M5M6N7/files \
  -H "Authorization: Bearer $GOONERSPAY_KEY" -H "Idempotency-Key: 01JBP89Z8Y7X6W5V4T3S2R1Q0P" \
  -H "Content-Type: application/pdf" --data-binary @entrega.pdf
```

```json
{
  "id": "file_01JBP8A1B2C3D4E5F6G7H8J9K0",
  "object": "dispute_file",
  "content_type": "application/pdf",
  "size": 48213,
  "sha256": "5d41c2a0c7f1f1b0a1f2e9b5f9f0b6b0e1a94a8fe5ccb19ba61c4c0873d391e9",
  "created_at": "2026-11-09T14:21:40Z"
}
```

`GET /v1/disputes/{id}/files/{file}` downloads it, and `DELETE` takes it back while the dispute has no answer. Documents are encrypted, and deleted 180 days after the dispute has ended.

`POST /v1/disputes/{id}/evidence` answers:

```json
{
  "files": ["file_01JBP8A1B2C3D4E5F6G7H8J9K0"],
  "explanation": "O cliente retirou o pedido no balcão e assinou a nota de entrega.",
  "use_auto_evidence": true,
  "submit": true
}
```

- Without `files`, all the dispute's documents go with the answer.
- Without `submit`, the answer is a draft: the next one replaces it, and at the deadline the last one is sent as it is.
- An answer that is sent is final. `represented_amount` says how much of the dispute it contests, and `filed_at` when operations filed it with the card scheme.

`POST /v1/disputes/{id}/accept` gives the amount up: the customer keeps it ([04 §3.4](04-serverless-backend.md#34-posting-catalogue)).

**Money.** The amount is taken from the merchant when the chargeback arrives, because the scheme debits the acquirer at once. If the available balance is short, the difference is booked as owed by the merchant (`ledger.owed_by_merchant`) and recovered from its next credits, before anything else can take them ([§6.2](#62-get-v1accountsidbalance)). While a dispute is open, refunds on the payment are refused with `409`: the cardholder already has the money back. `recovered_amount` is what a win brought back, which can be less than the amount.

**What the platform does by itself.** It sends `dispute.evidence_due_soon` when half and when four fifths of the time to answer have passed. At `evidence_due_at` it sends the draft, or accepts the dispute when there is none. It contests what the customer had got back before the dispute, whatever the merchant answers: at once when that is everything (`dispute.opened` then carries `status: represented`), or, when it is a part, once the merchant has given up the rest (`dispute.represented`, with that part as `represented_amount`).

`GET /v1/disputes` filters by `status` and `merchant_id`. Operations files the answers with the sponsor and imports how they ended ([operations runbook §4.6](../integration/operations-runbook.md#46-chargebacks)).

### 5.0a Pre-dispute alerts

Before filing a chargeback, many issuers warn the acquirer: Mastercard's **Ethoca** alerts, and Visa's **Verifi** CDRN and RDR. Refunding the sale then ends the dispute. There is no chargeback, no chargeback fee, and no count against the merchant in the schemes' monitoring programs (VAMP, ECM).

The alerts provider's adapter posts each alert, signed, to `POST /v1/dispute-alerts/inbound`. The platform finds the sale by its RRN and authorization code and refunds what is still refundable, up to the alert's amount. It answers the provider with the outcome:

- `refunded`;
- `already_refunded`;
- `in_dispute` (a chargeback came first);
- `not_found`;
- `refund_failed` (the merchant's available balance cannot cover the refund, or the network refused it, as for any refund; the chargeback then follows its course).

The tenant receives `dispute.alert`, and `GET /v1/dispute-alerts` lists them. An alert delivered twice answers the first result.

### 5.1 Fraud shield reviews

A sale the fraud shield approved but held, and a terminal it froze, open a review and send `risk.review_opened`. `GET /v1/risk/reviews?status=open` lists them oldest first (scope `risk:read`); each shows both halves of the decision, never the raw device observations:

```json
{
  "id": "rsk_01M67JBQ41BTCSJYAW2DYFM1TB",
  "object": "risk_review",
  "status": "open",
  "action": "allow_hold",
  "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P",
  "terminal_id": "TP000418",
  "payment_intent_id": "pi_01JBK3Z9Y8X7W6V5T4S3R2Q1P0",
  "amount": 150000,
  "outcome": "approved",
  "device": { "level": "low", "score": 0, "model": "gp-device-1", "signals": [] },
  "server": { "level": "medium", "score": 0.3, "signals": ["new_merchant_large_amount"] },
  "created_at": "2026-10-29T17:42:08Z"
}
```

`POST /v1/risk/reviews/{id}/resolve` with `{"resolution": "release", "note": "…"}` (scope `risk:write`) lets the held money settle on its schedule and a terminal frozen by the review sell again; `"fraud"` keeps the money held for the chargeback and revokes a frozen terminal. A chargeback of a held sale, or a refund of all of it, releases its hold: the loss is then charged to the merchant, and the money settles on its schedule. A refund of part of it frees nothing. A note is required, the call is audited and sends `risk.review_resolved`. `GET /v1/accounts/{id}/balance` shows held money apart from `pending`, as `held`.

---

## 6. Accounts, sub-ledgers and transfers

### 6.1 `POST /v1/accounts`

Not built. Every merchant has its account from creation (`account_id`, [§8.1](#81-post-v1merchants-onboarding)), and transfers and payouts move money between those accounts. A marketplace's own account is the merchant it creates for itself. A separate sub-ledger, whose holders are not merchants, would need its own KYB and payout rules. The planned shape:

```json
{
  "holder": { "type": "sub_merchant", "id": "mer_01JB9SE77ER000000000000001" },
  "type": "wallet",
  "currency": "BRL",
  "nickname": "Loja da Ana",
  "metadata": { "partner_ref": "seller-4431" }
}
```

```json
{
  "id": "acc_01JB9SE77ER000000000000001",
  "object": "account",
  "type": "wallet",
  "currency": "BRL",
  "holder": { "type": "sub_merchant", "id": "mer_01JB9SE77ER000000000000001" },
  "status": "active",
  "safeguarded": true,
  "created_at": "2026-10-29T12:00:00Z"
}
```

### 6.2 `GET /v1/accounts/{id}/balance`

```json
{
  "account_id": "acc_01JB9SE77ER000000000000001",
  "currency": "BRL",
  "available": 184220,
  "owed": 0,
  "pending": 512340,
  "reserved": 25000,
  "reserved_by_date": [
    { "date": "2027-01-14", "amount": 25000 }
  ],
  "instant_eligible": 498100,
  "held": 0,
  "pending_by_date": [
    { "date": "2026-10-30", "amount": 61200 },
    { "date": "2026-11-28", "amount": 431140 },
    { "date": "2026-12-28", "amount": 20000 }
  ],
  "as_of": "2026-10-29T17:45:00Z"
}
```

`available` can be paid out now. `pending` is receivable from the schemes by date. `instant_eligible` is the part of `pending` the liquidity engine will advance now, at the price a quote returns ([§7](#7-payouts-and-instant-settlement)): what fits in the merchant's advance limit. `reserved` is the rolling reserve held from earlier advances, and `reserved_by_date` is when it returns to `available` ([07 §1.4](07-enhancements.md#14-eligibility-limits-and-reserves)). `held` waits for a review of a sale ([07 §3.6](07-enhancements.md#36-decision-policy)).

`owed` is what the merchant owes the platform, after a chargeback or a returned Pix larger than its balance was. The next credits pay it before anything else: until then `available` is 0, and payouts, transfers, conversions into other currencies and purchases of shares find nothing to take. Nothing is advanced meanwhile either.

### 6.3 `GET /v1/accounts/{id}/entries`

Returns immutable ledger postings: `{ "id", "journal_id", "direction": "credit", "amount", "balance_after", "type": "card_capture", "reference": "pi_…", "posted_at" }`. Corrections are new reversing journals, never edits.

### 6.4 Split payments

Splits on a payment intent ([§4.2](#42-post-v1payment-intents)) divide its amount among accounts of the tenant, on card and Pix payments.

**Rules.** At most ten splits, adding up to `amount`, or the request fails with `422 split_mismatch`. Each is an active merchant's account, none twice. Exactly one has `bears_fees: true`, and it pays the MDR (or the Pix fee). Its amount must cover the highest fee the merchant's plan can charge on the sale.

**At capture.** The split is applied in one journal. The merchant of record (the intent's merchant, whose MID the network saw) is credited the sale net of fees, as its signed statement shows, and the same journal moves every other recipient's share to that recipient. Each share then settles under its recipient's own plan: its receivables, its instant settlement and advance fee, its payouts. The authorization's `settlement.splits` lists them.

**Reversals.** Refunds take the shares back pro rata to the splits' amounts, with the fee bearer taking the rounding. With `split_reversal: "primary_only"`, they are charged to the merchant of record alone. Canceling a captured split sale reverses every recipient's share and instant release. Chargebacks and MED returns are charged to the merchant of record, which recovers its partners' part by transfer (§6.5) or under its own terms.

### 6.5 `POST /v1/transfers`

```json
{
  "from_account": "acc_01JB9MKTP00000000000000001",
  "to_account": "acc_01JB9SE77ER000000000000001",
  "amount": 5000,
  "description": "Bônus de frete outubro"
}
```

```json
{
  "id": "tr_3QK8ZWJ5M2T7P4N6R9V1X0B8CD",
  "object": "transfer",
  "status": "posted",
  "amount": 5000,
  "currency": "BRL",
  "from_account": "acc_01JB9MKTP00000000000000001",
  "to_account": "acc_01JB9SE77ER000000000000001",
  "description": "Bônus de frete outubro",
  "journal_id": "jr_7MZD4W1Q8K3N5T2V6X9B0R4PFH",
  "posted_at": "2026-10-29T18:10:02Z"
}
```

Transfers stay inside one tenant. They are synchronous because they are a single ledger transaction: posted, or refused with `422 insufficient_funds` when the source's available balance is short. Money leaves only an active merchant's account and never arrives at a closed one (`409 merchant_not_active`).

The transfer is identified by the tenant and the `Idempotency-Key`. A retry, even after an error, returns the transfer the first attempt made, never a second one. `GET /v1/transfers/{id}` reads it back, and each posting appears in both accounts' entries (§6.3) with `type: "transfer"`. Sends `transfer.posted`.

---

## 7. Payouts and instant settlement

### 7.1 `POST /v1/payouts/quotes`

```json
{
  "account_id": "acc_01JB9SE77ER000000000000001",
  "amount": 400000,
  "speed": "instant",
  "destination": { "type": "pix", "key_type": "cnpj", "key": "12345678000195" }
}
```

```json
{
  "id": "pq_01JBK7F6G7H8J9K0M1M2N3P4Q5",
  "object": "payout_quote",
  "amount": 400000,
  "currency": "BRL",
  "funding": {
    "from_available": 184220,
    "advanced": 215780,
    "reserved": 0,
    "advance_detail": [
      { "receivable_date": "2026-10-30", "amount": 61200, "business_days": 1, "fee": 40, "reserve": 0 },
      { "receivable_date": "2026-11-28", "amount": 154580, "business_days": 21, "fee": 2147, "reserve": 0 }
    ]
  },
  "fee_total": 2187,
  "net_to_destination": 397813,
  "effective_monthly_rate_bps": 139,
  "risk_tier": "B",
  "expires_at": "2026-10-29T18:15:00Z"
}
```

The fee is priced per receivable from time value and risk: `amount × ((1 + r)^(business_days/252) − 1)`, where `r` is the funding cost plus the merchant's risk-tier spread (here tier B, 18% a year, about 1.39% a month) ([07 §1.3](07-enhancements.md#13-pricing-an-advance)). `npm run check` recomputes these fees. Advanced receivables are recorded against the registered receivable units, so the same receivable can never be advanced or pledged twice.

A quote advances at most what is left of the merchant's limit. In a tier with a rolling reserve, `reserve` is the part of each receivable that is held instead of paid, so more is advanced than `amount` needs. If other sales or payouts use the limit, or the balance, before the payout is created, it answers `409`: request a new quote. A merchant that owes ([§6.2](#62-get-v1accountsidbalance)) is advanced nothing: `422`.

The destination key is checked and stored as DICT holds it: CPF and CNPJ without punctuation, with valid check digits and a CNPJ's letters in capitals, e-mail in lowercase, phone in E.164, EVP as a UUID. A key that cannot exist gets `422` here, before anything reaches the PSP.

### 7.2 `POST /v1/payouts`

A partner's server signs it ([§1.7](#17-signed-requests)); a phone sends a `Step-Up` ([§3.2](#32-post-v1authnostr-merchant-apps)).

```json
{ "quote_id": "pq_01JBK7F6G7H8J9K0M1M2N3P4Q5" }
```

```json
{
  "id": "po_01JBK7H8J9K0M1M2N3P4Q5R6S7",
  "object": "payout",
  "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P",
  "status": "paid",
  "amount": 397813,
  "currency": "BRL",
  "rail": "pix",
  "end_to_end_id": "E12345678202610291742k3Q9xZ2mT8a",
  "quote_id": "pq_01JBK7F6G7H8J9K0M1M2N3P4Q5",
  "created_at": "2026-10-29T17:46:08Z",
  "paid_at": "2026-10-29T17:46:09Z"
}
```

The answer is `paid`, or `failed` with the amount back in the balance, a `failure_reason` and, when the bank gives one, its own explanation in `failure_detail`: usually the destination key. When the bank does not answer in time it is `processing`. **Do not pay again**: the platform asks the bank every minute, and `GET /v1/payouts/{id}` or the webhook `payout.paid` or `payout.failed` says how it ended. A payout the bank never received is sent again for 25 minutes, with its ID as the idempotency key, so it is paid once. After that, or when the merchant may no longer move money out, the amount goes back to the balance (`not_received`, `canceled`).

### 7.3 `POST /v1/payout-schedules`

A standing payout: every day, week or month, all that the merchant's balance has above an amount goes to one Pix key. Like a payout, it is signed by a partner's server ([§1.7](#17-signed-requests)) or confirmed at the phone with a `Step-Up` ([§3.2](#32-post-v1authnostr-merchant-apps)).

```json
{
  "account_id": "acc_01JB9SE77ER000000000000001",
  "frequency": "weekly",
  "weekday": 5,
  "time": "18:00",
  "keep": 50000,
  "minimum": 10000,
  "destination": { "type": "pix", "key_type": "cnpj", "key": "12345678000195" }
}
```

```json
{
  "id": "psch_01JBK7M9N0P1Q2R3S4T5V6W7X8",
  "object": "payout_schedule",
  "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P",
  "status": "active",
  "frequency": "weekly",
  "weekday": 5,
  "time": "18:00",
  "keep": 50000,
  "minimum": 10000,
  "currency": "BRL",
  "destination": { "type": "pix", "key_type": "cnpj", "key": "12345678000195" },
  "next_payout_at": "2026-10-30T21:00:00Z",
  "created_by": "device:dev_01JB9T2M4N5P6Q7R8S9T0V1W2X",
  "created_at": "2026-10-29T17:52:40Z"
}
```

- **When.** `daily`; `weekly` with a `weekday`, 1 (Monday) to 7; or `monthly` with a `day`, 1 to 31, which in a shorter month is its last one. `time` is Brasília's. The payout goes out within minutes of it, on weekends and holidays too, as Pix does.
- **How much.** Everything available above `keep`, which is 0 unless you say otherwise. Leave something for refunds, which take their money from the balance. Less than `minimum` (R$ 1,00) waits for the next date. No sale is advanced for it, so there is no fee.
- **Once a date.** Each date sends one payout, an ordinary one with the `schedule_id`: `payout.paid` or `payout.failed` tells how it ended, and after a failure the money waits in the balance for the next date. Dates that passed while the platform was down are not made up: the next payout takes all there is.
- **When nothing goes out.** `last_run` says why: `below_minimum`; `payouts_frozen`, while the merchant's money waits for its owner ([§8.10](#810-stopping-a-phone)) or for a new root key; `merchant_not_active`, while it is restricted.
- **One per merchant.** A new one takes the place of the one before (`replaced`).
- **It ends** with `POST /v1/payout-schedules/{id}/cancel`, which needs neither signature nor `Step-Up`: the money stays where it is. The platform ends it by itself when the bank refuses three payouts in a row (`destination_refused`); when the phone that set it up is stopped, or its key may have been copied (`device_revoked`), since whoever had it may have chosen the key; and when the merchant closes.
- **The merchant is told** when it is set up, with the date, the amount kept and the key in full, and when it ends (`payout_schedule.created`, `payout_schedule.ended`).

`GET /v1/payout-schedules` lists them, the newest first and the ended ones too: a merchant's with `merchant_id` or from its own phones, and all of yours without it. After a key of yours leaks, that is the list to read: what its holder set up goes on paying until you cancel it.

---

## 8. Merchants, devices and terminals

### 8.1 `POST /v1/merchants` (onboarding)

```json
{
  "legal": {
    "document": { "type": "cnpj", "number": "12345678000195" },
    "legal_name": "Cafe Aurora Ltda",
    "trade_name": "Café Aurora",
    "mcc": "5812",
    "address": { "street": "Rua Augusta", "number": "1500", "city": "São Paulo", "state": "SP", "postal_code": "01304-001", "country": "BR" },
    "representatives": [ { "cpf": "12345678909", "name": "Ana Souza", "birth_date": "1990-04-12", "role": "partner" } ]
  },
  "root_npub": "npub1lzswc94kw43a25ekcwqm2upevrhckduurcdx455zfm7jduw0h7cq5yqyz9",
  "contact": { "email": "ana@cafeaurora.example", "phone": "+5511999990000" },
  "settlement": { "default_speed": "instant", "pix_key": { "type": "cnpj", "key": "12345678000195" } }
}
```

```json
{
  "id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P",
  "object": "merchant",
  "account_id": "acc_01JB8Z2K5D6F7G8H9J0K1M2N3P",
  "legal_name": "Cafe Aurora Ltda",
  "trade_name": "Café Aurora",
  "mcc": "5812",
  "scheme_mid": "01JB8Z2K5D6F7G8",
  "city": "São Paulo",
  "root_npub": "npub1lzswc94kw43a25ekcwqm2upevrhckduurcdx455zfm7jduw0h7cq5yqyz9",
  "plan": { "credit_bps": 319, "debit_bps": 137, "installment_bps": 499, "pix_bps": 0, "tier": "B", "instant": true },
  "status": "active"
}
```

The document's `number` has no punctuation: the 11 digits of a CPF, or the 14 characters of a CNPJ. Companies opened since 31 July 2026 may have capital letters among the first twelve ([Receita Federal](https://www.gov.br/receitafederal/pt-br/centrais-de-conteudo/publicacoes/perguntas-e-respostas/cnpj/cnpj-alfanumerico.pdf)), so never keep a CNPJ as a number or strip what is not a digit. `12ABC34501DE35` is a valid one for tests.

`account_id` is the merchant's ledger account: balances, entries and payouts take it. `plan` sets the merchant's prices; without one the platform's default applies. `root_npub` is optional here: the owner's phone sets it when it enrolls ([§8.2](#82-enrolling-a-phone)). In production a new merchant starts `kyb_in_review` and takes no payments until KYB clears. The sandbox activates it at once, unless `KYB_REGISTRY=sandbox` turns the check on.

Within a minute the platform checks the merchant ([04 §2.5](04-serverless-backend.md#25-workflows)):

- It reads the CNPJ's registration at the Receita Federal.
- It compares the legal name, the city and the `representatives` with it. Representatives are matched by name and the CPF digits the registry publishes.
- It screens every name against the sanctions lists.

The outcome appears on the merchant as `kyb`:

```json
{ "kyb": { "outcome": "review", "checked_at": "2026-11-08T14:03:00Z",
  "findings": [ { "code": "legal_name_mismatch", "detail": "declared \"Cafe Aurora Comercio\"; the registry has \"CAFE AURORA LTDA\"" } ] } }
```

- **approved**: the merchant is activated (`merchant.kyb.approved`), at once where the platform approves automatically.
- **review**: people decide. When there are findings the partner can fix, `merchant.kyb.action_required` carries them. A CNPJ the registry does not have (`not_registered`) comes here too: the number is wrong, or the company is too new for the registry's last monthly load.
- **rejected**: the CNPJ is closed or unfit. An operator closes the merchant (`merchant.kyb.rejected`).

What sanctions screening found is compliance's and never appears here, so a merchant in `review` may list no findings. `GET /v1/merchants/{id}` reads it back, and `GET /v1/merchants` lists the tenant's merchants, newest first.

### 8.2 Enrolling a phone

A phone never holds an API key. The partner (or the owner's app, through its session) creates a single-use code with `POST /v1/merchants/{id}/enrollment-codes`, valid for 15 minutes:

```json
{ "code": "K7QM-4XDA-P2ZR", "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P", "expires_at": "2026-10-29T12:35:00Z" }
```

The owner types it into the app. `GET /v1/enrollment` with `Authorization: Enrollment K7QM-4XDA-P2ZR` says which merchant it is for, whether the merchant has a root key yet (`root_npub`), which phones it has now (`devices`), and the code's one-time `attestation_challenge`, which an iPhone attests over. On the first phone, the app creates the root key (the owner backs it up), signs a kind 17710 listing the phone, and sends the body below to `POST /v1/enrollment` with the same header. The code is spent, the signer becomes the merchant's root key, and the phone gets a terminal ID. Later phones are added by the root key: the owner's app signs a new list and posts it to `POST /v1/merchants/{id}/devices`, and the new phone logs in with its own key.

An owner who lost their phone types the root key they wrote down on a new one. It enrolls with a code as above, with a list that keeps the phones in `devices` the owner still has; the others are revoked at once. When the key itself is lost or compromised, operations replace it ([03 §4.4](03-nostr-layer.md#44-recovery-compromise-and-rebinding)). While that is under way `enrollment-codes` and `devices` answer `409`, and the merchant shows `payouts_frozen`:

```json
{ "payouts_frozen": { "reason": "root_key_changed", "until": "2026-10-30T12:35:00Z" } }
```

Payouts, payments abroad, crypto withdrawals and transfers out of the merchant answer `409 payouts_frozen` until then. Sales are not affected. The same happens, with the reason `device_stopped`, when a phone was stopped from another one ([§8.10](#810-stopping-a-phone)).

### 8.3 `POST /v1/merchants/{id}/devices`

Binds a device key. The request carries a device-authorization event (kind 17710) signed by the merchant's **root** key and listing the new device's npub ([03 §4.2](03-nostr-layer.md#42-device-authorization)), plus the platform's attestation evidence.

```json
{
  "device_npub": "npub1dg3wg0xfhkl044l50narr545m2j2za3ygkmygvzm3kdfp7m7ml3q22cfxr",
  "platform": "android",
  "model": "Pixel 9",
  "attestation": {
    "type": "android_key_attestation",
    "certificate_chain": ["MIICyjCCAm+gAwIBAgIBATAKBggqhkjOPQQDAjA5MQwwCgYDVQQMDANURUUxKTAnBgNVBAUTIGQ0Y2Q2…"],
    "play_integrity_token": "eyJhbGciOiJBMjU2S1ciLCJlbmMiOiJBMjU2R0NNIn0…"
  },
  "authorization_event": {
    "id": "eeb8fda719fa5813d637989236a770842af723e978911f8c8506f14f4923e8bf",
    "pubkey": "f8a0ec16b67563d55336c381b5703960ef8b379c1e1a6ad2824efd26f1cfbfb0",
    "created_at": 1793275930,
    "kind": 17710,
    "tags": [
      ["v", "1"],
      ["merchant", "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P"],
      ["device", "6a22e43cc9bdbefad7f47cfa31d2b4daa4a1762445b644305b8d9a90fb7edfe2", "android", "Caixa 1", "1793275930"],
      ["device", "68c56c9650ef52109ce0b18e95f24b0082da5fcb8bb7aed70728b086960a0510", "ios", "iPad balcão", "1793275930"]
    ],
    "content": "",
    "sig": "b19a1314953b8b64b8bc51bdac2ef1d9350d64e6b8818d28bd23d394a51c35239dadfdcc491ac62379d86587af0123317ce08f81ad6fb8dd244911abbef222ad"
  }
}
```

```json
{
  "id": "dev_01JB9A2B3C4D5E6F7G8H9J0K1M",
  "object": "device",
  "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P",
  "device_npub": "npub1dg3wg0xfhkl044l50narr545m2j2za3ygkmygvzm3kdfp7m7ml3q22cfxr",
  "platform": "android",
  "label": "Caixa 1",
  "model": "Pixel 9",
  "status": "active",
  "integrity": { "verdict": "verified", "method": "android_key_attestation", "security_level": "strongbox", "package": "br.com.gooners.pay", "dpop_jkt": "oKIywvGUpTVTyxMQ3bwIIeQUudfr_CkLMjCE19ECD-U" },
  "capabilities": ["tap_to_pay", "pix"],
  "terminal_id": "TP000418",
  "created_at": "2026-10-29T12:20:00Z",
  "listed": true
}
```

An iPhone's evidence is `{"type": "app_attest", "key_id": "…", "attestation": "…", "client_data": "goonerspay/v1/app-attest:<device key, hex>:<challenge>"}`. The challenge is the enrollment code's, or the one a refused login brings (§3.2). This route gives none, so a phone added here attests at its first login.

### 8.4 `POST /v1/terminals`

Registers a device as a terminal (its DE 41 terminal ID) and binds the terminal's mutual-TLS certificate, whose key is the terminal's hardware key ([05 §2.4](05-mobile.md#24-attestation-and-device-integrity)). Requests on `terminal.goonerspay.example` are then authenticated by that certificate. The request carries either the SHA-256 of a certificate an external terminal PKI issued, or the terminal's CSR for the platform's terminal CA to sign (below).

```json
{ "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P", "device_id": "dev_01JB9A2B3C4D5E6F7G8H9J0K1M", "type": "mpoc_cots", "certificate_sha256": "d1584e3831c2e9ee819f8f538d2b49bb70875c842070b678a35724243498ec24" }
```

```json
{ "terminal_id": "TP000418", "object": "terminal", "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P", "type": "mpoc_cots", "status": "active" }
```

**Certificates from a CSR.** With a terminal CA configured (`TERMINAL_CA_CERT` and its key in AWS KMS), send the terminal's CSR instead of a fingerprint: `"csr"` is a PKCS #10 request for an ECDSA P-256 key the terminal generated in its secure hardware (base64 DER or PEM). The platform signs a client certificate for the new terminal ID (common name the terminal ID, client authentication only, 30 days) and returns it once:

```json
{ "terminal_id": "TP000419", "object": "terminal", "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P", "type": "smart_pos", "status": "active",
  "certificate": "-----BEGIN CERTIFICATE-----\nMIIB…\n-----END CERTIFICATE-----\n",
  "certificate_sha256": "5b7c2f0e9d1a8b3c4e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d",
  "certificate_expires_at": "2026-12-08T14:02:11Z" }
```

Only the CSR's key is used: whatever names it asks for, the certificate names the terminal. A certificate belongs to one terminal (`409` for one already registered). Without a terminal CA, a CSR returns `501 terminal_pki_not_enabled` and certificates come from an external terminal PKI, registered by `certificate_sha256`.

**Renewal and phones.** `POST /v1/terminals/{id}/certificate` with `{ "csr": "…" }` issues the next certificate. A terminal calls it over its own mutual-TLS connection once a third of its certificate's life is left. The certificate it replaces keeps working until the terminal first presents the new one, so a lost response never locks it out. The app on a phone calls it with its session for the first certificate of the terminal its device runs; in production, card sales need that certificate. The response's `terminal_url` (the platform's `PUBLIC_TERMINAL_URL`) says where the terminal sends its card sales over mutual TLS: the apps renew there too, and fall back to their session only while they hold no valid certificate. On an iPhone the key lives in the Secure Enclave; Apple attests no such key, so no `key_attestation` is sent. When the phone's device attested with Android key attestation, the terminal key must be attested too: it is generated in the Keystore with the challenge `SHA-256("goonerspay/v1/terminal-key:" + terminal_id)`, and its chain is sent in `key_attestation` (base64 DER, leaf first); otherwise `422`. API keys cannot call it. Every certificate issued sends `terminal.certificate_issued`. A phone's certificate does not replace its device's rules: an iPhone selling with it still signs each authorization with its App Attest key (`App-Attest-Assertion`).

`POST /v1/terminals/{id}/revoke` with `{ "reason": "device lost" }` revokes a terminal for good: its certificate stops authenticating and its terminal ID takes no further authorizations. The call is recorded in the audit trail and sends `terminal.revoked`. When the terminal is a phone's, the phone stops with it ([§8.10](#810-stopping-a-phone)): otherwise it could still refund sales and send payouts.

A merchant takes payments and receives payouts only while `active`. Risk can make it `restricted` (new payments and payouts refused with `409 merchant_not_active`, balance held) and lift it again. `closed` is final, so it takes a merchant with nothing left here: no money, crypto, foreign currency or shares, no open dispute, and nothing under way. The status and its reason are on `GET /v1/merchants/{id}` ([operations runbook §4.2](../integration/operations-runbook.md#42-restricting-and-reactivating-a-merchant)).

---

### 8.5 `GET /v1/merchants/{id}/summary`

The merchant's day at a glance, in Brasília time (`?date=YYYY-MM-DD`; today by default): what the apps' and the console's home screens show first ([06 §6](06-design-system.md#6-zero-cognitive-friction-dashboard)). An app session reads its own merchant's; a partner key needs `payments:read`. Amounts are centavos.

- `sales`, `gross`, `refunded`, `fees`, `net`, `average_ticket`: the payments captured that day and not canceled. `refunded` is what went back of them since, by refund or under the MED.
- `by_method`: how customers paid (`credit`, `debit`, `card` when the funding is unknown, `pix`, `crypto`), largest first.
- `cash`: what the shop's phones wrote down as sold for cash ([03 §7.2](03-nostr-layer.md#72-what-works-offline)), without the sales taken back. The platform never holds this money, so no other figure counts it. A phone that has been offline adds its part when it is back.
- `hourly`: the gross captured in each of the 24 hours.
- `last_week`: the same weekday a week before, up to the same time of day when the date is today, and `change_pct` against it (null when it sold nothing). Its `hourly` is that whole day by hour, for the comparison line in the charts: what the rest of today looked like a week ago.
- `waiting`: charges shown and not yet paid (a Pix QR, a crypto transfer), and crypto payments the network is confirming or compliance is checking.
- `recent`: the day's eight latest payments, newest first, whatever their outcome.

```json
{
  "object": "day_summary",
  "merchant_id": "mer_01M69K0V3GC8TSECSX0HV48PR3",
  "date": "2026-11-06",
  "sales": 2,
  "gross": 12000,
  "refunded": 0,
  "fees": 383,
  "net": 11617,
  "average_ticket": 6000,
  "by_method": [{ "method": "credit", "sales": 2, "gross": 12000 }],
  "cash": { "sales": 3, "gross": 4250 },
  "hourly": [0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2000, 10000, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0],
  "last_week": {
    "date": "2026-10-30", "sales": 1, "gross": 8000, "change_pct": 50,
    "hourly": [0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 8000, 0, 0, 0, 0, 0, 3500, 0, 0, 0, 0, 0, 0]
  },
  "waiting": { "count": 1, "amount": 5000 },
  "recent": [
    { "id": "pi_01M69K1F0J7Q3ZB7Y2N8K4R5TW", "amount": 5000, "method": "crypto", "status": "requires_action", "created_at": "2026-11-06T14:21:09Z" },
    { "id": "pi_01M69K0Z8S5D2C1X4V6B3N7M9Q", "amount": 2000, "method": "credit", "status": "captured", "card": "visa •••• 1111", "created_at": "2026-11-06T14:20:51Z" }
  ]
}
```

### 8.6 `GET /v1/merchants/{id}/summary/period`

Sales by day from one Brasília day to another (`?from=&to=`, both included, at most 92 days; the last 30 days ending today by default), against the period just before, as long. When the period ends today the previous one ends at the same time of day. What the apps' and the console's 7- and 30-day charts show; the same access as §8.5.

```json
{
  "object": "period_summary",
  "merchant_id": "mer_01M69K0V3GC8TSECSX0HV48PR3",
  "from": "2026-10-31",
  "to": "2026-11-06",
  "days": 7,
  "sales": 41,
  "gross": 512340,
  "refunded": 2000,
  "fees": 14120,
  "net": 496220,
  "average_ticket": 12496,
  "by_method": [
    { "method": "credit", "sales": 22, "gross": 301200 },
    { "method": "pix", "sales": 15, "gross": 161140 },
    { "method": "debit", "sales": 4, "gross": 50000 }
  ],
  "cash": { "sales": 9, "gross": 13400 },
  "daily": [
    { "date": "2026-10-31", "sales": 8, "gross": 102000 },
    { "date": "2026-11-01", "sales": 3, "gross": 40100 },
    { "date": "2026-11-02", "sales": 5, "gross": 61500 },
    { "date": "2026-11-03", "sales": 6, "gross": 70240 },
    { "date": "2026-11-04", "sales": 7, "gross": 88500 },
    { "date": "2026-11-05", "sales": 7, "gross": 92000 },
    { "date": "2026-11-06", "sales": 5, "gross": 58000 }
  ],
  "previous": {
    "from": "2026-10-24",
    "to": "2026-10-30",
    "sales": 36,
    "gross": 455800,
    "change_pct": 12.4,
    "daily": [96000, 51000, 58300, 61000, 70500, 69000, 50000]
  }
}
```

### 8.7 Lists

Every list answers `{ "object": "list", "data": [...], "has_more": true, "next_cursor": "…" }`, newest first; pass `next_cursor` back as `starting_after` for the next page (`limit` up to 100, 20 by default).

| List | Filters |
|------|---------|
| `GET /v1/payment-intents` | `merchant_id` (an app session sees its own merchant's only), `status`, `method` (`credit`, `debit`, `prepaid`, `card`, `pix`, `crypto`), `txid` (of a Pix charge, or of a static code), `from` and `to` (Brasília days the payment was created) |
| `GET /v1/merchants` | `status` |
| `GET /v1/payment-links` | `merchant_id` (an app session sees its own merchant's only), `status` |
| `GET /v1/accounts/{id}/entries` | the cursor is the last entry's `id` (`jr_….2`: its journal and place in it) |
| `GET /v1/webhook-endpoints` | none; never shows secrets. `DELETE /v1/webhook-endpoints/{id}` stops an endpoint for good: it stays listed, `disabled`, with its history |
| `GET /v1/disputes`, `/v1/risk/reviews`, `/v1/settlements`, `/v1/compliance/cases`, `/v1/compliance/screenings`, `/v1/travel-rule/messages` | as their sections say |

### 8.8 `PUT /v1/merchants/{id}/nostr-notices`

Has the merchant told, at its own Nostr address, what happens to its money, its registration and its phones ([03 §5](03-nostr-layer.md#5-merchant-notifications)). Scope `merchants:write`; a phone's session cannot call it.

```json
{
  "npub": "npub10af8d2wt05f2570hfscwrxh9wgqrg25te45k4aeew6r9xmdhvm3qgztlc5",
  "relays": ["wss://inbox.relay.example"],
  "events": ["payout.paid", "payout.failed", "dispute.opened", "dispute.evidence_due_soon"]
}
```

```json
{
  "object": "nostr_notices",
  "npub": "npub10af8d2wt05f2570hfscwrxh9wgqrg25te45k4aeew6r9xmdhvm3qgztlc5",
  "relays": ["wss://inbox.relay.example"],
  "events": ["payout.paid", "payout.failed", "dispute.opened", "dispute.evidence_due_soon"],
  "from": "npub1u992sf3lxknxm976d634z0wytk4jrcwuqvl2klwp7t75q00s5ecsp6euk0"
}
```

- `relays` are the ones the address reads its private messages from (its kind 10050 list), at most five. Without them the messages go to the platform's relays, which `/.well-known/nostr.json` names; the merchant's app must then be told to read there.
- Without `events` the merchant hears of everything in the list except each sale (`payment_intent.captured`), which it gets only by name.
- The address gets a first message at once. When the address changes or `DELETE` stops the messages (`204`), the one before is told. The same settings again change nothing.
- `GET /v1/merchants/{id}` shows the settings as `nostr_notices`.
- An npub that is no public key, a relay that is not `wss://` on the public internet, or an event a merchant cannot be told about answers `422`. A platform without an inbox key or relays answers `503`.

### 8.9 `GET /v1/merchants/{id}/pix-code`

The code for the shop's counter, and what its other static codes are made of ([§4.4](#44-pix)). Scope `payments:read`, or the merchant's own app session.

```json
{
  "object": "pix_code",
  "merchant_id": "mer_01M69K0V3GC8TSECSX0HV48PR3",
  "key": "5f84a4c5-c5cb-4599-9f13-7eb4d419dacc",
  "description": "Cafe Aurora",
  "merchant_name": "Cafe Aurora",
  "merchant_city": "Sao Paulo",
  "txid_prefix": "GPA43WG9TM7C",
  "max_amount": 100000000,
  "br_code": "00020126730014br.gov.bcb.pix01365f84a4c5-c5cb-4599-9f13-7eb4d419dacc0211Cafe Aurora5204000053039865802BR5911Cafe Aurora6009Sao Paulo62160512GPA43WG9TM7C6304C10F"
}
```

- `br_code` is the counter's: print it once, and each customer types the amount. The web console prints it (*Cobrar*).
- A code for one sale names its amount, and has a `txid` of its own: `txid_prefix`, then up to 13 letters and digits. Here is one for R$ 45,00 with the `txid` `GPA43WG9TM7C7K3M9QZ2AB`: `00020126730014br.gov.bcb.pix01365f84a4c5-c5cb-4599-9f13-7eb4d419dacc0211Cafe Aurora520400005303986540545.005802BR5911Cafe Aurora6009Sao Paulo62260522GPA43WG9TM7C7K3M9QZ2AB6304C1DC`
- The payer's bank shows the name the platform's key is registered to. `description` is what tells the customer which shop it is.
- The answer changes only when the shop's name or city, or the platform's key, does. A phone keeps it for when it is offline.
- A merchant that may not take payments gets `409 merchant_not_active`; a platform without Pix answers `503`.

In the sandbox, `POST /v1/sandbox/pix/payments` has a customer pay a static code. `amount` is what they type, when the code names none:

```json
{ "br_code": "00020126730014br.gov.bcb.pix01365f84a4c5-c5cb-4599-9f13-7eb4d419dacc0211Cafe Aurora5204000053039865802BR5911Cafe Aurora6009Sao Paulo62160512GPA43WG9TM7C6304C10F", "amount": 4500 }
```

### 8.10 Stopping a phone

A phone is lost or stolen, and the owner's root key is not at hand. `GET /v1/merchants/{id}/devices` lists the merchant's phones, newest first, then the last twenty that stopped. `POST /v1/merchants/{id}/devices/{device}/revoke` stops one at once:

```json
{ "reason": "perdido ou roubado" }
```

```json
{
  "id": "dev_01JB9C4D5E6F7G8H9J0K1M2N3P",
  "object": "device",
  "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P",
  "device_npub": "npub1drzke9jsaafpp88qkx8ftujtqzpd5h7t3wm6a4c89zcgd9s2q5gq22qt3z",
  "platform": "ios",
  "label": "iPad balcão",
  "status": "revoked",
  "integrity": { "verdict": "verified", "method": "app_attest", "environment": "production", "app_attest_key": "BLy1jZ0Q6b8f…" },
  "capabilities": ["tap_to_pay", "pix"],
  "terminal_id": "TP000420",
  "created_at": "2026-10-29T12:32:00Z",
  "last_seen_at": "2026-10-29T17:41:33Z",
  "listed": true,
  "revoked_at": "2026-10-29T17:52:10Z",
  "revoked_by": "device",
  "revoked_by_device": "dev_01JB9A2B3C4D5E6F7G8H9J0K1M"
}
```

Its sessions end, its terminal takes no more sales, and enrollment codes it made are void. A phone that has already stopped answers `409`.

An active phone in the list also has the `message_key` of its last login ([§3.2](#32-post-v1authnostr-merchant-apps)), until that expires. The shop's other phones ask it with that key to take a card ([03 §4.6](03-nostr-layer.md#46-a-card-sale-on-another-phone-of-the-shop)). A stopped phone has none.

| Who stops it | `revoked_by` | The merchant's money |
|--------------|--------------|----------------------|
| The partner (`merchants:write`), here or by revoking its terminal | `partner` | Goes on |
| Operations ([runbook §4.4](../integration/operations-runbook.md#44-lost-or-stolen-device)) | `operator` | Goes on |
| Another phone of the merchant's, with a `Step-Up` ([§3.2](#32-post-v1authnostr-merchant-apps)) | `device`; `revoked_by_device` says which | Waits for the owner, 24 hours at most |
| The phone itself, when it is unpaired | `device`, with its own ID | Goes on |
| The owner, with a device list that leaves it out ([§8.3](#83-post-v1merchantsiddevices)) | `root_key` | Goes on |

**Why the money waits.** Anybody in the shop can stop a stolen phone, without looking for the owner first. A thief who can open one phone could do the same to all the others. So until the owner agrees, payouts, payments abroad, crypto withdrawals and transfers out of the merchant answer `409 payouts_frozen`, and the merchant shows it:

```json
{ "payouts_frozen": { "reason": "device_stopped", "until": "2026-10-30T17:52:10Z" } }
```

Sales go on. It ends when the root key signs a list without the phone, or brings the phone back. You hear of it at once (`device.revoked`), and so does the merchant ([§8.8](#88-put-v1merchantsidnostr-notices)): if nobody at the shop stopped that phone, call operations.

**Coming back.** A stopped phone does not bring itself back, not even the owner's with its root key: whoever stole it could. It comes back as a new phone comes in, with a newer list that names it, sent from another phone of the merchant's or with your key ([§8.3](#83-post-v1merchantsiddevices)), or with a new enrollment code ([§8.2](#82-enrolling-a-phone)). It keeps its ID and its terminal.

### 8.11 What a shop shows of itself

`GET /v1/merchants/{id}/public-profile` (`merchants:write`, or the merchant's own app session):

```json
{
  "object": "public_profile",
  "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P",
  "name": "cafe-aurora",
  "links_url": "https://pay.goonerspay.example/l/cafe-aurora",
  "profile": {
    "v": 1,
    "display_name": "Café Aurora",
    "nip05": "cafe-aurora@api.goonerspay.example",
    "cnpj": "12.345.678/0001-95",
    "city": "São Paulo",
    "methods": ["card_present", "pix", "payment_link"],
    "receipts": {
      "relays": ["wss://relay.goonerspay.example", "wss://relay2.goonerspay.example"],
      "signer": "efdc9ee499d020d1fd772e619bf637377a9384624aaf4830e3b2740f84ff15f6"
    }
  },
  "published": {
    "event_id": "8999e87464d7b73ac7e4b00bcc48628a2a805e29549b37070d64d111284850e1",
    "at": "2026-10-29T12:12:20Z",
    "current": true
  }
}
```

**The public name** begins the addresses of the shop's payment links. The first link gives it one, made from the trade name (`cafe-aurora`, or `cafe-aurora-2` when another shop has that). `PUT` with a name of 3 to 30 small letters, digits and hyphens changes it:

```json
{ "name": "aurora-centro" }
```

- Addresses made with an earlier name go on working, printed ones too. That is why no other shop ever gets a name somebody had, and why a shop has at most five; it can go back to one of its own.
- `409` says that the name is taken. A name customers would take for the platform's or a bank's answers `422`.
- Operations can take away a name that passes for somebody else ([runbook §4.22](../integration/operations-runbook.md#422-a-public-name-that-passes-for-somebody-else)). Its addresses stop at once, and the shop's links go on under a name such as `loja-7k2m`.

**The profile** is for customers who use Nostr. `profile` is exactly what the platform knows to be so. The owner's phone signs it with the root key, as the content of a kind 17711 event with the tags of [03 §4.5](03-nostr-layer.md#45-a-shops-public-name-links-and-profile), and sends it as `PUT` with `{ "event": { … } }`. It goes to the relays, and from then on `/.well-known/nostr.json?name=cafe-aurora` answers with the root key, so any Nostr app can check that the address is the shop's. `published.current` turns false when something in it changes, such as the name: sign it again. `DELETE` stops answering for the address (`204`); the name and the links stay.

## 9. Settlements and proofs

`GET /v1/settlements/{id}`:

```json
{
  "id": "st_01JBMB0C1D2E3F4G5H6J7K8M9M",
  "object": "settlement",
  "merchant_id": "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P",
  "date": "2026-10-29",
  "currency": "BRL",
  "gross": 50880,
  "fees": 2023,
  "refunds": 10000,
  "chargebacks": 0,
  "net": 38857,
  "transaction_count": 4,
  "statement": {
    "nostr_event_id": "21d9678ba31f3f0100b0290c3f139d62696d9c0dce4d5552a8797c263e7de847",
    "merkle_root": "6fb0c3b023b9d8f4b8cecd9c529ba34aee4103b9ebb88711ffd74d4f9eb8e9fe",
    "leaf_count": 4
  },
  "transparency": { "log_date": "2026-10-29", "root_event_id": "ce972f9491a2268228a90111758fc70caf0df897d57c2a20b436021bbb6b4f69" }
}
```

`gross` and `fees` are the day's sales; a sale canceled on its day counts in `gross` with no fee, and again in `refunds`. `refunds` is what went back to customers that day, by refund, by cancellation or under the MED. `chargebacks` is what the schemes took less what was won back, so it can be negative. Both count sales of any day. `net` is `gross` less the other three.

The signed statement lists every sale and every adjustment behind these totals, each on one statement only: its day's, or the next one when it was not ready by then ([03 §6.2](03-nostr-layer.md#62-formulas)).

A merchant's day is closed after 01:00 in Brasília: the platform builds every merchant's statement, commits all of them to that day's padded transparency log, signs the day's root (chained to the previous day's) and gift-wraps each statement to the merchant's root key and devices. `GET /v1/settlements?merchant_id=` lists statements newest day first, and `GET /v1/settlements/{id}/statement` returns the signed kind 7713 event itself. A day's root is public: `GET /v1/transparency/{date}` serves it without credentials, so anyone holding a proof can check it.

`GET /v1/settlements/{id}/proofs/{receipt_event_id}` returns the RFC 6962-style inclusion proof of one receipt in the statement, and of the statement in the public transparency root ([03 §6](03-nostr-layer.md#6-verifiable-settlement-transparency-log)):

```json
{
  "receipt_event_id": "18c003bb828009aa68df274084fb0bcca8de200d8b6c3908fa4bf2aeed447bd8",
  "statement_inclusion": {
    "leaf_index": 0,
    "tree_size": 4,
    "audit_path": [
      "879609922a1efeee501561a1089633d69051e17de80fdbe92328d060c68fdddc",
      "c1905e041b740bcd54e20405de88279b7741a809d6b24aa39cf912266e4ba61f"
    ],
    "root": "6fb0c3b023b9d8f4b8cecd9c529ba34aee4103b9ebb88711ffd74d4f9eb8e9fe"
  },
  "transparency_inclusion": {
    "leaf_index": 2,
    "tree_size": 8,
    "audit_path": [
      "334dbeca655f15009e2f80a644348699d3820640d684c92d22fb47640f3c41e1",
      "62724ab6d9e7820ec3692090fb00a047f5214a1998b03455f0b7e7a703b27426",
      "b03715f2093cc2a4ecec42a18e7e15dbbbe21949878595988274dc429800d022"
    ],
    "root": "8041bc764fe60daad1eb50c27fe2367a8a24fd7478d88ce0c6b064f3d0713ee5"
  }
}
```

---

## 10. Webhooks

### 10.1 Delivery format

Webhooks follow the [Standard Webhooks](https://www.standardwebhooks.com/) specification: three headers, and a signature over the event's ID, its time and the body. `signature_scheme` says how an endpoint's are signed. It is chosen when the endpoint is created:

| `signature_scheme` | What you hold | What is signed |
|--------------------|---------------|----------------|
| `v1` (default) | A secret, `whsec_…`, which is shown once | HMAC-SHA256 over `webhook-id.webhook-timestamp.body` |
| `v2a` | A public key, `whpk_…`, which can be read again at any time | Ed25519 over the SHA-256 hash of `endpoint-id.webhook-id.webhook-timestamp.body` |

With `v2a` nothing on your side is secret: whoever reads your configuration still cannot forge an event. The ID of your endpoint (`we_…`) is part of what is signed, so an event sent to somebody else does not pass for one of yours. Take that ID from your configuration, never from the request.

A delivery signed with `v1`:

```http
POST /hooks/goonerspay HTTP/1.1
Host: loja.example
Content-Type: application/json
webhook-id: msg_01JBK40ZQ8P7Y6X5W4V3U2T1S0
webhook-timestamp: 1793295731
webhook-signature: v1,AJC7y+Vo6KPncZvxSaIyjKWow3yceaSP8LoJqQbbhUQ=

{"type":"payment_intent.captured","timestamp":"2026-10-29T17:42:11Z","data":{"id":"pi_01JBK3T2W8C9M4N5P6Q7R8S9TA","object":"payment_intent","status":"captured","amount":12990,"currency":"BRL","merchant_id":"mer_01JB8Z2K5D6F7G8H9J0K1M2N3P"}}
```

This is a real signature. The test vectors below, one for each scheme, let integrators check their verifier; `npm run check` verifies them too:

```json
{
  "webhook_test_vector": {
    "secret": "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw",
    "webhook_id": "msg_01JBK40ZQ8P7Y6X5W4V3U2T1S0",
    "timestamp": "1793295731",
    "body": "{\"type\":\"payment_intent.captured\",\"timestamp\":\"2026-10-29T17:42:11Z\",\"data\":{\"id\":\"pi_01JBK3T2W8C9M4N5P6Q7R8S9TA\",\"object\":\"payment_intent\",\"status\":\"captured\",\"amount\":12990,\"currency\":\"BRL\",\"merchant_id\":\"mer_01JB8Z2K5D6F7G8H9J0K1M2N3P\"}}",
    "signature": "v1,AJC7y+Vo6KPncZvxSaIyjKWow3yceaSP8LoJqQbbhUQ="
  }
}
```

```json
{
  "webhook_test_vector_v2a": {
    "public_key": "whpk_sCWjn2sYhF3mr0toAgiklQA0gfWzToLfeD4bD013rGI=",
    "endpoint_id": "we_01M69K0V3GC8TSECSX0HV48PR3",
    "webhook_id": "msg_01JBK40ZQ8P7Y6X5W4V3U2T1S0",
    "timestamp": "1793295731",
    "body": "{\"type\":\"payment_intent.captured\",\"timestamp\":\"2026-10-29T17:42:11Z\",\"data\":{\"id\":\"pi_01JBK3T2W8C9M4N5P6Q7R8S9TA\",\"object\":\"payment_intent\",\"status\":\"captured\",\"amount\":12990,\"currency\":\"BRL\",\"merchant_id\":\"mer_01JB8Z2K5D6F7G8H9J0K1M2N3P\"}}",
    "signature": "v2a,m8XYbRnSHNcMPtF4L5fD97dZ5A4aiNzZqGVR3Thgc+grP1fRY74axnRIJzcsArpfP3PHtJPWVdUMXwXLnnzPAg=="
  }
}
```

Receivers must reject timestamps more than 5 minutes old, compare secrets' signatures in constant time, and accept any of several space-separated signatures during a rotation.

`POST /v1/webhook-endpoints/{id}/rotate-secret` (scope `webhooks:write`) issues a new secret, returned once, or for `v2a` a new `public_key`. The old one keeps signing beside it for `overlap_hours` (default 24, at most 168), so every delivery in that window carries both signatures and the receiver can switch whenever its deploy lands; a leaked secret is rotated with `"overlap_hours": 0`:

```json
{
  "id": "we_01M69K0V3GC8TSECSX0HV48PR3",
  "object": "webhook_secret",
  "secret": "whsec_X8b2kq0VbDqzJmC5R0Q4mYwTn1pYw0eA",
  "previous_secret_expires_at": "2026-11-01T19:02:11Z"
}
```

### 10.2 Semantics

- **At least once.** Receivers deduplicate on `webhook-id`.
- **Not ordered.** An endpoint is usually sent its events one at a time, in the order they happen. But one that fails is retried later without holding up the ones after it, and an endpoint that has fallen behind, with 25 events waiting or more, is sent several at once. So `refund.succeeded` can arrive before `payment_intent.captured`. Rely on the state in the payload and on its `created_at`, or fetch the object.
- **Retries**: 5 s, 30 s, 2 min, 10 min, 1 h, then every 3 h for 3 days. After that this delivery is given up, and the endpoint goes on getting new events.
- **A server that is away.** When yours does not answer within 10 seconds, or answers `429`, `502`, `503` or `504`, the platform stops sending and tries again after a second, then after two, four and so on, up to a minute. One event uses up a try each time; the others wait and lose nothing. As soon as your server answers, everything that waited is sent, whatever its schedule was. A slow server delays its own events, never another endpoint's.
- **Replay.** `POST /v1/webhook-endpoints/{id}/replay` sends the events of a time range again, with their original `webhook-id`: at most the last 30 days, after which they are deleted. An endpoint that takes the place of another also gets what the other one was sent, before it existed. What no endpoint took at the time cannot be replayed.
- **At most 20 endpoints** in use for each partner. One more is refused with `409`.
- **Thin by default.** Payloads carry the object's current state. Sensitive objects (disputes, KYB) carry only the ID and are fetched with an authenticated `GET`.
- **The merchant can hear too.** Most of these events can also reach the merchant itself, as a private message in plain Portuguese at a Nostr address it chooses ([§8.8](#88-put-v1merchantsidnostr-notices)).

### 10.3 Event catalogue

| Event | When |
|-------|------|
| `payment_intent.requires_action` | 3DS challenge, Pix QR shown |
| `payment_intent.authorized` / `.captured` / `.failed` / `.canceled` | State transitions (§4.1). `.captured` is also the first you hear of a Pix to a static code (§4.4), and of a payment through a link (`payment_link_id`, §4.8). `.canceled` carries the `reason`, when there is one: the caller's, `expired` or `compliance` |
| `payment_intent.late_payment` | A Pix arrived after its payment had ended, and goes back to the payer: `amount`, `end_to_end_id` and `cause` (`canceled`, `paid_twice`) (§4.4) |
| `payment_link.paid` | A customer paid a link (§4.8): its `id`, the `payment_intent_id` and the `amount`. Each payment of a link sends one |
| `refund.succeeded` / `.failed` | Refund outcome |
| `dispute.opened` / `.won` / `.lost` | A chargeback arrived; how it ended ([01 §7](01-acquiring-engine.md#7-disputes-and-chargebacks)). `.opened` carries the `status`: `represented` when the platform has already answered it, because the money had gone back |
| `dispute.evidence_due_soon` | Half, and later four fifths, of the time to answer a dispute have passed (§5) |
| `dispute.represented` | The merchant gave a dispute up, or its time ran out, and the platform contests what the customer had already got back (§5) |
| `payout.paid` / `.failed` | What became of a payout (§7.2): `end_to_end_id`; or `reason`, with the amount in the balance again. One of a standing payout carries its `schedule_id` |
| `payout_schedule.created` / `.ended` | A standing payout was set up (`frequency`, `next_payout_at`, and the one it `replaces`), or ended for a `reason` (§7.3). If neither you nor your merchant set it up, cancel it at once |
| `settlement.published` | Daily statement signed and published to Nostr |
| `payment_method.updated` | Network token lifecycle update (new expiry, reissued card) |
| `merchant.kyb.approved` / `.rejected` / `.action_required` | Onboarding: the merchant cleared KYB, was refused, or is in review with findings the partner can fix (`findings` as in the merchant's `kyb`) |
| `merchant.status_changed` | Restricted, reactivated or closed by risk or operations |
| `terminal.revoked` | A terminal was revoked (lost device, merchant closed, fraud confirmed) |
| `transfer.posted` | A transfer between two of the tenant's accounts was posted |
| `dispute.alert` | A pre-dispute alert arrived and was answered (§5.0a): the outcome and, when refunded, the refund |
| `terminal.certificate_issued` | The terminal CA signed a terminal's certificate (registration, a phone's first certificate, renewal); carries its SHA-256 and expiry, so an unexpected one can be spotted |
| `terminal.frozen` | The fraud shield froze a terminal pending a review (§5.1) |
| `risk.review_opened` / `.review_resolved` | A sale was held or a terminal frozen; a review released it or confirmed fraud (§5.1) |
| `payment_intent.med_returned` | A Pix was returned to the payer under the MED; the merchant was debited |
| `signing_key.registered` / `.revoked` | A key whose signature takes money out of your merchants was registered or revoked: its `id`, `name` and, when registered, `algorithm` ([§1.7](#17-signed-requests)). If you did not ask for it, call operations at once |
| `device.registered` | A phone was authorized to sell for a merchant, by its root key. If your merchant did not add one, call operations at once |
| `device.revoked` | A phone no longer sells for a merchant: `revoked_by` says who stopped it ([§8.10](#810-stopping-a-phone)). When it was another phone, `revoked_by_device` says which, and `payouts_frozen` how long the merchant's money waits for its owner |
| `merchant.root_key_rebind` | The merchant's root key is being replaced: `cause` (`lost`, `compromised`) and `status` (`requested`, `approved`, `rejected`, `completed`; then `root_npub` and `payouts_frozen`). If your merchant did not ask for it, call operations at once ([03 §4.4](03-nostr-layer.md#44-recovery-compromise-and-rebinding)) |
| `account.reserve.changed` | The merchant's risk tier changed, and with it its advance limit and reserve: `risk_tier`, `previous_risk_tier`, `reserve_bps` and the open `reasons` ([07 §1.4](07-enhancements.md#14-eligibility-limits-and-reserves)) |
| `payment_intent.processing` | A crypto payment was seen in time and waits for the network to confirm it (`reason: "confirming"`, §11.1), or is held while compliance checks who sent it (`"under_review"`, §11.6); it ends `captured` or `canceled` |
| `conversion.executed` / `.failed` | A conversion ended (§11.2): what was traded, and whether it was only `partial`; or the `reason` it failed for, with the merchant's money back |
| `crypto.withdrawal.sent` / `.failed` | The coins left the exchange, with the `txid` once it is known; or they did not, and are back in the holding (§11.3) |
| `international.payout.sent` / `.failed` | The money left for the bank abroad; or it did not, or came back days later (`reason: "returned"`), and is in the balance again (§11.4) |
| `international.credit.received` | Money arrived from abroad: `currency`, `amount` and `payer` |
| `crypto.deposit.credited` | Operations gave the merchant coins that arrived after their charge had ended, as a holding |
| `investment.order.executed` / `.failed` / `.settled` | An order at B3 was traded (whole or `partial`), was not, or its proceeds settled (§11.5) |
| `compliance.address_refused` | Sanctions screening refused a withdrawal address |
| `compliance.case_opened` / `.case_decided` | A deposit was held or a travel-rule review opened; compliance released, blocked or closed it (§11.6) |
| `compliance.party_refused` | A withdrawal was refused because its beneficiary or receiving provider is named on a sanctions list |

---

## 11. Crypto, accounts abroad and B3

What each operation means for the money, the venues and the rules is in [docs/09](09-digital-assets-international-b3.md). Every route below takes `merchant_id` with a partner key; an app session always acts for its own merchant. Decimal amounts of an asset are strings, never floats; reais stay integer centavos.

**When a venue does not answer.** An exchange, the bank abroad or the broker can carry something out without its answer arriving. A conversion, a withdrawal, a payment abroad or an order at B3 then answers `"status": "processing"`: what the merchant gives stays set aside, and the platform asks until it knows ([09 §2.1](09-digital-assets-international-b3.md#21-when-a-venue-does-not-answer)). It ends by itself, usually within minutes. Read it with `GET`, or wait for its webhook, and do not ask for it again under another `Idempotency-Key`: that would be a second one. A `failed` one has a `failure_reason`, and the merchant has everything back:

| `failure_reason` | What happened |
|------------------|---------------|
| `refused` | The exchange, bank or broker did not take it |
| `not_received` | It never reached them |
| `network_fee` | The blockchain charges more than twice what the withdrawal pays for |
| `returned` | The bank abroad sent the money back |
| `canceled` | Operations ended it, knowing that nothing was done |

### 11.1 A payment in crypto

A payment intent with `channel: "crypto"` is confirmed with the asset and network the customer will use. The answer asks for an exact amount: each pending charge to an address asks for a different one, which is how the deposit is matched. When the transfer arrives the platform sells it for reais at once and credits the merchant in reais, less the crypto fee (1.5% by default).

`POST /v1/payment-intents/{id}/confirm`

```json
{
  "payment_method_type": "crypto",
  "asset": "USDT",
  "network": "tron"
}
```

```json
{
  "id": "pi_01M685GPCKTEVA6GPB1DEGGA23",
  "object": "payment_intent",
  "status": "requires_action",
  "amount": 900000,
  "amount_captured": 0,
  "amount_refunded": 0,
  "currency": "BRL",
  "merchant_id": "mer_01M684RWYMZP1JMTS610WQYS3V",
  "channel": "crypto",
  "capture_method": "automatic",
  "installments": {
    "count": 1,
    "type": "none"
  },
  "latest_attempt": {
    "asset": "USDT",
    "network": "tron",
    "status": "pending",
    "type": "crypto"
  },
  "next_action": {
    "address": "T9eB2x7zfSotcLRNtYGTzR1uj5PLxVSXJM",
    "amount": "1678.398739",
    "amount_units": 1678398739,
    "asset": "USDT",
    "expires_at": "2026-10-31T05:19:31Z",
    "network": "tron",
    "price": "5.3622540000",
    "type": "crypto_transfer",
    "uri": "T9eB2x7zfSotcLRNtYGTzR1uj5PLxVSXJM"
  },
  "receipt": null,
  "created_at": "2026-10-31T05:04:31Z",
  "updated_at": "2026-10-31T05:04:31Z"
}
```

The customer has 15 minutes to send it. What counts is when the transfer was sent, not when the network confirms it. A transfer seen in time keeps its price: the intent goes to `processing` until the network confirms it, and can no longer be canceled. A charge nobody paid is canceled (`expired`), usually within a minute or two of its end. A transfer on another network, of another amount or after the end is not matched: operations returns it, or gives it to the merchant as coins when the customer agrees (`crypto.deposit.credited`).

`latest_attempt.status` says where the payment is:

| Status | The intent is | Meaning |
|--------|---------------|---------|
| `pending` | `requires_action` | Waiting for the transfer |
| `confirming` | `processing` | Seen; the network is confirming it, or its sender is being screened |
| `selling` | `processing` | It arrived, and is being sold for reais. The merchant receives the payment's amount less the fee whatever the market does |
| `held` | `processing` | Compliance is checking it |
| `paid` | `captured` | |
| `expired`, `late`, `blocked` | `canceled` | Nothing came in time; it came after the end; compliance refused it |

In the sandbox, `POST /v1/sandbox/crypto/payments/{id}` makes the customer's transfer arrive; `{"from": "TSanctionedTestAddressForSandbox12"}` makes it come from the sandbox's sanctioned wallet.

Before a deposit settles, the platform reads who sent it on the chain and screens every sender ([09 §6.5](09-digital-assets-international-b3.md#65-screening-who-sends-each-deposit)). A sender on a sanctions list, or one that cannot be screened, holds the payment: the intent stays `processing` (`latest_attempt.status: "held"`) until compliance releases it (`captured`) or blocks it (`canceled`). The reason is never shown to the merchant.

The confirmation may carry who the customer says they are, when the checkout asks (a CPF, as for an invoice): it is recorded as the originator of the deposit for the travel rule. It must identify the payer beyond a name (a document, an address or a date and place of birth):

```json
{
  "payment_method_type": "crypto",
  "asset": "USDT",
  "network": "tron",
  "payer": { "type": "natural", "name": "Ana Souza", "document": "52998224725", "country": "BR" }
}
```

### 11.2 Markets, holdings and conversions

`GET /v1/crypto/markets` gives the best price to sell (`bid`) and to buy (`ask`) each asset in reais across the connected exchanges, and where. `GET /v1/holdings` lists what a merchant holds besides reais, valued at the best price to sell now:

```json
{
  "data": [
    {
      "asset": "BTC",
      "kind": "crypto",
      "units": 99303,
      "amount": "0.00099303",
      "value_brl": 34686
    }
  ],
  "object": "list"
}
```

A conversion is quoted first and executed only on request, within 30 seconds. A buy names the reais to spend (`brl_amount`); a sale names the amount of the asset (`amount`). Foreign currency (USD, EUR, GBP) converts the same way and shows the IOF in `tax`.

`POST /v1/conversions`

```json
{
  "merchant_id": "mer_01M684RWYMZP1JMTS610WQYS3V",
  "side": "buy",
  "asset": "BTC",
  "brl_amount": 35000
}
```

```json
{
  "id": "cv_01M685GPDX3HSKP4NDQRDVQ8S7",
  "object": "conversion",
  "kind": "crypto",
  "merchant_id": "mer_01M684RWYMZP1JMTS610WQYS3V",
  "side": "buy",
  "asset": "BTC",
  "asset_units": 99303,
  "amount": "0.00099303",
  "brl_units": 35000,
  "fee": 525,
  "tax": 0,
  "total": 35525,
  "price": "352453.5000000000",
  "venue": "simex",
  "status": "quoted",
  "expires_at": "2026-10-31T05:05:01Z",
  "partial": false
}
```

`POST /v1/conversions/{id}/execute` executes it. A conversion trades once, however often it is executed. It is refused with `410` after the quote expires or when the market moved more than 1% against it, and with `422` when the wallet or the holding does not cover it or the amount is below the exchange's smallest order; nothing is charged then.

It answers `executed`, `processing` or `failed`, as above; `GET /v1/conversions/{id}` reads it again. When the exchange could trade only part of it, `partial` is true, the amounts are of that part, and the rest is back with the merchant.

### 11.3 `POST /v1/crypto/withdrawals`

Sends crypto the merchant holds to an outside address. The address is checked against the network's format and **screened against sanctions lists before anything moves** ([09 §6.1](09-digital-assets-international-b3.md#61-crypto-the-central-banks-vasp-rules)): a listed address is refused with `403 address_refused`, and a screening that cannot be completed with `503`; nothing is sent either way, and every screening is recorded. The amount and the network fee leave the holding at once. `destination_type` says whether the coins go to a wallet no provider keeps (`wallet`, the default) or to an account at another provider (`exchange`); the DeCripto reports them apart. Sending is final, so it needs `payouts:write` like a Pix payout.

Every withdrawal carries the **travel rule** ([09 §6.6](09-digital-assets-international-b3.md#66-the-travel-rule)): the originator (the merchant) and the beneficiary in IVMS101.2023. `beneficiary` names who owns the destination; without it, the merchant itself. To another provider, `beneficiary_vasp` is required and the receiving provider must accept the data before anything moves: a refusal answers `422 travel_rule_rejected` with its reason, no answer `503`. To a self-hosted wallet the request is the merchant's declaration of the owner. A document that is not a CPF or a CNPJ needs `document_type` (an IVMS101 national identifier type) and, for a company, `registration_authority`.

```json
{
  "merchant_id": "mer_01M684RWYMZP1JMTS610WQYS3V",
  "asset": "BTC",
  "network": "bitcoin",
  "address": "bc1qar0srrr7xfkvy5l643lydnw9re59gtzzwf5mdq",
  "amount": "0.0001",
  "destination_type": "exchange",
  "beneficiary": { "type": "natural", "name": "João Pereira", "document": "12345678909", "country": "BR" },
  "beneficiary_vasp": { "name": "Exchange Exemplo S.A.", "lei": "506700GE1G29325QX363", "country": "BR" }
}
```

```json
{
  "address": "bc1qar0srrr7xfkvy5l643lydnw9re59gtzzwf5mdq",
  "amount": "0.00010000",
  "asset": "BTC",
  "id": "cw_01M685GPECPEX6HF42YPAE277C",
  "merchant_id": "mer_01M684RWYMZP1JMTS610WQYS3V",
  "network": "bitcoin",
  "network_fee_units": 10000,
  "object": "crypto_withdrawal",
  "status": "sent",
  "created_at": "2026-10-31T05:04:33Z",
  "venue": "simex",
  "destination_type": "exchange",
  "value_brl": 3493,
  "travel_rule": { "id": "tr_01M685GPEE7Q5X5Z0R8B2Q4T0N", "status": "accepted", "reference": "trp-7f3a" }
}
```

It is `processing` until the exchange says that the coins left. Some exchanges have a person approve large withdrawals, so that can take hours. `sent` is final; `failed` gives the amount and the fee back. `GET /v1/crypto/withdrawals/{id}` reads it, with its `txid` once the exchange gives it. A second request with the same `Idempotency-Key` never sends twice, however long after the first; the key of another withdrawal answers `422`.

### 11.4 Accounts abroad

`GET /v1/international/accounts` gives the merchant's USD, EUR and GBP balances and the bank details a payer abroad uses. The `reference` names the merchant and must be on the payment; operations looks after a credit without it. A credit sends `international.credit.received`.

```json
{
  "currency": "USD",
  "units": 11994,
  "amount": "119.94",
  "receive": {
    "currency": "USD",
    "holder": "goonerspay (sandbox)",
    "bank": "Sandbox Bank NA",
    "account_number": "8310004421",
    "routing_number": "026009593",
    "reference": "GP4B7F1E67FD"
  }
}
```

`POST /v1/international/payouts` pays a beneficiary abroad from a foreign balance. The fee is in the same currency (USD 5.00, EUR 4.00, GBP 4.00 by default), and leaves the balance with the amount.

```json
{
  "merchant_id": "mer_01M684RWYMZP1JMTS610WQYS3V",
  "currency": "USD",
  "amount": "50.00",
  "reference": "Invoice 7",
  "beneficiary": {
    "name": "Acme Inc",
    "type": "business",
    "country": "US",
    "routing_number": "026009593",
    "account_number": "12345678"
  }
}
```

```json
{
  "id": "ip_01M685GPF5QNXJP7R068J42NN9",
  "object": "international_payout",
  "merchant_id": "mer_01M684RWYMZP1JMTS610WQYS3V",
  "currency": "USD",
  "units": 5000,
  "amount": "50.00",
  "fee": "5.00",
  "beneficiary": {
    "name": "Acme Inc",
    "type": "business",
    "country": "US",
    "account_number": "12345678",
    "routing_number": "026009593"
  },
  "reference": "Invoice 7",
  "status": "sent",
  "created_at": "2026-10-31T05:04:33Z"
}
```

It is `processing` until the provider says that the money left, then `sent`. A payment the provider refuses is `failed`, with the amount and the fee back in the balance. The bank abroad can also return one days later, for example because the account was closed: it then goes from `sent` to `failed` with `returned`, and the amount and the fee are back. `GET /v1/international/payouts/{id}` reads it. A second request with the same `Idempotency-Key` never pays twice.

### 11.5 B3

`PUT /v1/investments/profile` records the answers to the suitability questions (CVM Resolution 30); the profile follows from them. Without a profile an order is `404 investor_profile_missing`; a conservative profile cannot buy variable income (`409 investor_profile_unsuitable`).

```json
{
  "merchant_id": "mer_01M684RWYMZP1JMTS610WQYS3V",
  "answers": {
    "horizon": 2,
    "tolerance": 2,
    "experience": 1
  }
}
```

`GET /v1/investments/quotes/{ticker}?side=buy&quantity=150` returns the last price and, when asked with a quantity, what the order would come to:

```json
{
  "ticker": "PETR4",
  "name": "PETROBRAS PN",
  "kind": "share",
  "lot": 100,
  "last": "38.50",
  "change": "0.00",
  "at": "2026-10-31T04:51:31.835828424Z",
  "market_open": true,
  "estimate": {
    "side": "buy",
    "quantity": 150,
    "gross": 577500,
    "fees": 174,
    "total": 577674,
    "set_aside": 589224,
    "settles_on": "2026-11-04"
  }
}
```

The order itself trades at the market, so it can come to a little more or less. `set_aside` is what leaves the wallet until the broker answers. While B3 is closed, `market_open` is false and `opens_at` says when it opens next; an order is then `409 market_closed`, except in the sandbox, which trades at any hour. A ticker that B3 does not list is `422 unlisted_instrument`.

`POST /v1/investments/orders` sends the order through the broker, in standard lots of 100 and the fractional market for the rest (two legs for 150 shares; ETFs, FIIs and BDRs trade from 1). A buy is paid from the wallet now; a sale's proceeds arrive at settlement, two trading days later. Until the broker answers, a buy has the last price and 2% more set aside in the wallet (that is its `total` while `processing`), and a sale has its shares set aside.

```json
{
  "merchant_id": "mer_01M684RWYMZP1JMTS610WQYS3V",
  "ticker": "PETR4",
  "side": "buy",
  "quantity": 150
}
```

```json
{
  "id": "inv_01M685GPFF0FWD00DYZNPZ1KE4",
  "object": "investment_order",
  "merchant_id": "mer_01M684RWYMZP1JMTS610WQYS3V",
  "ticker": "PETR4",
  "side": "buy",
  "quantity": 150,
  "price": "38.5000",
  "gross": 577500,
  "fees": 174,
  "total": 577674,
  "status": "executed",
  "trade_date": "2026-10-31",
  "settles_on": "2026-11-04",
  "legs": [
    "brk_01M685GPFFAAG84VTBVNKGB2AM",
    "brk_01M685GPFFF99JZ252M733QHTD"
  ],
  "partial": false
}
```

An order is `processing`, `executed`, `settled` after two trading days, or `failed`. When only part of it was traded, for example one of its two legs, `partial` is true, `quantity` and the amounts are of that part, and the merchant has the rest back.

`GET /v1/investments/positions` returns the positions, each valued at the last price (`result` = `value` − `cost`, in centavos), and the recent orders with how each one ended. `available` is false on a platform without a broker, which has no prices and takes no orders.

### 11.6 Compliance and the travel rule

Held deposits and travel-rule reviews are cases ([09 §6.7](09-digital-assets-international-b3.md#67-compliance-cases)). `GET /v1/compliance/cases?status=open|released|blocked|closed|all` lists them newest first (scope `compliance:read`):

```json
{
  "id": "cc_01M68ZT7GTR3WAHDDZF05WFGNW",
  "object": "compliance_case",
  "kind": "deposit_screening",
  "reason": "sanctions_hit",
  "subject": "deposit:simex/dep_01M68ZT7GS3WQ6PJ2Y7R9C1KQB",
  "merchant_id": "mer_01M68ZT2DMNAK5SQ7RNAG7T6HF",
  "payment_intent_id": "pi_01M68ZT7EARV2P539BX2SP25AP",
  "holds_funds": true,
  "asset": "USDT",
  "units": 14919173,
  "amount": "14.919173",
  "status": "open",
  "detail": { "network": "tron", "txid": "2465…1ba", "senders": ["TSanctionedTestAddressForSandbox12"], "matches": ["static: sandbox test list"] },
  "decided_at": null,
  "created_at": "2026-10-31T12:44:07Z"
}
```

`POST /v1/compliance/cases/{id}/decision` (scope `compliance:write`, granted by name, never through `*`) takes `{"action": "release" | "block" | "close", "note": "…"}`; the note is required and kept with who decided. A case holding funds is released (the payment settles) or blocked (the coins stay frozen, the payment is canceled); a review is closed. A case already decided answers `409`.

`GET /v1/compliance/screenings?purpose=withdrawal|deposit_sender&result=clear|hit|error` lists every address screening. `GET /v1/travel-rule/messages?direction=outbound|inbound` lists every travel-rule message with the counterparty and the outcome (`accepted`, `rejected`, `unreachable`, `self_declared`, `received`, `matched`, `refused`), without the payload; `GET /v1/travel-rule/messages/{id}` adds the IVMS101 payload and needs `travel_rule:read`. Payloads are stored sealed under the vault's KEK and redacted after the record-keeping period (`redacted_at`).

`POST /v1/travel-rule/inbound` is for the travel-rule adapter, not partners: it posts what other providers send, signed with the shared secret (`webhook-id`, `webhook-timestamp`, `webhook-signature`, as in §10.1), and receives the platform's answer for the sender:

```json
{
  "reference": "trp-91c2",
  "asset": "USDT",
  "network": "tron",
  "address": "T9eB2x7zfSotcLRNtYGTzR1uj5PLxVSXJM",
  "amount": "27.966350",
  "txid": "91078c1e…767c",
  "originator_vasp": { "name": "Outra Exchange S.A.", "lei": "506700GE1G29325QX363" },
  "ivms101": {
    "originator": { "originatorPerson": [ { "naturalPerson": {
      "name": { "nameIdentifier": [ { "primaryIdentifier": "Souza", "secondaryIdentifier": "Ana", "naturalPersonNameIdentifierType": "LEGL" } ] },
      "customerIdentification": "cust-778" }, "accountNumber": [ "TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy" ] } ] },
    "beneficiary": { "beneficiaryPerson": [ { "legalPerson": {
      "name": { "nameIdentifier": [ { "legalPersonName": "Mercado Bom Preço Ltda", "legalPersonNameIdentifierType": "LEGL" } ] } } } ] },
    "payloadMetadata": { "payloadVersion": "101.2023" }
  }
}
```

```json
{ "status": "accepted", "reference": "tr_01M68ZT4S222Y4KJ3X047N8T99", "reason": "" }
```

An invalid payload or an address that is not the platform's answers `{"status": "rejected", "reason": "…"}`; a bad signature `401`.

## 12. ISO 8583 mapping summary

| API field | ISO 8583 | Notes |
|-----------|----------|-------|
| `amount` | DE 4 | n12, minor units |
| `currency` | DE 49 | `986` |
| `emv_application` (`credit`/`debit`) | DE 3 positions 3–4, plus the AID selected in DE 55 tag `84` | Brazilian combo cards |
| `channel` + entry method | DE 22, DE 25 / DE 61 | [01 §3.5](01-acquiring-engine.md#35-data-elements) |
| `merchant.mcc` / `statement_descriptor` | DE 18 / DE 43 | |
| `terminal_id` / scheme merchant ID | DE 41 / DE 42 | |
| `three_ds.eci`, authentication value | Scheme fields (Visa CAVV field; Mastercard DE 48 SE 42/43) | |
| `installments` | Scheme-specific installment fields (Visa and Mastercard Brazil domestic specifications) | |
| `stan` / `rrn` | DE 11 / DE 37 | Idempotency at the switch |
| Response `authorization_code` / `response_code` | DE 38 / DE 39 | |
| `network_transaction_id` | Visa transaction ID / Mastercard trace ID | Stored for MIT linkage |

---

## 13. Endpoint index

| Method | Path | Host | Scope | Idempotent | Notes |
|--------|------|------|-------|-----------|-------|
| POST | `/oauth2/token` | api | the client's certificate (mTLS) | — | Client credentials; a 5-minute token bound to the certificate |
| POST | `/v1/auth/nostr` | api | — | — | NIP-98 + DPoP |
| GET | `/v1/signing-keys` | api | any of the partner's keys | Yes | What its servers sign with, and whether they have to ([§1.7](#17-signed-requests)) |
| POST | `/v1/payment-intents` | api | `payments:write` | Key | |
| GET | `/v1/payment-intents` | api | `payments:read` or the merchant's session | Yes | Filters: merchant, status, method, txid, dates ([§8.7](#87-lists)) |
| GET | `/v1/payment-intents/{id}` | api | `payments:read` | Yes | |
| POST | `/v1/payment-intents/{id}/confirm` | api | `payments:write` | Key | 3DS, Pix, crypto |
| POST | `/v1/payment-intents/{id}/capture` | api | `payments:write` | Key | |
| POST | `/v1/payment-intents/{id}/cancel` | api | `payments:write` | Key | Reversal |
| POST · GET | `/v1/payment-links` | api | `payments:write` · `payments:read`, or the merchant's session | Key · Yes | An address where a customer pays ([§4.8](#48-payment-links)) |
| GET | `/v1/payment-links/{id}` | api | `payments:read` or the merchant's session | Yes | With what was paid through it |
| POST | `/v1/payment-links/{id}/close` | api | `payments:write` or the merchant's session | Key | |
| PUT | `/v1/payment-links/{id}/event` | api | the merchant's session | Yes | The link signed by the phone: kind 37710 or 7710 |
| POST | `/v1/terminal/authorizations` | terminal | terminal cert | STAN | CDE |
| POST | `/v1/refunds` | api | `refunds:write` or an app session | Key | App sessions refund their own merchant's sales |
| GET | `/v1/refunds/{id}` | api | `payments:read` | Yes | |
| POST | `/v1/payment-methods` | vault | publishable key / mTLS | Key | Planned (CDE) |
| DELETE | `/v1/payment-methods/{id}` | vault | `payments:write` | Yes | Planned; deletes network tokens too |
| GET | `/v1/disputes` · `/v1/disputes/{id}` | api | `disputes:write` | Yes | |
| POST | `/v1/disputes/{id}/files` | api | `disputes:write` | Key | A document as the body, up to 4 MiB |
| GET · DELETE | `/v1/disputes/{id}/files/{file}` | api | `disputes:write` | Yes | Deleting ends with the answer |
| POST | `/v1/disputes/{id}/evidence` · `/accept` | api | `disputes:write` | Key | |
| GET | `/v1/risk/reviews` · `/{id}` | api | `risk:read` | Yes | Held sales and frozen terminals |
| POST | `/v1/risk/reviews/{id}/resolve` | api | `risk:write` | Key | Audited |
| POST | `/v1/accounts` | api | `accounts:write` | Key | Planned |
| GET | `/v1/accounts/{id}/balance` · `/entries` | api | `accounts:read` | Yes | |
| POST | `/v1/transfers` | api | `accounts:write` | Key | Signed ([§1.7](#17-signed-requests)) |
| GET | `/v1/transfers/{id}` | api | `accounts:read` | Yes | |
| POST | `/v1/payouts/quotes` | api | `payouts:write` | Key | |
| POST | `/v1/payouts` | api | `payouts:write` | Key | Signed ([§1.7](#17-signed-requests)) |
| GET | `/v1/payouts/{id}` | api | `accounts:read` | Yes | What became of it |
| POST · GET | `/v1/payout-schedules` | api | `payouts:write` · `accounts:read` | Key · Yes | Standing payouts ([§7.3](#73-post-v1payout-schedules)). Setting one up is signed ([§1.7](#17-signed-requests)) |
| POST | `/v1/payout-schedules/{id}/cancel` | api | `payouts:write` | Key | Ends one; the money stays |
| POST · GET | `/v1/merchants` | api | `merchants:write` | Key · Yes | Create; list, newest first |
| GET | `/v1/merchants/{id}` | api | `merchants:write` or the merchant's session | Yes | |
| PUT · DELETE | `/v1/merchants/{id}/nostr-notices` | api | `merchants:write` | Yes | Tells the merchant what happens, at its own Nostr address ([§8.8](#88-put-v1merchantsidnostr-notices)) |
| GET · PUT · DELETE | `/v1/merchants/{id}/public-profile` | api | `merchants:write` or the merchant's session | Yes | Its public name, and the profile its root key signed ([§8.11](#811-what-a-shop-shows-of-itself)) |
| POST | `/v1/merchants/{id}/devices` | api | `merchants:write` or the owner's session | Key | Root-signed kind 17710 |
| GET | `/v1/merchants/{id}/devices` | api | `merchants:write` or the merchant's session | Yes | Its phones, and who stopped the others |
| POST | `/v1/merchants/{id}/devices/{device}/revoke` | api | `merchants:write`, or the merchant's session with a `Step-Up` | Key | Stops a lost phone at once ([§8.10](#810-stopping-a-phone)) |
| POST | `/v1/merchants/{id}/enrollment-codes` | api | `merchants:write` or the owner's session | Key | Single use, 15 minutes. A partner's server signs it ([§1.7](#17-signed-requests)) |
| GET · POST | `/v1/enrollment` | api | enrollment code | — | The phone enrolls itself |
| GET | `/v1/merchants/{id}/summary` | api | `payments:read` or the merchant's session | Yes | The day at a glance |
| GET | `/v1/merchants/{id}/summary/period` | api | `payments:read` or the merchant's session | Yes | By day, against the period before |
| GET | `/v1/merchants/{id}/pix-code` | api | `payments:read` or the merchant's session | Yes | The counter's Pix code, and what codes made offline need ([§8.9](#89-get-v1merchantsidpix-code)) |
| POST | `/v1/terminals` | api | `merchants:write` | Key | Issues the mTLS certificate |
| POST | `/v1/terminals/{id}/revoke` | api | `merchants:write` | Key | Audited |
| GET | `/v1/settlements` · `/{id}` · `/{id}/statement` · `/{id}/proofs/{receipt_event_id}` | api | `settlements:read` | Yes | App sessions see their own merchant |
| GET | `/v1/transparency/{date}` | api | none (public) | Yes | The day's kind 7715 root |
| GET | `/.well-known/nostr.json` | api | none (public, any origin) | Yes | NIP-05: the receipts, transparency and inbox keys and the relays, and by its name a shop whose profile is out; the receipt claim page (`/c`) checks receipts against it |
| POST · GET | `/v1/terminal/journal` | api | app session | Yes | The device's kind 7714 journal; answers `missing` ranges and forks |
| GET | `/v1/payment-intents/{id}/receipt` | api | `payments:read` or the merchant's session | Yes | The signed receipt (kind 7711) and what changed the sale since (kind 7712) |
| GET | `/v1/payment-intents/{id}/journal` | api | `payments:read` | Yes | The devices' signed entries about a payment |
| POST | `/v1/webhook-endpoints` · `/{id}/replay` · `/{id}/rotate-secret` | api | `webhooks:write` | Key | Rotation keeps the old secret signing for an overlap |
| GET · DELETE | `/v1/webhook-endpoints` · `/{id}` | api | `webhooks:write` | Yes | List and read (never secrets); DELETE stops an endpoint for good, audited |
| GET | `/v1/crypto/markets` | api | `assets:read` | Yes | Best bid and ask across the exchanges |
| GET | `/v1/holdings` | api | `assets:read` | Yes | Crypto and foreign balances, valued in reais |
| POST | `/v1/conversions` | api | `assets:write` | Key | A 30-second quote |
| GET · POST | `/v1/conversions/{id}` · `/{id}/execute` | api | `assets:read` · `assets:write` | Yes | Execute is idempotent |
| POST | `/v1/crypto/withdrawals` | api | `payouts:write` | Key | Signed ([§1.7](#17-signed-requests)). Final once sent; screening and the travel rule first |
| GET | `/v1/crypto/withdrawals/{id}` | api | `assets:read` | Yes | What became of it |
| GET | `/v1/compliance/cases` · `/{id}` | api | `compliance:read` | Yes | Held deposits and travel-rule reviews |
| POST | `/v1/compliance/cases/{id}/decision` | api | `compliance:write` | Key | Release, block or close, with a note |
| GET | `/v1/compliance/screenings` | api | `compliance:read` | Yes | Every withdrawal address and deposit sender screened |
| GET | `/v1/travel-rule/messages` | api | `compliance:read` | Yes | Travel-rule messages sent and received, without payloads |
| GET | `/v1/travel-rule/messages/{id}` | api | `travel_rule:read` | Yes | With the IVMS101 payload (names and documents) |
| POST | `/v1/travel-rule/inbound` | api | the adapter's signature | Reference | Messages from other providers |
| GET | `/v1/international/accounts` | api | `assets:read` | Yes | Balances and details to receive from abroad |
| POST | `/v1/international/payouts` | api | `payouts:write` | Key | Signed ([§1.7](#17-signed-requests)). Given back in full when it fails or is returned |
| GET | `/v1/international/payouts/{id}` | api | `assets:read` | Yes | What became of it |
| GET | `/v1/investments/quotes/{ticker}` | api | `assets:read` | Yes | Shares, units and BDRs |
| GET · PUT | `/v1/investments/profile` | api | `assets:read` · `assets:write` | Yes | Suitability (CVM Resolution 30) |
| POST | `/v1/investments/orders` | api | `assets:write` | Key | Through the broker; D+2 |
| GET | `/v1/investments/positions` | api | `assets:read` | Yes | |
| POST | `/v1/sandbox/pix/payments/{id}` · `/v1/sandbox/pix/payments` · `/v1/sandbox/crypto/payments/{id}` · `/v1/sandbox/international/credits` | sandbox | `payments:write` | — | Sandbox only: the customer pays the Pix charge, or a static code; the crypto transfer arrives; a credit comes from abroad |
