# Module 3: Decentralized Infrastructure and the Nostr Protocol

Nostr (*Notes and Other Stuff Transmitted by Relays*) is a simple protocol: clients sign JSON events with secp256k1 Schnorr keys (BIP-340) and publish them to relays, which store and forward them without being trusted. The platform uses it as a **trust plane**: a signed, portable, multi-relay channel for everything that happens *around* a payment.

Every event example in this module is real. They are produced by `payments/tools/gen-nostr-examples.mjs` from public test keys and verified by `npm run check` ([§11](#11-verification)).

---

## 1. What Nostr is and is not for

| Use it for | Why it fits | Never use it for | Why not |
|------------|-------------|------------------|---------|
| Receipts the customer owns | A signed event verifies anywhere, offline, without the platform | Card authorization | Synchronous, online, issuer-bound; must go over VisaNet/Banknet ([01](01-acquiring-engine.md)) |
| Settlement statements and the transparency log | Signatures plus Merkle roots make statements tamper-evident and publicly anchored | The ledger of record | Relays may drop data. The ledger is strongly consistent and authoritative ([04 §3](04-serverless-backend.md#3-ledger)) |
| Device-signed terminal journals | A hash chain signed on the device survives offline periods and proves ordering | Clear PII or card data | Relays are untrusted hosts. Everything sensitive is NIP-44 encrypted and gift-wrapped, and PAN never appears even encrypted |
| Merchant notifications and device-to-device messages | No public HTTPS endpoint or push vendor needed. Any Nostr app shows a merchant's notifications | Anything needing guaranteed delivery deadlines | Delivery is best-effort. Webhooks and in-app sync stay the guaranteed channel |
| Passwordless, phishing-resistant login (NIP-98, NIP-46) | Signature over the exact URL, method and body | The legal identity of the merchant | That is the KYB record, which the platform must be able to freeze and rebind ([§4.4](#44-recovery-compromise-and-rebinding)) |

The platform treats every relay the way the SMA messenger does ([`messenger/docs/00-overview.md`](../../messenger/docs/00-overview.md) §2): an adversary that can read, drop, reorder, replay and forge anything it carries. Signatures defeat forgery. Encryption and gift wrapping defeat reading. Multiple relays plus the ledger defeat dropping. Event IDs plus sequence numbers defeat replay and reordering.

---

## 2. Event kinds

### 2.1 Registry

| Kind | Class (NIP-01) | Name | Signed by | Visibility | Delivered to |
|------|----------------|------|-----------|-----------|--------------|
| **7710** | regular | Payment request: a link that is paid once ([§4.5](#45-a-shops-public-name-links-and-profile)) | Authorized merchant device | Who has the link's address | On no relay; at the link's address |
| **7711** | regular | Payment receipt | Platform receipts key | Gift-wrapped (kind 1059) | One-time claim key; merchant root key; customer npub if known |
| **7712** | regular | Payment adjustment: money of a sale that went back to its customer, or came back from them | Platform receipts key | Gift-wrapped | Same as the receipt it references |
| **7713** | regular | Daily settlement statement | Platform receipts key | Gift-wrapped | Merchant root key and each device |
| **7714** | regular | Terminal journal entry (hash-chained) | Merchant device | Gift-wrapped | Platform inbox key and merchant root key |
| **7715** | regular | Settlement transparency root | Platform transparency key | **Public** | Platform relays + the public relays in `TRANSPARENCY_MIRRORS`, at least two |
| **7716** | regular | Hourly head of the operations audit trail ([§6.3a](#63a-the-operations-audit-trail)) | Platform transparency key | **Public** | The same as 7715 |
| **17710** | replaceable | Device authorization list | Merchant **root** key | Public | Platform relays |
| **17711** | replaceable | Merchant payment profile ([§4.5](#45-a-shops-public-name-links-and-profile)) | Merchant root key | Public | Platform relays |
| **27710** | ephemeral | A card sale on another phone of the shop, and how it goes there ([§4.6](#46-a-card-sale-on-another-phone-of-the-shop)) | A merchant device's message key | Gift-wrapped as kind **21059** | The message key of another device of the same merchant |
| **27711** | ephemeral | Reconciliation request | Merchant device | Gift-wrapped as 21059 | Platform inbox key |
| **27712** | ephemeral | Reconciliation response | Platform inbox key | Gift-wrapped as 21059 | Requesting device |
| **37710** | addressable (`d` tag) | Payment link ([§4.5](#45-a-shops-public-name-links-and-profile)) | Authorized merchant device | Public | Platform relays |

**Collision check.** On 2026-10-29 the NIPs repository's kind table had no entries at 7710–7715, 17710–17711, 27710–27712 or 37710. 7716 was added later: on 2026-12-22 neither [D-Central's list](https://d-central.tech/nostr-event-kinds-reference/) nor the [`nostr` crate](https://docs.rs/crate/nostr/latest/source/src/event/kind.rs) (0.44.3) had it. The nearest neighbours are NIP-60 (7374–7376) and NIP-CC (7516–7517, 37516–37517). These kinds are **provisional**. The plan is to propose them as a NIP after six months in production (assumption A6 in [00](00-executive-summary.md#10-assumptions-and-open-questions)), and to re-check the table before each release.

**Standard NIPs used**: NIP-01 (events), NIP-05 (`cafe-aurora@api.goonerspay.example`), NIP-17 (private messages), NIP-19 (bech32), NIP-24 (profiles that say they are a bot), NIP-40 (expiration), NIP-42 (relay auth), NIP-44 v2 (encryption), NIP-46 (remote signing), NIP-49 (encrypted key export), NIP-59 (gift wrap), NIP-65 (relay lists), NIP-77 (negentropy sync) and NIP-98 (HTTP auth). **Avoided**: NIP-04 (deprecated), NIP-26 delegation (marked unrecommended), NIP-03 (marked unrecommended; §6.5 uses RFC 3161 and OpenTimestamps directly).

### 2.2 Conventions

1. **`content` is canonical JSON** (sorted keys, no whitespace, integers only), so any implementation reproduces the bytes. Every payload has `"v": 1`.
2. **Money is an object**: `{ "value": 12990, "currency": "BRL", "exponent": 2 }`.
3. **Public events carry no personal data in tags or content**, beyond what the merchant publishes about itself (trade name, CNPJ, city). CNPJ data is public in Brazil. CPF data never appears.
4. **The `merchant` tag** names the merchant's root pubkey on every merchant-scoped event, so a client can resolve the device authorization list (§4.2). A merchant that has no root key yet has no such tag.
5. **Schemas**: one JSON Schema per kind in [`nostr/schemas/`](../nostr/schemas). For kinds with JSON content, the parsed content is checked against `$defs/content`. The receipt schema explicitly rejects any `pan`, `number` or `track2` field.

### 2.3 Why inner events are signed

NIP-59 normally wraps an unsigned "rumor", so that the sender can deny authorship. Receipts, statements and journals need the opposite: **non-repudiation**. The platform must not be able to deny a receipt it issued, and a device must not be able to deny a journal entry. So the innermost event is a fully signed event. The seal and the wrap still hide the author, recipient, kind and timing from relays. Standard NIP-59 clients unwrap it unchanged and simply see an extra `sig` field.

```mermaid
flowchart LR
  I["Inner event<br/>kind 7711, signed by the receipts key"] -->|"NIP-44 to recipient<br/>(author's key)"| S["Seal<br/>kind 13, signed by the receipts key<br/>tags: none"]
  S -->|"NIP-44 to recipient<br/>(one-time key)"| W["Gift wrap<br/>kind 1059, signed by a one-time key<br/>tags: p = recipient"]
  W --> R(["Relays see only:<br/>kind 1059, random pubkey, recipient p-tag"])
```

---

## 3. Receipts

### 3.1 Flow

```mermaid
sequenceDiagram
  autonumber
  participant T as Terminal app
  participant SW as Auth switch
  participant BUS as Event stream
  participant RS as Receipt signer (Nitro Enclave)
  participant RL as Platform relays (×3)
  participant C as Customer phone

  T->>SW: Card-present authorization (01 §3.1)
  SW-->>T: Approved
  SW->>BUS: payment.authorized (outbox)
  BUS->>RS: Build receipt 7711 (canonical JSON)
  RS->>RS: Sign with the receipts key (never leaves the enclave)<br/>derive one-time claim key k
  RS->>RL: Gift wrap → claim key (kind 1059)
  RS->>RL: Gift wrap → merchant root key
  RS-->>T: receipt event id + claim URL (k in the fragment)
  T->>C: Show QR: https://r.goonerspay.example/c#k=…
  C->>RL: NIP-42 AUTH as claim key, REQ {kinds:[1059], #p:[P_k]}
  RL-->>C: Gift wrap
  C->>C: Unwrap, verify seal and inner signatures,<br/>check the signer against goonerspay.example NIP-05
  opt Customer has a Nostr identity
    C->>RL: Re-wrap the receipt to their own npub (kept in their inbox)
  end
```

### 3.2 Claim by QR

The customer does not need an app, an account, a phone number or an e-mail address:

1. For each receipt the enclave derives a **one-time claim key** `k` (32 random bytes) and wraps the receipt to `P_k = k·G`.
2. The terminal shows `https://r.goonerspay.example/c#k=<hex>`. The secret is in the **URL fragment**, which browsers never send to the server.
3. The page is static. It runs the relay query and decryption in the browser, verifies both signatures, and renders the receipt. It offers "save to my Nostr inbox", "download PDF" and "share".
4. Once the page has opened the receipt, it tells the platform so, in a request signed with `k`. The platform notes the first time: evidence in "not recognized" disputes ([01 §7.2](01-acquiring-engine.md#72-automated-evidence)). The page says that it does this.
5. Unclaimed claim wraps expire from relays after 90 days (NIP-40 `expiration` on the wrap). The merchant's copy and the archive keep the receipt.

**As built.** The platform serves the claim page at `/c`, so `RECEIPT_CLAIM_BASE` is `https://<host>/c` for a host routed to it.

- **Discovery.** The page reads `/.well-known/nostr.json` (NIP-05) on the same host. It names the receipts key (`receipts@<host>`) and the relays (`RELAYS_PUBLIC`, by default `RELAYS`).
- **Opening the receipt.** It answers the relay's NIP-42 challenge with the claim key, then opens the wrap and the seal with NIP-44 v2. It checks the wrap's, the seal's and the receipt's signatures, and that the receipts key signed them.
- **Showing it.** It shows the receipt in Portuguese, with "imprimir ou salvar em PDF" and the signed receipt as a download. Whatever changed the sale since ([§3.5](#35-what-changes-a-sale-kind-7712)) is listed under the amount, with what the customer paid in the end. The page goes on listening while it is open, so a refund given at the counter appears on it within seconds.
- **Noting that it was opened.** The page sends `POST /c/opened` with `{"receipt": "<event ID>"}` and a NIP-98 event signed by the claim key, whose public half the platform knows. Only the link's holder can sign it, and only somebody who opened the receipt knows its ID. The platform keeps the time and that signed event, once; it answers `204` whether or not they match, so nobody can ask which receipts exist. A proxy in front of the page must forward this path too.
- **Security.** Its policy allows scripts and connections only to its own origin and the named relays. The key never leaves the fragment.
- **Tests.**
  - Its crypto (`static/claim/nostr.js`) is held to the example below and to nostr-tools by `npm run check`.
  - `TestReceiptClaim` and the smoke test claim a real sale's receipt through a relay.
- **Sandbox relay.** `relaysim` (`internal/relay`) is a relay with these rules: anyone publishes, gift wraps are read only by their authenticated recipient, and claims are logged. Of a replaceable event it keeps the newest version only (NIP-01), as strfry does, and answers an older one `replaced:`.

### 3.3 Example receipt (kind 7711, inner event)

```json
{
  "id": "18c003bb828009aa68df274084fb0bcca8de200d8b6c3908fa4bf2aeed447bd8",
  "pubkey": "efdc9ee499d020d1fd772e619bf637377a9384624aaf4830e3b2740f84ff15f6",
  "created_at": 1793295730,
  "kind": 7711,
  "tags": [
    ["merchant", "f8a0ec16b67563d55336c381b5703960ef8b379c1e1a6ad2824efd26f1cfbfb0"],
    ["e", "a14d60ce8cf49c2c466a55a184869f29ef6954e6383144abe702bbec4c74e02b", "wss://relay.goonerspay.example", "journal"]
  ],
  "content": "{\"amount\":{\"currency\":\"BRL\",\"exponent\":2,\"value\":12990},\"authorization\":{\"approved_at\":\"2026-10-29T17:42:10Z\",\"code\":\"B7K2Q9\",\"rrn\":\"630217004211\",\"stan\":\"004211\",\"terminal_id\":\"TP000418\"},\"fiscal_note\":\"Comprovante de pagamento. Não é documento fiscal.\",\"installments\":{\"count\":1,\"type\":\"none\"},\"merchant\":{\"address\":\"Rua Augusta 1500, São Paulo - SP\",\"cnpj\":\"12.345.678/0001-95\",\"id\":\"mer_01JB8Z2K5D6F7G8H9J0K1M2N3P\",\"name\":\"Café Aurora\",\"nip05\":\"cafe-aurora@api.goonerspay.example\"},\"method\":{\"aid\":\"A0000000031010\",\"application_label\":\"VISA CREDITO\",\"brand\":\"visa\",\"cvm\":\"no_cvm\",\"entry_mode\":\"contactless\",\"funding\":\"credit\",\"last4\":\"0119\",\"type\":\"card\"},\"payment_intent_id\":\"pi_01JBK3Z9Y8X7W6V5T4S3R2Q1P0\",\"receipt_id\":\"rcpt_01JBK3Z9Y8X7W6V5T4S3R2Q1P0\",\"settlement_date\":\"2026-10-29\",\"v\":1}",
  "sig": "e96abe46fcd9e57b6542aed7a15a32880a2aaefe5971d68200771d66fe70069593701889a6ae0430d7b02b1bd0f1671bff44e80da9fa93f9c000e5d3349b454f"
}
```

The second tag links the receipt to the **device-signed journal entry** for the same tap ([§7](#7-terminal-journal-and-offline-first-logging)). Two independent parties, the platform and the merchant's device, have signed the same event.

The sealed and wrapped forms are in [`nostr/examples/1059-receipt-giftwrap.json`](../nostr/examples/1059-receipt-giftwrap.json), together with the claim URL for the test claim key.

**Verifying a receipt** (any client, offline once fetched):

1. Unwrap the 1059 with the claim key and check the wrap's signature. Decrypt the seal and check that its signature is by `pubkey` P.
2. Decrypt the inner event. Check that its `pubkey` equals the seal's (anti-impersonation), and check its `id` and `sig`.
3. Check that P is the platform receipts key published at `https://goonerspay.example/.well-known/nostr.json?name=receipts`, cached and pinned in the merchant app.
4. Validate the content against [`kind-7711.receipt.schema.json`](../nostr/schemas/kind-7711.receipt.schema.json).
5. Optionally, fetch the inclusion proof ([§6.5](#65-verification)) once the day's statement is published.

### 3.4 Data minimization

A receipt carries what an EMV receipt must show (merchant, amount, date, last four digits, application label, AID, authorization code, terminal ID). It never carries the PAN, the track data, the cardholder name or the customer's CPF, unless the customer asks for a CPF on the receipt for tax purposes, in which case the CPF goes only in the copy wrapped to the customer's own key. These rules come from LGPD data minimization and PCI DSS v4.0.1 requirement 3.4 (PAN display masking).

The receipt is a **payment voucher** (*comprovante de pagamento*), not a fiscal document. The merchant's NFC-e (consumer electronic invoice) remains the merchant's obligation. When the merchant's ERP issues it, its access key can be attached in a later 7712 adjustment of type `fiscal_link` (reserved: not in the schema yet).

### 3.5 What changes a sale (kind 7712)

A receipt never changes: it says what happened at the counter. When money of the sale goes back later, or comes back, the receipts key signs a kind 7712 that names the receipt:

| `type` | What happened |
|--------|---------------|
| `refund` | The merchant refunded all of it or a part. `refund_id` is the refund's |
| `reversal` | The sale was canceled on its day |
| `med_return` | The payer's bank took a Pix back under the MED |
| `chargeback` | The cardholder disputed the sale, and the money went back to the issuer |
| `chargeback_reversed` | The merchant won the dispute, and the money came back |

```json
{
  "id": "df1a0389ba9a3832fd8e80b8afe5f13b91842f53a3dfce2e43d248213fc04e6f",
  "pubkey": "efdc9ee499d020d1fd772e619bf637377a9384624aaf4830e3b2740f84ff15f6",
  "created_at": 1793302930,
  "kind": 7712,
  "tags": [
    ["merchant", "f8a0ec16b67563d55336c381b5703960ef8b379c1e1a6ad2824efd26f1cfbfb0"],
    ["e", "f7f891e21ba91ff57a5c2aced701474df8c770dfec66c21830721480318fc772", "wss://relay.goonerspay.example", "receipt"]
  ],
  "content": "{\"adjustment_id\":\"adj_01JBMQ0A9S8D7F6G5H4J3K2M1P\",\"amount\":{\"currency\":\"BRL\",\"exponent\":2,\"value\":10000},\"payment_intent_id\":\"pi_01JBK8V6B5N4M3Q2W1E0R9T8Y7\",\"processed_at\":\"2026-10-29T19:42:10Z\",\"reason\":\"requested_by_customer\",\"refund_id\":\"re_01JBMQ0A9S8D7F6G5H4J3K2M1N\",\"type\":\"refund\",\"v\":1}",
  "sig": "bcbd6581b3e7eb84c9fc4851929de94520f9a7aa578ea19290bb176130daf3569f9c8ae1fb130f70f2245d554de877431a9bab19428804eda7652acdd4a66d1c"
}
```

- **It goes to everyone who got the receipt**: the claim key (until the receipt's own copy expires), the merchant's root key, and the customer's own key when the sale named one. The customer opens the same QR code and sees both.
- **It is signed within seconds** of the money moving, and only once the sale's receipt is signed, so the note always has a receipt to name. `processed_at` is when the money moved.
- **The same list is on the merchant's daily statement** ([§6.2](#62-formulas)), under the same five types.
- **`reason` is what the merchant gave.** One is left out: a refund for `fraudulent` says nothing about it, because the customer reads the note too.
- `GET /v1/payment-intents/{id}/receipt` returns the signed receipt and its adjustments to the partner and to the merchant's phones.

---

## 4. Merchant identity and authentication

### 4.1 Key hierarchy

```mermaid
flowchart TD
  KYB["KYB record (legal anchor)<br/>CNPJ, representatives, liveness"] -->|"binds"| RK
  RK["Root key (secp256k1)<br/>written down by the owner (nsec, NIP-19)<br/>kept offline, used rarely"] -->|"signs kind 17710"| DAL["Device authorization list"]
  DAL --> D1["Device key: Android terminal<br/>random, wrapped by a StrongBox AES key<br/>unlocked by biometrics"]
  DAL --> D2["Device key: iPad<br/>random, wrapped by a Secure Enclave P-256 key (ECIES)<br/>unlocked by Face ID"]
  DAL --> D3["Web dashboard<br/>no key: NIP-46 remote signing via the phone"]
  D1 -->|"signs"| E1["NIP-98 logins, 7710 requests, 7714 journals, 37710 links"]
  D2 -->|"signs"| E1
  D2 -->|"vouches for 24 h"| MK["Message key<br/>in memory only, new with each start of the app"]
  D1 -->|"vouches for 24 h"| MK
  MK -->|"signs"| E2["27710 between the shop's phones (§4.6)"]
  RK -->|"signs"| PROF["17711 profile"]
```

**The owner's copy.** The phone that creates the root key shows it once as an `nsec` for the owner to write down, and goes on only after that. Typed on a new phone, it brings the merchant's phones back under the owner's control (§4.4).

**A copy with a password.** On the same screen, or later in *Ajustes*, the owner can also have a copy that only a password opens (`ncryptsec1…`, [NIP-49](https://nips.nostr.com/49)): a code to keep in an e-mail or a cloud drive, or a page to print with its QR code. A new phone takes it typed, pasted or read with the camera, and asks for the password.

- **Whoever finds the copy can guess for as long as they like**, so the app refuses a password that is easy to guess, and each guess costs 64 MiB of memory (scrypt with N = 2¹⁶).
- **It always asks for the finger or the face first.** Whoever chooses the password could use the copy, and an owner's phone lying unlocked on the counter must not be enough.
- **The phone makes it by itself.** Nothing of it reaches the platform, and nobody can recover the password. The paper stays the way back for an owner who forgot it.
- Copies made in other Nostr apps work too, up to N = 2¹⁸. After the root key was replaced (§4.4), an old copy opens a key that authorizes nothing.

**Why device keys are wrapped rather than hardware-resident.** StrongBox and the Secure Enclave support NIST P-256, not secp256k1. A phone cannot hold a Nostr key in hardware directly. Each device therefore generates a random secp256k1 key, encrypts it under a hardware-resident key that requires user presence, and decrypts it into memory only for the moment of signing. An attacker with the app's storage gets ciphertext. An attacker with code execution on an unlocked phone can sign while the device is unlocked, which is the same limit as every software key and is why the platform also attests the device ([05 §2.4](05-mobile.md#24-attestation-and-device-integrity)).

**Why not a custodial key on the server.** That would recreate the password database the brief wants to remove. The platform holds only public keys.

### 4.2 Device authorization

The merchant root key publishes a replaceable kind 17710 event listing the devices it authorizes:

```json
{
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
```

Rules:

1. **The newest `created_at` wins** (NIP-01 replaceable semantics). The platform rejects a 17710 whose `created_at` is older than the one it holds, and rejects one more than 10 minutes in the future.
2. **The server-side binding is authoritative for API access.** `POST /v1/merchants/{id}/devices` ([02 §8.3](02-api-reference.md#83-post-v1merchantsiddevices)) stores the device record with its attestation. Revoking a device takes effect in the platform immediately. The new 17710 then tells everyone else.
3. **Adding a device needs the root key; stopping one does not.** A stolen cashier's phone cannot enrol a second one, and nobody has to find the owner before they stop it ([02 §8.10](02-api-reference.md#810-stopping-a-phone)). The partner and operations can, and so can any other phone of the merchant's with somebody at it (step-up, §4.3). The platform acts at once: the phone's sessions end, its terminal is revoked, and enrollment codes it made are void.

   Stopped from another phone, the merchant's money waits for the root key: until it signs a list without the phone, or brings the phone back, and for 24 hours at most (`ROOT_REBIND_HOLD`). Otherwise whoever can open one phone could stop all the others and empty the account. Sales go on, and the partner and the merchant are told at once. This takes the place of a code by SMS: such a code reaches whoever holds the number, and often the very phone that was stolen.

   A stopped phone cannot bring itself back, not even the owner's, which holds the root key: a thief would do just that. A newer list that names it has to come from another phone, from the partner, or with an enrollment code.
4. At most 20 devices per merchant. Larger merchants use sub-merchants.

### 4.3 Logins

- **App to API**: NIP-98 (kind 27235) over the exact URL, method and body hash, exchanged for a 15-minute DPoP-bound session ([02 §3.2](02-api-reference.md#32-post-v1authnostr-merchant-apps)). A real signed login event and its `Authorization` header are in [`nostr/examples/27235-nip98-login.json`](../nostr/examples/27235-nip98-login.json).
- **Web dashboard**: the browser shows a `nostrconnect://` QR. The merchant scans it with the phone app, which acts as a NIP-46 remote signer and approves each signature with biometrics. The dashboard never holds a key, and phishing a password becomes impossible because there is none.
- **Step-up**: a session proves which phone asks, not that anybody is there. So payouts, a standing payout, crypto withdrawals, payments abroad and stopping another phone also carry the device key's signature over that very request and its `Idempotency-Key`, made behind a finger, a face or the screen lock ([02 §3.2](02-api-reference.md#32-post-v1authnostr-merchant-apps); a signed one is in [`nostr/examples/27235-step-up.json`](../nostr/examples/27235-step-up.json)). Adding a phone needs the root key, which the phone unwraps the same way. Partners' servers sign with RFC 9421 instead ([02 §1.7](02-api-reference.md#17-signed-requests)).

### 4.4 Recovery, compromise and rebinding

| Event | Procedure | Who signs |
|-------|-----------|-----------|
| Device lost | Stop it from another phone, or have the partner or operations do it ([02 §8.10](02-api-reference.md#810-stopping-a-phone)). It stops at once, and so does a standing payout it set up. Then the owner takes it off the list | Another device with a step-up; then the root key |
| Owner's phone lost, root key written down or copied | A new enrollment code from the partner, then the owner types the key on the new phone, or opens the copy with its password. It signs a list that keeps the phones the owner still has; the lost one stops at once | The root key |
| Root key lost (nobody has it) | Re-KYB: liveness of a legal representative + document check + OTP. The platform **rebinds** the merchant to a new root npub. The merchant's phones keep selling until the new key lists the ones it keeps | Platform (operational decision, four-eyes) |
| Root key compromised | Freeze payouts at once (the platform can, by design). Re-KYB, rebind, re-enrol devices. Receipts are unaffected: the platform signs them | Platform + merchant |
| Platform receipts key rotated | New key published at `/.well-known/nostr.json` and in 17711 profiles. The old key stays valid for verifying events dated before the rotation | Platform (HSM-sealed key ceremony) |

**How a rebind works** ([runbook §4.15](../integration/operations-runbook.md#415-replacing-a-lost-or-compromised-root-key)). Whoever replaces the root key takes over the merchant's phones, and the balance is one payout away. So a caller who talks one operator into it must gain nothing:

1. One operator identifies the legal representative again and records how. If the key is compromised, money stops leaving the merchant at that moment: payouts, payments abroad, crypto withdrawals and transfers.
2. A **different** operator approves. The database refuses an approval by the person who asked. Approval voids every enrollment code issued before it; for a compromised key it also removes the key and revokes every phone, session and terminal.
3. The representative types a code on their phone. The phone creates the new key, so no operator ever sees or chooses it. The key must be new to this merchant.
4. Money waits 24 hours after the change (`ROOT_REBIND_HOLD`), and the partner is told at every step (`merchant.root_key_rebind`). If the real owner was impersonated, they have a day to say so. Sales go on throughout.

The platform acts only on the root it holds, so it ignores the old root from the moment of the change, whatever date its events carry. One exception: a terminal's journal may still name the old root in entries written before the phone heard of the change. The device signs those, not the root.

This is the honest limit of "sovereign identity" in a regulated business. The merchant controls its credentials and can carry its signed history anywhere. The legal relationship stays with a KYB'd entity, which the platform must be able to freeze, recover and rebind.

### 4.5 A shop's public name, links and profile

What a shop says to everybody. All of it is optional: a shop that makes no link and publishes no profile has no name here and signs nothing public but its device list. The API is in [02 §4.8](02-api-reference.md#48-payment-links) and [02 §8.11](02-api-reference.md#811-what-a-shop-shows-of-itself).

**The name.** `cafe-aurora` begins the addresses of the shop's links. While its profile is out it is a Nostr address too (NIP-05): `/.well-known/nostr.json?name=cafe-aurora` on the host in `NOSTR_HOST` answers with the root key, and the receipts of new sales name `cafe-aurora@<host>`. Asked without a name, the file lists the platform's own keys and no shop, so nobody can copy the list of merchants from it.

**What is signed:**

| | 37710, a link | 7710, a link that is paid once | 17711, the profile |
|---|---|---|---|
| Signed by | The phone's key | The phone's key | The root key, on the owner's phone |
| Tags | `d` (the end of its address), `title`, `price` (`"9.90"`, as in NIP-99), `merchant` (the root key); `expiration` when it ends | `merchant`, `expiration` | `v`, and a `relay` for each that carries the receipts |
| Content | `amount`, `checkout_url`, `methods`, `title` | `amount`, `checkout_url`, `description`, `expires_at`, `methods`, `request_id` (the link's ID) | `display_name`, `nip05`, `cnpj`, `city`, `methods`, and who signs the receipts |
| Where | The relays, and the link's address with `/event` behind it | Only the latter: what one customer owes is nobody else's business | The relays |

A real link, signed by the phone *Caixa 1* of [§4.2](#42-device-authorization):

```json
{
  "id": "43af1fcc7fb90dfbc2304796b7d2a7c03e4df6527b0f428c97d57300e313bcb1",
  "pubkey": "6a22e43cc9bdbefad7f47cfa31d2b4daa4a1762445b644305b8d9a90fb7edfe2",
  "created_at": 1793209330,
  "kind": 37710,
  "tags": [
    ["d", "cappuccino"],
    ["title", "Cappuccino"],
    ["price", "9.90", "BRL"],
    ["merchant", "f8a0ec16b67563d55336c381b5703960ef8b379c1e1a6ad2824efd26f1cfbfb0"]
  ],
  "content": "{\"amount\":{\"currency\":\"BRL\",\"exponent\":2,\"value\":990},\"checkout_url\":\"https://pay.goonerspay.example/l/cafe-aurora/cappuccino\",\"methods\":[\"pix\"],\"title\":\"Cappuccino\",\"v\":1}",
  "sig": "104d0e26145b2793cc5c1acd3d96e39b95a98d5f9ec03f78161cfce87b6263ed58f34b48b13ef4f00ce1a8806e23a6c2c5c02a5a6acecba44f263e763db4d28a"
}
```

- **The platform takes only what it would have written itself.** It works out the event from the link, or from what it knows of the shop, and compares kind, tags and content; the event must be from the last ten minutes and signed by the session's own phone, or by the root key. So nobody can use a shop's key to promise a price its page does not ask, or a name and a CNPJ it does not have.
- **What a reader checks.** The signature; that the root key's device list (kind 17710) names the phone that signed; and, when the shop has a profile, that NIP-05 answers its address with that root key. The amount and the receiver of the money come from the page in any case, never from the event.
- **When something changes.** A new version of the profile, or of a link after the shop took another name, replaces the one before on the relays (NIP-01). Closing a link leaves its event there: whoever follows it finds a page that says so and takes no money. The platform asks no relay to delete anything (NIP-09), because no relay has to.
- **When a name is taken away** ([runbook §4.22](../integration/operations-runbook.md#422-a-public-name-that-passes-for-somebody-else)), what was signed under it leads nowhere. `published.current` turns false until the owner signs again, and the links lose their events and work on without them.

### 4.6 A card sale on another phone of the shop

The sale is typed on one phone and the card is read on another: the first has no reader, its card sales were turned off ([02 §3.3](02-api-reference.md#33-what-a-phone-runs-and-stopped-versions)), or the customer stands at the other till. Kind 27710 is what the two say to each other. How it looks is in [05 §2.11](05-mobile.md#211-a-card-on-another-phone-of-the-shop).

**The phones only talk.** No message says that money was paid. The phone that asks makes the payment at the platform and follows it there. The phone that is asked looks the payment up before it reads a card, and charges it with its own terminal, as if the sale had been typed on it. Each of them shows what the platform says of the payment. So the worst a false message could do is to put a request on a screen.

**A key for messages.** The two exchange something every 3 seconds, and the device key opens only behind a finger or a face. So the app makes a random *message key* each time it starts and keeps it in memory only. At each login, while the device key is open, that key vouches for the message key for 24 hours: a BIP-340 signature of the SHA-256 of

```text
goonerspay/v1/message-key:<device key>:<message key>:<expires_at>
```

with both keys in hex and `expires_at` in whole seconds, in UTC. It cannot be taken for the signature of an event, whose hash is that of a JSON array. The login hands key and signature to the platform ([02 §3.2](02-api-reference.md#32-post-v1authnostr-merchant-apps)), and the shop's other phones read them with the list of its phones ([02 §8.10](02-api-reference.md#810-stopping-a-phone)).

**A message** names three keys: the message key it is for (`p`), the shop's root key, and the device key that vouches for its author, with the time and the signature of that. Here *iPad balcão* asks *Caixa 1* to take a card:

```json
{
  "id": "04eab6404c1af8df72f78816e08126c1029faebd48efb28644483d6e1fd2d51c",
  "pubkey": "f9bd3636b5d73b64a43d9b924a73dc5d51958e7fe148882afd54be02908dd34f",
  "created_at": 1793295705,
  "kind": 27710,
  "tags": [
    ["p", "767ca94eb295d4e60d2cd21b408051b2cac6a0bc532666557f420f8c281a5731"],
    ["merchant", "f8a0ec16b67563d55336c381b5703960ef8b379c1e1a6ad2824efd26f1cfbfb0"],
    ["device", "68c56c9650ef52109ce0b18e95f24b0082da5fcb8bb7aed70728b086960a0510", "2026-10-30T10:22:10Z", "11b41c588855daaefb8279c8bcea2adbdb960591ccb6e66a0b7208907686d05147f4069abe46c35f7fc2912883c2770841fac3cfbc0219d828b437ada9718e61"]
  ],
  "content": "{\"action\":\"charge\",\"amount\":{\"currency\":\"BRL\",\"exponent\":2,\"value\":12990},\"display\":\"Mesa 4\",\"method\":\"credit\",\"payment_intent_id\":\"pi_01JBK3Z9Y8X7W6V5T4S3R2Q1P0\",\"ttl_s\":20,\"v\":1}",
  "sig": "914081572f32727b3b736b42fa57ccbb218501571909b5bcd66bdb3cc00e776f12e71c864cfbdf165f6110c059cccd94d76e2e3372c723af094c3e64001f1dcc"
}
```

| `action` | Who says it | What it says |
|----------|-------------|--------------|
| `charge` | The phone that asks | The payment, its amount, `method` (`credit` or `debit`), `installments` above one, and in `display` what it is for |
| `cancel` | The phone that asks | It takes the sale back. This stops it until the card has been read |
| `status` | The phone that is asked | How the sale stands there, in `state` |

| `state` | Meaning |
|---------|---------|
| `shown` | It is on the screen and waits for somebody to accept it |
| `busy`, `unable`, `refused` | The phone is in the middle of another sale; it takes no cards now; somebody there said no |
| `charging` | It waits for the card. `goes_on_as` names the payment that goes on after the bank asked for the PIN |
| `authorizing` | The card has been read. The sale cannot be taken back any more |
| `approved`, `declined`, `ended` | How it ended there. `ended` is a sale given up before a card was read |

**What a phone listens to.** It ignores a message unless all of this holds:

1. The wrap is for its own message key; the wrap, the seal and the message are signed, and the last two by the same key (NIP-59).
2. The message names the shop's root key, and a device key that vouches for its author now. Two clocks may be 2 minutes apart.
3. That device key is an active phone of the shop. When it is not in the list the phone has, it asks the platform for the list again, at most every 10 seconds.
4. The message is no older than its `ttl_s`, 20 seconds, and was not heard before.

**How it goes.**

- **Asking.** The phone sends `charge` at once and again every 3 seconds, and the other answers each time how the sale stands, and by itself when that changes. So nothing depends on one message arriving. After 10 seconds of silence the cashier who waits is told. After 20 seconds in which nobody asked, the other phone takes the request off its screen.
- **Accepting.** Somebody taps "Cobrar", and the phone asks the platform for the payment. It goes on only when that is a card sale of the shop, for the amount the message named, and not paid yet. From here on the sale does not need the phone that asked.
- **Ending.** When the other phone says `busy`, `unable`, `refused`, `declined` or `ended`, the phone that asked cancels the payment at the platform. When the platform answers that a card got there first, it goes on following the payment.
- **The PIN.** A bank that asks for the PIN ends the payment, and the next one is made by the phone that has the customer. It names it in `goes_on_as`. The phone that asked follows it only when the platform says it is a card sale for the same amount, made after the first.
- **A phone that goes away.** A sale that was handed over waits 10 minutes for its card, whatever screen the first phone shows. Then the platform is told to cancel it.
- **The books.** The phone that took the card writes the journal ([§7.1](#71-hash-chained-journal)) and keeps the sale. The other writes nothing.

**On the way.** The wrap is ephemeral (kind 21059): a relay hands it to whoever reads for that key at that moment and keeps no copy. The apps use all the relays that the login names at once, so one that is down costs no time. They are connected only while the app is on the screen, somebody has logged in, and the shop has another phone. They say who they are with the message key (NIP-42), send a sign of life every 20 seconds, and dial again after 1 to 30 seconds. The relay learns that two random keys, new with each start of an app, talk to each other, and from where.

**When a phone is stolen.** Once it is stopped, its login and its message key are gone at the platform. The other phones find that out the next time they load the list. Until then, for a day at most, it could make a request appear on a colleague's screen. No money can move that way: the request must name a payment of the shop that is waiting for a card, which a stopped phone cannot make, and somebody must tap "Cobrar" and hold a card to the phone.

---

## 5. Merchant notifications

A partner hears of everything through webhooks. The merchant itself can hear of it too, in plain Portuguese sentences, as **private messages (NIP-17)** at a Nostr address it chooses. That needs no HTTPS endpoint, no push vendor and no account with a third party, and any Nostr app that has private messages shows them:

> Café Aurora: o saque de R$ 3.000,00 caiu na conta.

The partner turns them on with `PUT /v1/merchants/{id}/nostr-notices` ([02 §8.8](02-api-reference.md#88-put-v1merchantsidnostr-notices)): the address (an npub), the relays it reads its messages from, and which events it wants to hear about.

- **What is told.** A payout that arrived or failed, a standing payout set up or ended, with the key its money goes to, a dispute and its deadline and how it ended, a Pix the customer's bank took back, a refund that failed, the daily statement, money sent or received abroad and in crypto, the registration, and everything about who can sell for the shop: a phone added or removed, a terminal stopped, the root key being replaced. Each sale too, if the merchant asks for it.
- **Who writes.** The platform's inbox key, `inbox@<host>` in the NIP-05 file. It is a key of its own, so that a message can never pass for a receipt. It has a profile (kind 0) that says it is a bot; nobody reads what is answered.
- **Who can change it.** Only the partner's API key, never a phone's session. The new address is told that the messages come there now, and the one before is told that they no longer do, so nobody can move them behind the owner's back.
- **Several shops, one address.** Every message begins with the shop's name.
- **What a relay sees.** A wrap by a one-time key for the address, dated at random within the last two days (NIP-59). It learns that the address got a message, not from whom, about what or when.
- **Not a proof.** As NIP-17 asks, the message itself is not signed: the reader knows who wrote it and can prove it to nobody. What a merchant may need to prove, receipts and statements, is signed (§2.3).

This is the message above, as the reader's app finds it inside the wrap ([`14-merchant-notice.json`](../nostr/examples/14-merchant-notice.json)). The `event` tag names the webhook event and what it is about, for software that reads along:

```json
{
  "id": "72bc275eabc1d7c11d8f07bacd95b1c1d7212baa441332d6ff746f2c5d23e156",
  "pubkey": "e14aa8263f35a66d97da6ea3513dc45dab21e1dc033eab7dc1f2fd403df0a671",
  "created_at": 1793303030,
  "kind": 14,
  "tags": [
    ["p", "7f5276a9cb7d12aa79f74c30e19ae57200342a8bcd696af7397686536db766e2"],
    ["event", "payout.paid", "po_01JBK7H8J9K0M1M2N3P4Q5R6S7"]
  ],
  "content": "Café Aurora: o saque de R$\u00a03.000,00 caiu na conta."
}
```

Webhooks and the API remain the guaranteed channel. A message is queued in the same transaction as its webhook and sent as §8.3 says: a relay that is down gets it when it is back, within 72 hours. A relay that asks who is writing is told (NIP-42). The platform forgets a message after 13 months.

---

## 6. Verifiable settlement transparency log

### 6.1 Construction

```mermaid
flowchart TB
  R1["Receipt 7711 id"] & R2["Receipt 7711 id"] & R3["…"] --> MT1["Statement Merkle tree<br/>RFC 6962, leaves = receipt ids in capture order"]
  MT1 --> RR["receipts_root"]
  RR --> BODY["Statement body<br/>totals, count, lines, adjustments, receipts_root"]
  BODY -->|"SHA-256(canonical JSON)"| SC["statement_commitment"]
  SALT["Per-merchant, per-day random salt<br/>(only in the encrypted statement)"] --> LEAF
  SC --> LEAF["Log leaf = 'goonerspay/v1/statement-leaf' ‖ salt ‖ commitment"]
  LEAF --> MT2["Daily log tree<br/>all merchants' leaves + dummy padding,<br/>sorted by leaf hash"]
  MT2 --> ROOT["kind 7715 root (public), signed,<br/>prev = yesterday's root event"]
  ROOT --> TSA["RFC 3161 timestamp (ICP-Brasil TSA)<br/>+ OpenTimestamps (Bitcoin)"]
  ROOT --> PUB(["Platform relays + ≥ 2 independent public relays"])
  ROOT --> ST["kind 7713 statement (gift-wrapped):<br/>body + commitment + salt + leaf index + audit path"]
```

### 6.2 Formulas

```text
receipts_root        = MTH( [receipt_event_id_1, …, receipt_event_id_n] )              (RFC 6962, SHA-256)
statement_commitment = SHA-256( canonical_json(statement_body) )
log_leaf             = "goonerspay/v1/statement-leaf" ‖ salt(32 B) ‖ statement_commitment(32 B)
log_root(date)       = MTH( sort_by_leaf_hash( leaves(date) ∪ dummy_padding(date) ) )
```

`MTH` uses RFC 6962 domain separation (`0x00` for leaves, `0x01` for nodes), so a leaf can never be confused with an internal node.

The statement body lists every sale in `lines`, and every time money went back to a customer or came back from one in `adjustments`: `refund`, `reversal` (a sale canceled on its day), `med_return` (a Pix taken back under the MED), `chargeback` and `chargeback_reversed` (won back), each with its amount, its day and the sale's receipt. The totals are the sums of these two lists: `gross` and `fees` from the lines, `refunds` from the first three types, `chargebacks` from the fourth less the fifth. A refund or chargeback the platform did not list therefore shows as a total that does not add up.

Every sale and every adjustment is on exactly one statement: its day's, or the next one when it was not ready by then. A sale is ready once its receipt is signed, and what went back of it waits for it.

A relay event holds 64 KiB at most, and a gift wrap encrypts its content twice, so a day of more than about 180 sales does not fit in one. That statement is in the log like any other; the merchant reads it from the API (`GET /v1/settlements/{id}/statement`) instead of the relay.

### 6.3 What it proves and what it does not

| Proves | Does not prove |
|--------|----------------|
| On that date the platform committed to exactly this statement for this merchant. It cannot later present a different statement without either forking the signed root chain (detectable: roots are timestamped and mirrored by third parties) or breaking SHA-256 | That fees are correct. That is the contract, checked by the merchant app against the pricing in force |
| Every receipt in the statement is the one the platform signed | That the statement is complete. The phones compare it with what they sold themselves ([§9](#9-cross-node-reconciliation)) |
| The history of roots is append-only (each root names its predecessor) | Anything about other merchants |

### 6.3a The operations audit trail

Every operator action, every partner call that changes access and every order that takes money out of a merchant is a row of the platform's audit trail (`ops_audit`), an order with the signature it came with. The rows form a hash chain: each row's hash is SHA-256 over the previous row's hash and the row's own fields, so editing, removing or inserting a row breaks every hash after it. The table is append-only for the application's role.

Every hour the platform signs the hash of the last row written before the hour and publishes it (kind 7716):

```json
{
  "id": "2c3e8bf3c381a78948539494515084bed8f662e41a31e49349d6a1caa325a746",
  "pubkey": "34decc3681764daa5132ca5fac8052d0db91b4d9bef3b5dfa7fa001bcadf9f89",
  "created_at": 1793300405,
  "kind": 7716,
  "tags": [
    ["log", "goonerspay-audit-v1"],
    ["expiration", "1795978805"],
    ["e", "406489466598410ac212508e13251e7c3c59ad564cf6765b8e99879527b86c33", "wss://relay.goonerspay.example", "prev"]
  ],
  "content": "{\"head\":\"9b55a3e23e5e0add6efa2dfe2d11142baf9dccd143adb397c1ac3ea49ccec417\",\"log\":\"goonerspay-audit-v1\",\"prev\":\"406489466598410ac212508e13251e7c3c59ad564cf6765b8e99879527b86c33\",\"v\":1}",
  "sig": "e0345f85b02919277cf9306f675a02ef4706eec8efee1c26b1627dd7b505dd797d0e75249da5d44e04a5cdbf515e27be0a682c44d82fa33058f2d338241db221"
}
```

- **It gives nothing away.** The hash covers a random salt in each row, so nobody can test a guess about what an operator did against it. It says neither how many rows there are nor, being on the hour, when one was written. An hour without new rows publishes nothing.
- **It is out of the platform's reach.** It goes to the relays and to the mirrors of [§6.6](#66-anchoring), like the daily root. `prev` names the head before, so one that a relay lacks shows. Relays may drop it after 31 days (NIP-40): the daily root covers its rows for good.
- **It never covers up a change.** The platform signs a head only when the trail goes on from the last one it signed. Otherwise it signs nothing and raises an alarm, within a minute.

Each day's root carries the chain's head too, in its content:

```json
{ "audit": { "seq": 1874, "head": "9c0f…e1" } }
```

Once a head is published, rewriting the trail up to that row (even recomputing the whole chain) no longer matches what the public holds. `platform audit-verify` recomputes every hash and compares the chain with every head the platform signed: the copies in its database, and what the relays and mirrors hold, which whoever controls the database cannot delete ([runbook §6](../integration/operations-runbook.md#6-audit-trail)). An auditor with a copy of the trail can do the same against relays of their choice. Only the rows of the running hour can still be changed unseen. The rows themselves stay private; they are copied to write-once storage in the same rhythm, so what they said survives too.

### 6.4 Privacy

The public sees one root per day, a tree size rounded up to a multiple of 4,096 with dummy leaves, and leaves sorted by hash. A leaf is a salted commitment: without the salt, which exists only inside the merchant's encrypted statement, nobody can test whether a guessed statement is in the tree. Neither the number of merchants (beyond the rounding) nor any merchant's volume can be read from the log. This matters for [07 §2](07-enhancements.md#2-zero-knowledge-compliance-zkc): the log adds transparency without leaking the volume data the ZK features protect.

### 6.5 Verification

The example day has four receipts and a log padded to 8 leaves (production pads to 4,096). The day's root:

```json
{
  "id": "ce972f9491a2268228a90111758fc70caf0df897d57c2a20b436021bbb6b4f69",
  "pubkey": "34decc3681764daa5132ca5fac8052d0db91b4d9bef3b5dfa7fa001bcadf9f89",
  "created_at": 1793325600,
  "kind": 7715,
  "tags": [
    ["log", "goonerspay-settlement-v1"],
    ["date", "2026-10-29"],
    ["e", "6e6de4463518d8806d3787cbd89991db6c45d9eb26e4781600111e9f7c831f47", "wss://relay.goonerspay.example", "prev"]
  ],
  "content": "{\"date\":\"2026-10-29\",\"log\":\"goonerspay-settlement-v1\",\"padding\":\"dummy leaves to a multiple of 8 (production: 4096)\",\"prev\":\"6e6de4463518d8806d3787cbd89991db6c45d9eb26e4781600111e9f7c831f47\",\"root\":\"8041bc764fe60daad1eb50c27fe2367a8a24fd7478d88ce0c6b064f3d0713ee5\",\"tree_size\":8,\"v\":1}",
  "sig": "f2fc2d315ef6c999a26cd98e4cd4ac0125249e4f7203a58465246d07f780eb6cab774ae48e59741280a9468c2efde9e6384ef9514567d3dd42eaa780c21eb1de"
}
```

Proof that receipt `ff0385…8ee2` is in the statement, and that the statement is in the public log (`GET /v1/settlements/{id}/proofs/{receipt_event_id}`, [02 §9](02-api-reference.md#9-settlements-and-proofs)):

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

Verifier steps (implemented in `tools/check.mjs`):

1. Verify the receipt's inclusion in `receipts_root` (RFC 9162 §2.1.3.2).
2. Add up the lines and the adjustments, and compare the sums with the totals.
3. Recompute `statement_commitment` from the statement body and compare it with the value in the statement.
4. Build `log_leaf` from the salt and the commitment, and verify its inclusion in the 7715 root.
5. Verify the 7715 signature against the platform transparency key, and walk `prev` back to a root you have seen before, or to a timestamped one.

Daily totals in the example statement ([`7713-settlement-statement.json`](../nostr/examples/7713-settlement-statement.json)): gross R$ 508,80, fees R$ 20,23, refunds R$ 100,00, net R$ 388,57. The refund is the one in [`7712-adjustment.json`](../nostr/examples/7712-adjustment.json).

### 6.6 Anchoring

Each root event ID (a SHA-256) is time-stamped by **RFC 3161 time-stamping authorities**, every one in `TSA_URLS`. An authority accredited under ICP-Brasil (an ACT) gives the stamp legal evidentiary value in Brazil; public authorities (DigiCert, Sectigo) add independent witnesses. The platform verifies each token against the authority's roots (`TSA_ROOTS`) before keeping it, and serves the tokens with the root at `GET /v1/transparency/{date}` (`timestamps`). Anyone can check one with the event ID alone:

```bash
openssl ts -verify -digest <event id> -in token.der -token_in -CAfile authority-root.pem
```

**OpenTimestamps** dates the same event ID in Bitcoin, so the date stands without trusting any authority. The calendars in `OTS_CALENDARS` promise to put the ID in a Bitcoin transaction. The platform asks hourly, and once a block confirms a promise it checks the whole path: the hashes from the event ID to the block's Merkle root, the block header's proof of work (read from `OTS_EXPLORER`, best your own node's), and six blocks of depth. The proof is served as `opentimestamps`, at first with the promises, then with the block. Anyone checks it with the reference client and a Bitcoin node:

```bash
curl -s https://api.goonerspay.example/v1/transparency/2026-10-29 | jq -r .opentimestamps.proof | base64 -d > root.ots
ots verify -d <event id> root.ots
```

A stamp dates a root's content, not its signature, so stamps alone would not show a second root signed for the same day. Publication does. (NIP-03 would publish the proofs as kind 1040 events, but it is now marked "unrecommended", so the platform does not.) Each root is also published to the relays in `TRANSPARENCY_MIRRORS`: name at least two public ones that somebody else runs, so that any later fork is visible to anyone. The hourly heads of the audit trail (§6.3a) go there too. A mirror that is down gets both when it is back (§8.3).

---

## 7. Terminal journal and offline-first logging

### 7.1 Hash-chained journal

Every terminal keeps an append-only journal of security-relevant events (session start, tap started, authorization result, receipt shown, static Pix QR shown, cash sale recorded or taken back, configuration change, attestation refresh). Each entry is a kind 7714 event signed by the device key, with `seq` (monotonic) and `prev` (the previous entry's event ID) inside the encrypted content. Entries travel gift-wrapped to the platform inbox key and to the merchant root key, or, as the apps built so far do it, straight to the platform inside the phone's session (`POST /v1/terminal/journal`, [05 §2.5](05-mobile.md#25-offline-first-queue-and-nostr-sync)).

The example in [`nostr/examples/7714-terminal-journal.json`](../nostr/examples/7714-terminal-journal.json) is entry 412, the `auth_result` for the receipt in §3.3. The receipt's `e` tag points to it.

An `auth_result` says `approved`, `declined`, `timeout`, `canceled` (nobody was charged: the card never reached the platform, or a QR code was taken away) or `under_review` (a crypto payment held for a check). When the answer to a sale was lost, or a crypto payment waits for its network, the entry is written once the platform has said what became of it, so the journal records no guess.

Three entries carry sales the platform hears of only afterwards. `pix_static_shown` has the `txid` of a static code the phone drew, and the `amount` it asks for. `cash_sale` has the `amount` the cashier took. `cash_sale_voided` takes one back: `voids` is the ID of its entry. The platform refuses a cash sale without an amount in centavos of BRL, a code without a `txid` and a voided sale without `voids`; the [schema](../nostr/schemas/kind-7714.terminal-journal.schema.json) says the same.

What this gives:

- **Tamper evidence**: removing or changing an entry breaks the chain at the next one. Two different entries with the same `seq` are a signed proof of a fork (a cloned app, or a manipulated device). The key may be in two places, so nothing it signs counts as somebody's word any more: the terminal is revoked, and the phone sends no money and stops no other phone (`403 device_in_doubt`) until it is paired again, with a new key.
- **Offline ordering**: entries written while offline are signed and sent later, in order. The platform detects gaps (`seq` jumps) and asks for them via reconciliation (§9).
- **Dispute evidence**: the device's own signed view of a tap, independent of the platform's logs ([01 §7.2](01-acquiring-engine.md#72-automated-evidence)).

### 7.2 What works offline

| Action | Offline? | How |
|--------|----------|-----|
| Card authorization (tap) | **No** | Tap-to-phone authorizes online, and the platform offers no offline card acceptance (no floor limits, no deferred authorization). The app says so plainly and offers the alternatives below |
| Static Pix QR for a fixed amount, or for the counter, where the payer types it | Yes | The phone draws it from what it keeps of [`GET /v1/merchants/{id}/pix-code`](02-api-reference.md#89-get-v1merchantsidpix-code): the platform's key and the shop's part of the `txid`. The customer pays with their own connection. The platform credits the Pix to the shop by the `txid`, whether or not the phone ever comes back, and the phone finds the payment by it later |
| Cash sale | Yes | A journal entry. The day's and the period's summaries show cash beside the other figures. It is never a ledger movement: the money is in the shop's till |
| Showing past sales and statements | Yes | Every phone keeps the shop's sales and signed statements of the last 31 days, and shows from when they are. A statement is checked again each time it is opened (§6.5), with or without a connection ([05 §2.5](05-mobile.md#25-offline-first-queue-and-nostr-sync)) |
| Sending the journal | Deferred | Kept in an app-private file, sent in `seq` order at the next login ([05 §2.5](05-mobile.md#25-offline-first-queue-and-nostr-sync)) |

---

## 8. Relay architecture

### 8.1 Topology

```mermaid
flowchart TB
  subgraph AWS["AWS sa-east-1"]
    RA["strfry relay ×2<br/>+ write policy"]
  end
  subgraph GCP["GCP southamerica-east1"]
    RG["strfry relay ×2<br/>+ write policy"]
  end
  subgraph AZ["Azure Brazil South"]
    RZ["strfry relay ×2<br/>+ write policy"]
  end
  RA <-- "negentropy (NIP-77)" --> RG
  RG <-- "negentropy" --> RZ
  RZ <-- "negentropy" --> RA
  RA & RG & RZ --> ING["Ingest → Kafka → WORM archive"]
  SIGN["Receipt / statement signer"] --> RA & RG & RZ
  RA & RG & RZ -- "7715 and 7716 only" --> PUB(["≥ 2 independent public relays"])
  APP["Merchant and customer clients"] --> GLB["Anycast DNS<br/>relay.goonerspay.example"] --> RA & RG & RZ
  APP -.-> OWN(["Merchant's own relays (NIP-65)"])
```

strfry is chosen because it is a mature C++ relay with LMDB storage, built-in negentropy sync and a pluggable write policy. The platform runs it on containers, not functions: relays hold long-lived WebSocket connections.

### 8.2 Relay policy

| Policy | Rule |
|--------|------|
| Accepted kinds | Top level: 0 (the platform inbox key's own profile), 1059, 21059, 10002, 10050, 7710, 7715, 7716, 17710, 17711, 37710. Kinds 13, 14 and 7711–7714 are accepted only *inside* gift wraps; published bare, they are rejected so private data cannot leak by mistake |
| Writes | From the platform's own network (`RELAYS`): any accepted kind. A gift wrap is signed by a one-time key, so its author cannot tell the platform from anyone else; a relay outside that network can ask who is writing (NIP-42), and the platform logs in with its inbox key. On the public address (`RELAYS_PUBLIC`): authorized merchant devices may write 7710, 37710, 17710/17711 (root) and 1059 addressed to platform or merchant keys. Anyone else: rejected |
| 21059, between a shop's phones ([§4.6](#46-a-card-sale-on-another-phone-of-the-shop)) | On the public address, from any connection that said who it is (NIP-42), and only for a key that somebody connected there reads for at that moment. Otherwise the answer is `false` with `mute:`. Never stored. The relay cannot tell a shop's message key from a stranger's, because it is random and new with each start of an app; the limits below keep strangers from using it as a chat server |
| Reads of 1059 / 21059 | Only by a NIP-42-authenticated client whose pubkey equals the wrap's `p` tag. The claim page authenticates *as* the claim key |
| Public reads | 7715, 7716, 17710, 17711, 37710, and a 7710 a shop chooses to publish itself (the platform sends none) |
| Limits | 64 KiB per event, 8 KiB for a 21059 (the largest message of [§4.6](#46-a-card-sale-on-another-phone-of-the-shop) takes 4); per-pubkey rate limits; per-IP connection limits; NIP-13 proof of work required for unauthenticated publishing to the public mirror |
| Retention on relays | 1059 receipt wraps: 13 months (claim wraps 90 days). Statements: 13 months. 7715 roots: forever. 7716 heads: until they expire, after 31 days. Archive: 10 years, which covers Brazilian financial-record retention with margin |

### 8.3 Durability model

Relays are a **cache with signatures**, not storage of record. Every event the platform signs is first written to the archive, then published. If every relay lost its data, the platform could republish everything from the archive, and every signature would still verify. Conversely, data found only on a relay and not in the ledger has no financial effect. The ledger always wins.

**As built.** The archive is the table `nostr_events`, written in the same transaction as what the event documents: a sale and its receipt, a closed day with its statements and root. In that transaction one row per copy goes into a queue (`nostr_deliveries`): the claim key's, the root key's, each phone's, each mirror's. Messages to merchants (§5) wait in the same queue.

- **Sending.** A receipt leaves at once, everything else within a second. A copy is delivered when two of the platform's relays have answered `OK true` (one, when there is only one, or for a relay outside the platform).
- **Trying again.** After 5 s, 30 s, 2 min, 10 min, 1 h, then every 3 h for 72 hours. The wrap is stored before it is first sent, so every attempt sends the same event and a relay that has it already changes nothing. A server that stops loses nothing: another one goes on.
- **No holding up.** Relays the platform does not run are served by a loop of their own, so a mirror that hangs delays no receipt.
- **Giving up.** After 72 hours, once the copy has expired, or at once when no relay could take it (it is larger than 64 KiB).
- **Republishing.** `platform nostr-republish -since …` sends a period's events again to everybody who gets one, from the archive ([runbook §4.20](../integration/operations-runbook.md#420-relays-that-were-down-or-lost-events)).

### 8.4 Capacity

At 1 million card transactions a day: about 6 events per transaction (two receipt wraps, two journal wraps, a message where the merchant asked for one, and a share of statements), so about 6 million events a day, 70 per second on average and about 700 per second at a 10× peak. A single strfry instance handles thousands of writes per second, so six instances across three providers are sized for availability, not throughput.

---

## 9. Cross-node reconciliation

| Pair | Mechanism | Detects |
|------|-----------|---------|
| Relay ↔ relay | Negentropy set reconciliation (NIP-77), continuous | Events missing on one relay |
| Ledger ↔ relays | Every copy of every signed event waits in the queue until enough relays have accepted it (§8.3). `goonerspay_nostr_late` counts those still waiting after 60 s | Lost publishes |
| Device ↔ platform | Ephemeral 27711 / 27712 exchange ([`nostr/examples/27711-reconciliation.json`](../nostr/examples/27711-reconciliation.json)): the device sends its journal head (`seq`, ID) and receipt count, and the platform answers `consistent`, `device_behind` (with missing receipt IDs), `platform_behind` (asks for journal entries) or `fork_detected` | Missing receipts, unpublished journals, cloned devices |
| Statement ↔ the phone's own sales | Each phone writes down what it charged and looks for it in the statements, by receipt and by amount. A sale is in its day's statement, or in the next one when its receipt was not signed by then. Once that one is out too, the phone names every sale of its own that no statement has, or that one has with another amount ([05 §2.5](05-mobile.md#25-offline-first-queue-and-nostr-sync)) | A sale left out of the statements, or changed there. Not a sale too many: a phone knows only its own |

```mermaid
sequenceDiagram
  participant D as Device
  participant P as Platform inbox
  D->>P: 27711 {journal_head: {seq: 412, id}, receipts_since, known_receipts: 4}
  P->>P: Compare with ledger + stored journal chain
  alt Same head, same counts
    P-->>D: 27712 {status: consistent}
  else Device has entries the platform lacks
    P-->>D: 27712 {status: platform_behind}
    D->>P: Send the missing 7714 entries again
  else Same seq, different id
    P-->>D: 27712 {status: fork_detected}
    P->>P: Freeze terminal, open a risk case
  end
```

---

## 10. Security considerations

| Threat | Mitigation |
|--------|------------|
| Relay reads receipts | NIP-44 v2 encryption, gift wrap (random author key, messages to merchants carry a random date of the last 2 days, per NIP-59; receipts use real time because they must arrive in seconds) |
| Relay learns who pays whom | Claim keys are one-time. Merchant wraps go to the root key, which is public anyway. Customers' own npubs appear only if the customer opts in |
| Forged receipts or statements | BIP-340 signatures by keys pinned in the app and published via NIP-05. Signing keys live only inside an attested Nitro Enclave, sealed by KMS under an enclave-measurement policy ([04 §4.2](04-serverless-backend.md#42-key-management)) |
| Replay of payment requests | A link that is paid once has one open charge at a time and takes one payment, whoever opens it; NIP-40 `expiration` |
| A shop that passes for another | The page and the profile show the trade name, CNPJ and city the platform checked, never what the event says. Names that pass for the platform or a bank cannot be had, a name never goes to a second shop, and operations can take one away (§4.5) |
| Relay censorship or outage | Three providers plus merchant-chosen relays. The ledger and HTTPS APIs as fallback |
| A false request on a colleague's phone | The message key is vouched for by a device key of the shop, for a day; the phone looks the payment up at the platform, and somebody must accept it and hold a card there (§4.6) |
| Device clone | Fork detection in the journal chain (§7.1), after which the phone neither sells by card nor sends money; attestation; one session for each device key: a copy that logs in puts the phone out within a minute |
| Stolen phone, unlocked | Money leaves only with a step-up: the device key signs that very request behind a finger, a face or the screen lock (§4.3). Any other phone, the partner or operations stops it at once (§4.2) |
| Stolen phone, and its lock is known | It can stop the shop's other phones, but then the money waits for the root key, and the partner and the merchant are told at once (§4.2). The owner's phone holds the root key itself: stopped once, it does not come back by its own hand |
| Quantum adversary | Schnorr over secp256k1 is not post-quantum. Confidentiality relies on NIP-44 (ECDH), so harvest-now-decrypt-later applies to gift-wrapped content. Mitigations: receipts hold little sensitive data by design (§3.4); the TLS hop is hybrid post-quantum ([02 §2.2](02-api-reference.md#22-profile)); roots are anchored with hash-based timestamps. When a post-quantum Nostr encryption NIP exists, wraps migrate to it, reusing the X-Wing and ML-DSA work in the SMA messenger |

---

## 11. Verification

`cd payments/tools && npm ci && npm run check` verifies, for every example in `nostr/examples/` and every event embedded in these documents:

- the NIP-01 event ID and the BIP-340 signature;
- gift wraps: decrypting with the test recipient key, the seal's signature, empty seal tags, and author equality between seal and inner event;
- the content against the kind's JSON Schema;
- both Merkle inclusion proofs and the statement commitment;
- the statement totals against its lines;
- that every event embedded in a document is byte-identical to the generated file.
