# Where the Project Stands

Every feature the specification describes, one row each: whether it exists, and what is left. The totals in §1 are counted from the rows in §3 by `npm run check`, so they cannot drift apart.

---

## 1. In numbers

| State | Features | What it means |
|-------|---------:|---------------|
| **Built** | 58 | The code exists and tests exercise it. In the sandbox it runs against simulators; the last column says what the real thing needs |
| **Partly** | 2 | Part of it works. The last column names the rest |
| **To build** | 5 | Specified, no code yet, and nobody outside the project is needed |
| **Waiting** | 8 | It cannot be finished here: a contract, a licence, hardware, a certificate or real data has to come first |
| **Later** | 7 | Planned for Phases 2 and 3 of the [roadmap](08-roadmap-risks.md#1-phases) |
| **Total** | 80 | |

A row is a feature, not an amount of work: "Built" counts the ledger and a sound effect alike.

Two other measures:

- **The API.** The contract has 104 operations. 101 are built and exercised by tests; 3 are marked planned (two for stored cards, one for sub-ledger accounts).
- **Connections to the outside world.** Of the 35 [integration points](../integration/integration-points.md#1-at-a-glance), 21 are fully built, 7 partly, 4 speak a contract that needs a translator to the chosen provider, 2 are files people move, and 1 (online card payments) is missing.

**Nothing here has touched real money.** No sponsor, bank, card network or store has been connected yet. Before a first real sale come the contracts and credentials in the last column, the deployment, the certification tests and an independent penetration test ([08 §2](08-roadmap-risks.md#2-certification-and-licensing), [security assessment §4](../integration/security-assessment.md#4-residual-risks-and-next-steps)).

---

## 2. What to do next

**What only the business can start**, in the order it unblocks the most:

1. A sponsor acquirer. It brings the card host, its message dialect, the settlement and chargeback files, and the PIN key.
2. A bank for Pix: charges (API Pix) and transfers out.
3. A card-reading supplier: an MPoC SDK vendor for Android; for iPhone, Apple's Tap to Pay entitlement with a payment provider, or a reader vendor.
4. A receivables registrar (CERC, Núclea, B3 or TAG).
5. The Apple and Google developer accounts, the product's domains, and the cloud accounts to deploy to.
6. A provider that checks people: CPF, liveness, politically exposed persons.
7. A PCI assessor and an independent penetration test.

**What can be built without anyone else** is every row marked "To build" below, and the rest of each row marked "Partly".

---

## 3. Every feature

### Taking payments

| Feature | Spec | State | What is left |
|---------|------|-------|--------------|
| Card authorizations: sessions with the card host, timeouts, reversals that survive a crash, no double charge | [01 §2–3](01-acquiring-engine.md#3-authorization-switch-and-iso-8583) | Built | The sponsor's message dialect and its test host |
| Online PIN, translated inside the payment HSM | [02 §4.5](02-api-reference.md#45-post-v1terminalauthorizations-card-present-cde) | Built | The acquirer's PIN key |
| Refunds and cancellations | [02 §4.6](02-api-reference.md#46-capture-cancel-refund) | Built | |
| Pix: QR charges, refunds, returns for fraud (MED), daily reconciliation | [02 §4.4](02-api-reference.md#44-pix) | Built | The bank's credentials |
| Crypto payments settled in reais | [09 §3.2](09-digital-assets-international-b3.md#32-a-payment-in-crypto) | Built | An authorized exchange account |
| Split payments for marketplaces | [02 §6.4](02-api-reference.md#64-split-payments) | Built | |
| Routing each card sale by expected margin, and to a second route when the first is down | [01 §6](01-acquiring-engine.md#6-smart-transaction-routing) | Partly | Each route has a fixed approval rate. The trained approval model and its experiments (§6.4) need real sales |
| Pix QR without a connection, and cash sales | [03 §7.2](03-nostr-layer.md#72-what-works-offline), [05 §2.5](05-mobile.md#25-offline-first-queue-and-nostr-sync) | Built | |
| Payment links, what one customer owes (a payment request), and the shop's public name and profile (kinds 37710, 7710, 17711; NIP-05) | [02 §4.8](02-api-reference.md#48-payment-links), [02 §8.11](02-api-reference.md#811-what-a-shop-shows-of-itself), [03 §4.5](03-nostr-layer.md#45-a-shops-public-name-links-and-profile) | Built | A public host for the page |
| A card on another phone of the shop (kind 27710) | [05 §2.11](05-mobile.md#211-a-card-on-another-phone-of-the-shop), [03 §4.6](03-nostr-layer.md#46-a-card-sale-on-another-phone-of-the-shop) | Built | Production relays that pass kind 21059 on |
| Online card payments: 3-D Secure, network tokens, stored cards | [01 §4–5](01-acquiring-engine.md#4-emv-3-d-secure-card-not-present) | Waiting | A certified 3DS server; Visa and Mastercard token contracts |

### Money

| Feature | Spec | State | What is left |
|---------|------|-------|--------------|
| Double-entry ledger, with nine invariants checked every minute and every night | [04 §3](04-serverless-backend.md#3-ledger) | Built | |
| Balances, entries and transfers | [02 §6](02-api-reference.md#6-accounts-sub-ledgers-and-transfers) | Built | |
| Payouts by Pix, with the price quoted first | [02 §7](02-api-reference.md#7-payouts-and-instant-settlement) | Built | A translator to the bank's transfer API |
| Instant settlement: a price by risk, exposure limits, a rolling reserve, automatic downgrades | [07 §1.3–1.4](07-enhancements.md#14-eligibility-limits-and-reserves) | Built | The real cost of money |
| Card receivables: the payment schedule, and registration before any advance | [07 §1.6](07-enhancements.md#16-registrar-interplay) | Built | The registrar's contract, and a translator to its API |
| Reconciling the sponsor's settlement and chargeback files | [01 §8.3](01-acquiring-engine.md#83-reconciliation-invariants) | Built | A converter from the sponsor's formats |
| Accounts in dollars, euros and pounds; paying abroad | [09 §4](09-digital-assets-international-b3.md#4-accounts-abroad) | Built | A câmbio institution and a partnership with Wise: its ordinary API token cannot fund transfers from a Brazilian account ([09 §8](09-digital-assets-international-b3.md#8-operations-and-what-is-left)) |
| Holding, converting and withdrawing crypto | [09 §3.3](09-digital-assets-international-b3.md#33-holdings-conversions-and-withdrawals) | Built | An authorized exchange account |
| B3 shares: orders, positions, settlement | [09 §5](09-digital-assets-international-b3.md#5-b3) | Built | A broker, and a translator to its API |
| Scheduled payouts: the balance goes to one Pix key every day, week or month | [02 §7.3](02-api-reference.md#73-post-v1payout-schedules) | Built | The bank's payout API, as for every payout |
| Funding optimizer: which money pays for each day's advances | [07 §1.5](07-enhancements.md#15-funding-optimizer) | To build | Useful once there is more than one source of funding |
| Accounts for people who are not merchants (`/v1/accounts`) | [02 §6.1](02-api-reference.md#61-post-v1accounts) | To build | First a decision: how such a holder is identified and paid out |
| Daily reconciliation with the central-bank account (CCME) | [04 §3.6](04-serverless-backend.md#36-safeguarding-reconciliation) | Waiting | The bank's statement format. The ledger already checks the balance it should have |
| Yield on balances | [07 §1.7](07-enhancements.md#17-yield-on-balances-the-compliant-version) | Later | Counsel's opinion and a partner bank |

### Disputes and risk

| Feature | Spec | State | What is left |
|---------|------|-------|--------------|
| Chargebacks from notice to outcome, with their deadlines and money | [01 §7.1](01-acquiring-engine.md#71-lifecycle) | Built | The sponsor's chargeback file |
| Alerts that refund a sale before it becomes a chargeback | [02 §5.0a](02-api-reference.md#50a-pre-dispute-alerts) | Built | Enrollment in Ethoca and Verifi, through the sponsor |
| Visa and Mastercard monitoring ratios, watched daily | [01 §7.3](01-acquiring-engine.md#73-monitoring-programmes) | Built | Visa's thresholds for Brazil, once published |
| Evidence gathered automatically for each dispute, the shop's documents, and reminders as the deadline nears | [01 §7.1–7.2](01-acquiring-engine.md#72-automated-evidence) | Built | What the sponsor's portal asks for in each case |
| Arbitration | [01 §7.1](01-acquiring-engine.md#71-lifecycle) | Waiting | The sponsor handles it until its interface is known |
| Fraud shield: signals from the phone and the server, holds, reviews | [07 §3](07-enhancements.md#39-what-the-reference-implementation-builds) | Built | Thresholds tuned on real sales |
| Trained fraud models | [07 §3.4](07-enhancements.md#34-model) | Waiting | Labelled fraud from real sales |
| Stopping a version of the app or of the card SDK | [05 §2.4](05-mobile.md#24-attestation-and-device-integrity) | Built | |

### Merchants, identity and compliance

| Feature | Spec | State | What is left |
|---------|------|-------|--------------|
| Checking companies: registry, partners, sanctions, risk, review by a person | [04 §2.5](04-serverless-backend.md#25-workflows) | Built | |
| Checking people: CPF, liveness, politically exposed persons | [04 §2.5](04-serverless-backend.md#25-workflows) | Waiting | A provider |
| Pairing phones with the owner's key; login without a password | [03 §4](03-nostr-layer.md#4-merchant-identity-and-authentication) | Built | |
| Proof that a phone and the app on it are genuine | [05 §2.4](05-mobile.md#24-attestation-and-device-integrity), [§3.6](05-mobile.md#36-keys-and-integrity-on-ios) | Built | The release certificates and the Play Console link |
| Replacing a lost or stolen root key, with two operators | [03 §4.4](03-nostr-layer.md#44-recovery-compromise-and-rebinding) | Built | |
| Stopping a lost phone from another phone, by the partner or by operations, without the owner's key | [02 §8.10](02-api-reference.md#810-stopping-a-phone), [03 §4.2](03-nostr-layer.md#42-device-authorization) | Built | |
| A copy of the owner's key that only a password opens (NIP-49) | [03 §4.1](03-nostr-layer.md#41-key-hierarchy) | Built | |
| Signing in to the web console with the phone (NIP-46) | [03 §4.1](03-nostr-layer.md#41-key-hierarchy) | To build | |
| Sanctions screening, the travel rule and compliance cases | [09 §6](09-digital-assets-international-b3.md#6-rules-and-authorizations) | Built | A travel-rule network |
| Monthly crypto report to the Receita (DeCripto) | [09 §6.3](09-digital-assets-international-b3.md#63-reporting-crypto-to-the-receita-federal) | Built | The company's certificate, to file it |
| Monthly sales file for each state (DIMP) | [04 §2.4](04-serverless-backend.md#24-regulatory-reporting) | To build | |
| Suspicious-activity reports (COAF) and central-bank statistics | [04 §2.4](04-serverless-backend.md#24-regulatory-reporting) | To build | |
| Personal data: kept only as long as needed, and requests from the people it describes (LGPD) | [04 §4.7](04-serverless-backend.md#47-lgpd) | Partly | Travel-rule and risk data are deleted on time. Missing: the data inventory, and answering a person's request |
| Back-office for operators: company sign-on, queues, two people for the riskiest decisions | [runbook](../integration/operations-runbook.md) | Built | The company's sign-on provider |
| Audit trail: a hash chain that nobody can edit unseen, copied to write-once storage | [runbook §6](../integration/operations-runbook.md#6-audit-trail) | Built | A write-once bucket |
| The audit trail's head signed and published every hour, and compared with what the relays hold | [03 §6.3a](03-nostr-layer.md#63a-the-operations-audit-trail) | Built | Public mirrors |

### Receipts and the public record

| Feature | Spec | State | What is left |
|---------|------|-------|--------------|
| Signed receipts the customer opens from a QR, with no app | [03 §3](03-nostr-layer.md#3-receipts) | Built | Two relays and a public address |
| Signed notes on a receipt when money goes back (kind 7712), shown behind the same QR | [03 §3.5](03-nostr-layer.md#35-what-changes-a-sale-kind-7712) | Built | Two relays and a public address |
| Private messages to the merchant over Nostr: payouts, disputes, statements, new phones | [03 §5](03-nostr-layer.md#5-merchant-notifications) | Built | |
| Sending again what a relay missed, from the archive | [03 §8.3](03-nostr-layer.md#83-durability-model), [§9](03-nostr-layer.md#9-cross-node-reconciliation) | Built | |
| Daily statements and the public log, dated by time-stamping authorities and by Bitcoin | [03 §6](03-nostr-layer.md#6-verifiable-settlement-transparency-log) | Built | An ICP-Brasil time-stamp contract |
| A signed journal on each phone, compared with the platform's | [03 §7](03-nostr-layer.md#7-terminal-journal-and-offline-first-logging), [§9](03-nostr-layer.md#9-cross-node-reconciliation) | Built | |

### The apps

| Feature | Spec | State | What is left |
|---------|------|-------|--------------|
| Android and iPhone apps: charge, Pix, today, money, statements, phones | [05](05-mobile.md) | Built | |
| Two-tap checkout, sunlight theme, sounds, haptics, spoken amounts | [06 §3–7](06-design-system.md#5-the-two-tap-checkout) | Built | |
| Statements checked on the phone against the public log | [03 §6.5](03-nostr-layer.md#65-verification) | Built | |
| Past sales and statements kept on the phone, to read without a connection, and compared with what the phone sold itself | [03 §7.2](03-nostr-layer.md#72-what-works-offline), [05 §2.5](05-mobile.md#25-offline-first-queue-and-nostr-sync) | Built | |
| Reading real cards: Android tap, Tap to Pay on iPhone, Bluetooth readers | [05 §2](05-mobile.md#2-android-terminal-production-spec), [§3.2](05-mobile.md#32-acceptance-modes-and-fallback) | Waiting | The suppliers in §2. The places they plug into are built, and the sandbox sells through emulators |
| Where to hold the card, drawn over the phone's antenna where the phone says where it is, and a terminal's four lights and tone | [05 §2.7](05-mobile.md#27-tap-ergonomics) | Built | |
| Buying and selling B3 shares from the owner's phone | [05 §2.9](05-mobile.md#29-buying-and-selling-at-b3) | Built | |
| Safer releases: nothing is built from a library that changed, and each release has the list of its components, checked for known vulnerabilities | [05 §4.1](05-mobile.md#41-what-a-release-is-made-of) | Built | |
| Publishing in the stores, signed and in stages | [05 §4](05-mobile.md#4-release-and-security-engineering) | Waiting | The developer accounts and signing certificates |

### The platform

| Feature | Spec | State | What is left |
|---------|------|-------|--------------|
| Partner API: idempotency, versions, errors, rate limits, tokens bound to a certificate | [02 §1–3](02-api-reference.md#1-conventions) | Built | |
| Payouts, transfers and pairing codes signed by the partner's own server, so that a leaked API key moves no money, and a record of who ordered each | [02 §1.7](02-api-reference.md#17-signed-requests) | Built | |
| Signed webhooks (with a shared secret, or checked with a public key), with retries and replay. A slow receiver holds up nobody else's | [02 §10](02-api-reference.md#10-webhooks) | Built | |
| Web console, integration guide, Postman collection | [10](10-integration-guide.md) | Built | |
| Card vault, reader keys in a payment HSM, receipt keys in a separate signer | [04 §4.2](04-serverless-backend.md#42-key-management) | Built | The key ceremonies |
| One encryption key per partner, destroyed when the partner leaves | [00 §6.2](00-executive-summary.md#62-tenancy-model), [04 §4.2](04-serverless-backend.md#42-key-management) | Built | A trial in a real AWS or Google Cloud account |
| The database itself keeps partners apart (row-level security), behind queries that already do | [00 §6.2](00-executive-summary.md#62-tenancy-model) | Built | |
| Metrics, alerts and the runbook for each | [04 §6](04-serverless-backend.md#6-observability-and-slos) | Built | A Prometheus and an on-call rota |
| Traces across services, and a test sale every minute | [04 §5.3](04-serverless-backend.md#53-proving-it), [§6](04-serverless-backend.md#6-observability-and-slos) | Built | A collector for the traces; the sponsor's test card |
| PCI DSS assessment, penetration test, external scans | [08 §2](08-roadmap-risks.md#2-certification-and-licensing) | Waiting | An assessor, and a deployment to assess |
| Running on three cloud providers and surviving the loss of one | [04 §5](04-serverless-backend.md#5-multi-region-multi-provider-resilience) | Later | |

### Later phases

| Feature | Spec | State | What is left |
|---------|------|-------|--------------|
| Direct membership of Visa and Mastercard, with their clearing files, and the central bank's authorization | [01 §1](01-acquiring-engine.md#1-integration-models), [08 §2](08-roadmap-risks.md#2-certification-and-licensing) | Later | About a year of licensing |
| Credentials that prove a merchant's figures without the details (SD-JWT) | [07 §2.2](07-enhancements.md#22-two-tiers) | Later | |
| Zero-knowledge proofs | [07 §2.3](07-enhancements.md#23-tier-2-construction) | Later | An external cryptography audit |
| Issuing cards | [08 §1](08-roadmap-risks.md#1-phases) | Later | |
| A second metropolitan region | [08 §1](08-roadmap-risks.md#1-phases) | Later | |
