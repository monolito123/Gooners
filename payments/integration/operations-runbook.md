# Operations runbook

This is how goonersPAY is run day to day once merchants are live: what runs by itself, which files operations imports, what to alert on, and what to do when something goes wrong. Commands run in the platform's container, with the same environment as `platform serve`:

```bash
docker compose exec platform platform recon-exceptions -tenant 00000000-0000-4000-8000-000000000001
```

Every command that changes access or money needs `-reason` and records who ran it. Both go to the `ops_audit` table, together with the partner API calls that change access (for example a terminal revoked through the API is recorded as `api:ak_…`).

Who ran it comes from the company's identity provider. Run `platform login` once per session (the provider's device login; the token lasts about an hour), and check it with `platform whoami`. The commands then record your verified e-mail. `-actor`, shown below, is optional, and if given must be that e-mail. Production refuses commands without the login. Outside production, without `OPERATOR_OIDC_ISSUER`, `-actor` is taken as typed.

**The back-office.** The daily decisions also have a web screen at `OPS_PUBLIC_URL`, behind the same identity provider ([integration points #24](integration-points.md#8-operations)). It shows a queue per partner and decides KYB, compliance cases, fraud reviews and reconciliation exceptions. It also shows each chargeback's case, to print and file with the sponsor (§4.6). It also registers partners' signing keys, revokes keys and terminals, and searches and verifies the audit trail. It runs the same code as the commands and records your verified e-mail the same way, so each procedure below applies whichever you use, and this work needs no database credentials. Issuing API keys, imports and manual postings (`recon-allocate`, `write-off`) stay in the commands. A session lasts at most eight hours and ends after 30 minutes without use; *Sair* ends it at once.

## 1. Daily schedule (Brasília time)

| When | What | How |
|------|------|-----|
| Every minute | Payments, cancellations and refunds a stopped server left halfway (§4.17), Pix whose notification never came (§4.8), Pix charges nobody paid in time and Pix no sale was waiting for (§4.18), crypto deposits and the sale of crypto payments, payouts, trades and transfers whose outcome nobody told (§4.19), scheduled receivable releases, standing payouts whose time has come, receipts the signer owes, dispute deadlines and their two reminders (§4.6), recovery of what merchants owe (from their wallets, then their reserves), reserves past their 90 days | `platform serve`. One replica runs them at a time (lease in `job_leases`) |
| Every minute, on every replica | A test sale through every site of every card route that has one (§4.24) | `platform serve`, for the routes with a `test_sale` |
| Every minute, and all of it at 05:00 | The ledger's invariants (§4.25): L3 to L6 from its balances, and once a night all nine from every posting | Automatic. After a manual posting, or whenever you like, `platform verify-ledger` asks all nine (exit 1 on a violation) |
| Every hour | The audit trail: its new rows to write-once storage, and its head signed and published (§6) | Automatic. `platform audit-verify` compares the trail with what was published; so does the job `audit-trail`, every night from 03:00 |
| 06:00 | Pix reconciliation of the previous day against `GET /pix`, and a look at every Pix of the last 100 days with a return, for returns nobody told the platform about | Automatic. Re-run the first with `platform recon-pix -tenant … -date YYYY-MM-DD` |
| When the sponsor's settlement report arrives | Card settlement reconciliation | `platform recon-card -tenant … -report <report id> -date … -file report.csv` |
| When the sponsor's chargeback file arrives | Chargeback intake and outcomes | `platform disputes-import -tenant … -file chargebacks.csv` |
| 02:00 | Custody reconciliation: the balances at each exchange and at the currency provider against the ledger ([09 §8](../docs/09-digital-assets-international-b3.md#8-operations-and-what-is-left)) | Automatic. Re-run with `platform recon-custody`; exceptions under the platform tenant `00000000-0000-0000-0000-000000000000` |
| 03:00 | Deletes what need not be kept any longer: the numbers of cards without a sale for 540 days, the documents of disputes that ended 180 days ago, webhooks after 30 days, old fraud assessments and names in crypto transfers | Automatic (`retention` in `goonerspay_daily_job_age_seconds`) |
| 04:00 | Merchants' dispute ratios against the schemes' programmes, fraud spikes and ticket shifts; those that need it are advanced less (§4.14). A few merchants' CNPJ registrations are also read again each minute, so each is checked about every 30 days | Automatic; `platform downgrades -tenant …` lists the open reasons |
| First days of the month | Last month's DeCripto written for review (§4.10) | Automatic; `platform decripto -month YYYY-MM` writes the file |
| By the last business day of the month | File last month's DeCripto at the Coleta Nacional (§4.10) | e-CAC with the company's e-CNPJ; then `platform decripto-filed` |
| 09:00 | Work the exception queue (§5), the platform tenant's included | Back-office › Conciliação, or `platform recon-exceptions -tenant …` |
| Every minute; decided the same day | Deposits held by the screening of their senders, travel-rule reviews (§4.12) | Back-office › Compliance, or `platform compliance-cases -tenant …`; held deposits whose screening failed are re-screened every ten minutes by the job |
| 10:00 | File the answers to disputes with the sponsor, and call the merchants who have not answered (§4.6) | Back-office › Contestações, or `platform disputes-list -tenant …` (then `-view unanswered`) |
| Daily | Safeguarding: reserve vs the CCME statement and Selic custody ([04 §3.6](../docs/04-serverless-backend.md#36-safeguarding-reconciliation)) | Treasury |

## 2. Import formats

Sponsors deliver settlement and chargeback data in their own formats (fixed-width files, EDI, a portal export or an API). Each sponsor gets a small converter to the two CSV formats below, which are the platform's contract. Amounts are integer centavos. Files are UTF-8 with a header line.

### 2.1 Settlement report

```csv
record_type,brand,rrn,auth_code,amount,interchange,scheme_fees,net,case_id
sale,visa,000000000123,A1B2C3,12990,210,16,12764,
refund,visa,000000000456,,990,,,-990,
chargeback,visa,000000000123,,12990,,,-12990,VCR-2026-11-0458812
chargeback_reversal,visa,000000000123,,12990,,,12990,VCR-2026-11-0458812
```

| Column | Meaning |
|--------|---------|
| `record_type` | `sale`, `refund`, `chargeback` or `chargeback_reversal` |
| `brand` | `visa`, `mastercard`, `elo` |
| `rrn`, `auth_code` | DE 37 and DE 38 of the original authorization, used to match |
| `amount` | Gross amount of the transaction |
| `interchange`, `scheme_fees` | Actual costs (sales). The differences with the estimates booked at capture are posted as true-ups |
| `net` | Signed effect on the cash settled: positive for sales and reversals, negative for refunds and chargebacks. For a sale, `net = amount − interchange − scheme_fees` |
| `case_id` | Network case ID of a chargeback or its reversal |

The report ID passed to `recon-card` must be unique per report: it is the idempotency key of the settlement journal, so the same report is never posted twice. One journal per report posts the cash received, clears the scheme receivables and payables it settles, and posts the interchange and scheme-fee true-ups. Anything that does not match waits in `liability.recon_suspense` with an exception (§5).

### 2.2 Chargeback notices

```csv
event,scheme,network_case_id,reason_code,category,amount,rrn,auth_code,evidence_due_at
opened,visa,VCR-2026-11-0458812,10.4,fraud,12990,000000000123,A1B2C3,2026-11-18T23:59:59Z
pre_arbitration,visa,VCR-2026-11-0458812,,,,,,
won,visa,VCR-2026-11-0458812,,,12990,,,
lost,mastercard,MC-2026-0002211,,,,,,
```

`category` is `fraud`, `authorization`, `processing_error` or `consumer_dispute`. `evidence_due_at` is the merchant's deadline (RFC 3339), set a few days before the sponsor's so operations has time to file. A `won` line may name the `amount` that came back. Without one it is what the answer contested, or the whole amount when the issuer withdrew the chargeback before there was an answer. Each notice applies once: importing the same file again only applies the lines that failed the first time.

## 3. Alerts

The platform serves Prometheus metrics on `METRICS_ADDR` (internal network only).

| Metric | Alert when | First response |
|--------|------------|----------------|
| `goonerspay_ledger_violations_total` by `invariant` | Any rise: **page** | §4.25: the ledger contradicts itself, or it and the sales say different things |
| `goonerspay_daily_job_age_seconds` by `job` | Above 93600 (26 hours) | A job of §1 that runs once a day has not ended well since yesterday. It is tried again every minute: its error is in the log, `daily job` with the `job`'s name |
| `goonerspay_safeguarding_headroom_centavos` | Below 3% of client liabilities; **page** at zero | Treasury tops up the reserve (`safeguard_topup`). At zero L5 is violated: an e-money incident for the BCB |
| `goonerspay_reversal_queue_depth` | Above 0 for 10 minutes | Card host unreachable or refusing reversals. Check route health in the logs and call the sponsor's NOC. Reversals keep retrying by themselves |
| `goonerspay_test_sale_age_seconds` by `route`, `site` | Above 180: **page** | §4.24: nothing that worked has gone through this site for three minutes. With the other site well, sales go on there |
| `goonerspay_card_authorizations_total` with `outcome` `timeout`, `not_sent` or `given_up` | More than 1% of authorizations over 5 minutes | `timeout`, `not_sent` (no route could take the sale): as for the reversal queue. The router moves traffic to a healthy route if there is one. `given_up`: the platform could not write the sale, see 5xx below |
| `goonerspay_card_sale_own_seconds` | p99 above 0.12 for 5 minutes | §4.24, *Following one sale*: which step takes the time. Usually the database or the key service |
| `goonerspay_card_host_seconds` by `site`, `message` | p99 above 1.5 s for 5 minutes | The card host is slow: tell the sponsor's NOC, with the site and since when |
| `goonerspay_http_requests_total` with `code` 5xx | More than 1% of requests over 5 minutes | Incident. Check the database (`/readyz`) and the logs by `request_id` |
| `goonerspay_refunds_unanswered` by `method` | Above 0 for 10 minutes | §4.17: refunds without an answer for over half an hour. The merchants' money is set aside meanwhile |
| `goonerspay_pix_list_age_seconds` | Above 600 | §4.8: the PSP's list of received Pix cannot be read. A Pix whose notification is lost stays unseen meanwhile |
| `goonerspay_pix_found_total` | More than a few an hour | §4.8: notifications are being lost |
| `goonerspay_pix_charges_overdue` | Above 0 for 10 minutes | §4.18: the PSP does not end charges whose time is over |
| `goonerspay_pix_returns_unanswered` | Above 0 for 10 minutes | §4.18: a Pix that arrived too late is not back with its payer after half an hour |
| `goonerspay_pix_late_total` by `cause` | Above its weekly baseline | `canceled`: merchants cancel while customers are paying. `paid_twice`: customers do not see that the first one went through |
| `goonerspay_payments_interrupted` by `channel` | Above 0 for 10 minutes | §4.17: the job that ends them is not running, or fails |
| `goonerspay_payments_given_up_total` by `reason` | `connection_lost` above 1% of card sales over an hour; any rise of `processing_error` | §4.17: approved cards that were given back because the terminal had left, or because the platform could not write the sale |
| `goonerspay_receipts_missing` | Above 0 for 15 minutes | The receipts' signer is down ([signer](hsm.md)), or does not sign kind 7712 (`SIGNER_KINDS`). Sales and payouts go on; receipts and the notes on them are signed when it is back, and a sale without one at 01:00 goes to the next day's statement |
| `goonerspay_nostr_late` by `relays` | `platform`: above 0 for 5 minutes. `named`: above 0 for a day | §4.20. `platform`: customers' QR codes find no receipt. `named`: a public mirror does not take the daily root or the audit trail's heads, or a merchant's own relay does not take its messages |
| `goonerspay_nostr_abandoned` by `relays` | Any rise that `goonerspay_nostr_too_large_total` does not explain | §4.20: copies were given up after 72 hours. Send them again once the relays are back |
| `goonerspay_nostr_too_large_total` | Never by itself | A merchant sold more than about 180 times in a day: its statement is read from the API, not from the relay ([03 §6.2](../docs/03-nostr-layer.md#62-formulas)) |
| `goonerspay_audit_chain_failures_total` | Any rise | §6: the audit trail was altered. A security incident |
| `goonerspay_audit_unpublished_seconds` | Above 7200 | §6: the hourly head is not being signed. The transparency signer is down, or does not sign kind 7716 (`SIGNER_KINDS`) |
| `goonerspay_audit_exports_total` with `result="error"` | Rising for an hour | §6: the audit trail's new rows do not reach the write-once storage |
| `goonerspay_webhook_delivery_seconds{attempt="first"}` | p99 above 5 s for 15 minutes | Either the platform sends too late (is its database slow? is a replica down?), or a busy partner's server takes long to answer: the steps `webhook …` in the traces show which. One slow server holds up only its own events |
| `goonerspay_receipt_publish_seconds` | p95 above 3 s for 15 minutes | §4.20: the platform's relays are slow or one of them is down |
| `goonerspay_payout_seconds` | p95 above 10 s for 15 minutes | The bank is slow to confirm. Nothing is lost: §4.19 has those without an answer |
| `goonerspay_trace_spans_total{result="dropped"}` | Rising for an hour | The traces' collector is down or refuses them (the log says which). Nothing else is affected |
| `goonerspay_webhook_backlog`, `goonerspay_webhook_abandoned` | Backlog growing for 15 minutes; any new abandoned delivery | A partner's server is away or too slow: `webhook delivery failed` in the log names the endpoint. Tell the partner. An endpoint that does not answer is tried again every minute at most, and gets everything when it is back; what has failed for 72 hours is given up, and the partner can have it replayed for 30 days |
| `goonerspay_recon_exceptions_open` | Any, at 09:00 | Work the queue (§5) |
| `goonerspay_recon_suspense_centavos` | Not zero at the end of the day | Allocate it (§5) |
| `goonerspay_merchant_shortfall_centavos` | Growing day over day | Risk review of the merchants that owe money (§4.6, §4.7) |
| `goonerspay_disputes_unfiled` | Above 0 on a business day | §4.6: answers to disputes that have not gone to the sponsor for over 24 hours. After the sponsor's deadline the money is lost |
| `goonerspay_disputes_unanswered` | Any, at 10:00 | §4.6: call the merchant. Four fifths of the time to answer have passed |
| `goonerspay_pix_med_returns_total` | Any | Risk review of the merchant (§4.7) |
| `goonerspay_risk_reviews_open`, `goonerspay_terminals_frozen` | A review older than one business day; any frozen terminal | Work the review (§4.9): the merchant's money or till waits on it |
| `goonerspay_address_screenings_total{result="error"}`, `goonerspay_address_screening_hits_24h` | Any error for 5 minutes (withdrawals are refused and deposits held meanwhile); any hit | A stale list or a provider down: check the lists' refresh in the logs (§4.11). A hit on a withdrawal: §4.11; on a deposit sender (`purpose="deposit_sender"`): §4.12 |
| `goonerspay_compliance_held_deposits`, `goonerspay_compliance_cases_open` | Any held deposit for 4 hours; any open case at the end of the day | §4.12 |
| `goonerspay_deposit_screenings_total{verdict="screening_failed"}`, `goonerspay_deposits_unscreened` | Any for 15 minutes | A sender lookup is down (the node, Esplora, the provider): the logs name it. Deposits wait meanwhile and are re-screened once it is back. The second counts those not finished after 15 minutes |
| `goonerspay_outcomes_unknown` by `kind` | Above 0 for 10 minutes | §4.19: a payout, a trade, a withdrawal, a payment abroad or an order at B3 has had no outcome for over half an hour (a day, for a transfer the venue has accepted). The merchant's money is set aside meanwhile |
| `goonerspay_travel_rule_refusals_24h{status="unreachable"}` | Above 3 in an hour | The travel-rule network or its adapter is down: withdrawals to other providers are refused meanwhile (§4.13) |
| `goonerspay_name_screenings_total{result="error"}` | Any for 15 minutes | The SDN list is stale or unreadable: withdrawals with travel-rule data are refused and deposits with an originator held meanwhile (§4.11) |
| `goonerspay_root_rebinds_waiting` | Above 0 for 30 minutes | §4.15: a second operator has to decide; if the key is compromised the merchant's payouts wait on it |
| `goonerspay_app_version_refusals_total` | Rising with no block set in the last days | §4.16: many phones still run a stopped version, or an app release says the wrong version: check `app-versions` |
| `goonerspay_app_versions_stopped` | A block older than 30 days | §4.16: lift it when nobody runs the version any more, so the list stays readable |
| `goonerspay_risk_downgrades_open` | A reason older than two business days | §4.14: the merchant is advanced less until someone looks |
| `goonerspay_merchants_over_dispute_threshold` | Any | The scheme can identify this merchant: restrict it (§4.2) or agree a remediation plan with the sponsor the same day |
| `goonerspay_dispute_ratio_bps` by `programme` | Above 30 (0.30%: 60% of the 0.50% Visa allows an acquirer), or `card_testing` above its weekly baseline | The schemes watch the acquirer's portfolio too: find the merchants that weigh most in `merchant_monitoring` |
| `goonerspay_reserve_mismatch_centavos` | Not zero for 5 minutes | The reserve accounts and their lots disagree: look for `settle reserves` errors in the logs before anything else touches the merchant |
| `goonerspay_api_keys_expiring_14d` | Above 0 | Issue the partner's replacement key and agree when the old one lapses (§4.5) |
| `goonerspay_signatures_refused_total` | Any rise | §4.5: a partner's server asked for money to leave without a valid signature. The log has the partner, the API key and the reason. Ask the partner whether it was theirs: if not, somebody has their API key |
| `goonerspay_decripto_unfiled` | Above 0 five business days before the deadline | File it (§4.10) |
| `goonerspay_risk_assessments_total` by `action` | Declines or holds above their weekly baseline | A new attack, or a rule misfiring on honest sales: read `goonerspay_risk_signals_total` by `signal`, and move a misfiring rule to shadow (`RISK_MODE=shadow`) while it is fixed |

## 4. Procedures

### 4.1 KYB approval

In production a merchant is created as `kyb_in_review` and cannot take payments. Within a minute the platform checks it ([04 §2.5](../docs/04-serverless-backend.md#25-workflows)):

- It reads the CNPJ's registration at the Receita Federal (`KYB_REGISTRY`).
- It compares the legal name, the city and the representatives with what was declared. Representatives are matched by name and the CPF digits the registry publishes.
- It screens every name against the sanctions lists: the company, its trade name, its partners and the representatives.

The result is on the merchant. Partners see `kyb.outcome` and the findings they can act on. Operators see everything on the merchant's page in the back-office (*Lojistas e KYB*), or with `platform kyb`:

```bash
platform kyb -tenant T -merchant mer_…            # registry data, every finding, the screening
```

- **approved**: with `KYB_AUTO_APPROVE=on` the merchant is already active. Otherwise activate it (below).
- **review**: people decide. A high-risk MCC, a company opened less than 180 days ago, a suspended CNPJ, a name or a representative the registry does not show, a CNPJ the registry does not have, or an individual (CPF), whose identity is checked with documents and liveness. The open registry is loaded once a month, so look up a CNPJ it does not have at the Receita Federal itself (*Comprovante de Inscrição e de Situação Cadastral*): a new company is there, a wrong number is not. Once approved, the monthly re-read (§1) compares the company with what was declared as soon as the registry has it. A name on a sanctions list also opens a compliance case (`kind: merchant_kyb`, §4.11). Compliance closes it, and only then is the merchant decided.
- **rejected**: the CNPJ is closed, unfit or null. Close the merchant after reading the result.

A registry that does not answer is retried every ten minutes; nothing is decided without it. Once the partner corrects the data, or the registry is updated, ask for a fresh check (*Verificar de novo* on the merchant's page):

```bash
platform kyb-recheck -tenant T -merchant mer_… -reason "representative corrected" -actor ana@goonerspay.example
```

To decide, use the buttons on the merchant's page (each asks for the reason), or:

```bash
platform merchant-status -tenant T -merchant mer_… -status active -reason "KYB case 2026-0042 approved" -actor ana@goonerspay.example
platform merchant-status -tenant T -merchant mer_… -status closed -reason "KYB case 2026-0043 rejected: UBO not verified" -actor ana@goonerspay.example
```

The partner receives `merchant.kyb.approved` or `merchant.kyb.rejected`. Before either, a `review` with findings the partner can fix sends `merchant.kyb.action_required` with those findings.

### 4.2 Restricting and reactivating a merchant

| Status | New payments | Payouts | Refunds, disputes, MED | Terminals |
|--------|:------------:|:-------:|:----------------------:|:---------:|
| `kyb_in_review` | no | no | n/a | can be registered |
| `active` | yes | yes | yes | yes |
| `restricted` | no | no (the balance is held) | yes | kept, but authorizations are refused |
| `closed` | no | no | disputes and MED still debit (as owed) | revoked |

Restrict on risk signals (VAMP ratio, MED returns, a fraud report), then lift it once the review clears. Both send `merchant.status_changed`.

### 4.3 Closing a merchant

A closed merchant never opens again, and its account neither pays nor receives. So it may have nothing left with the platform: no money, crypto, foreign currency or shares, no open dispute, and no payment, refund, payout, conversion, withdrawal or order under way. Otherwise the platform refuses to close it and says what is still there. Restrict it if it should stop selling now, pay out or sell what it has, and wait for the rest to settle.

Chargebacks can still arrive for months after closing. They are booked as owed by the merchant (`asset.merchant_recoverable.*`). When collection fails, write the amount off as a loss:

```bash
platform write-off -tenant T -merchant mer_… -reason "closed 2026-08; collection exhausted, case 77" -actor ana@goonerspay.example
```

### 4.4 Lost or stolen device

**A phone that runs the app.** Whoever is at the shop can stop it at once from any other phone of the shop, in *Aparelhos*: tell them that first ([02 §8.10](../docs/02-api-reference.md#810-stopping-a-phone)). If there is no other phone, the partner stops it in the console (*Terminais e aparelhos*, *Celulares da loja*) or through the API, and operations on the merchant's page in the back-office (*Parar*) or with:

```bash
platform device-revoke -tenant T -device dev_01JB9C4D5E6F7G8H9J0K1M2N3P -reason "reported stolen, ticket 512" -actor ana@goonerspay.example
```

It stops selling, refunding and sending money at that moment, enrollment codes it made are void, and a standing payout it had set up ends. Then look at what left the merchant's account since it was lost: a payout sent before that is not undone.

- **Payouts wait** when another phone of the shop stopped it, until the owner confirms on their own phone, and for 24 hours at most. The merchant's page says so (*Saídas de dinheiro paradas*). Do not shorten it for a caller: it is there in case the phone that did the stopping is the stolen one. When the partner or operations stops a phone, nothing waits.
- **It turned up.** The owner gives it back in *Aparelhos* (*Devolver*) or adds it again. If it is the owner's own phone, it comes back with a new enrollment code, made on another phone of the shop or by the partner, and keeps the root key.
- **Nobody at the shop stopped it.** The merchant gets a message for each phone that stops. If they did not expect it, take it as a stolen phone that is putting the others out: stop the one that did it (`revoked_by_device`), and the owner gives the others back.

If it was the **owner's phone** and they have the root key on paper, or a copy of it and its password, they need no operator: the partner issues a code (console, *Terminais e aparelhos*), and on the new phone the owner taps *Sou o dono e perdi o outro celular* and types the key or opens the copy. Without either: §4.15.

**A card reader without the app** is stopped by its terminal, by the partner (`POST /v1/terminals/{id}/revoke` with a `reason`) or by operations (*Chaves e terminais*, or the command below). Its certificate stops authenticating and its ID takes no authorizations. Register a new terminal for the replacement. If the terminal is a phone's, the phone stops with it.

```bash
platform terminal-revoke -tenant T -terminal T7Q2M9KX -reason "reported stolen, ticket 512" -actor ana@goonerspay.example
```

### 4.5 API keys, signing keys and webhook secrets

```bash
platform apikey-list -tenant T                                   # find the key's ak_ ID by name; expires_at shows when it lapses
platform apikey-revoke -tenant T -id ak_3f9a… -reason "key in a public log" -actor ana@goonerspay.example
platform apikey -tenant T -name integration -scopes payments:read,payments:write -live -expires 8760h
```

The back-office (*Chaves e terminais*) lists the keys and revokes them; issuing stays in the command, which shows the key once. Revocation takes effect on the next request. Keys expire after a year unless issued with `-expires 0`; before one lapses (`goonerspay_api_keys_expiring_14d`), issue the replacement and agree with the partner when the old one stops. An API key alone neither takes money out of a merchant nor moves it to another (below), but it reads the merchants' data, refunds sales and trades balances: revoke a leaked one at once.

**A partner's signing key** ([02 §1.7](../docs/02-api-reference.md#17-signed-requests)) is what lets its servers take money out: payouts, withdrawals, payments abroad, transfers and enrollment codes. Whoever gets a key of their own registered in a partner's name needs only an API key for the rest. So the partner says which key is theirs, on a call that you make:

1. The partner sends the public key, by any way. It is no secret, but it can be swapped on its way.
2. In *Chaves e terminais*, *Registrar uma chave*: say what it is for, paste it, *Ver o código*. Call the partner at a number that was on file before, and have them read the ID they computed. If theirs is another one, do not register the key, and tell them.
3. Say how they confirmed it, then *Registrar*. The partner's webhook gets `signing_key.registered`.

```bash
platform signing-key -tenant T -name "payouts server" -key signing.pub.pem          # shows the ID and registers nothing
platform signing-key -tenant T -name "payouts server" -key signing.pub.pem -reason "called the number on file, Ana read the ID" -actor ana@goonerspay.example
platform signing-key-list -tenant T
platform signing-key-revoke -tenant T -id sig_3457… -reason "server replaced" -actor ana@goonerspay.example
```

A partner that replaces its key has the new one registered first, and the old one revoked once its servers sign with the new one. A private key that leaked is revoked at once, although the partner then sends no money until the next one is registered. A revoked key never comes back: the partner makes another pair.

**After a signing key leaked**, look for standing payouts too. One set up with it goes on paying by itself, to whatever Pix key it names, whether or not the signing key still works. List them, look at the ones set up since the leak (`created_by` is the API key that asked), and have the partner check those with each merchant. The partner cancels a wrong one; so can you, here or on the merchant's page in the back-office (*Saque programado*, *Parar*):

```bash
platform payout-schedules -tenant T                              # the active ones of every merchant; -merchant ID for all that one had
platform payout-schedule-stop -tenant T -id psch_01JBK7M9N0P1Q2R3S4T5V6W7X8 -reason "the merchant does not know the Pix key" -actor ana@goonerspay.example
```

A merchant who calls about one it did not ask for is the same case. It got a message, with the key, the moment the payout was set up.

A leaked webhook secret is rotated by the partner, or by operations with the partner's key, with no overlap: `POST /v1/webhook-endpoints/{id}/rotate-secret {"overlap_hours": 0}`; a planned rotation keeps the default 24 hours, during which deliveries carry both signatures.

### 4.6 Chargebacks

1. **Intake.** `disputes-import` opens the dispute and posts the `chargeback` journal at once: the scheme takes the money from the acquirer, so the platform takes it from the merchant's balance. Whatever the balance cannot cover is booked as owed and recovered automatically from the merchant's next credits, before the merchant can take any of them out. The partner receives `dispute.opened`. Refunds on the payment are refused while the dispute is open, because the cardholder already has the money back.
2. **Merchant response.** The partner answers through the API, adding documents if the merchant has any (`POST /v1/disputes/{id}/files`, then `/evidence` with `submit: true`), or gives the amount up (`/accept`). The dispute shows the evidence the platform already holds and what an answer would rest on ([01 §7.2](../docs/01-acquiring-engine.md#72-automated-evidence)). Reminders go out when half and when four fifths of the time have passed; after the second one the dispute shows under *Esperando a loja* in the work queue: call the merchant. At the deadline a saved draft is sent as it is, and a dispute without one is accepted.
3. **Answers of the platform's own.** When the customer had got the money back before the chargeback (a refund, a cancellation, an earlier dispute), the platform contests that part whatever the merchant does. These cases wait to be filed like any other: look at the refund's RRN and authorization code in the evidence, which is what the issuer needs to find it.
4. **Filing.** Every morning, open *Contestações* › *A enviar ao patrocinador*. Print the case or save it as a PDF, download the documents, and file them through the sponsor's portal or API, which reaches Visa Resolve Online or Mastercom. Then note the sponsor's reference with *Marcar como enviada* (audited; the reference can be corrected later). By command: `disputes-list`, `dispute-show -id …` (everything but the documents, which only the back-office and the API download) and `dispute-filed -id … -reference …`.
5. **Outcome.** The sponsor's file reports `won`, `lost` or `pre_arbitration`. A win credits the merchant (`chargeback_won`) and books the amount as owed back by the scheme, which the `chargeback_reversal` line of a later settlement report clears. A loss needs no posting: the money was already taken. After a `pre_arbitration`, decide with the sponsor whether the case is worth arbitration, whose fees the loser pays; the platform waits for the line that says how it ended.

A chargeback on an approval that never became a sale (the platform had already reversed it) cannot be imported: nothing was taken for it. Answer it with the sponsor, with the reversal's RRN, and note it in the ticket.

### 4.7 Pix returned under the MED

When the payer's PSP returns a Pix under the Mecanismo Especial de Devolução (fraud claim `MED_FRAUDE`, operational failure `MED_OPERACIONAL`), the devolução appears on the original Pix and reaches the platform through the webhook or, when that is lost, through the daily look at the Pix of the last 100 days. The platform debits the merchant (whatever the balance cannot cover is booked as owed), marks the payment refunded and sends `payment_intent.med_returned`. Operations then reviews the merchant: repeated MED fraud returns are a reason to restrict it (§4.2). The precautionary block (*bloqueio cautelar*) that precedes a MED return happens at the PSP and is not visible through API Pix.

### 4.8 Pix webhooks not arriving

Every minute the platform reads the PSP's list of received Pix and books those it was not told about, so a customer at the counter waits a minute or two instead of a second. `goonerspay_pix_found_total` counts them. Check the listener's certificate and the URL registered with `PUT /webhook/{chave}` (it is re-registered at every start).

If the list cannot be read either (`goonerspay_pix_list_age_seconds`), the PSP's API is down for the platform: read the reason in the logs (`book Pix without a notification`) and open a ticket. When it is back, the platform catches up with the last seven days by itself, and reconciles the days it missed the next time it is past 06:00. For anything older, run the reconciliation of that day:

```bash
platform recon-pix -tenant T -date YYYY-MM-DD
```

### 4.9 Fraud shield reviews

The fraud shield ([07 §3](../docs/07-enhancements.md#3-autonomous-fraud-shield)) holds the money of a sale it doubts, or freezes a terminal it believes compromised, and opens a review. List them in the back-office (*Revisões de fraude*, with a button for each resolution) or with `GET /v1/risk/reviews` (key with `risk:read`). Each shows the action, both scores and the signal codes; the payment, its journal entries (`GET /v1/payment-intents/{id}/journal`) and the merchant's history give the rest. Call the merchant when in doubt: a till that sold to the same card five times may be a regular customer.

- Genuine: `POST /v1/risk/reviews/{id}/resolve` with `{"resolution": "release", "note": "…"}`. The held money settles on its schedule; a terminal frozen by the review sells again.
- Fraud: `{"resolution": "fraud", "note": "…"}`. The money stays held to cover the chargeback (the refund or chargeback, once booked, releases it to settle on schedule); a terminal frozen by the review is revoked (the merchant re-enrolls the phone after a check, §4.4). Refund the cardholder when the issuer asks, and consider restricting the merchant (§4.2).

Both are audited. A step-up (the card asked for its PIN) and a plain decline need no review: no money moved.

### 4.10 Filing the DeCripto

The DeCripto ([09 §6.3](../docs/09-digital-assets-international-b3.md#63-reporting-crypto-to-the-receita-federal)) of each month is due by the last business day of the next, 23:59:59 Brasília. The platform writes it on the first days of the month.

1. `platform decripto -month 2026-10 -out decripto-2026-10.txt` writes the file and prints the count and total of each record type, the SHA-256 and any warnings. Resolve every warning first: a trade or withdrawal without an outcome (settle it, §4.19, and write the file again), a withdrawal without a value in reais (value it at the market of that day and add it), a CNPJ with letters (check that the Coleta Nacional's validator takes it: the manual still says digits only). For a December's file, also check the two points of [09 §6.3](../docs/09-digital-assets-international-b3.md#63-reporting-crypto-to-the-receita-federal): no client whose controllers abroad the CARF would report, and no tax residence of the platform outside Brazil.
2. Validate and transmit the file in the Coleta Nacional (e-CAC), with the company's e-CNPJ certificate. A file too large to validate can be split by the manual's rule (each part with its own 0000 and 9999, no operation split).
3. `platform decripto-filed -month 2026-10 -sha256 <as printed> -receipt <receipt number> -actor you@goonerspay.example`. The month is then never rewritten; a correction is a rectifying file prepared by hand from the stored one.

### 4.11 A withdrawal address refused by sanctions screening

A hit refuses the withdrawal before anything moves and records it in `address_screenings` (`result = 'hit'`), with the lists or provider that matched; the partner receives `compliance.address_refused`. Do not tell the merchant which list matched. Compliance reviews the merchant's activity the same day, decides whether a report to the COAF is due, and records the decision. A false positive (an address wrongly listed) is cleared only by the list's owner or the provider; the platform keeps refusing until then.

When screening errors (`result = 'error'`), withdrawals are refused with `503`: a list older than 72 hours, a list source that cannot be read, or the provider down. Fix the source (the logs say which); the next refresh, every six hours, or a restart reloads the lists.

### 4.12 A held crypto deposit

A deposit whose sender is on a sanctions list (`sanctions_hit`), or whose senders could not be screened (`screening_failed`), is held: the coins are booked to `liability.compliance_hold.<asset>`, the charge waits and the merchant's terminal says the payment is being checked. Nothing tells the merchant or the customer why, and nobody may (Law 9.613/1998, art. 11).

1. Open the case: Back-office › Compliance, or `platform compliance-cases -tenant T` (the platform tenant `00000000-0000-0000-0000-000000000000` holds the deposits no charge matches). The case lists the transaction, the senders, the matches and any errors.
2. `screening_failed`: the job screens it again every ten minutes once the lookup or the list is back, and releases it if every sender is clear. Release it by hand only after screening the senders yourself, and say how in the note.
3. `sanctions_hit`: compare the match with the list's entry (the address, the asset, the program). `name_match` (a payer or an originator whose name is on the list): namesakes are common; compare the document, the date and place of birth and the country with the list's entry before deciding, and say what you compared in the note. A deposit held because the name could not be screened is not released by the job: decide it by hand. A **possible match** (the case's `possible` list: a name that only resembles a listed one, by one letter, a transliteration or a partial name) is decided the same way. Releasing or closing it clears that name for that entry in the tenant, so the same person is not flagged again for it. Block when in doubt; an exact match is never cleared. A false positive (the list's own error, or an entry since removed): release, with the evidence in the note; the charge settles for the intent's amount.
4. A real match: block. The coins stay frozen in `liability.compliance_hold`; they are never returned to the sender, and the charge is canceled. The same day, report the frozen assets to the Ministry of Justice and Public Security as Law 13.810/2019 and Resolution BCB 44/2020 require, and file the communication to the COAF (Siscoaf); record both protocol numbers in the case's note trail (the decision note says what was done; add the protocols to the ticket).
5. Every decision is `platform compliance-decide -tenant T -case cc_… -action release|block -reason "…" -actor you@goonerspay.example`, or the back-office's buttons; the decision, its author and the note are kept.

A blocked deposit is released only by a court order or the Ministry's instruction: the case's decision is final in the platform; the release is a manual journal with the order's reference, approved by two people.

Travel-rule reviews (`originator_missing`, `beneficiary_mismatch`) hold nothing. Ask the merchant who paid (or why the beneficiary named by the other provider is not them), record the answer, and close the case. A review closes by itself when the other provider's message arrives.

### 4.13 Travel-rule refusals

A withdrawal to another provider goes only after that provider accepts the travel-rule message. `422 travel_rule_rejected` carries its reason (an unknown account, a name that does not match its customer): the merchant corrects the beneficiary or the provider, nothing moved. `503` means the network or the receiving provider did not answer: retry later; if a provider never answers, it may not be on any travel-rule network yet, and the merchant must send to a wallet they own instead. Report recurring difficulties with a counterparty to the Central Bank as Resolution BCB 520/2025 asks. Every attempt is in `travel_rule_messages` (Console › Compliance › Regra de viagem).

### 4.14 A merchant advanced less

The platform lowers a merchant's risk tier one level for each open reason: it advances less and holds more in reserve ([07 §1.4](../docs/07-enhancements.md#14-eligibility-limits-and-reserves)). The merchant keeps selling, and sales past its limit settle on their normal dates. The back-office shows the open reasons under *Revisões de fraude* and on each merchant's page; the partner sees them in `risk_reasons` and gets `account.reserve.changed`.

| Reason | Look at | Close it when |
|--------|---------|---------------|
| `dispute_ratio` | The month's disputes: one product, one terminal, one kind of buyer? | The cause is gone (a faulty batch refunded, a clearer statement descriptor). A pattern calls for a restriction (§4.2) |
| `fraud_spike` | The cards and terminals of the sales confirmed as fraud | The terminals involved are revoked and the week after is clean |
| `ticket_shift` | Ask the merchant what changed; compare with its MCC | The new business is known, and its MCC and KYB still fit |
| `journal_fork` | The terminal's journal ([03 §7.1](../docs/03-nostr-layer.md#71-hash-chained-journal)): a copied key, a restored backup or a fault. The phone neither sells by card nor sends money | The phone is accounted for, and paired again with a new key. Its old terminal stays revoked |
| `kyb_change` | The difference shown, against the merchant's file | New partners passed KYB. A closed CNPJ calls for §4.3 |

```bash
platform merchant-risk -tenant T -merchant mer_…       # its tier, limit, reserve, reasons and ratios
platform downgrade-clear -tenant T -merchant mer_… -cause dispute_ratio -reason "supplier's faulty batch, all refunded" -actor ana@goonerspay.example
platform merchant-tier -tenant T -merchant mer_… -tier A -reason "two clean years" -actor ana@goonerspay.example
```

What you closed does not open the reason again; new events do. A new merchant starts at tier B or lower, and `merchant-tier` is how it moves up.

### 4.15 Replacing a lost or compromised root key

The root key decides which phones sell for a merchant and see its money ([03 §4.4](../docs/03-nostr-layer.md#44-recovery-compromise-and-rebinding)). An impostor who gets it replaced owns the account, so expect this procedure to be attacked: urgency, a "new phone number" and a caller who knows the CNPJ prove nothing.

1. **Is the key really gone?** An owner who has it on paper, or a copy of it and its password, needs no operator (§4.4).
2. **Identify the legal representative again**, as at KYB: liveness and document at the identity provider, and a one-time code to the phone in the KYB record, never to a number given now. Write down the references.
3. **Ask for the replacement.** *Lojistas* › the merchant › *Chave raiz e aparelhos*. Choose *Comprometida* if anyone else may have the key, or if you doubt it: money stops leaving at once. Sales go on.
4. **Another operator decides.** They call the representative on the KYB number themselves. Approving a compromised key's replacement revokes every phone of the merchant until step 6; approving a lost key's leaves them selling.
5. **Hand the code over** (*Gerar o código do aparelho novo*) while the representative has the new phone in hand. It lasts 15 minutes. Show it or say it; never send it by e-mail or through the person who called.
6. The app creates the new key, asks which phones stay, and shows the key to be written down. Payouts reopen 24 hours later (`ROOT_REBIND_HOLD`).

```bash
platform root-rebind -tenant T -merchant mer_… -cause compromised -reason "liveness 8812, RG and code to the KYB phone" -actor ana@goonerspay.example
platform root-rebind-decide -tenant T -rebind rkr_… -decision approve -reason "called the KYB number, ticket 640" -actor bruno@goonerspay.example
platform root-rebind-code -tenant T -rebind rkr_… -actor ana@goonerspay.example
platform root-rebinds -tenant T                        # those waiting; add -merchant for one merchant's history
```

If the owner says it was not them, at any point: ask for a new replacement as *compromised* (payouts stop again), restrict the merchant (§4.2) if money already left, and open a security incident. The operators, the evidence and the code's issue are in the audit trail (`merchant.root_rebind.*`, `enrollment_code.create`).

### 4.16 Stopping a compromised version

For a vulnerability in the app or in the card SDK: a vendor's advisory, a finding from the MPoC attestation service, or stolen signing keys. One operator is enough, because every minute counts; the audit trail (`app_version.block`) shows who did it and why.

1. **Which versions?** The vendor or the finding says it. *Versões do app* (or `platform app-versions`) lists what the phones run.
2. **How much to stop?**
   - *Sem cartão* (`no_card`), when the hole is in reading cards. The merchants keep selling by Pix. This is the only choice for a card SDK.
   - *Precisa atualizar* (`update`), when the app itself is unsafe: keys, sessions, the payout screen. The app shows only the update screen, so **publish the fixed build in its store first**, or merchants cannot sell at all. If you cannot wait for the stores, stop card sales now and require the update later.
3. **See how many phones stop** before confirming (*Ver quantos aparelhos param*, or `-dry-run`). A block with no first version (*Da versão*) also stops the phones that do not say what they run.
4. **Stop it.** It is in force on every server within 15 seconds. Sales under way can finish or be canceled.
5. **Tell the merchants** what happened and what to do, and open a security incident. If cards may be exposed, the acquirer and the MPoC lab have deadlines of their own.
6. **Lift it** when the fix is checked: after a new SDK ships, the block stays on the old versions only. Card sales come back on each phone at its next login, within 15 minutes.

```bash
platform app-versions                                  # what the phones run, and the blocks in force
platform app-block -component acme-mpoc -to 2.3.1 -effect no_card -dry-run -reason "vendor advisory 12" -actor ana@goonerspay.example
platform app-block -component acme-mpoc -to 2.3.1 -effect no_card -reason "vendor advisory 12" -actor ana@goonerspay.example
platform app-block -component android -to 141 -effect update -reason "session token in the log" -actor ana@goonerspay.example
platform app-unblock -block vbl_… -reason "2.3.2 verified, ticket 702" -actor bruno@goonerspay.example
```

`-component` is `android` or `ios` (with the build number) or the card SDK's name (with its version). The header is the app's own word: a modified app can claim a good version, and App Attest and Play Integrity are what stop that one.

### 4.17 Money halfway: refunds without an answer, interrupted sales

The platform finishes these by itself, every minute. This is for when it does not, or when somebody asks where their money is.

**"The card was charged, but the app showed an error."** Open the payment (`GET /v1/payment-intents/{id}`, or the merchant's recent sales in the back-office):

| `status` | What happened | What to say |
|----------|---------------|-------------|
| `captured` | It is a sale. Only the answer was lost | The merchant keeps it, or cancels it the same day |
| `failed`, `connection_lost` | The phone lost its connection before the answer, so the approval was reversed | The amount leaves the customer's statement when their bank applies the reversal: minutes for most, a few days for some |
| `failed`, `processing_error` | The network did not answer, or a server stopped halfway. Reversed as well | The same |
| `processing` | Not decided yet. It ends within three minutes | Look again before charging a second time |

If a customer still sees the charge after a week, take the authorization's RRN to the sponsor: the reversal went out (`reversal_queue`, or `goonerspay_reversal_queue_depth` if it is still waiting), and the issuer has to apply it.

**A refund stays `pending`.** The merchant's wallet has already paid, and the customer has not been paid yet, or nobody confirmed it. **Never send the money again by hand**: the platform asks again under the same ID, and a transfer beside it pays the customer twice.

1. Read the reason in the logs (`resume refunds`).
2. *Pix* (`pix_return`): ask the PSP about the *devolução*. Its ID is the refund's in lower case without `re_`, on the original Pix's end-to-end ID. While the PSP is down or says `EM_PROCESSAMENTO`, there is nothing to do but wait and open a ticket. Once it answers `DEVOLVIDO` or `NAO_REALIZADO`, the refund ends within a minute.
3. *Card* (`card_credit`): the card vault, the card host or the database is unreachable. The refund goes on when it is back.

**`connection_lost` is rising.** Terminals leave before the answer. One merchant: its internet. Every merchant at once: something in front of the platform gives up sooner than the card network answers. No proxy or load balancer may cut `POST /v1/terminal/authorizations` before 30 seconds, and each must close its own request when the phone disconnects ([02 §4.5](../docs/02-api-reference.md#45-post-v1terminalauthorizations-card-present-cde)).

**`goonerspay_payments_interrupted` or `processing_error` is rising.** Servers stop in the middle of sales. Look for restarts and for a deploy that kills a server before its requests end (it needs 15 seconds after `SIGTERM`), and for database errors under `capture`.

### 4.18 Pix that no sale was waiting for

**After its payment had ended.** A customer can pay a Pix charge in the same second the merchant cancels it, or pay it twice. The platform never gives that money to the merchant: it sends it back to the payer by itself, tells the partner (`payment_intent.late_payment`) and shows it on the payment (`late_payments`). **Do not refund it by hand**, or the customer is paid twice.

- **"I paid and the shop says it was canceled."** Open the payment. `pending`: the bank is returning it. `returned`: it is in the account it came from; the customer's bank shows it as a *devolução*. An empty `late_payments` means that no Pix arrived for this payment: ask the customer for the receipt's end-to-end ID and look for it at the PSP.
- **`goonerspay_pix_returns_unanswered`.** The PSP does not end the devolução. The platform asks again every minute under the same ID. Read the reason in the logs (`send Pix back`) and open a ticket with the PSP.
- **`pix_not_returned` in the exception queue.** The payer's bank refused the money, usually because the account was closed, or the PSP refused to send it. It is in suspense. Ask the partner what the customer received:
  - The customer took the goods: give the money to the merchant with `platform recon-allocate -tenant T -amount N -to liability.merchant_wallet.mer_… -reason "…"`.
  - Otherwise pay the customer back another way, to an account in the same name and tax ID as the payer's, and allocate the amount to `asset.settlement_bank`.
- **`goonerspay_pix_charges_overdue`.** The PSP did not say whether a charge whose time is over was paid. Until it does, the payment stays `requires_action`. Read the reason in the logs (`end unpaid Pix charges`); it is usually the PSP's API, or a missing `cob.write` scope.

**With nobody's name on it** (`unidentified_pix`, platform tenant). A Pix says which charge or which shop's static code it pays in its `txid`. One whose `txid` is missing or unknown, that paid a closed shop's code, or that is above the most one payment may be, is no sale yet. Its money waits in the platform's own books. The exception says why, and what the payer wrote.

1. Look the Pix up at the PSP by its end-to-end ID, the exception's `reference`: who paid, from which bank, and when. A shop that misses a payment finds the same ID on its customer's receipt.
2. Record whose it is, which also closes the exception:

```bash
# Its payer's: the platform asks the PSP to pay it back
platform pix-decide -id E18236120202610291812s0a7f3c9b21 -as returned -reason "sent to the key by mistake, ticket 911" -actor ana@goonerspay.example
# A shop's: it becomes a sale, with its fee, its receipt and the partner's webhook
platform pix-decide -id E18236120202610291812s0a7f3c9b21 -as credited -merchant mer_… -reason "for order 7, the shop and the payer agree, ticket 911" -actor ana@goonerspay.example
# The platform's own, moved between its accounts
platform pix-decide -id E18236120202610291812s0a7f3c9b21 -as own -reason "reais for payouts" -actor ana@goonerspay.example
```

- **Credit it only when the shop and the payer say the same**, and never on the word of somebody who sent you a receipt: the money leaves for good with the shop's next payout. Otherwise return it.
- **Do not return it on the PSP's own screens.** `returned` uses one ID per Pix, so it never pays twice. A return made there anyway, or by the payer's bank (MED), is booked by itself, and closes the exception once nothing is left.
- **It comes back to the queue** when the payer's bank refuses the return. Ask the payer for another account in the same name and tax ID, pay it from there, and close it as `own` with that in the reason.
- **A shop's customer paid its static code twice, or the wrong amount.** That money is the shop's, and only the shop returns it, with a refund. The platform never does it by itself: anybody can make a second code with the same `txid`, pay it one centavo and wait for the money of a real sale.

### 4.19 Something without an outcome

The payout bank, an exchange, the currency provider or the broker was asked for something, and its answer never came. The merchant sees *Em processamento*, and what it gave is set aside. The platform asks again every minute and books the answer by itself ([09 §2.1](../docs/09-digital-assets-international-b3.md#21-when-a-venue-does-not-answer); for payouts, [02 §7.2](../docs/02-api-reference.md#72-post-v1payouts)). What it cannot find out comes here.

**Do not do it again at the venue, and do not give the merchant the money back with a journal.** If the first one turns out to have been done, either of these pays twice.

1. `platform outcomes` lists them, oldest first: the `kind`, the `id`, the `venue`, `what` was asked for, `since` when, and `look_for`, the numbers the venue knows it by.
2. Look for the `id` in the logs. When a venue is down, or its key may not read orders or withdrawals, everything asked of it stays open: fix that, and it ends by itself within minutes.
3. Otherwise find it on the venue's own screens, by `look_for`, then by amount and time. Kraken keeps no number of ours on a withdrawal. When it is not plain, ask the venue's support and wait for its answer.
4. Record what you found, in the environment of `platform serve`:

```bash
# A trade was made: the venue's number, how much, for how many centavos before fees, and the fee
platform outcome-decide -id cv_… -as done -ref 881276 -executed 0.00099303 -reais 35000 -fee 0.35 -reason "in the order history" -actor ana@goonerspay.example
# The coins, or the money, left
platform outcome-decide -id cw_… -as done -ref 5521 -txid 91078c1e… -reason "in the withdrawal history" -actor ana@goonerspay.example
# A payout was paid: the Pix's end-to-end ID, from the bank's statement
platform outcome-decide -id po_… -as done -ref E12345678202610291742k3Q9xZ2mT8a -reason "in the bank's statement, ticket 4471" -actor ana@goonerspay.example
# Nothing was done, and the venue says that nothing will be
platform outcome-decide -id ip_… -as failed -reason "canceled at the provider, ticket 4471" -actor ana@goonerspay.example
```

`done` books it as if the venue had said so; `failed` gives the merchant everything back. Neither can be undone, so be sure before `failed`: "I cannot find it" is not "it was not done".

- **Fees** are in reais unless `-fee-asset` says otherwise; a transfer's is in the asset it moved.
- **An order at B3** can have two parts, `inv_…-0` and `inv_…-1` in `look_for`. Settle each with `-part 1` or `-part 2`; `-executed` is the number of shares.
- **A payment made in crypto** (`pi_…`) is the sale of coins the customer already sent, so the merchant is paid either way. `done`: they were sold. `failed`: this attempt sold nothing, and the platform sells them again. Either shows within two minutes.
- **"The trade is known, and could not be booked yet"**: the venue did answer, and the ledger refuses what it said. Read the error in the logs; usually the platform's custody at the venue is short in the books.

**Coins and money nobody was waiting for** are the exceptions `unapplied_crypto_deposit` and `unapplied_fx_credit` of the platform tenant (§5). Do what the customer or the payer wants, then record it with the exception's `reference`, which also closes it:

```bash
platform deposit-decide -id binance/769800519366885376 -as returned -reason "paid twice, sent back, ticket 902" -actor ana@goonerspay.example
platform deposit-decide -id binance/769800519366885376 -as credited -merchant mer_… -reason "the customer agreed, ticket 902" -actor ana@goonerspay.example
platform credit-decide -id wise/TRANSFER-1874204 -as credited -merchant mer_… -reason "invoice 7, the payer left the reference out" -actor ana@goonerspay.example
```

- *Coins* came after the charge had ended, a second time, or in another amount. `returned`: first send the whole deposit back on the exchange's own screen, its network fee included, to an address the customer gives (the one it came from may belong to an exchange). `credited`: only when the customer agrees that the merchant keeps them. The merchant gets the coins as a holding, and settles the sale with the customer.
- *Money from abroad* came without a merchant's reference (`GP…`). Find the merchant by the invoice or the payer, or return it at the provider first. A payment abroad that came back and was not recognised is one of these too: credit the merchant that had sent it.
- A deposit compliance holds, or whose senders are not screened yet, is refused here: §4.12 comes first.

### 4.20 Relays that were down, or lost events

The platform keeps every event it signs, and tries each copy for 72 hours. Sales, refunds and payouts never wait for a relay; customers' QR codes do.

1. **While they are down** there is nothing to do but bring them back. What waits goes out by itself: within minutes after a short outage, within three hours after a long one.
2. **After more than 72 hours**, or when a relay came back without its data, send the period again:

```bash
platform nostr-republish -since 2026-10-26 -reason "relay2 rebuilt, ticket 5120" -actor ana@goonerspay.example
platform nostr-republish -since 2026-10-29T14:00:00-03:00 -until 2026-10-29T18:00:00-03:00 -kind 7711 -reason "receipts only" -actor ana@goonerspay.example
```

It answers how many copies are on their way; the running platform sends them. A date is a day in Brasília, from its start. Copies whose time is over stay out: a QR code works for 90 days. A relay that had not lost them gets them again in new wraps, which changes nothing for whoever reads them. After changing the receipts key, copies of what the old key signed cannot be sent again; `GET /v1/payment-intents/{id}/receipt` and `GET /v1/settlements/{id}/statement` still return them.

**One copy that never arrives** while others do: `last_error` in the table `nostr_deliveries` says what the relays answered. For a merchant's messages (role `notice`), the relays are the ones its partner named: ask the partner to name others.

### 4.21 A vulnerability in a component

It comes as a build that fails (`govulncheck`, or the apps' check against osv.dev), or as news about a library.

1. **Is it in a release?** Ask the lists kept with the releases ([05 §4.1](../docs/05-mobile.md#41-what-a-release-is-made-of)), not today's code:

```bash
node payments/tools/sbom.mjs vulnerable releases/*/goonerspay-android.cdx.json   # everything osv.dev knows about them
grep -l '"name": "okhttp-android"' releases/*/*.cdx.json                        # which releases have one library
```

2. **Is the code used?** For the platform, `make vuln` names the function and the path to it. For the apps, read the advisory. A flaw in code nobody calls waits for the next release.
3. **Fix it.** Update the component and its record, and release. Nothing in production is patched by hand.
4. **The phones.** Once the fixed app is in the stores, stop the versions before it if the flaw reaches card data, keys or money ([§4.16](#416-stopping-a-compromised-version)): first card sales, then the whole version.
5. Write down what was affected, from when to when. If personal or card data may have been read, tell the sponsor and the data-protection officer the same day: both have deadlines of their own.

### 4.22 A public name that passes for somebody else

Somebody says that a payment link's address passes for their shop, a brand or a bank. The name is the part after `/l/`: `cafe-aurora` in `https://pay.goonerspay.example/l/cafe-aurora/cappuccino`. A shop's first name is made from its trade name, and it can choose others ([02 §8.11](../docs/02-api-reference.md#811-what-a-shop-shows-of-itself)).

1. **Whose is it?** The back-office finds it on the merchants' page (*De quem é este link de pagamento?*): paste the address. Or:

```bash
platform public-name -name cafe-aurora
```

2. **Is it theirs?** Open the merchant: its trade name, its CNPJ and the registry's data, and its earlier names. Two shops may well be called the same; the one that came second has a number behind its name.
3. **Take it away** when customers would take the shop for somebody it is not:

```bash
platform public-name-withdraw -name cafe-aurora -reason "passes for Café Aurora of Recife; complaint of 24 December" -actor ana@goonerspay.example
```

Every address with that name stops at once, printed ones too, and nobody can have the name again. The shop's links go on under a name such as `loja-7k2m`, and it can choose another. Who has a code already may still pay it.

4. **If it was meant to deceive,** that is fraud and not a matter of names: restrict the merchant (`merchant-status`), look at what was paid through its links (their payments have a `payment_link_id`), and tell the partner.

### 4.23 When a partner leaves

What the platform keeps sealed for a partner is under a key of that partner's own: its customers' card numbers, its webhook secrets, the names in its crypto transfers and the documents of its disputes. When none of it is needed any more, two operators destroy the key, and no copy of it opens after that, in a backup either. The ledger, the receipts, the statements and the audit trail are not sealed under it: they stay for as long as the law asks.

1. **Settle.** Every merchant pays out or sells what it has, and you close them one by one (§4.3).
2. **Stop the partner's access.** Revoke its API keys and its signing keys (§4.5), and its OAuth clients (`platform oauth-client-revoke`).
3. **See what is in the way,** and until when:

```bash
platform partner-keys -tenant T
```

```json
[
  {
    "object": "partner_key",
    "tenant_id": "00000000-0000-4000-8000-0000000000aa",
    "key_id": "aws-kms:arn:aws:kms:sa-east-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab",
    "status": "in_use",
    "created_at": "2026-12-24T19:17:08Z",
    "in_the_way": [
      { "what": "card numbers, for refunds and disputes", "count": 1843, "until": "2028-06-16" },
      { "what": "documents of disputes", "count": 2, "until": "2027-05-30" }
    ]
  }
]
```

What has an `until` goes by itself, each night. A card's number is deleted 540 days after its last sale, the longest a purchase can be disputed (Visa Core Rules §11.11.2.4). The documents of a dispute go 180 days after it ended. The names in crypto transfers go after `TRAVEL_RULE_RETENTION_YEARS`, which is ten years: for a partner that took crypto, that is when this procedure can end.

4. **Ask,** once nothing is in the way:

```bash
platform partner-key-destroy -tenant T -reason "contract ended on 31 March 2027, case 5310" -actor ana@goonerspay.example
```

5. **Another operator decides,** with cloud credentials that may destroy a partner's key ([hsm.md](hsm.md#who-may-do-what-in-the-kms)):

```bash
platform partner-key-decide -tenant T -decision approve -reason "checked with the contract" -actor bia@goonerspay.example
```

The platform looks once more at what is in the way, has the KMS destroy the key, and stops the partner's webhook endpoints. Whoever asked can withdraw the request (`-decision reject`), never approve it. If the command fails halfway, run it again: the answer is the same.

**The wrong partner?** The KMS keeps a destroyed key for 30 days, until `recoverable_until`. Bring it back there, then have the platform try it and use it again:

```bash
aws kms cancel-key-deletion --key-id 1234abcd-12ab-34cd-56ef-1234567890ab && aws kms enable-key --key-id 1234abcd-12ab-34cd-56ef-1234567890ab
platform partner-key-restore -tenant T -reason "the wrong partner, incident 5311" -actor ana@goonerspay.example
```

In Google Cloud, restore and enable each version of the key (`gcloud kms keys versions restore`, then `enable`), and set its yearly rotation again (`gcloud kms keys update --rotation-period 365d --next-rotation-time …`). The partner's webhook endpoints stay stopped: it creates new ones.

A partner that comes back later is a new partner, with a tenant ID of its own.

### 4.24 A test sale that fails

Every minute each replica sends a test card through every site of every card route, and undoes the sale through the same site ([04 §5.3](../docs/04-serverless-backend.md#53-proving-it)). The log says `test sale failed` with the `route`, the `site`, the `result` and a `trace_id`; `goonerspay_test_sales_total` counts them by result:

| Result | What it means | What to do |
|--------|---------------|------------|
| `not_sent` | The site is not signed on | The line, the VPN or the host is down. The log says why: `session down`, with the site as its `session`. Call the sponsor's NOC with the site |
| `timed_out` | Signed on, but no answer in time | As above: the host takes messages and answers none. The reversal is queued |
| `not_undone` | Approved, and its reversal had no answer | The host answers authorizations but not reversals: customers' reversals wait too (`goonerspay_reversal_queue_depth`) |
| `refused` | Another response code than the ones expected; the log has it | If customers' sales go through, it is the test card: expired, blocked, or over a limit at the sponsor. Ask for another, and put it in the routes file. If they do not, the sponsor changed something |
| `error` | The platform's own failure; the log has it | The database or the key service: see the alerts on 5xx |

- **One site fails:** sales go through the other by themselves. It can wait for the sponsor, not for the morning: with the second one down, there are no card sales.
- **All sites of the only route fail:** card sales are down. Tell the partners; Pix, cash and payment links work.
- When a site works again the log says `test sales work again`.

**The test card.** It is in the routes file, under `test_sale` of its route:

```json
{
  "name": "sponsor",
  "test_sale": {
    "pan": "5555555555554444", "expiry": "3012", "brand": "mastercard",
    "merchant_id": "000000004127731", "terminal_id": "TEST0001", "mcc": "5999",
    "merchant_name": "Teste", "merchant_city": "Sao Paulo",
    "amount": 0, "expect": ["00", "85"]
  }
}
```

- Use only a card the scheme or the sponsor issued for tests, with the merchant and terminal numbers they give for it. Never anybody's own, and never a colleague's: it would be used 1,440 times a day through each site.
- The sponsor has to agree beforehand: how many (one a minute through each site from each replica), what they cost, and what their fraud systems will make of them.
- `amount` 0 only asks whether the card is good, and there is nothing to undo; some issuers answer it with `85`. An amount (up to 10000 centavos) tries the reversal too. `track2`, `emv` (DE 55), `entry_mode` and `funding` are for sponsors that want more.
- A routes file with a card number in it belongs in the secret store, like the keys.
- Test sales are kept for 30 days in `authorizations`, under the platform tenant (`00000000-0000-0000-0000-000000000000`) and without a payment. A settlement report that charges for them has their RRNs.

**Following one sale.** With a collector ([platform README](../platform/README.md#configuration), `OTEL_EXPORTER_OTLP_ENDPOINT`), every request that failed and one in twenty of the others can be opened as a trace: the time in the database, at the key service, at the card host by site and message, at the signer, and later the webhook and the receipt's copies. Search by the `trace_id` of a log line, by `goonerspay.request_id` (what partners quote from the `Request-Id` header) or by `goonerspay.authorization`. To see everything for a while, set `TRACES_SHARE=1`.

### 4.25 The ledger is wrong

`goonerspay_ledger_violations_total` rose: a check found an invariant of the ledger violated ([04 §3.3](../docs/04-serverless-backend.md#33-posting-rules-and-invariants)). The log says `ledger invariant violated` with the `invariant`, how many `violations` there are, and the `first` ten, each of which begins with the partner's tenant ID.

1. **Ask again:** `platform verify-ledger` lists up to a hundred violations of each invariant. It only reads.
2. **Hold the money** of the merchants it names: `merchant-status … -status restricted` (§4.2).
3. **Find out why**, by the invariant:

| | What it says | What it means |
|---|--------------|---------------|
| L1 | A journal's debits and credits differ | No program of the platform can write one: somebody changed the database. A security incident; keep a copy of the database and its logs before anything else |
| L2 | A balance is not the sum of its postings | The same. The line says both amounts, and the postings are the ones to believe |
| L3 | A wallet, a holding or another account that may not is below zero | L2 as well: the same. L3 alone: more left than there was, so read the account's last journals |
| L4 | A currency's balances do not cancel out | L1 or L2 as well, which name the journal or the account. The minute's check asks neither: run `verify-ledger` |
| L5 | Clients' money exceeds the reserve | The ledger is right and the reserve is short: `goonerspay_safeguarding_headroom_centavos` (§3) |
| L6 | An asset's custody does not cover what is held for merchants | Compare with the exchange: `platform recon-custody` (§5, `custody_mismatch`) |
| L7 | A sale and its journal differ, or one is without the other | The merchant sees one amount and was paid another. The line has the payment and both amounts |
| L8, sold `nothing` | A card was charged and there is no sale | The customer paid for nothing. The platform undoes these by itself (§4.17) and did not. Give the sponsor the authorization's RRN and have it undone |
| L8, approved `nothing` | A sale the network does not know, or was told to forget | The merchant was credited, and no settlement will come for it (§5, `unsettled_capture`) |
| L9 | What a merchant is owed is not what its payment schedule adds up to | The schedule pays it and is registered with the registrar: it would pay too much, or leave something behind. Compare the merchant's `receivables` with its `card_capture` journals |

4. **Never edit the ledger**, neither a posting nor a balance: what is wrong stays as evidence, and a correction is a journal of its own, approved by two people, with the reason. The cause is a program's fault or somebody's hand, so tell the engineers in either case.

The alarm goes on, once a minute or once a night, until the check finds nothing.

**Asking from elsewhere.** An auditor can run `platform verify-ledger` with a database user that can only read:

```sql
CREATE ROLE ledger_auditor LOGIN BYPASSRLS PASSWORD '…';
GRANT pg_read_all_data TO ledger_auditor;
```

Without `BYPASSRLS` the database refuses the question: such a user sees no partner's rows, and an empty ledger would look like a right one.

## 5. Reconciliation exceptions

The back-office (*Conciliação*) and `platform recon-exceptions` list the open ones. Close each with what was done (*Marcar como resolvida*, or `recon-resolve`); moving money (`recon-allocate`) stays in the command:

```bash
platform recon-allocate -tenant T -amount 4912 -to liability.merchant_wallet.mer_… -reason "line 5: sale on a terminal registered late" -actor ana@goonerspay.example
platform recon-resolve -tenant T -id 17 -resolution "allocated to the merchant, ticket 881" -actor ana@goonerspay.example
```

`recon-allocate` moves cash out of suspense to the settlement bank (returned to the sponsor), a scheme receivable or payable, interchange, scheme fees, fraud loss or a merchant's wallet. A positive amount clears cash received, a negative one clears cash taken.

| Kind | Meaning | Usual resolution |
|------|---------|------------------|
| `unmatched_sale` | The network settled a sale the platform has no approval for | Ask the sponsor. Another acquirer's sale: return it, then allocate to `asset.settlement_bank`. An approval lost by the platform (it should not happen): rebuild it from the sponsor's authorization log and allocate to the merchant |
| `settled_after_reversal` | A canceled payment was settled: the reversal did not reach the issuer | File a reversal claim or a credit with the sponsor. Allocate when the money comes back |
| `duplicate_settlement` | A sale, refund or chargeback appears in a second report | Ask the sponsor to claw it back; allocate when it does |
| `amount_mismatch` | Settled amount differs from the platform's | Partial clearing or a sponsor error. Ask the sponsor, then allocate the difference |
| `brand_mismatch`, `inconsistent_line` | The line contradicts the platform's records or itself | Fix the converter or ask the sponsor for a corrected report |
| `unmatched_refund` | The network settled a refund the platform did not send, or the PSP returned a Pix nobody asked it to | Ask the sponsor or the PSP. A refund done in its portal must be debited from the merchant by allocation: a negative amount to its wallet |
| `unmatched_chargeback` | A chargeback settled before its notice arrived | Import the notice, then allocate the suspense to `liability.scheme_payable.<brand>` |
| `unexpected_reversal` | The scheme reversed a chargeback the platform has not seen won | Import the `won` notice, then allocate to `asset.scheme_receivable.<brand>` |
| `unsettled_capture` | A capture two to seven days old is in no report | Ask the sponsor. Usually a late batch; it clears when the report arrives |
| `unidentified_pix` | A Pix arrived that names no charge and no shop, or that may not be a sale (platform tenant) | §4.18: return it, or credit the shop it was meant for, with `pix-decide`, which closes this. Closed by hand, its money stays in suspense and nothing asks about it again |
| `not_at_psp` | The ledger credited a Pix the PSP does not know | A P1 with the PSP: the merchant was paid for money nobody can find |
| `pix_not_returned` | A Pix arrived after its payment had ended, and could not be returned to the payer | §4.18: its money is in suspense |
| `replay_failed` | Replaying a Pix through the normal path failed | Read the detail; fix and re-run `recon-pix` |
| `custody_mismatch` | An exchange or the currency provider holds a different amount of an asset than the ledger's custody plus what is not applied yet (platform tenant) | First the trades and transfers there without an outcome, which the detail counts (§4.19). Then find the movement: the venue's history against the journals of that asset. A fee the venue charged differently: book it to `expense.venue_fees.<asset>`. A transfer treasury made without a journal: post it. Anything unexplained is a security incident |
| `unapplied_crypto_deposit` | Crypto arrived that matches no charge, or after its charge had ended (platform tenant); its senders were screened clear | §4.19: return it, or give it to the merchant when the customer agrees, and record that with `deposit-decide`, which closes this. Closed by hand, it comes back the next night. If the detail says its screening never finished, nothing may be done with it until it has (§4.12) |
| `unapplied_fx_credit` | Money arrived from abroad without a reference any merchant has (platform tenant) | §4.19: credit the merchant it was meant for, or return it at the provider, with `credit-decide`, which closes this |
| `custody_unreadable` | The venue's balances could not be read | The read-only key or the venue's API; re-run `platform recon-custody` once fixed |

## 6. Audit trail

```sql
SELECT at, actor, action, target, detail FROM ops_audit WHERE tenant_id = '…' ORDER BY at DESC LIMIT 50;
SELECT * FROM ops_audit WHERE target = 'mer_…' ORDER BY at;
```

Journals are never edited. A correction is a new journal, and every manual posting (`recon-allocate`, `write-off`, `settle`) has an audit row naming the operator. So has whatever takes money out of a merchant, by whoever ordered it: `payout.order`, `crypto_withdrawal.order`, `international_payout.order`, `transfer.post` and `enrollment_code.create` name the API key or the phone, and keep the text it signed with the signature (`proof`). Compliance decisions (`compliance_case.release`, `.block`, `.close`) and webhook secret rotations are audited too.

The trail is a hash chain and append-only: `UPDATE` and `DELETE` on `ops_audit` fail, and each row's hash covers the previous one ([03 §6.3a](../docs/03-nostr-layer.md#63a-the-operations-audit-trail)). Every hour the platform signs the chain's head and publishes it on its relays and on the mirrors (`TRANSPARENCY_MIRRORS`); each day's transparency root has it too. The nightly job compares the whole chain with every published head, those in the database and those the relays hold. So does

```bash
platform audit-verify      # rows, head, published heads compared, what each relay gave, and any problem; exits 1 if the trail was altered
platform audit-verify -relays wss://relay.example -key npub1…   # the same against other relays, for an auditor with a copy of the database
```

The command knows the platform's key from the signer, like `serve`. After that key changes, name the old one in `TRANSPARENCY_FORMER_KEYS`: what it signed would otherwise count as somebody else's. Two databases never share a transparency key, or each would miss the other's heads.

The back-office's *Trilha de auditoria* filters the trail by partner, target and operator, and its *Conferir agora* runs the same check. Each back-office sign-in is a row too (`operator.sign_in`, with the provider's subject).

**Copies.** Every hour the new rows are also copied to WORM storage (`AUDIT_EXPORT_BUCKET`, S3 Object Lock in compliance mode for ten years). Nobody can change or delete a copy before then, the account's root user included. `audit_exports` lists them: the object key, which rows are in it, the chain's head after them and the object's SHA-256.

A copy is JSON lines: a header with the hash before its first row, one line per row, and an end line with the row count and the last hash. Its key says the day and the numbers of its rows: `audit/2026/10/29/000000001875-000000001881.jsonl`. Recompute each row's hash from the line's own strings: the SHA-256 of `salt`, `prev_hash`, `seq`, `tenant_id`, `actor`, `action`, `target`, `detail` and `at`, one after the other, each written as its length in bytes, a colon and itself. A row without a `salt` is older than the salt, and its hash is the SHA-256 of `prev_hash|seq|tenant_id|actor|action|target|detail|at`. If the export job reports that a copy exists "with other content", someone wrote that key outside the platform. Keep both, and compare the copy with the chain before anything else.

**After a restored backup** the trail lacks the rows written since, and the check names the heads published in the meantime. Read those rows in the WORM copies. Then record in the trail why they are missing; the check accepts that for these heads and no others:

```bash
platform audit-verify | jq -r '.missing[].id'
platform audit-accept -events <id>,<id> -reason "restored the backup of 14:00, incident 5120" -actor ana@goonerspay.example
```

A failure (`goonerspay_audit_chain_failures_total` increases) is a security incident: the problems name the first row that no longer matches, or since when published heads have rows that the trail lacks. `missing` in the command's answer has those heads as the platform signed them: keep them, they prove that the trail was another. Preserve the database as it is (a snapshot), compare it with the latest backup and the WORM copies, and treat every operator action since the last good head as unverified until explained.
