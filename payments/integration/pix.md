# Connecting to a bank (PSP) for Pix

The platform receives Pix through a partner PSP (a bank or payment institution that participates in Pix) using the **API Pix**. That is the standard the Banco Central publishes (github.com/bacen/pix-api, v2.x) and every PSP exposes to its receiving users. Because the contract is standard, the integration is mostly configuration. The one piece that is not standard is sending Pix (payouts), which goes through a small bank-specific adapter.

## Model A: receiving user of a PSP (implemented)

```mermaid
sequenceDiagram
  autonumber
  participant P as Platform
  participant PSP as Partner PSP (API Pix)
  participant Payer as Payer's bank app
  P->>PSP: POST /oauth/token (client credentials, mutual TLS)
  P->>PSP: PUT /webhook/{chave} {webhookUrl}
  P->>PSP: PUT /cob/{txid} {valor, chave, calendario}
  PSP-->>P: 201 cob {location, pixCopiaECola}
  P-->>Payer: Dynamic BR Code (QR on the terminal or checkout)
  Payer->>PSP: Pays (via SPI)
  PSP->>P: POST {webhookUrl}/pix {pix: [...]} (mutual TLS, PSP's client certificate)
  P->>PSP: GET /pix/{e2eid} (never trust the webhook body)
  P->>P: Ledger: credit the merchant wallet and fund the safeguarding reserve
  Note over P,PSP: Refunds: PUT /pix/{e2eid}/devolucao/{id} → webhook when DEVOLVIDO / NAO_REALIZADO
  Note over P,PSP: Canceled or not paid in time: PATCH /cob/{txid} {status: REMOVIDA_PELO_USUARIO_RECEBEDOR}
```

### What to obtain from the PSP

| Item | Variable |
|------|----------|
| API Pix base URL for homologation and production, including the major version (`…/v2`) | `PIX_BASE_URL` |
| OAuth token URL and how client credentials are sent (HTTP Basic, the usual choice, or form fields) | `PIX_TOKEN_URL`, `apipix.Config.TokenAuth` |
| `client_id` / `client_secret` with scopes `cob.write cob.read pix.write pix.read webhook.write webhook.read` | `PIX_CLIENT_ID`, `PIX_CLIENT_SECRET` |
| The client certificate for mutual TLS (issued by the PSP, or an ICP-Brasil certificate registered with it) and the PSP's server CA | `PIX_TLS_CERT`, `PIX_TLS_KEY`, `PIX_TLS_CA` |
| The Pix key of the platform's receiving account (CNPJ or random EVP key) | `PIX_KEY` |
| The CA of the PSP's **webhook client certificate**, so the platform can verify the PSP when it calls the webhook | `PIX_WEBHOOK_TLS_CA` |
| The transfer (payout) API documentation | A `pixout.Sender` adapter |

### Steps

1. **Run against the simulator.** `docker compose up` already runs this whole flow with `pixsim` (API Pix with mutual TLS both ways). `internal/pixsim/sim_test.go` and `internal/e2e` exercise every call.
2. **Point to the PSP's homologation environment**: set the variables above, `PLATFORM_ENV=certification`, and a public HTTPS address for `PIX_WEBHOOK_ADDR` (`PIX_WEBHOOK_PUBLIC_URL`). The platform registers the webhook at start. The PSP will POST to `<PIX_WEBHOOK_PUBLIC_URL>/pix`, which is exactly the path the receiver serves.
3. **Check PSP-specific behaviour** against the standard: token auth style, scope names, whether `PUT /webhook` is allowed or must be done in the PSP's portal, webhook retry policy, how soon a received Pix appears in `GET /pix` (the platform reads each one again for five minutes) and how often that list may be read (once a minute), whether it reports the `txid` of a static code as it was written, and certificate rotation. The client already retries 429 and 5xx on idempotent calls, refreshes the token on 401, and maps problem responses (with `violacoes`) to `apipix.Error`.
4. **Run the Pix scenarios** of [certification-test-plan.md](certification-test-plan.md) with the PSP's test payers.
5. **Production**: switch the URLs and certificates, and keep the webhook CA pinned to the PSP's client CA only.

### Payouts (sending Pix)

API Pix covers receiving only. Each bank exposes its own API for sending transfers, so payouts go through the `pixout.Sender` interface:

```go
type Sender interface {
	Send(ctx context.Context, t Transfer) (Result, error) // idempotent on t.IdempotencyKey (the payout ID)
	Get(ctx context.Context, id string) (Result, error)   // id is that key
}
```

`pixout.HTTPSender` implements a small generic contract (`POST /pagamentos/pix`, `GET /pagamentos/pix/{id}`), which is what `pixsim` serves. For a real bank, write an adapter that maps `Transfer` to the bank's request (amount as `"123.45"`, key type and key, idempotency header or field), and maps its statuses to `EM_PROCESSAMENTO`, `REALIZADO` and `NAO_REALIZADO`.

Two answers move money, so an adapter gives them only when it is sure:

- **`*pixout.Rejection`** from `Send`: the bank refused the transfer, and nothing was sent. The merchant gets the money back at once, with the bank's explanation. An expired credential, a rate limit or "this key is already being processed" (401, 403, 408, 409, 425, 429) is not a refusal.
- **`pixout.ErrNotFound`** from `Get`: the bank has never received a transfer with this key. The platform then sends it again with the same key.

Any other error leaves the payout `processing`. The wallet was debited in the same transaction that wrote the payout down, so a server that stops at any point leaves either both or neither. `FinishPayouts` asks `Get` about each open payout every minute. One the bank does not know is sent again until 25 minutes after the merchant asked, unless the merchant may no longer move money out; after that the money goes back. What the bank's API cannot tell reaches operations after 30 minutes ([runbook §4.19](operations-runbook.md#419-something-without-an-outcome)).

### How a charge ends

A charge that is canceled, or that nobody paid by its `expiracao` (30 minutes), is taken back with `PATCH /cob/{txid}`. When the PSP refuses, because the charge was paid or removed before, `GET /cob/{txid}` says which, and a paid one is credited like any other. (The same `GET` finds a charge whose creation was carried out but not answered.) No charge is given up on the platform's word alone, so a PSP that is down leaves it open until it answers. The one exception is a merchant who cancels: the payment is canceled after five seconds, and the charge is taken back later.

A Pix that still arrives after that, or a second one for a charge already paid, goes back to its payer with `PUT /pix/{e2eid}/devolucao/{id}` (natureza `ORIGINAL`). The ID comes from the Pix's own end-to-end ID, so a repeated request never returns it twice. The merchant's wallet is not touched. A devolução that ends `NAO_REALIZADO` leaves the money in suspense and raises `pix_not_returned` ([runbook §4.18](operations-runbook.md#418-pix-that-no-sale-was-waiting-for)).

### Static codes, and Pix that name nobody

A static code is made without the PSP: by a shop's phone that has no connection, or once for a counter ([02 §8.9](../docs/02-api-reference.md#89-get-v1merchantsidpix-code)). It holds `PIX_KEY` and a `txid` of up to 25 characters that starts with the shop's own twelve. Whoever pays it needs no charge at the PSP, and the PSP cannot tell whether a `txid` was used before.

- **The `txid` is a shop's**: the Pix becomes a sale of that shop, already paid, whatever its amount. The platform returns none by itself. Anybody can make a second code with the same `txid`, so returning a "repeated" or a "wrong" one would let a customer pay a centavo, show the receipt and get a sale's money back.
- **It is no shop's, or there is none** (a transfer to the key, a home-made code, a closed shop, more than one payment may be): the money goes to the platform's own books (`liability.recon_suspense` of the platform tenant), and `unidentified_pix` asks operations whose it is ([runbook §4.18](operations-runbook.md#418-pix-that-no-sale-was-waiting-for)). What the PSP or the payer's bank returns of it meanwhile is booked by itself.

API Pix notifies only Pix that carry a `txid`. The others are found in the list the platform reads every minute.

### Lost notifications, reconciliation and MED returns

**Every minute** the platform reads `GET /pix?inicio=…&fim=…` (paged with `paginacao.paginaAtual`) from where it stopped, and books the Pix whose webhook never came. It leaves out the last 15 seconds, whose notifications may still be on the way, and reads the five minutes before again, for a PSP that lists a Pix late. Every Pix goes through the same path as the webhook, which re-reads it with `GET /pix/{e2eid}` and is idempotent: nothing is credited twice.

**Every day at 06:00** (Brasília time) it compares the previous day's list with the ledger, and those of the seven days before that it was down for. Amounts that differ from the charge, and credits the PSP does not know, become exceptions. `platform recon-pix -tenant … -date …` runs the same thing on demand.

**Also every day** it reads, a day at a time, every Pix of the last 100 days with a devolução (`devolucaoPresente=true`), because a payer has 80 days to complain, and the banks up to 11 more to decide ([Guia MED](https://www.bcb.gov.br/content/estabilidadefinanceira/pix/Guia_MED.pdf), version 4.4). A return whose notification was lost is booked then. One of a sale that neither the platform nor a payer's bank asked for was made in the PSP's own screens: its cash goes to suspense, and `unmatched_refund` asks operations to charge it to the merchant.

Devoluções the platform did not request, with `natureza` `MED_OPERACIONAL` (BE08) or `MED_FRAUDE` (FR01), are returns made by the payer's PSP under the Mecanismo Especial de Devolução. They debit the merchant (whatever its balance cannot cover is booked as owed and recovered from later credits), mark the payment refunded and send `payment_intent.med_returned` ([runbook §4.7](operations-runbook.md#47-pix-returned-under-the-med)). `pixsim` can play one: `POST /sim/med/{e2eid}`.

### Gaps to close before production volume

| Gap | What to add |
|-----|-------------|
| Due-date charges (`cobv`), Pix Automático (`rec`, `cobr`) | Same client pattern, new endpoints of the same standard |
| MED claims against the platform as the payer's PSP | Only relevant with outgoing Pix volume under Model B |

## Model B: direct SPI participant (future)

Becoming a direct Pix participant means a BCB authorization as a Pix participant with its own ISPB, connection to the RSFN, ICP-Brasil certificates, ISO 20022 messages to the SPI (`pacs.008` credit transfers, `pacs.002` status, `pacs.004` returns), the DICT API for keys, and homologation with the Banco Central. None of that is in this repository. The seams are where it would plug in: an SPI-backed `pixout.Sender` for outgoing transfers, and an inbound handler that turns SPI credits into the same `OnPix` path the API Pix webhook uses today.
