# Module 9: Crypto, Accounts Abroad and B3

A merchant on goonersPAY can take a payment in a stablecoin and receive reais, hold and trade crypto, keep dollars, euros and pounds with bank details to receive from abroad and pay abroad, and buy and sell shares at B3. This module is how each works, what it costs, which partners carry it, the rules that apply, and what remains before production.

Everything here is built and tested against simulators that behave like the venues (`go test ./...`, the smoke run, the web console and both apps). In production each line runs only through an authorized partner, and the platform refuses to start without naming it (§6).

---

## 1. What is built

| Capability | Platform | Web console | Apps | In production it needs |
|------------|----------|-------------|------|------------------------|
| Crypto payment, settled in reais | Unique-amount charges, deposits read every minute, the sale repeated until it is made, fee | Charge with QR and countdown | Checkout method (opt-in) | An exchange account and a VASP authorization (§6.1) |
| Crypto prices, holdings, buy and sell | Router across Binance, Kraken and Coinbase | Markets, holdings, quote and confirm | Ativos: holdings, quote and confirm | Same |
| Crypto withdrawal | Address checks per network, sanctions screening and the travel rule before anything moves, fees; followed until the venue says it left | Enviar cripto (with the destination's owner and provider) | Not in the apps (final once sent) | Same, plus withdrawal allow-lists at the venue and the lists or provider of §6.1 |
| Screening of deposit senders | Who sent each deposit, read from the chain; screened before the deposit settles; held for compliance on a hit or when it cannot be screened | Compliance: cases, release or block | The terminal shows "Pagamento em verificação" | A node or an analytics provider per network (§6.5) |
| Travel rule | IVMS101.2023 with every withdrawal, accepted by the receiving provider before the coins move; the owner's declaration for self-hosted wallets; other providers' messages matched to deposits | Compliance: the messages; Cobrar: the payer's CPF (optional) | | A travel-rule network behind the adapter (§6.6) |
| What a venue never answered (§2.1) | Asked about every minute until it is known; nothing is given back before, nothing is asked for twice | "Em processamento" | "Em processamento" | |
| Custody reconciliation | The balances at each exchange and at the currency provider against the ledger, every night; unapplied deposits and credits | | | The venues' read-only keys |
| DeCripto (monthly report to the Receita) | The file in the Receita's layout, version 2.0, written on the first days of each month | | | Filing at the Coleta Nacional with the company's e-CNPJ certificate |
| Accounts abroad (USD, EUR, GBP) | Balances, bank details, references, credits | Accounts, details, simulated credit | Ativos: balances and details to copy | A câmbio institution and a Wise Platform contract (§6.2) |
| Buying and selling foreign currency | Quotes with IOF apart | Converter | Ativos | Same |
| Paying abroad | IBAN, ABA, sort code checks; given back when it is refused, or when the bank abroad returns it | Pagar no exterior | Not in the apps | Same |
| B3 shares, units, BDRs | Tickers, lots, fractional market, session, D+2, fees | Suitability, quote, order, portfolio | Ativos: positions and orders; on the owner's phone also suitability, quote and order ([05 §2.9](05-mobile.md#29-buying-and-selling-at-b3)) | A broker (corretora) that is a B3 participant (§6.4) |

---

## 2. One ledger, many assets

The ledger of [04 §3](04-serverless-backend.md) now keeps balances in any asset. An account has one currency; a journal moves one currency and balances to zero in it. A conversion is two journals, one per currency, written together with the same reference.

| Asset | Smallest unit | Decimals | Networks |
|-------|---------------|:--------:|----------|
| BRL, USD, EUR, GBP | centavo, cent, penny | 2 | |
| BTC | satoshi | 8 | bitcoin |
| ETH | gwei | 9 | ethereum |
| USDT | micro-USDT | 6 | tron, ethereum, polygon, solana |
| USDC | micro-USDC | 6 | ethereum, polygon, solana |

ETH is kept in gwei, not wei, so every amount fits a signed 64-bit integer; a withdrawal never asks for less than a gwei. Decimal amounts cross the API as strings ("0.00099303"), never floats, and parsing refuses more decimals than the asset has. Conversions round against the platform (a buyer never receives more than the price allows).

| Account | Meaning |
|---------|---------|
| `asset.custody.<venue>.<asset>` | What the platform holds at an exchange, a bank abroad or a broker |
| `liability.merchant_holding.<merchant>.<asset>` | What it owes each merchant in that asset |
| `liability.asset_clearing.<asset>` | What is being sold: a customer's crypto between its arrival and its sale, a merchant's between the order and its outcome |
| `liability.orders_in_transit` | Reais taken from wallets for a purchase (of crypto, of foreign currency, of shares) until its outcome is booked. It is client money until then |
| `liability.broker_settlement.<broker>` | Owed to the broker for purchases until B3 settles them |
| `liability.iof_payable` | IOF withheld on câmbio, owed to the Receita Federal |
| `revenue.conversion_fees` | The visible fee on conversions and crypto payments |
| `revenue.conversion_result` | The difference between the price promised and the price obtained (may be negative) |
| `revenue.conversion_result.<asset>` | The same in another asset: what an order's rounding to the venue's lot leaves over, and transfer fees less what the venue charged for them |
| `expense.venue_fees.<asset>` | What the exchange charged |
| `liability.compliance_hold.<asset>` | A deposit compliance has not cleared (§6.5): held until a decision, frozen for good once blocked |

Three of the ledger's invariants ([04 §3.3](04-serverless-backend.md#33-posting-rules-and-invariants)) are about these accounts. They are checked every minute, and at the end of every end-to-end test:

- **L4**: the trial balance is zero **in each currency**.
- **L5**: the safeguarded reais cover every merchant wallet and reserve, and the client money on its way: refunds and payouts by Pix, and the orders above.
- **L6**: in each asset other than reais, the custody accounts cover the merchants' holdings, what is being sold and what compliance holds: the platform never owes more bitcoin than it has.

A crypto payment of R$ 9.000,00 in USDT, as the sandbox posts it (one journal in reais after the sale):

| Account | Debit | Credit |
|---------|------:|-------:|
| `asset.custody.simex.brl` (proceeds of the sale, less the exchange's fee) | 9.035,65 | |
| `liability.merchant_wallet.m` | | 8.865,00 |
| `revenue.conversion_fees` (1.5%) | | 135,00 |
| `revenue.conversion_result` (the spread the sale earned) | | 35,65 |
| `asset.safeguarding_reserve` / `asset.settlement_bank` | 8.865,00 | 8.865,00 |

The customer sent 1678.398709 USDT. The exchange trades in steps of 0.1, so 1678.3 were sold and 0.098709 stayed with the platform (`revenue.conversion_result.usdt`).

### 2.1 When a venue does not answer

An exchange, the currency provider and the broker are other companies' systems. They can carry out an order, a withdrawal or a payment and the answer can still be lost. The platform then must not give the money back, because it may have been spent, and must not ask again, because it would be spent twice. So everything it asks of them goes the same way (`internal/payments/outcomes.go`): conversions, the sale of a crypto payment, withdrawals, payments abroad and orders at B3.

1. **Set aside.** One transaction takes what the merchant gives and writes a row that says what is about to be asked, under an ID of the platform's own. Money for a purchase waits in `liability.orders_in_transit`, an asset being sold in `liability.asset_clearing.<asset>`, and what is sent away leaves the holding and custody at once.
2. **Ask, once.** The venue has a minute to answer, or less when the request that waits for it has less.
3. **Book the answer.** Done: the venue's amounts, fees and number are kept first and booked next, so that a stop in between loses nothing. Refused: the merchant has everything back, and the row says why.
4. **No answer.** The row stays `processing`, which is what the merchant sees, and a job asks every minute what became of it. Only what the venue has still never seen two minutes after it was asked counts as not received. Everything else waits for a real answer.

A trade the venue filled in part is booked in part: the merchant gets that part at the promised price, and the rest back (`partial`).

A failed one says why in its `failure_reason` ([02 §11](02-api-reference.md#11-crypto-accounts-abroad-and-b3)).

How each venue is asked again:

| Venue | An order or a conversion | A transfer |
|-------|--------------------------|------------|
| Binance | By our ID (`origClientOrderId`), open or ended; its fees from `myTrades` | By our ID (`withdrawOrderId`) in the withdrawals of the week from the asking |
| Kraken | By `cl_ord_id`, a UUID made from our ID, among the open and then the closed orders. An order carries a deadline of ten seconds, so one that was held up does not trade later | By the number Kraken gave. Without it, the one withdrawal of that amount to that address at that time which no other withdrawal of ours has; when two fit, a person decides |
| Coinbase | Among the product's orders of those minutes, by `client_order_id` | It is only traded with, never sent from |
| Wise | The same quote under the same `X-idempotence-uuid` is the same conversion | Among the transfers created in the ten minutes around it, by `customerTransactionId`. One still waiting for its money is funded; a second funding answers `409` and changes nothing |
| The broker | `GET /orders/{client_id}` (§5.2) | |

Some outcomes no program can find out: a venue that closed the account, two withdrawals that look alike, a transfer the provider calls `unknown`. An operator settles those from the venue's own records, with a reason and their name: `platform outcomes` lists what is open, and `platform outcome-decide` says how it ended ([runbook §4.19](../integration/operations-runbook.md#419-something-without-an-outcome)). The gauge `goonerspay_outcomes_unknown` counts what has had no outcome for 30 minutes, or for a day when the venue has accepted the transfer and is carrying it out.

---

## 3. Crypto

### 3.1 Venues

The platform is a client of exchanges; it does not run an order book. Each adapter signs requests as the venue documents and is tested against a fake server that checks the signature.

| Venue | Authentication | Our number on an order | Reference |
|-------|----------------|------------------------|-----------|
| Binance | `X-MBX-APIKEY` header; HMAC-SHA256 over the query string and body, with `timestamp` and `recvWindow` | `newClientOrderId`, unique among open orders only: once the first is filled, the same number trades again. So an order without an answer is looked up, never repeated | [Binance: request security](https://developers.binance.com/docs/binance-spot-api-docs/rest-api/request-security) |
| Kraken | `API-Key`; `API-Sign` = base64(HMAC-SHA512(base64-decoded secret, path ‖ SHA-256(nonce ‖ body))) | `cl_ord_id`, a UUID made from the platform's ID, also unique among open orders only; withdrawals by named key (`KRAKEN_WITHDRAW_KEYS`) | [Kraken: Spot REST authentication](https://docs.kraken.com/api/docs/guides/spot-rest-auth) |
| Coinbase Advanced Trade | A fresh ES256 JWT per request: `kid` = key name, random `nonce`, `iss` "cdp", `uri` "METHOD host/path", 120 s | `client_order_id`: a repeated one returns the first order | [Coinbase: JWT authentication](https://docs.cdp.coinbase.com/get-started/authentication/jwt-authentication) |

`EXCHANGES=binance,kraken,coinbase` turns them on. The router asks each venue for its book and buys at the lowest ask and sells at the highest bid; `GET /v1/crypto/markets` shows both and where. A merchant's quote goes to the venue with the best price among those where the platform has what the trade needs.

Market orders are sized in the asset, in the steps the venue trades it in (its lot). A sale is rounded down to a step. A purchase orders 0.15% more, since Binance takes its fee out of the coins, and is rounded up. What that leaves over is the platform's. An amount below the venue's smallest order is refused before anything moves.

Before executing, the platform re-reads the book. If the price moved more than **1%** against the quote (the slippage guard), the quote ends (`410`) and nothing is charged.

### 3.2 A payment in crypto

```mermaid
sequenceDiagram
  participant C as Customer wallet
  participant A as App or checkout
  participant P as goonersPAY
  participant X as Exchange
  A->>P: POST /v1/payment-intents (channel crypto), confirm (USDT, tron)
  P->>X: deposit address for USDT on tron
  P-->>A: next_action crypto_transfer: send exactly 1678.398739 USDT to T9eB…
  C->>X: transfer on Tron
  loop every minute
    P->>X: the latest deposits, confirmed or not
  end
  P->>P: match by address, network and exact amount
  P-->>A: payment_intent.processing (confirming) until the network confirms it
  P->>P: screen who sent it (§6.5)
  loop until it is sold
    P->>X: sell USDT for BRL (market)
  end
  P->>P: credit the merchant R$ (amount − 1.5%), receipt
```

- **Price.** The charge converts the amount in reais at the best bid less a 0.5% spread (`CRYPTO_SPREAD_BPS`), so the sale on arrival covers it.
- **Matching.** Several charges can share a deposit address, so each pending charge asks for a different amount: the platform adds a tail in the last decimals until no other pending charge to that address asks for the same. A deposit matches when address, network and amount are exactly a charge's. An amount asked for within the last day is not asked for again, so a late or a second payment does not pay for someone else's sale.
- **Paid in time.** A quote lasts 15 minutes, and what counts is when the payment is sent. A deposit the venue shows before the end keeps its price even when the network confirms it later, as a Bitcoin payment often does. The payment is then `processing`, can no longer be canceled, and settles once the deposit is confirmed. A transaction the wallet replaces with one that pays a higher fee is recognised.
- **The end of a quote.** A quote nobody paid is canceled, but only once its venue's deposits were read after its end (or after 24 hours in which they could not be): an exchange that is down does not cancel a payment made in time. A payment the network has not confirmed after 72 hours is given up.
- **Late, wrong or second transfers.** Coins no open charge matches are recorded and raised to operations (`unapplied_crypto_deposit`). An operator returns them at the exchange or, when customer and merchant agree, gives them to the merchant as coins (`platform deposit-decide`).
- **Settlement.** The asset is sold at once, and the merchant is credited the payment's amount in reais less the fee (`CRYPTO_FEE_BPS`, 150 by default), whatever the market did meanwhile: `revenue.conversion_result` takes the difference. A sale the venue refuses is made again, after one minute, then two, up to every half hour; one without an answer is asked about first (§2.1). Coins too few for the venue to trade stay with the platform, and the merchant is paid all the same. The receipt is a Nostr receipt like any other ([03](03-nostr-layer.md)).
- **Refunds.** A crypto payment is not refunded through `POST /v1/refunds` (`409`): the sender's address may belong to an exchange, and the asset's price has moved. The merchant returns crypto to an address the customer gives: buy it (`POST /v1/conversions`) and send it (`POST /v1/crypto/withdrawals`). The apps say so when "Cancelar venda" is tapped on a crypto sale.

### 3.3 Holdings, conversions and withdrawals

A merchant may also keep crypto: buy with reais from the wallet, sell into it, and send it out. Every conversion is quoted first (30 seconds, the fee shown apart) and executed only on request. It trades once, however often it is executed.

A withdrawal checks the address against the network (Bitcoin bech32 or base58, Ethereum and Polygon hex, Tron base58 `T…`, Solana base58), screens it against sanctions lists (§6.1) and takes the amount and the network fee from the holding. It is `processing` until the exchange says that the coins left, then `sent`, which is final; one the exchange refuses is given back with its fee. The exchange's own fee for the network may be at most twice what the merchant pays for it: above that nothing leaves (`network_fee`). It also records its value in reais at the best price to sell at that moment, and whether it goes to a wallet no provider keeps or to an account at another provider (`destination_type`), which the DeCripto reports apart.

---

## 4. Accounts abroad

### 4.1 Model

Each merchant has a USD, EUR and GBP balance (accounts `liability.merchant_holding.<m>.usd` and so on) held at the platform's account with an electronic money institution abroad, today the Wise Platform API. Payers abroad pay into the platform's account in that currency with the merchant's **reference**, `GP` and ten hexadecimal characters derived from the merchant's ID (`merchant_fx_reference()` in migration 0014). The platform reads the account's movements of the last 14 days, credits the merchant whose reference is on the payment, and raises anything else to operations (`unapplied_fx_credit`): an operator returns it at the provider, or credits the merchant it was meant for (`platform credit-decide`). The platform's own conversions on the statement are left out.

| Call | Wise Platform API |
|------|-------------------|
| Rates | `GET /v1/rates` |
| Quotes | `POST /v3/profiles/{profileId}/quotes` |
| Incoming credits | Balance statements of the multi-currency account |
| Bank details to receive | The account details of each balance (IBAN and BIC, ABA routing and account, sort code) |
| Paying abroad | Recipient (`POST /v1/accounts`), quote, `POST /v1/transfers` with the quote, then funding from the balance |

The [Wise Platform API reference](https://docs.wise.com/api-reference/preview) and its [send-money guide](https://docs.wise.com/guides/product/send-money/use-cases/enterprise/send-money) describe the same four steps. Every write that moves money carries a UUID made from the platform's own operation ID. A transfer created again under the same `customerTransactionId` is the first one, and funding it a second time is refused; a payment without an answer is looked up first all the same (§2.1).

### 4.2 Converting and paying

Buying foreign currency with reais, or selling it into reais, is a conversion like §3.3 with IOF withheld and shown on the quote. A payment abroad debits the balance plus a fee in the same currency (USD 5.00, EUR 4.00, GBP 4.00), checks the beneficiary (IBAN by mod-97, ABA routing number by its checksum, UK sort code), and is given back with its fee when the provider refuses it. It is `processing` until the provider says that the money left, then `sent`.

The bank abroad can still send it back days later, for a closed account for example. The platform looks at each payment every six hours for 14 days, and gives a returned one back with its fee (`returned`). The provider's own charge is booked once it is known.

### 4.3 IOF

IOF on câmbio is withheld on each conversion and posted to `liability.iof_payable`. The defaults follow the rates in force at the time of writing, and both are configuration (`IOF_FX_OUT_BPS`, `IOF_FX_IN_BPS`) because they have changed twice since 2025:

| Operation | Default | Basis |
|-----------|--------:|-------|
| Reais into a foreign balance (outbound) | 3.5% (350 bps) | Decree 12.499/2025 |
| A foreign balance back into reais (inbound) | 0.38% (38 bps) | Decree 6.306/2007 |

Decree 12.499 of 11 June 2025 raised IOF on outbound remittances to 3.5%; Congress suspended it (Legislative Decree 176/2025); a provisional STF decision of 16 July 2025 restored it, and at the time of writing the merits had not been judged ([PwC](https://www.pwc.com.br/pt/consultoria-tributaria-societaria/thinking-about-taxes/tax-legis/2025/iof-alteracoes-decreto-federal-12499-2025.html), [Demarest](https://demarest.com.br/wp-content/uploads/2025/07/DEMAREST_Majoracao_IOF-Decisao_Cautelar_16_07_25_v2.pdf), [Agência Brasil](https://agenciabrasil.ebc.com.br/economia/noticia/2025-07/entenda-como-fica-iof-apos-decisao-de-ministro-do-stf), [O Tributo](https://o-tributo.com/iof-cambio-remessas-exterior-2026)). Remittances classified as investment abroad pay 1.1%; the platform does not classify them that way and charges the general rate. The câmbio institution that carries the operation (§6.2) confirms the rate in force before go-live.

---

## 5. B3

### 5.1 What the platform enforces

| Rule | Implementation |
|------|----------------|
| Tickers | Four letters or digits and a class: 3 to 8 shares, 11 units (and ETFs, FIIs), 31 to 35 and 39 BDRs (`brokerage.Parse`). Rights, subscription warrants and receipts are not offered |
| Lots | Shares, and the units made of them (KLBN11), trade in lots of 100; the rest goes to the fractional market as ticker + `F` (PETR4F), so 150 shares are two orders ([Mais Retorno](https://maisretorno.com/portal/termos/m/mercado-fracionario)). ETFs, FIIs and BDRs trade from 1 ([B3, September 2020](https://www.b3.com.br/pt_br/noticias/alteracao-no-lote-padrao-de-bdrs-e-etfs.htm)). A ticker does not say whether an 11 is a unit or a fund: `brokerage.go` lists the nine units in [B3's trades of 22 December 2026](https://bvmf.bmfbovespa.com.br/InstDados/SerHist/COTAHIST_D22122026.ZIP). A new unit belongs on that list: until then B3 refuses an order for it that is not a multiple of 100, and the money comes back |
| Session | 10:00 to 16:55 Brasília while the United States keeps daylight time, 10:00 to 17:55 otherwise; in 2026 the long session returns on 3 November ([Jornal do Comércio](https://www.jornaldocomercio.com/economia/2026/10/1268516-b3-amplia-horario-de-negociacao-ate-17h55-a-partir-de-3-11-com-fim-do-horario-de-verao-nos-eua.html), [Renova Invest](https://renovainvest.com.br/blog/horario-da-bolsa-quando-abre-e-fecha-o-pregao-na-b3/)). Outside it, production orders are refused; the sandbox trades at any hour |
| Trading days | Brazilian business days, without 24 and 31 December |
| Settlement | D+2: two trading days after the trade ([B3](https://www.b3.com.br/pt_br/noticias/liquidacao-em-d-2.htm), [gov.br](https://www.gov.br/investidor/pt-br/investir/como-investir/como-funciona-a-bolsa/liquidacao-e-custodia)). A purchase is paid from the wallet at once and owed to the broker until D+2; a sale's proceeds reach the wallet at D+2 (`SettleInvestments`, a nightly job) |
| Fees | B3 trading and settlement fees of 0.03% of the value, rounded up to the centavo (`brokerage.Fees`); the broker's brokerage is the broker's own price |
| Suitability | Three questions give *conservador*, *moderado* or *arrojado* (CVM Resolution 30). No profile on file: no order. A conservative profile cannot buy variable income |

B3 is studying a move to D+1; the settlement rule is one function (`brokerage.Settlement`) for that day.

### 5.2 Brokers and prices

goonersPAY is not a B3 participant. Orders go to a broker through a small contract (`BROKER_URL`): `GET /quotes/{ticker}`; `POST /orders`, answered with the fills, where the same `client_id` trades once; and `GET /orders/{client_id}`, which says what became of an order: `404` when the broker never received it, `409` while it is open, `422` when it was refused. A `404` for a quote means that B3 does not list the ticker, and the merchant is told so. Prices for display may come from [brapi.dev](https://brapi.dev/docs/acoes) (`BRAPI_TOKEN`), which are about 15 minutes old; the price that counts is the broker's fill. Custody of the shares is at B3's depository in the merchant's name, through the broker; the platform's ledger mirrors positions and cash, not the custody itself.

Before an order, the quote tells what it would come to at the last price: the value, the fees, the total, what a purchase sets aside, and the day it settles ([02 §11.5](02-api-reference.md#115-b3)). While B3 is closed, it also tells when the next session opens. The console and the apps show these figures and calculate none of their own.

A purchase sets aside the last price, the fees and 2% more until the broker answers, and the difference goes back with the fill. A sale sets the shares aside, so that they cannot be sold twice. When an order has two parts, a standard lot and the rest on the fractional market, and the first is refused, the second is not placed.

---

## 6. Rules and authorizations

### 6.1 Crypto: the Central Bank's VASP rules

Law 14.478/2022 set the legal framework for virtual-asset service providers, and Decree 11.563/2023 made the Central Bank their regulator. Resolutions BCB 519, 520 and 521, of 10 November 2025, in force from 2 February 2026, set the authorization of the providers (SPSAVs), how they operate (including segregating clients' assets from their own) and which crypto operations count as câmbio ([Mattos Filho](https://www.mattosfilho.com.br/unico/normas-regulamentacao-ativos-virtuais/), [Demarest](https://demarest.com.br/wp-content/uploads/2025/11/Demarest_BC_regulamenta_a_prestacao_de_servicos_de_ativos_virtuais.pdf), [Cescon Barrieu](https://cesconbarrieu.com.br/novas-resolucoes-do-banco-central-sobre-ativos-virtuais/)). For goonersPAY:

- Holding crypto for merchants and converting it is a VASP activity. Production starts only with `CRYPTO_AUTHORIZATION` naming the platform's own authorization or the authorized provider it acts for; the platform refuses otherwise.
- Segregation is already the ledger's shape: custody accounts per venue and asset, merchant holdings per merchant, and invariant L6.
- Payments in stablecoins to or from abroad may be câmbio under Resolution 521; the crypto payments here are domestic (a Brazilian merchant, an exchange in Brazil or abroad through the authorized provider). Counsel classifies each flow before launch ([08](08-roadmap-risks.md)).
- Transition deadlines for providers already operating ran through 2026; one guide gives 30 October 2026 for filing authorization requests. Confirm against the Central Bank's text.
- **Sanctions screening.** Every withdrawal address is screened before anything moves, against all the sources configured, and the result is recorded (`address_screenings`), clear or not. A listed address is refused (`403 address_refused`) and the attempt is kept for compliance; a screening that cannot be completed refuses too (`503`): an error is never a pass. The sources are lists, refreshed every six hours and refused once older than 72 hours: OFAC's `SDN.CSV`, whose remarks carry each "Digital Currency Address - XBT …" ([OFAC Sanctions List Search](https://sanctionssearch.ofac.treas.gov/)), or one address per line, such as the nightly lists extracted from OFAC's data ([0xB10C/ofac-sanctioned-digital-currency-addresses](https://github.com/0xB10C/ofac-sanctioned-digital-currency-addresses)) or a compliance team's own; and a screening provider through a small contract (`GET {SCREENING_URL}?network=…&address=…` answering `{"sanctioned": …, "matches": […]}`) an adapter translates to the contracted vendor's API. Production refuses to start crypto without at least one source. The sandbox refuses its own synthetic test addresses (`0x0000000000000000000000000000000000000bad` and `TSanctionedTestAddressForSandbox12`) so integrations can see a refusal.

### 6.2 Câmbio and accounts abroad

Foreign-currency balances, conversions and payments abroad are câmbio operations and require an institution authorized by the Central Bank for câmbio, or a partnership with one under the foreign-exchange framework of Law 14.286/2021 (the eFX model). `FX_AUTHORIZATION` names it; production refuses to start without it. IOF is §4.3.

### 6.3 Reporting crypto to the Receita Federal

IN RFB 2.291 of 14 November 2025 created the DeCripto, replacing IN RFB 1.888/2019 with per-operation reporting aligned with the OECD's crypto-asset framework; providers in Brazil report their clients' operations, monthly, through e-CAC ([Mattos Filho](https://www.mattosfilho.com.br/unico/decripto-receita-federal-ocde/), [Normas Legais](https://www.normaslegais.com.br/legislacao/instrucao-normativa-rfb-2291-2025.htm), [Cepeda](https://cepeda.law/instrucao-normativa-rfb-no-2-291-2025-declaracao-de-criptoativos-decripto/?lang=en)). Sources differ on the first month due (July 2026 is the most cited). The monthly obligation started on 1 July 2026, and each month is due by the last business day of the next, 23:59:59 Brasília ([Receita Federal: atos da DeCripto](https://www.gov.br/receitafederal/pt-br/assuntos/orientacao-tributaria/declaracoes-e-demonstrativos/criptoativos/decripto), [DNA Law](https://dnalaw.law/2025/11/19/in-rfb-no-2-291-2025-inaugura-novo-marco-regulatorio-para-reporte-de-criptoativos/)).

The platform writes the file itself (`internal/decripto`), in the national-provider ("Exchange") layout of version 2.0, as the [Manual de Orientação do Leiaute da DeCripto](https://www.gov.br/receitafederal/pt-br/centrais-de-conteudo/publicacoes/manuais/manual-orientacao-leiaute-criptoativos/manualdecripto_v2.pdf) of December 2026 describes it: UTF-8 text, one record per line ending in CR LF, fields joined by `|`, no apostrophes, decimal commas without thousands separators, dates as DDMMAAAA in Brasília, CNPJ and CPF without punctuation. Version 2.0 counts from December 2026's operations, due in January 2027 ([CRCMG](https://crcmg.org.br/noticias/receita-federal-publica-versao-2-0-do-leiaute-e-atualiza-o-manual-da-decripto/)). In the records this platform writes it changed one, 2000, which only a December's file has, so the same code writes the months before. The tests reproduce the manual's own examples of records 0110, 0350, 0450 and 0650 byte for byte. Each operation of the platform's clients becomes:

| Operation | Records |
|-----------|---------|
| A crypto payment to a merchant | 0350 (code III, transfer in for the sale of goods or services, `TipoTransferenciaEntrada` 6) and 0110 (code I, the merchant sells the coins to the platform for the amount in reais, with the fee) |
| A deposit given to a merchant by an operator (§3.2) | 0350, valued in reais when it arrived |
| A conversion | 0110: buying, the merchant is the buyer and the platform the seller; selling, the reverse |
| A withdrawal to an account at another provider | 0450 (code IV, `TipoTransferenciaSaida` 1), valued in reais when sent |
| A withdrawal to a wallet no provider keeps | 0650 (code VI) |
| December's file (delivered in January) | Also 1000/1010, each client's balance in reais and in each crypto-asset on 31 December, from the ledger's postings; and 2000/2999: the platform reports from Brazil, where it is resident for tax (`CARF901`), and has no data for the CARF because it served no reportable person (reason 3): its clients are businesses that sell in Brazil |

Record 0000 names the platform (`PLATFORM_DOCUMENT`, `REPORTING_NAME`, `REPORTING_URL`) and 9999 closes the file with the count and total of each record type. The file is written on the first days of each month for the previous one and kept with its SHA-256 (`decripto_reports`); `platform decripto -month YYYY-MM` writes it out for review, and once operations has transmitted it through the Coleta Nacional with the company's e-CNPJ certificate, `platform decripto-filed` records the receipt. A filed month is never rewritten: a correction is a rectifying file. Warnings (a conversion or withdrawal that has no outcome yet (§2.1), a withdrawal without a price in reais, a CNPJ with letters, which the manual still types as digits only) are listed for operations to resolve before filing. Two things no program can tell, and operations check before a December's file: that no client is a company whose income is mostly passive and whose controllers live abroad, which the CARF would report (records 2110 to 2650, not built), and that the platform's own residence is only in Brazil.

### 6.4 B3 and the investor's profile

Orders reach B3 only through a broker authorized by the CVM and accepted as a B3 participant; goonersPAY is the merchant's interface and keeps the record. CVM Resolution 30 makes the distributor verify that a product suits the client's profile ([CVM study, Capital Aberto](https://capitalaberto.com.br/regulamentacao/estudo-sobre-cvm-30-aponta-melhorias-para-a-norma/)); the platform records the answers and the profile, refuses orders without one, and refuses variable income to a conservative profile. The broker remains responsible for its own suitability process and may replace the questionnaire with its own.


### 6.5 Screening who sends each deposit

Withdrawal addresses are screened before anything is sent (§6.1); deposits are screened before anything is credited. An exchange reports the address a deposit arrived at, not where it came from, so the platform reads the transaction on its own network (`internal/chain`) and screens every address that funded it against the same sources as withdrawals:

| Network | Lookup | Senders |
|---------|--------|---------|
| bitcoin | An Esplora server, `GET /tx/:txid` ([Esplora HTTP API](https://github.com/Blockstream/esplora/blob/master/API.md)), Blockstream's or the platform's own | The address of every input's previous output |
| ethereum, polygon | A JSON-RPC node, `eth_getTransactionByHash` and `eth_getTransactionReceipt` ([Ethereum JSON-RPC](https://ethereum.org/en/developers/docs/apis/json-rpc/)) | The transaction's signer and, for a token, the `from` of each ERC-20 `Transfer` log that paid the deposit address (a contract wallet or a router may move tokens for someone else); a transaction that paid the address nothing is refused |
| tron | A full node's HTTP API, `POST /wallet/gettransactionbyid` with `visible: true` ([TRON documentation](https://tronprotocol.github.io/documentation-en/api/http/block-and-tx-query/gettransactionbyid/)), TronGrid or the platform's own | The `owner_address` of the transaction's contract, who signed it (for TRC-20, the holder calling `transfer`) |
| any network, several sources | Comma-separated URLs in one setting are independent sources asked together: the senders are every address any of them names, and one that fails holds the deposit, so a compromised or broken source can add a sender but never hide one |
| any (and solana) | A provider through a small contract, `GET {SENDER_LOOKUP_URL}?network=…&asset=…&txid=…&address=…` answering `{"senders": […]}`, which an adapter translates to a blockchain-analytics vendor's API | What the provider answers |

Each sender's screening is recorded in `address_screenings` with the purpose `deposit_sender` and the deposit it was for. Then:

- **Clear**: the deposit goes on as before (a charge paid in time settles; one paid late, or a deposit no charge matches, waits for operations).
- **A hit**: the coins are booked to `liability.compliance_hold.<asset>` (custody against the hold), the charge waits (`held`; the intent shows `processing`, and the terminal says the payment is being checked, never why), and a compliance case opens (§6.7). A deposit no charge matches is held the same way, under the platform tenant. Funds from a person a sanctions list names are frozen, not returned: Law 13.810/2019 has the obliged entities of Law 9.613/1998 comply with UN Security Council sanctions without delay and without prior notice to the sanctioned, and report the assets to the Ministry of Justice and Public Security ([Lei 13.810/2019](https://www.planalto.gov.br/ccivil_03/_ato2019-2022/2019/lei/l13810.htm), [Resolução BCB 44/2020](https://www.ancord.org.br/wp-content/uploads/2020/11/Resolucao-BCB-n-44-de-24_11_2020.pdf)).
- **Cannot be screened** (no lookup for the network, the node down, a list stale): the deposit is held exactly as for a hit, with the reason `screening_failed`. The job re-screens such deposits every ten minutes; one that comes back clear is released by the system and settles, one that hits becomes a sanctions case. An error is never a pass.

The custody reconciliation counts held and blocked deposits as booked (they are in custody through the hold), not as unapplied; a deposit whose screening was interrupted, by a restart for example, is taken up again within minutes, and until it is finished it is reported as unapplied with that reason (`goonerspay_deposits_unscreened` counts those older than 15 minutes). In the sandbox the in-memory exchange knows who sent each simulated deposit; `POST /v1/sandbox/crypto/payments/{id}` with `{"from": "TSanctionedTestAddressForSandbox12"}` shows a held payment.

### 6.6 The travel rule

FATF Recommendation 16 has the provider sending a virtual-asset transfer pass the identification of who sends and who receives it to the provider receiving it. Resolution BCB 520/2025 (art. 44) brings it to Brazil in two stages: between authorized providers in Brazil by February 2027, and in operations with the exterior by February 2028; the resolution sets no minimum value, and providers may rely on clients' documented self-declarations during both stages ([CSMV](https://www.csmv.com.br/boletins/o-novo-marco-regulatorio-do-banco-central-para-ativos-virtuais-analise-das-resolucoes-bcb-no-519-520-e-521-2025/), [Chambers](https://chambers.com/articles/o-novo-marco-regulatório-do-banco-central-para-ativos-virtuais-análise-das-resoluções), [Notabene](https://notabene.id/post/brazils-central-bank-regulates-virtual-asset-service-providers-what-bcb-resolutions-mean-for-crypto-compliance)). Resolution 521 requires identifying the owner of a self-custodied wallet a client transfers to or from.

The data travels in the interVASP Messaging Standard, IVMS101.2023 ([the standard](https://cdn.jsdelivr.net/npm/ivms101@2.0.0/specs/ivms101-2023.md), [21 Analytics](https://21analytics.ch/blog/what-is-the-intervasp-messaging-standard-ivms-and-why-it-should-be-the-basics-of-your-fatf-travel-rule-implementation)): `originator.originatorPerson`, `beneficiary.beneficiaryPerson`, `originatingVASP`, `beneficiaryVASP` and `payloadMetadata.payloadVersion` `101.2023`. `internal/travelrule` builds and validates it against the standard's constraints: C1 and C4 (what identifies an originator), C2 (a birth date in the past), C3 (ISO 3166 countries), C5 and C6 (a legal name), C7 and C9 (a legal person's identifier type, registration authority, no country of issue), C8 (a usable address), C10 (a registration authority on GLEIF's list, embedded from its version 1.9) and C11 (the LEI's ISO 17442 check digits). A merchant with a CNPJ is a legal person whose identifier is a `RAID` of the CNPJ registry (`RA000681`, "Cadastro Nacional da Pessoa Jurídica", Receita Federal, in [GLEIF's Registration Authorities List](https://www.gleif.org/en/lei-data/code-lists/gleif-registration-authorities-list)), identified at the platform by its merchant id; one with a CPF (an MEI) is a natural person with a `TXID` issued by Brazil. The platform is the originating provider, by its LEI (`PLATFORM_LEI`) or its CNPJ.

**Withdrawals.** Every withdrawal carries the data (above `TRAVEL_RULE_THRESHOLD_BRL` when set; by default every one). The beneficiary is the merchant itself unless the request names another (`beneficiary`: type, name, document, country, address). Then:

- To an account at another provider (`destination_type` `exchange`), `beneficiary_vasp` (name, LEI, country, the network's id for it) is required, and the message goes through the travel-rule network before anything moves: `POST {TRAVEL_RULE_URL}/transfers` with the payload, answering `accepted` or `rejected` once the receiving provider has. A rejection refuses the withdrawal (`422 travel_rule_rejected`, with the provider's reason), no answer refuses it too (`503`), and so does a missing network: the coins never leave without an acceptance.
- To a self-hosted wallet, there is nobody to send it to: the request is the merchant's declaration of who owns the wallet (itself by default), recorded as `self_declared`.

Every attempt, accepted or not, is kept in `travel_rule_messages` with the payload as sent; the withdrawal's response carries its id and status.

**Names.** Where the lists carry names, the names in travel-rule data are screened too:

- OFAC's `SDN.CSV`: its individuals and entities, not vessels or aircraft;
- the UN Security Council Consolidated List: its individuals and entities with their aliases, except the low-quality ones.

Names are compared as words, without accents, punctuation, order or the particles of Portuguese and Spanish names ("AL-ZAWAHIRI, Ayman" is "Ayman al-Zawahiri", "SILVA, João da" is "Joao Silva"). A name that only resembles a listed one is a **possible match**, treated like a hit until a person decides. That covers the same words spelled one edit apart or transliterated another way (MOHAMMED, MUHAMMAD; QADHAFI, GADDAFI), and a partial name covering at least half of a listed one ("Ayman Zawahiri"). Arabic particles are ignored, and every word must match. When compliance closes or releases a possible match, that name and entry are cleared for the tenant; an exact match is never cleared. A beneficiary or receiving provider on the list refuses the withdrawal (`403`, a review on record); an originator another provider names, or a payer who declares a listed name, holds the deposit exactly as a listed address does (`name_match`); a listed name that arrives after the deposit settled opens a review. Namesakes are common, which is why a person decides (runbook §4.12). Address lists and providers' address contracts carry no names: without the SDN list, names are not screened and the metric `goonerspay_name_screenings_total{result="skipped"}` says so. The sandbox lists the synthetic name "Sandbox Sanctioned Person".

**Personal data.** IVMS101 payloads and payers' declarations name people and their documents. They are stored sealed under the partner's own key, each bound to its record (a message whose deposit is not known yet belongs to no partner, and waits under the platform's key), and read back only by `GET /v1/travel-rule/messages/{id}` with the `travel_rule:read` scope; lists carry none. After the record-keeping period (`TRAVEL_RULE_RETENTION_YEARS`, default ten, as Circular BCB 3.978/2020 art. 67 is read for institutions the Central Bank regulates ([Confidata](https://confidata.com.br/blog/prazo-guarda-documentos-empresa-tabela-lgpd)); never under the five years of Law 9.613/1998 art. 10; confirm against the Circular's text) the nightly job redacts them: what each transfer was and how it ended stays, the names go.

**Deposits.** The travel-rule adapter posts what other providers send to `POST /v1/travel-rule/inbound`, signed like the platform's own webhooks (the `webhook-id`, `webhook-timestamp` and `webhook-signature` headers, HMAC-SHA256 with `TRAVEL_RULE_INBOUND_SECRET`, five minutes of tolerance). The platform answers `accepted`, or `rejected` with the reason when the payload breaks the standard or the address is not one of its own; both are recorded, and the same reference twice answers the first result. An accepted message is matched to its deposit by transaction id, or by asset, network, address, memo and amount, whichever arrives first. A message naming a beneficiary whose document is not the merchant's opens a review. At the counter, the checkout may ask the customer's name and CPF (the console's Cobrar does; `payer` on the confirmation); that declaration is recorded as the deposit's originator. A deposit worth `TRAVEL_RULE_REVIEW_BRL` or more (default R$ 5.000,00) that arrives with neither opens a review; it is not held, since paying from a self-hosted wallet is the ordinary case at a counter, and a message that arrives later closes the review by itself.

### 6.7 Compliance cases

Held deposits and travel-rule reviews are compliance cases (`compliance_cases`), one per deposit and kind, read and decided through `GET /v1/compliance/cases`, `POST /v1/compliance/cases/{id}/decision` (scopes `compliance:read` and `compliance:write`; a partner's `*` key reads cases but cannot decide them, since `compliance:write` is granted by name to the platform's compliance officers), the console's Compliance screen, or `platform compliance-cases` and `platform compliance-decide` for the platform tenant's (deposits no charge matches). A decision needs a note and is kept with who made it:

| Case | Decisions |
|------|-----------|
| A deposit held, `sanctions_hit` or `screening_failed` | **release**: the hold is undone; a charge that waited settles for the intent's amount (the wait was the platform's, so the result account absorbs the market's move); a deposit no charge matches becomes an ordinary unapplied deposit. **block**: the coins stay in `liability.compliance_hold`, the charge is canceled (`payment_intent.canceled`, reason `compliance`), and operations reports it ([runbook §4.12](../integration/operations-runbook.md#412-a-held-crypto-deposit)) |
| A review, `originator_missing` or `beneficiary_mismatch` | **close**: nothing was held |

Neither the merchant's apps nor the payment's webhooks say why a payment is being checked: the tenant receives `compliance.case_opened` and `compliance.case_decided`, and the payment `payment_intent.processing` with the reason `under_review` (Law 9.613/1998, art. 11, forbids telling the client about a report to the COAF). `GET /v1/compliance/screenings` lists every screening, and `GET /v1/travel-rule/messages` every message, sent and received.

---

## 7. Configuration

| Variable | Meaning |
|----------|---------|
| `EXCHANGES` | `binance`, `kraken`, `coinbase`, comma-separated; `sandbox` (the default in the sandbox) is an in-memory venue |
| `BINANCE_API_KEY`, `BINANCE_SECRET_KEY` | Binance spot keys (trade and withdraw, IP-restricted) |
| `KRAKEN_API_KEY`, `KRAKEN_SECRET_KEY`, `KRAKEN_WITHDRAW_KEYS` | Kraken keys; withdrawal key names per address (`address=name;…`), as Kraken only withdraws to named addresses |
| `COINBASE_KEY_NAME`, `COINBASE_PRIVATE_KEY` | CDP key name (`organizations/…/apiKeys/…`) and its EC private key (PEM) |
| `CRYPTO_AUTHORIZATION` | Required in production with any exchange (§6.1) |
| `CRYPTO_FEE_BPS`, `CRYPTO_SPREAD_BPS` | Defaults 150 and 50 |
| `FX_PROVIDER` | `wise`, or `sandbox` (the default in the sandbox) |
| `WISE_TOKEN`, `WISE_PROFILE_ID`, `WISE_BASE_URL` | Wise Platform credentials and profile |
| `FX_AUTHORIZATION` | Required in production with an FX provider (§6.2) |
| `FX_FEE_BPS`, `FX_SPREAD_BPS`, `IOF_FX_OUT_BPS`, `IOF_FX_IN_BPS` | Conversion fee and spread; IOF out and in (defaults 350 and 38) |
| `BROKER_URL`, `BROKER_TOKEN`, `BROKER_NAME` | The broker contract of §5.2; the sandbox uses an in-memory broker |
| `BRAPI_TOKEN` | Display prices from brapi.dev |
| `SANCTIONS_LISTS` | Sanctions lists, comma-separated paths or https URLs: OFAC's `SDN.CSV`, the UN Security Council Consolidated List (XML), or one address per line (§6.1). Production requires it with the SDN file and the UN list: merchants' names at KYB and the names in travel-rule data are screened only against lists that hold names |
| `SCREENING_URL`, `SCREENING_TOKEN` | A screening provider's adapter (§6.1). With the lists, production needs at least one source |
| `PLATFORM_DOCUMENT`, `REPORTING_NAME`, `REPORTING_URL` | The platform's CNPJ, name and URL in the DeCripto (record 0000) and the travel rule; production needs the CNPJ and the URL with crypto on |
| `BITCOIN_ESPLORA_URL`, `ETHEREUM_RPC_URL`, `POLYGON_RPC_URL`, `TRON_API_URL`, `TRON_API_KEY` | Where the senders of deposits are read on each network (§6.5); comma-separated URLs are independent sources asked together |
| `SENDER_LOOKUP_URL`, `SENDER_LOOKUP_TOKEN` | A provider's adapter for the networks without their own lookup, and solana. Production needs every network covered |
| `TRAVEL_RULE_URL`, `TRAVEL_RULE_TOKEN` | The travel-rule network's adapter (§6.6); the sandbox uses an in-memory network |
| `TRAVEL_RULE_INBOUND_SECRET` | The `whsec_…` secret the adapter signs inbound messages with; required in production with crypto |
| `TRAVEL_RULE_THRESHOLD_BRL`, `TRAVEL_RULE_REVIEW_BRL` | From what value a withdrawal carries the data (default: every one) and a deposit without originator data opens a review (default 5000) |
| `PLATFORM_LEI` | The platform's LEI, sent as the originating provider's identifier when set |
| `TRAVEL_RULE_RETENTION_YEARS` | How long the travel rule's personal data is kept before it is redacted (default 10, at least 5) |

Every basis-point setting accepts 0 to 2000. Production refuses the sandbox venue, the sandbox FX provider, and either line without its authorization.

---

## 8. Operations and what is left

The periodic jobs run every minute under a lease, so one replica runs them:

- the exchanges' deposits are read and matched, for charges that are open or ended in the last seven days (§3.2), and paid charges are sold;
- crypto charges nobody paid are canceled;
- conversions, withdrawals, payments abroad and B3 orders without an outcome are asked about (§2.1);
- credits into the accounts abroad are read and applied by reference (§4.1);
- deposits that could not be screened are screened again every ten minutes (§6.5);
- payments abroad of the last 14 days are looked at every six hours, in case they came back (§4.2);
- B3 trades are settled after D+2;
- last month's DeCripto is written on the first days of the month.

Operations procedures are in the [operations runbook](../integration/operations-runbook.md).

**Custody reconciliation, every night after 02:00 Brasília.** For each exchange and for the currency provider the platform reads the account's balances (Binance `GET /api/v3/account`, Kraken `Balance`, Coinbase `GET /api/v3/brokerage/accounts`, every page, Wise's balances; available plus held) and compares each asset with the sum of `asset.custody.<venue>.<asset>` across every tenant, plus the deposits and credits that arrived and the ledger has not applied. Before comparing, it records the venue's last week of deposits for every asset, so a transfer that arrived when no charge was waiting is found too. Each difference is a `custody_mismatch` exception (expected, actual, the gap, and how many trades and transfers there have no outcome yet, which may explain it). Each unapplied deposit is an `unapplied_crypto_deposit` and each unapplied credit an `unapplied_fx_credit`, in the reconciliation queue under the platform tenant (`00000000-0000-0000-0000-000000000000`); `platform recon-custody` runs it on demand. A venue that cannot be read is an exception too (`custody_unreadable`), never a pass. In the sandbox the in-memory venue keeps balances as a real account would, so the end-to-end test proves the books and the venue agree after payments, conversions and withdrawals, and catches a coin that leaves without a journal.

Before production, in order:

1. The authorizations of §6 (or the partners that hold them), and contracts with the exchanges, the FX institution, the broker and a screening provider (or the lists' sources).
2. The câmbio reporting the FX institution requires; the first DeCripto filings reviewed with the accountants before transmission.
3. A contract with a travel-rule network (TRP, TRISA or a vendor) and its adapter to the contract of §6.6; nodes or an analytics provider for the senders of deposits on every network; the Central Bank's detailed requirements for the travel rule as they are published, and the reports of difficulties with counterparties the resolution asks for; a name-screening provider if §6.6's matching is not enough; confirming the retention period against Circular BCB 3.978/2020.
4. Read-only keys at each venue for the custody reconciliation, separate from the trading keys.
5. Classification by counsel of each flow under Resolution BCB 521 (domestic payment, câmbio, or international transfer).
6. **Wise's access for a Brazilian account.** A personal API token cannot do what §4 needs: Wise says that funding transfers and reading balance statements through one is supported only for accounts based in the United States, Canada, Australia, New Zealand, Singapore and Malaysia ([personal API tokens](https://docs.wise.com/guides/developer/auth-and-security/personal-api-token)), and those two calls need strong customer authentication for a profile registered anywhere else ([SCA](https://docs.wise.com/guides/developer/auth-and-security/sca-and-2fa)). The contract with Wise has to say which credentials the platform gets, and how it reads statements and funds transfers without a person approving each one. The adapter does not answer Wise's authentication challenge.
7. **Small real transactions before the first merchant.** The adapters follow the venues' documents and were never run against the venues. Some points the documents leave open: that Binance takes the network fee out of the amount asked for (the platform adds it); that a balance at Wise is its `amount` plus its `reservedAmount`; that the statement's number for a returned payment ends in the transfer's ID. Wise now documents its API by version (`2026Q4`), while the adapter calls the `/v1` to `/v4` paths. One purchase, one sale, one withdrawal and one payment abroad of small amounts, followed by `platform recon-custody`, settle them.
