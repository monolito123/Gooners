# Module 10: Integrating with goonersPAY

This module is for the developers who connect a partner's systems to the platform: a BaaS partner, a marketplace, an ERP, or the operator's own back office. It goes from an empty machine to a first Pix payment and its webhook, then sets out the rules every integration follows and the checklist to go live. The reference is [02](02-api-reference.md); the machine-readable contract is [`api/openapi.yaml`](../api/openapi.yaml), and [`api/goonerspay.postman_collection.json`](../api/goonerspay.postman_collection.json) has every operation ready to call.

---

## 1. Who calls what

| Client | Authenticates with | Calls |
|--------|--------------------|-------|
| A partner's server | An API key with scopes: `Authorization: Bearer sk_test_…` (sandbox) or `sk_live_…` ([02 §3.1](02-api-reference.md#31-post-oauth2token-partners)); and its own signature on what takes money out of a merchant ([§5](#5-signing-what-sends-money-out)) | Every partner route: merchants, payments, refunds, payouts, lists, summaries, webhooks, compliance |
| The merchant apps | A 15-minute session from a NIP-98 login, bound to a DPoP key in the phone's hardware ([02 §3.2](02-api-reference.md#32-post-v1authnostr-merchant-apps)) | Their own merchant only |
| Terminals | A certificate issued after attestation | Card-present authorizations |
| The partner's webhook receiver | Verifies the platform's signature ([§4](#4-webhooks)) | Receives events |

Keys never go into an app or a browser that someone else controls: a merchant's phone logs in with its own key, and the web console asks for the key each session and keeps it in memory only. What the console signs payouts with is made in the browser and cannot be read out of it.

---

## 2. A sandbox in five minutes

With Docker:

```bash
cd payments/platform
docker compose up --build                       # the API on http://localhost:8080, with every simulator
docker compose exec platform platform apikey -tenant 00000000-0000-4000-8000-000000000001 -name my-integration
```

`apikey` prints the key once (`sk_test_…`); `-scopes` narrows it (by default it holds every scope except the compliance officers' two). Without Docker, with PostgreSQL installed, `DATABASE_URL=postgres://… go run ./cmd/smoke -serve sandbox.json` starts the same stack and writes its URL, a key and a merchant to `sandbox.json`.

In Postman, import the collection and set two variables: `baseUrl` (`http://localhost:8080`) and `apiKey`. Every request already sends `Api-Version` and a fresh `Idempotency-Key`, and its body starts from the reference's example. The web console is at `http://localhost:8080/console/`.

---

## 3. A first Pix payment

```bash
export API=http://localhost:8080 KEY=sk_test_…
H=(-H "Authorization: Bearer $KEY" -H "Api-Version: 2026-10-01" -H "Content-Type: application/json")

# A merchant (the sandbox activates it at once; production starts it in KYB review).
curl -s "${H[@]}" -H "Idempotency-Key: $(uuidgen)" $API/v1/merchants -d '{
  "legal": {"document": {"type": "cnpj", "number": "12345678000195"}, "legal_name": "Cafe Aurora Ltda",
            "trade_name": "Café Aurora", "mcc": "5812", "address": {"city": "São Paulo"}}}'

# A charge of R$ 129,90 by Pix, then the QR code to show the customer (next_action.br_code).
curl -s "${H[@]}" -H "Idempotency-Key: $(uuidgen)" $API/v1/payment-intents -d '{"merchant_id": "mer_…", "amount": 12990, "channel": "pix"}'
curl -s "${H[@]}" -H "Idempotency-Key: $(uuidgen)" $API/v1/payment-intents/pi_…/confirm -d '{"payment_method_type": "pix"}'

# The sandbox pays it as a bank app would: the PSP's webhook captures it, and yours follows.
curl -s "${H[@]}" -X POST $API/v1/sandbox/pix/payments/pi_…

# What happened, as the merchant sees it.
curl -s "${H[@]}" "$API/v1/payment-intents?merchant_id=mer_…&status=captured"
curl -s "${H[@]}" $API/v1/merchants/mer_…/summary
```

Amounts are integers in centavos ([02 §1.6](02-api-reference.md#16-common-formats)). A card-present sale needs a terminal: `go run ./cmd/tapsim` emulates one against the sandbox ([platform README](../platform/README.md#quick-start)). Crypto charges are paid with `POST /v1/sandbox/crypto/payments/{id}`, and a credit from abroad arrives with `POST /v1/sandbox/international/credits`.

If you build your own phone app, the sandbox started with `cmd/smoke -serve` keeps a few versions stopped, to test against ([02 §3.3](02-api-reference.md#33-what-a-phone-runs-and-stopped-versions)): `GoonersPay-App: android/7` or `ios/7` has to update, and a phone with `sandbox-reader/0.7` takes no cards.

---

## 4. Webhooks

Register an endpoint with `POST /v1/webhook-endpoints` (`{"url": "https://…", "events": ["*"]}`). The answer carries the signing secret, `whsec_…`, once. (With `"signature_scheme": "v2a"` it carries a public key instead, `whpk_…`: see [below](#checking-a-v2a-signature).) `GET /v1/webhook-endpoints` lists them without secrets, and `DELETE /v1/webhook-endpoints/{id}` stops one for good. Deliveries follow Standard Webhooks ([02 §10](02-api-reference.md#10-webhooks)): verify every one before trusting it, on the raw body, before parsing it.

```js
// Verifies a goonersPAY webhook (Standard Webhooks, v1). secret is the endpoint's whsec_… value,
// headers the request's (lower-case names), body the raw body as received.
import { createHmac, timingSafeEqual } from 'node:crypto';

export function verifyWebhook(secret, headers, body, now = Math.floor(Date.now() / 1000)) {
  const id = headers['webhook-id'], ts = headers['webhook-timestamp'], sigs = headers['webhook-signature'];
  if (!id || !ts || !sigs) return false;
  if (Math.abs(now - Number(ts)) > 300) return false; // more than five minutes off: a replay
  const key = Buffer.from(secret.replace(/^whsec_/, ''), 'base64');
  const expected = createHmac('sha256', key).update(`${id}.${ts}.${body}`).digest();
  // While a secret rotates, a delivery carries one signature per secret: any valid one passes.
  return sigs.split(' ').some((s) => {
    const [version, value = ''] = s.split(',');
    const given = Buffer.from(value, 'base64');
    return version === 'v1' && given.length === expected.length && timingSafeEqual(given, expected);
  });
}
```

```python
# Verifies a goonersPAY webhook (Standard Webhooks, v1). body is the raw request body, bytes.
import base64, hashlib, hmac, time

def verify_webhook(secret, headers, body, now=None):
    msg_id, ts, sigs = headers.get("webhook-id"), headers.get("webhook-timestamp"), headers.get("webhook-signature")
    if not (msg_id and ts and sigs):
        return False
    if abs((now if now is not None else time.time()) - int(ts)) > 300:
        return False  # more than five minutes off: a replay
    key = base64.b64decode(secret[len("whsec_"):] if secret.startswith("whsec_") else secret)
    expected = hmac.new(key, msg_id.encode() + b"." + ts.encode() + b"." + body, hashlib.sha256).digest()
    for s in sigs.split(" "):
        version, _, value = s.partition(",")
        if version == "v1" and hmac.compare_digest(base64.b64decode(value or ""), expected):
            return True
    return False
```

Both are run by `npm run check` against the signed test vector of [02 §10.1](02-api-reference.md#101-delivery-format), with a tampered body, a stale timestamp and a rotation header. Then:

- **Answer fast.** Return `2xx` within 10 seconds and do the work afterwards; anything else is retried after 5 s, 30 s, 2 min, 10 min, 1 h and then every 3 h, for 72 hours. Your events are sent one after another, so a server that takes a second for each gets one a second.
- **Deduplicate** on `webhook-id`: delivery is at least once.
- **Recover** what you missed with `POST /v1/webhook-endpoints/{id}/replay` (up to 30 days), or read the lists ([§6](#6-the-rules-every-integration-follows)). After replacing an endpoint with a new one, replay to the new one: it gets what the old one was sent.
- **Rotate** the secret with `POST /v1/webhook-endpoints/{id}/rotate-secret`: both secrets sign during the overlap, so you can deploy the new one at your own pace.

### Checking a v2a signature

An endpoint created with `"signature_scheme": "v2a"` needs no secret: the platform signs with a private key that never leaves it, and you check with the public one. `GET /v1/webhook-endpoints/{id}` shows it again at any time.

```js
// Verifies a goonersPAY webhook signed with v2a. endpointId is your endpoint's we_… ID and publicKeys its
// whpk_… values: one, or two while the key rotates. Both come from your configuration, never from the request.
import { createHash, createPublicKey, verify } from 'node:crypto';

export function verifySignedWebhook(endpointId, publicKeys, headers, body, now = Math.floor(Date.now() / 1000)) {
  const id = headers['webhook-id'], ts = headers['webhook-timestamp'], sigs = headers['webhook-signature'];
  if (!id || !ts || !sigs) return false;
  if (Math.abs(now - Number(ts)) > 300) return false; // more than five minutes off: a replay
  const hash = createHash('sha256').update(`${endpointId}.${id}.${ts}.${body}`).digest();
  const keys = publicKeys.map((k) => createPublicKey({
    format: 'jwk', key: { kty: 'OKP', crv: 'Ed25519', x: Buffer.from(k.replace(/^whpk_/, ''), 'base64').toString('base64url') },
  }));
  return sigs.split(' ').some((s) => {
    const [version, value = ''] = s.split(',');
    return version === 'v2a' && keys.some((k) => verify(null, hash, k, Buffer.from(value, 'base64')));
  });
}
```

`npm run check` runs this one against its own vector. The standard's libraries for other languages (`standardwebhooks` in npm and PyPI) check both schemes too.

---

## 5. Signing what sends money out

Payouts, standing payouts, crypto withdrawals, payments abroad, transfers and enrollment codes need your server's signature beside the API key: in production always, in the sandbox once you have a signing key ([02 §1.7](02-api-reference.md#17-signed-requests)). An API key that leaks then moves no money.

Make the pair as the reference shows, send operations the public half, and have them hear its ID from you on the phone. Your own sandbox takes it from standard input:

```bash
docker compose exec -T platform platform signing-key -tenant 00000000-0000-4000-8000-000000000001 \
  -name my-server -key - -reason "my own sandbox" -actor me@example.com < signing.pub.pem
```

Then send these three headers with each of those requests:

```js
// The headers that sign a request which sends money out (RFC 9421). privateKey is your server's key
// (PEM, Ed25519 or ECDSA P-256), body the exact text you send, now the time in seconds.
import { createHash, createPrivateKey, createPublicKey, sign } from 'node:crypto';

export function signatureHeaders(privateKey, { method, url, body, idempotencyKey }, now = Math.floor(Date.now() / 1000)) {
  const key = createPrivateKey(privateKey);
  const spki = createPublicKey(key).export({ type: 'spki', format: 'der' });
  const id = 'sig_' + createHash('sha256').update(spki).digest('hex').slice(0, 32);
  const { host, pathname } = new URL(url);
  const digest = `sha-256=:${createHash('sha256').update(body).digest('base64')}:`;
  const params = `("@method" "@authority" "@path" "content-digest" "idempotency-key");created=${now};keyid="${id}"`;
  const base = Buffer.from([
    `"@method": ${method}`, `"@authority": ${host}`, `"@path": ${pathname}`,
    `"content-digest": ${digest}`, `"idempotency-key": ${idempotencyKey}`, `"@signature-params": ${params}`,
  ].join('\n'));
  const value = key.asymmetricKeyType === 'ed25519' ? sign(null, base, key) : sign('sha256', base, { key, dsaEncoding: 'ieee-p1363' });
  return { 'Content-Digest': digest, 'Signature-Input': `sig1=${params}`, Signature: `sig1=:${value.toString('base64')}:` };
}
```

`npm run check` runs this code and compares it with the reference's example. A server in Go imports `github.com/monolito123/Gooners/payments/platform/pkg/httpsig` and calls `httpsig.Sign(request, body, key, time.Now())`, where the key is a `crypto.Signer`, so it can live in an HSM. Any library for RFC 9421 does as well: cover the five parts that `Accept-Signature` names.

When the platform answers `403 signature_required`:

| `detail` says | Look at |
|---------------|---------|
| `the request is not signed` | The three headers did not arrive. A proxy of yours may drop them |
| `no active signing key has the ID` | The key was not registered, was revoked, or belongs to another environment: `GET /v1/signing-keys` |
| `more than 5m0s from this server's clock` | Your server's clock, or a request that waited in a queue: sign when you send |
| `the sha-256 is not the one of the body received` | You signed one serialization of the JSON and sent another: serialize once, sign and send that text |
| `does not verify` | Compare `signature_base` in the answer with the text you signed. Often it is the address: sign the one you call, not your proxy's |

Sign every retry anew, with the same `Idempotency-Key`. The Postman collection does not sign: try these requests there while your sandbox has no signing key.

---

## 6. The rules every integration follows

| Rule | What to do |
|------|-----------|
| Idempotency | Send an `Idempotency-Key` (a UUID) on every `POST` and keep it with your record until you have the answer: a retry with the same key and body returns the first answer with `Idempotent-Replayed: true`, never a second charge ([02 §1.4](02-api-reference.md#14-idempotency)) |
| Errors | Problem Details with a stable `code` and the `request_id` ([02 §1.5](02-api-reference.md#15-errors)). Retry `409 idempotency_in_progress`, `429` and `503` after `Retry-After`, with exponential backoff and the same idempotency key; do not retry other `4xx`: the request needs fixing |
| Lists | `?limit=` (up to 100) and `?starting_after=` the last `next_cursor`, newest first ([02 §8.7](02-api-reference.md#87-lists)) |
| Versions | Send `Api-Version: 2026-10-01`; each response names the version that answered it ([02 §1.3](02-api-reference.md#13-versioning)) |
| Rate limits | Read `RateLimit` (what is left) and slow down before a `429` ([02 §1.6](02-api-reference.md#16-common-formats)) |
| Payments you did not create | A Pix to a shop's static code, on its counter or on a phone without a connection, becomes a payment by itself ([02 §4.4](02-api-reference.md#44-pix)). When `payment_intent.captured` names one you do not know, read it and add it |
| Money and time | Centavos as integers; times in RFC 3339 UTC; the summaries' days are Brasília days |
| Scopes | Give each integration the scopes it uses: a reporting job needs `payments:read`, `accounts:read` and `settlements:read`, never `payouts:write` |
| Support | Quote the `Request-Id` of the call in question |

Reconcile every day: `GET /v1/settlements` gives each merchant's signed daily statement, which the console and the apps check against the public transparency root ([03 §6](03-nostr-layer.md#6-verifiable-settlement-transparency-log)), and `GET /v1/accounts/{id}/entries` the ledger postings behind the balance.

---

## 7. How the contract stays true

The OpenAPI file is the contract, and CI holds the platform to it on every change:

- **Every route the platform serves is in the contract, and every operation the contract offers is served** (`npm run check`). Operations that are designed but not built yet are marked `x-goonerspay-availability: planned` and answer nothing: stored cards (`/v1/payment-methods`) and sub-ledger accounts (`/v1/accounts`).
- **Every response of the end-to-end suite is validated against its schema**, and every request the platform accepted against its request schema; every operation offered must be exercised (`check-responses.mjs --strict`, in the platform workflow). A success status the contract does not list fails the build.
- **The reference's examples validate against the contract**, and the summaries' figures add up as the platform computes them.
- **The Postman collection is generated** from the contract (`npm run postman`), and the check fails when it is stale.

---

## 8. Going live

The partner's side:

1. A live key (`platform apikey -live`, issued by the operator) with the narrowest scopes, kept in a secret manager. Keys expire after a year by default: issue the next one before (`goonerspay_api_keys_expiring_14d` warns the operator).
2. Webhook endpoints on public `https` (production refuses others), the secret in a secret manager, the verifier above.
3. Idempotency keys stored with every write, retries with backoff, `Request-Id` in your logs.
4. A signing key registered by operations, its private half in a secret manager or HSM ([§5](#5-signing-what-sends-money-out)). Production takes no payout, standing payout, withdrawal, payment abroad, transfer or enrollment code without it.
5. A daily reconciliation against settlements and entries.

The platform's side is the operator's: `platform integrations` lists every external API the platform talks to and how ready each is, and `-strict` exits non-zero until everything production needs is live. Production refuses to start without them anyway ([§9](#9-the-providers-behind-the-platform)).

---

## 9. The providers behind the platform

Every external dependency sits behind an interface with a simulator for the sandbox and an adapter for the real provider. [`integration/integration-points.md`](../integration/integration-points.md) lists each one with the exact place it plugs into the code, what exists and what remains to build. `platform integrations` reports each from the environment alone, and production refuses to start without the ones it marks required:

```
   INTEGRATION                              STATE      PRODUCTION  DETAIL
○  Public API (HTTPS)                       off        required    PUBLIC_API_URL is not an https address (the sandbox's plain HTTP)
○  Pix PSP (API Pix)                        off        required    PIX_BASE_URL not set
◐  KEK (KMS)                                simulated  required    a software KEK in memory (VAULT_KEK_HEX)
◐  Signer (receipts and transparency keys)  simulated  required    keys in the platform's memory (RECEIPTS_SECRET_HEX, TRANSPARENCY_SECRET_HEX)
◐  Crypto exchanges                         simulated              the sandbox exchange
○  Nostr relays                             off        required    nothing is published: the receipt QR leads nowhere
○  Receipt claim page                       off        required    RECEIPT_CLAIM_BASE is the placeholder https://r.goonerspay.example/c: host the page and set it
```

(An excerpt: ● live, ◐ simulated, ◑ partly configured, ○ off.) `-json` prints the same for tooling.

| Integration | Real provider | Settings | Production |
|-------------|---------------|----------|------------|
| Scheme host | The sponsor acquirer, then Visa and Mastercard ([integration](../integration/README.md)) | `ROUTES_FILE` (TLS, verified dialect files) | Required |
| Pix PSP | Any bank with the Banco Central's API Pix ([integration/pix.md](../integration/pix.md)) | `PIX_BASE_URL`, `PIX_CLIENT_ID/SECRET`, `PIX_KEY`, `PIX_TLS_*`, `PIX_WEBHOOK_*` | Required |
| Pix payouts | The bank's transfer API, through the generic contract (it reuses the API Pix connection's token and mutual TLS) | `PAYOUT_BASE_URL` | Required |
| Receivables registrar | CERC, Núclea, B3 or TAG, through the generic contract | `REGISTRAR_URL`, `PLATFORM_DOCUMENT` | Required |
| Device attestation | Apple App Attest, Android key attestation | `APPATTEST_*`, `ANDROID_ATTESTATION_*` | Required |
| Key custody | A KMS key for the vault, beside which the platform makes one for each partner; a payment HSM for readers' keys; and the signer service ([integration/hsm.md](../integration/hsm.md)); adapters built | `KEK_PROVIDER`, `KEK_KEY_ID`, `CARDDATA_HSM_KEY_ARN`, `CARDDATA_PIN_KEY_ARN`, `SIGNER_URL` | Required |
| Crypto exchanges | Binance, Kraken, Coinbase (adapters built) | `EXCHANGES`, each exchange's keys, `CRYPTO_AUTHORIZATION` | With crypto |
| Sanctions screening | OFAC's `SDN.CSV` (names and addresses), address lists, and optionally a screening provider for addresses | `SANCTIONS_LISTS` (with the SDN file in production), `SCREENING_URL` | With crypto |
| Deposit sender lookups | Esplora, Ethereum and Polygon JSON-RPC, a Tron node, or a provider | `*_ESPLORA_URL`, `*_RPC_URL`, `TRON_API_URL`, `SENDER_LOOKUP_URL` | With crypto |
| Travel rule | A travel-rule network, through the generic contract | `TRAVEL_RULE_URL`, `TRAVEL_RULE_INBOUND_SECRET`, `PLATFORM_LEI` | With crypto |
| DeCripto | Not an API: the platform writes the file, and operations transmits it at the Receita Federal's Coleta Nacional with the e-CNPJ | `PLATFORM_DOCUMENT`, `REPORTING_NAME`, `REPORTING_URL` (record 0000) | With crypto |
| FX provider | Wise Platform (adapter built) | `FX_PROVIDER`, `WISE_*`, `FX_AUTHORIZATION` | With accounts abroad |
| Broker and market data | A B3 broker through the generic contract; brapi.dev quotes | `BROKER_*`, `BRAPI_TOKEN` | With B3 |
| Nostr relays | At least two relays with NIP-42 reads of gift wraps (operated or contracted) | `RELAYS`, `RELAYS_PUBLIC` | Required: every sale's receipt QR |
| Transparency mirrors | Public relays that somebody else runs: at least two, for the daily root and the audit trail's hourly head ([03 §6.6](03-nostr-layer.md#66-anchoring)) | `TRANSPARENCY_MIRRORS` | Optional |
| Receipt claim page | Served by the platform at `/c`, with the NIP-05 file ([03 §3.2](03-nostr-layer.md#32-claim-by-qr)); it needs a public address | `RECEIPT_CLAIM_BASE` | Required |
| Payment links | The page where a customer pays one, served by the platform at `/l` ([02 §4.8](02-api-reference.md#48-payment-links)); it needs a public address and Pix | `PAYMENT_LINK_BASE` | Optional |

What each needs in contracts, certification and keys is in [`integration/README.md`](../integration/README.md); the regulatory side of crypto, câmbio and B3 in [09](09-digital-assets-international-b3.md).
