package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/assets"
	"github.com/monolito123/Gooners/payments/platform/internal/db"
	"github.com/monolito123/Gooners/payments/platform/internal/exchange"
	"github.com/monolito123/Gooners/payments/platform/internal/fx"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/travelrule"
)

// What becomes of a crypto withdrawal or a payment abroad.
const (
	OutgoingProcessing = "processing" // asked for, and the venue has not said that it left
	OutgoingSent       = "sent"
	OutgoingFailed     = "failed" // it did not leave, or it came back: the merchant has it all again
)

// mostFeeTimes bounds what a venue may charge for a withdrawal: this many times what the merchant
// pays for it. Beyond that nothing is sent.
const mostFeeTimes = 2

// outgoing is a merchant's asset on its way out of a venue, as asset_transfers keeps it: a crypto
// withdrawal, or a payment to a bank abroad.
type outgoing struct {
	id, tenant, merchant string
	kind                 string // crypto or fx
	venue, asset, status string
	units, fee           int64  // the fee is the merchant's, on top of the units
	venueFee             *int64 // what the venue charged, once it said so
	value                *int64 // in reais, when it was sent
	to                   destination
	ref, txid, reason    string
	askedAt              time.Time
	by                   Order // who asked for it, while it is sent
}

// destination is where a transfer goes: an address, or a bank account.
type destination struct {
	Network     string         `json:"network,omitempty"`
	Address     string         `json:"address,omitempty"`
	Memo        string         `json:"memo,omitempty"`
	Type        string         `json:"type,omitempty"` // wallet or exchange
	Beneficiary fx.Beneficiary `json:"beneficiary,omitzero"`
	Reference   string         `json:"reference,omitempty"`
}

// outgoingNames is what the books and the events call each kind.
var outgoingNames = map[string]struct{ key, typ, event string }{
	"crypto": {"crypto_withdraw", "crypto_withdrawal", "crypto.withdrawal"},
	"fx":     {"fx_payout", "international_payout", "international.payout"},
}

const outgoingCols = `id, tenant_id::text, merchant_id, kind, venue, asset, status, units, fee_units, venue_fee, value_brl, destination,
	COALESCE(venue_ref, ''), COALESCE(txid, ''), COALESCE(reason, ''), created_at`

func (s *Service) getOutgoing(ctx context.Context, tenantID, id string) (*outgoing, error) {
	t := &outgoing{}
	var to []byte
	err := s.pool.QueryRow(ctx, `SELECT `+outgoingCols+` FROM asset_transfers WHERE tenant_id = $1 AND id = $2`, tenantID, id).Scan(&t.id, &t.tenant, &t.merchant, &t.kind, &t.venue,
		&t.asset, &t.status, &t.units, &t.fee, &t.venueFee, &t.value, &to, &t.ref, &t.txid, &t.reason, &t.askedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	t.asset = strings.TrimSpace(t.asset)
	return t, json.Unmarshal(to, &t.to)
}

// requestID is the ID of what was asked for with key: a request made again finds the first.
func requestID(prefix, tenantID, key string) string {
	if key == "" {
		return ids.New(prefix)
	}
	return ids.FromSeed(prefix, []byte(tenantID+"\n"+key))
}

// askedBefore is the transfer an earlier request with t's key asked for, or nil. The key of another
// transfer is refused.
func (s *Service) askedBefore(ctx context.Context, t *outgoing) (*outgoing, error) {
	was, err := s.getOutgoing(ctx, t.tenant, t.id)
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	case was.kind != t.kind || was.merchant != t.merchant || was.asset != t.asset || was.units != t.units || was.to != t.to:
		return nil, invalid("the Idempotency-Key was used for another transfer")
	}
	return was, nil
}

// taken is what a transfer takes from the merchant and from the venue's custody. A venue takes its
// network fee together with the coins; what the currency provider charges is booked once it says.
func (t *outgoing) taken() []ledger.Posting {
	left := t.units + t.fee
	if t.kind == "fx" {
		left = t.units
	}
	ps := []ledger.Posting{{Account: ledger.MerchantHolding(t.merchant, t.asset), Direction: ledger.Debit, Amount: t.units + t.fee},
		{Account: ledger.Custody(t.venue, t.asset), Direction: ledger.Credit, Amount: left}}
	return append(ps, assetResult(t.asset, t.units+t.fee-left)...)
}

// feeLeft is what stays with the platform of the fee that left custody when the transfer was taken.
// It is negative when the venue charged more.
func (t *outgoing) feeLeft() int64 {
	switch {
	case t.venueFee == nil:
		return 0
	case t.kind == "fx":
		return -*t.venueFee
	}
	return t.fee - *t.venueFee
}

// send takes a transfer's units and fee from the merchant, together with the note that the venue is
// being asked, and asks it. What it answers is in the status: processing while that is not known.
func (s *Service) send(ctx context.Context, t *outgoing) (*outgoing, error) {
	if err := s.ensure(ctx, t.tenant, custodyAcct(t.venue, t.asset), holdingAcct(t.merchant, t.asset), resultAcct(t.asset)); err != nil {
		return nil, err
	}
	names := outgoingNames[t.kind]
	to, err := json.Marshal(t.to)
	if err != nil {
		return nil, err
	}
	t.askedAt, t.status = s.cfg.Now(), OutgoingProcessing
	posted, err := s.postAlso(ctx, t.tenant, names.key+":"+t.id, names.typ, t.id, t.taken(), func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO asset_transfers (id, tenant_id, merchant_id, kind, venue, asset, units, fee_units, destination, status, value_brl, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'processing', $10, $11)`, t.id, t.tenant, t.merchant, t.kind, t.venue, t.asset, t.units, t.fee, to, t.value, t.askedAt); err != nil {
			return err
		}
		return audit(ctx, tx, t.tenant, t.by.Actor, names.typ+".order", t.id, t.by.detail(map[string]any{"merchant_id": t.merchant, "asset": t.asset, "units": t.units}))
	})
	if err != nil {
		return nil, err
	}
	if !posted { // by a request with the same key at the same moment, which asks the venue
		return s.getOutgoing(ctx, t.tenant, t.id)
	}
	actx, cancel := s.asking(ctx, t.askedAt)
	defer cancel()
	out, err := s.askOutgoing(actx, t, false)
	return s.concludeOutgoing(ctx, t, out, err)
}

// askOutgoing asks the venue for a transfer; again asks what became of it.
func (s *Service) askOutgoing(ctx context.Context, t *outgoing, again bool) (exchange.Transfer, error) {
	if t.kind == "fx" {
		if s.fx == nil || s.fx.Name() != t.venue {
			return exchange.Transfer{}, fmt.Errorf("the currency provider %s is not configured", t.venue)
		}
		ask := s.fx.Pay
		if again {
			ask = s.fx.FindPayment
		}
		p, err := ask(ctx, fx.Payment{ClientID: t.id, Currency: t.asset, Units: t.units, Beneficiary: t.to.Beneficiary, Reference: t.to.Reference, AskedAt: t.askedAt})
		return exchange.Transfer{ID: p.ID, State: p.State, Reason: p.Reason, FeeUnits: p.FeeUnits, HasFee: p.HasFee}, err
	}
	venue, err := s.venue(t.venue)
	if err != nil {
		return exchange.Transfer{}, err
	}
	ask := venue.Withdraw
	if again {
		ask = venue.FindWithdrawal
	}
	var failed error
	out, err := ask(ctx, exchange.Withdrawal{ClientID: t.id, Asset: t.asset, Network: t.to.Network, Address: t.to.Address, Memo: t.to.Memo, Units: t.units,
		FeeUnits: t.fee, MostFee: mostFeeTimes * t.fee, AskedAt: t.askedAt, VenueID: t.ref, Used: func(ref string) bool {
			var used bool // by a transfer of any partner: they share the platform's account
			if err := s.pool.QueryRow(db.Everywhere(ctx), `SELECT EXISTS (SELECT 1 FROM asset_transfers WHERE venue = $1 AND venue_ref = $2 AND id <> $3)`, t.venue, ref, t.id).Scan(&used); err != nil {
				failed = err
			}
			return used
		}})
	if failed != nil {
		return exchange.Transfer{}, failed
	}
	return out, err
}

// concludeOutgoing books what the venue said about a transfer: it left, or it did not and the
// merchant has it back. Until the venue knows, or while nobody does, it stays processing.
func (s *Service) concludeOutgoing(ctx context.Context, t *outgoing, out exchange.Transfer, err error) (*outgoing, error) {
	var reason, detail string
	if err != nil {
		if reason, detail = s.failure(err, t.askedAt), err.Error(); reason == "" {
			s.log.Warn("the outcome of a transfer is not known yet", "transfer", t.id, "venue", t.venue, "err", err)
			return s.getOutgoing(ctx, t.tenant, t.id)
		}
	} else {
		if err := s.keepOutgoing(ctx, t, out); err != nil { // the venue has it: ResumeOutgoing goes on
			s.log.Error("a transfer's answer is not kept yet", "transfer", t.id, "ref", out.ID, "err", err)
			return s.getOutgoing(ctx, t.tenant, t.id)
		}
		switch out.State {
		case exchange.Sent:
			if err := s.bookSent(ctx, t); err != nil {
				s.log.Error("a transfer was sent and is not booked yet", "transfer", t.id, "ref", out.ID, "err", err)
			}
			return s.getOutgoing(ctx, t.tenant, t.id)
		case exchange.Failed:
			reason, detail = FailedRefused, nonEmpty(out.Reason, "canceled by "+t.venue)
		default:
			return s.getOutgoing(ctx, t.tenant, t.id)
		}
	}
	s.log.Warn("a transfer failed", "transfer", t.id, "venue", t.venue, "reason", reason, "err", detail)
	if err := s.giveOutgoingBack(ctx, t, OutgoingProcessing, reason, detail); err != nil && !errors.Is(err, ErrConflict) {
		return nil, err
	}
	return s.getOutgoing(ctx, t.tenant, t.id)
}

// keepOutgoing keeps the venue's reference, the transaction and the fee, as soon as they are known.
func (s *Service) keepOutgoing(ctx context.Context, t *outgoing, out exchange.Transfer) error {
	var fee *int64
	if out.HasFee {
		fee = &out.FeeUnits
	}
	return s.pool.QueryRow(ctx, `UPDATE asset_transfers SET venue_ref = COALESCE(venue_ref, NULLIF($2, '')), txid = COALESCE(NULLIF($3, ''), txid),
		venue_fee = CASE WHEN status = 'processing' THEN COALESCE($4, venue_fee) ELSE venue_fee END, updated_at = now() WHERE id = $1 RETURNING COALESCE(venue_ref, ''), COALESCE(txid, ''), venue_fee`,
		t.id, out.ID, out.TxID, fee).Scan(&t.ref, &t.txid, &t.venueFee)
}

// bookSent ends a transfer that left, with the difference between what the merchant paid for it and
// what the venue charged.
func (s *Service) bookSent(ctx context.Context, t *outgoing) error {
	names := outgoingNames[t.kind]
	end := func(ctx context.Context, tx pgx.Tx) error {
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM asset_transfers WHERE id = $1 FOR UPDATE`, t.id).Scan(&status); err != nil {
			return err
		}
		switch status {
		case OutgoingSent:
			return nil
		case OutgoingFailed:
			return fmt.Errorf("%w: %s was given back, and %s sent it as %s", ErrConflict, t.id, t.venue, t.ref)
		}
		if _, err := tx.Exec(ctx, `UPDATE asset_transfers SET status = 'sent', updated_at = now() WHERE id = $1`, t.id); err != nil {
			return err
		}
		return s.tell(ctx, tx, t.tenant, t.merchant, names.event+".sent", t.event(), map[string]string{"crypto": "envio de " + quantity(t.asset, t.units) + " feito.",
			"fx": "pagamento de " + quantity(t.asset, t.units) + " ao exterior feito."}[t.kind])
	}
	n, custody := t.feeLeft(), ledger.Custody(t.venue, t.asset)
	if n < 0 {
		have, err := s.ledger.Balance(ctx, t.tenant, custody)
		if err != nil {
			return err
		}
		if have < -n { // more left than the books have there: the custody reconciliation shows the rest
			s.log.Error("a venue's fee is more than its custody holds", "transfer", t.id, "account", custody, "fee", *t.venueFee, "have", have)
			n = -have
		}
	}
	if n == 0 {
		return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return end(ctx, tx) })
	}
	return s.postThen(ctx, t.tenant, names.key+"_fee:"+t.id, names.typ+"_fee", t.id, append(assetResult(t.asset, n), adds(custody, n)), end)
}

// giveOutgoingBack gives the merchant the units and the fee of a transfer again.
func (s *Service) giveOutgoingBack(ctx context.Context, t *outgoing, from, reason, detail string) error {
	names := outgoingNames[t.kind]
	_, err := s.postAlso(ctx, t.tenant, names.key+"_back:"+t.id, names.typ+"_reversed", t.id, ledger.Reverse(t.taken()), func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE asset_transfers SET status = 'failed', reason = $3, detail = $4, updated_at = now() WHERE id = $1 AND status = $2`, t.id, from, reason, detail)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: the transfer ended meanwhile", ErrConflict)
		}
		data := t.event()
		data["reason"] = reason
		return s.tell(ctx, tx, t.tenant, t.merchant, names.event+".failed", data, map[string]string{"crypto": "o envio de " + quantity(t.asset, t.units),
			"fx": "o pagamento de " + quantity(t.asset, t.units) + " ao exterior"}[t.kind]+" não deu certo, e o valor voltou para o seu saldo.")
	})
	return err
}

func (t *outgoing) event() map[string]any {
	a, _ := assets.Get(t.asset)
	if t.kind == "fx" {
		return map[string]any{"id": t.id, "merchant_id": t.merchant, "currency": t.asset, "amount": a.Format(t.units)}
	}
	e := map[string]any{"id": t.id, "merchant_id": t.merchant, "asset": t.asset, "amount": a.Format(t.units), "network": t.to.Network}
	if t.txid != "" {
		e["txid"] = t.txid
	}
	return e
}

// ResumeOutgoing finds out what became of transfers without an outcome: every minute in the first
// hour, then every ten (a venue may have a person approve a withdrawal). It returns how many ended.
func (s *Service) ResumeOutgoing(ctx context.Context) (int, error) {
	return s.resume(ctx, `UPDATE asset_transfers SET updated_at = now() WHERE id IN (SELECT id FROM asset_transfers
		WHERE status = 'processing' AND updated_at < now() - CASE WHEN created_at > now() - interval '1 hour' THEN interval '1 minute' ELSE interval '10 minutes' END
		ORDER BY updated_at LIMIT 200 FOR UPDATE SKIP LOCKED) RETURNING tenant_id::text, id`, func(ctx context.Context, x openRow) (bool, error) {
		t, err := s.getOutgoing(ctx, x.tenant, x.id)
		if err != nil || t.status != OutgoingProcessing {
			return false, err
		}
		out, err := s.askOutgoing(ctx, t, true)
		t, err = s.concludeOutgoing(ctx, t, out, err)
		return err == nil && t.status != OutgoingProcessing, err
	})
}

// FindReturnedPayouts looks again, every six hours for two weeks, at the payments abroad that were
// sent. One the beneficiary's bank returned goes back to its merchant, the fee included. It returns
// how many did.
func (s *Service) FindReturnedPayouts(ctx context.Context) (int, error) {
	return s.resume(ctx, `UPDATE asset_transfers SET updated_at = now() WHERE id IN (SELECT id FROM asset_transfers
		WHERE kind = 'fx' AND status = 'sent' AND created_at > now() - interval '14 days' AND updated_at < now() - interval '6 hours'
		ORDER BY updated_at LIMIT 200 FOR UPDATE SKIP LOCKED) RETURNING tenant_id::text, id`, func(ctx context.Context, x openRow) (bool, error) {
		t, err := s.getOutgoing(ctx, x.tenant, x.id)
		if err != nil {
			return false, err
		}
		out, err := s.askOutgoing(ctx, t, true)
		if err != nil || out.State != exchange.Failed {
			return false, err
		}
		err = s.takeBack(ctx, t, out.Reason)
		return err == nil, err
	})
}

// takeBack ends a payment abroad whose money came back, sent or still on its way.
func (s *Service) takeBack(ctx context.Context, t *outgoing, why string) error {
	s.log.Warn("a payment abroad came back", "transfer", t.id, "venue", t.venue, "status", t.status, "reason", why)
	return s.giveOutgoingBack(ctx, t, t.status, FailedReturned, nonEmpty(why, "returned"))
}

// ---------------------------------------------------------------- crypto withdrawals

// CryptoWithdrawal sends a merchant's crypto to an address.
type CryptoWithdrawal struct {
	ID, MerchantID, Asset, Network, Address, Memo, Amount, Venue, Status string
	Units, FeeUnits                                                      int64
	// DestinationType says where the coins go: "wallet" (one no provider keeps, the
	// default) or "exchange" (an account at another provider). The DeCripto reports them
	// apart (records 0650 and 0450).
	DestinationType string
	ValueBRL        *int64 // at the best price to sell when sent
	TxID            string // once the venue gives it
	FailureReason   string
	CreatedAt       time.Time
	// TravelRule is the identification sent (to a provider) or declared (for a wallet).
	TravelRule *TravelRuleMessage
}

// CryptoWithdrawalRequest asks to send a merchant's crypto out. Beneficiary is who owns the
// destination (the merchant itself when nil); BeneficiaryVASP is the provider that holds it,
// required for destination_type exchange.
type CryptoWithdrawalRequest struct {
	MerchantID, Asset, Network, Address, Memo, Amount, DestinationType string
	Beneficiary                                                        *travelrule.Party
	BeneficiaryVASP                                                    *travelrule.VASP
	// Key identifies the request (the caller's Idempotency-Key): made again, it finds the first.
	Key string
	By  Order
}

func (t *outgoing) withdrawal() *CryptoWithdrawal {
	a, _ := assets.Get(t.asset)
	return &CryptoWithdrawal{ID: t.id, MerchantID: t.merchant, Asset: t.asset, Network: t.to.Network, Address: t.to.Address, Memo: t.to.Memo, Amount: a.Format(t.units), Venue: t.venue,
		Status: t.status, Units: t.units, FeeUnits: t.fee, DestinationType: nonEmpty(t.to.Type, "wallet"), ValueBRL: t.value, TxID: t.txid, FailureReason: t.reason, CreatedAt: t.askedAt}
}

// GetCryptoWithdrawal reads a withdrawal.
func (s *Service) GetCryptoWithdrawal(ctx context.Context, tenantID, id string) (*CryptoWithdrawal, error) {
	t, err := s.getOutgoing(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if t.kind != "crypto" {
		return nil, ErrNotFound
	}
	w := t.withdrawal()
	msg, err := scanTravel(s.pool.QueryRow(ctx, `SELECT `+travelCols+` FROM travel_rule_messages WHERE transfer_id = $1 AND direction = 'outbound' ORDER BY created_at DESC LIMIT 1`, id))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	w.TravelRule = msg
	return w, nil
}

// WithdrawCrypto sends units of an asset from the merchant's holding to an address outside
// the platform, from a venue whose custody covers it. The network fee is the merchant's.
// Before anything moves, the address is screened and the travel-rule data is sent or
// recorded (docs/09 §6.1 and §6.6). What the venue answers is in the status.
func (s *Service) WithdrawCrypto(ctx context.Context, tenantID string, r CryptoWithdrawalRequest) (*CryptoWithdrawal, error) {
	if s.exchanges == nil {
		return nil, ErrCryptoDisabled
	}
	switch r.DestinationType {
	case "":
		r.DestinationType = "wallet"
	case "wallet", "exchange":
	default:
		return nil, invalid("destination_type is wallet or exchange")
	}
	if r.DestinationType == "exchange" && r.BeneficiaryVASP == nil {
		return nil, invalid("beneficiary_vasp is required for a transfer to another provider (destination_type exchange)")
	}
	a, err := cryptoAsset(r.Asset)
	if err != nil {
		return nil, err
	}
	if !a.OnNetwork(r.Network) {
		return nil, invalid("%s moves on %s, not %q", a.Code, strings.Join(a.Networks, ", "), r.Network)
	}
	if re := addressFormats[r.Network]; re == nil || !re.MatchString(r.Address) {
		return nil, invalid("%q is not a %s address", r.Address, r.Network)
	}
	units, err := a.Parse(r.Amount)
	if err != nil || units <= 0 {
		return nil, invalid("amount: a positive %s amount", a.Code)
	}
	t := &outgoing{id: requestID("cw", tenantID, r.Key), tenant: tenantID, merchant: r.MerchantID, kind: "crypto", asset: a.Code, units: units, fee: cryptoNetworkFees[a.Code+"/"+r.Network],
		to: destination{Network: r.Network, Address: r.Address, Memo: r.Memo, Type: r.DestinationType}, by: r.By}
	if was, err := s.askedBefore(ctx, t); err != nil {
		return nil, err
	} else if was != nil {
		return s.GetCryptoWithdrawal(ctx, tenantID, t.id)
	}
	m, err := s.GetMerchant(ctx, tenantID, r.MerchantID)
	if err != nil {
		return nil, err
	}
	if err := requireMoneyOut(m); err != nil {
		return nil, err
	}
	// Nothing is sent to an address sanctions screening has not cleared (docs/09 §6.1). It
	// comes before the balance check, so every attempt is screened and recorded.
	if err := s.screenAddress(ctx, tenantID, m.ID, r.Network, r.Address); err != nil {
		return nil, err
	}
	need := t.units + t.fee
	have, err := s.holds(ctx, tenantID, ledger.MerchantHolding(m.ID, a.Code))
	if err != nil {
		return nil, err
	}
	if have < need {
		return nil, fmt.Errorf("%w: the %s balance does not cover %s plus the network fee %s", ErrFunds, a.Code, a.Format(t.units), a.Format(t.fee))
	}
	for _, v := range s.exchanges.Venues {
		if c, err := s.ledger.Balance(ctx, tenantID, ledger.Custody(v.Name(), a.Code)); err == nil && c >= need {
			t.venue = v.Name()
			break
		}
	}
	if t.venue == "" {
		return nil, fmt.Errorf("%w: no venue holds enough %s; treasury must rebalance", ErrUnavailable, a.Code)
	}
	t.value = s.worth(ctx, a, t.units)
	// Travel rule: to another provider the data goes first and the coins only if it accepts.
	if _, err = s.travelRuleOut(ctx, tenantID, m, t.withdrawal(), r.Beneficiary, r.BeneficiaryVASP); err != nil {
		return nil, err
	}
	if _, err = s.send(ctx, t); err != nil {
		return nil, err
	}
	return s.GetCryptoWithdrawal(ctx, tenantID, t.id)
}

// ---------------------------------------------------------------- payments abroad

// InternationalPayout is a payment from a merchant's foreign account to a bank abroad.
type InternationalPayout struct {
	ID            string         `json:"id"`
	Object        string         `json:"object"`
	MerchantID    string         `json:"merchant_id"`
	Currency      string         `json:"currency"`
	Units         int64          `json:"units"`
	Amount        string         `json:"amount"`
	Fee           string         `json:"fee"`
	Beneficiary   fx.Beneficiary `json:"beneficiary"`
	Reference     string         `json:"reference"`
	Status        string         `json:"status"`
	FailureReason string         `json:"failure_reason,omitempty"`
	CreatedAt     string         `json:"created_at"`
}

// PayoutAbroad asks for a payment to a bank abroad.
type PayoutAbroad struct {
	MerchantID, Currency, Amount, Reference string
	Beneficiary                             fx.Beneficiary
	// Key identifies the request (the caller's Idempotency-Key): made again, it finds the first.
	Key string
	By  Order
}

func (t *outgoing) payout() *InternationalPayout {
	a, _ := assets.Get(t.asset)
	return &InternationalPayout{ID: t.id, Object: "international_payout", MerchantID: t.merchant, Currency: t.asset, Units: t.units, Amount: a.Format(t.units), Fee: a.Format(t.fee),
		Beneficiary: t.to.Beneficiary, Reference: t.to.Reference, Status: t.status, FailureReason: t.reason, CreatedAt: t.askedAt.UTC().Format(time.RFC3339)}
}

// GetInternationalPayout reads a payment abroad.
func (s *Service) GetInternationalPayout(ctx context.Context, tenantID, id string) (*InternationalPayout, error) {
	t, err := s.getOutgoing(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if t.kind != "fx" {
		return nil, ErrNotFound
	}
	return t.payout(), nil
}

// PayAbroad sends money from the merchant's foreign account to a bank abroad. The fee is in the
// currency. What the provider answers is in the status.
func (s *Service) PayAbroad(ctx context.Context, tenantID string, r PayoutAbroad) (*InternationalPayout, error) {
	if s.fx == nil {
		return nil, ErrFXDisabled
	}
	a, err := fxCurrency(r.Currency)
	if err != nil {
		return nil, err
	}
	units, err := a.Parse(r.Amount)
	if err != nil || units <= 0 {
		return nil, invalid("amount: a positive %s amount", a.Code)
	}
	if err := r.Beneficiary.Validate(a.Code); err != nil {
		return nil, invalid("%v", err)
	}
	if len(r.Reference) > 35 {
		return nil, invalid("reference is limited to 35 characters")
	}
	t := &outgoing{id: requestID("ip", tenantID, r.Key), tenant: tenantID, merchant: r.MerchantID, kind: "fx", venue: s.fx.Name(), asset: a.Code, units: units, fee: fxPayoutFees[a.Code],
		to: destination{Beneficiary: r.Beneficiary, Reference: r.Reference}, by: r.By}
	if was, err := s.askedBefore(ctx, t); err != nil {
		return nil, err
	} else if was != nil {
		return was.payout(), nil
	}
	m, err := s.GetMerchant(ctx, tenantID, r.MerchantID)
	if err != nil {
		return nil, err
	}
	if err := requireMoneyOut(m); err != nil {
		return nil, err
	}
	have, err := s.holds(ctx, tenantID, ledger.MerchantHolding(m.ID, a.Code))
	if err != nil {
		return nil, err
	}
	if have < t.units+t.fee {
		return nil, fmt.Errorf("%w: the %s account does not cover %s plus the fee %s", ErrFunds, a.Code, a.Format(t.units), a.Format(t.fee))
	}
	if t, err = s.send(ctx, t); err != nil {
		return nil, err
	}
	return t.payout(), nil
}
