package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/assets"
	"github.com/monolito123/Gooners/payments/platform/internal/brokerage"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/pricing"
	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
)

// Why an order at B3 cannot go in. Each has a code of its own at the API: what to do next differs.
var (
	// ErrInvestDisabled is an investment call without a configured broker.
	ErrInvestDisabled = fmt.Errorf("%w: no broker is configured", ErrDisabled)
	// ErrUnlisted is a ticker B3 does not trade.
	ErrUnlisted = errors.New("not listed at B3")
	// ErrMarketClosed is an order outside B3's session.
	ErrMarketClosed = errors.New("B3 is closed")
	// ErrNoProfile is a merchant that has not answered the suitability questionnaire.
	ErrNoProfile = errors.New("no investor profile")
	// ErrProfile is a purchase that does not fit the merchant's profile.
	ErrProfile = errors.New("the investor profile does not fit")
)

// Investor profiles (suitability, Resolução CVM 30).
const (
	ProfileConservative = "conservador"
	ProfileModerate     = "moderado"
	ProfileAggressive   = "arrojado"
)

// SuitabilityAnswers are the questionnaire's three answers, each 0 to 2: how long the money
// can stay invested, how much loss the merchant accepts, how much the merchant knows of
// variable income.
type SuitabilityAnswers struct {
	Horizon    int `json:"horizon"`    // 0 under a year, 1 one to three years, 2 longer
	Tolerance  int `json:"tolerance"`  // 0 no loss, 1 some loss, 2 large swings
	Experience int `json:"experience"` // 0 none, 1 some, 2 broad
}

// Profile scores the answers.
func (a SuitabilityAnswers) Profile() (string, error) {
	for _, v := range []int{a.Horizon, a.Tolerance, a.Experience} {
		if v < 0 || v > 2 {
			return "", invalid("each answer is 0, 1 or 2")
		}
	}
	switch n := a.Horizon + a.Tolerance + a.Experience; {
	case n <= 1 || a.Tolerance == 0:
		return ProfileConservative, nil
	case n <= 4:
		return ProfileModerate, nil
	}
	return ProfileAggressive, nil
}

// InvestorProfile is the merchant's suitability on file.
type InvestorProfile struct {
	MerchantID string             `json:"merchant_id"`
	Profile    string             `json:"profile"`
	Answers    SuitabilityAnswers `json:"answers"`
	UpdatedAt  string             `json:"updated_at"`
}

// SetInvestorProfile records the questionnaire and the profile it gives.
func (s *Service) SetInvestorProfile(ctx context.Context, tenantID, merchantID string, a SuitabilityAnswers) (*InvestorProfile, error) {
	if _, err := s.GetMerchant(ctx, tenantID, merchantID); err != nil {
		return nil, err
	}
	p, err := a.Profile()
	if err != nil {
		return nil, err
	}
	b, _ := json.Marshal(a)
	if _, err := s.pool.Exec(ctx, `INSERT INTO investor_profiles (tenant_id, merchant_id, profile, answers, updated_at) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (merchant_id) DO UPDATE SET profile = EXCLUDED.profile, answers = EXCLUDED.answers, updated_at = EXCLUDED.updated_at`,
		tenantID, merchantID, p, b, s.cfg.Now()); err != nil {
		return nil, err
	}
	return s.GetInvestorProfile(ctx, tenantID, merchantID)
}

// GetInvestorProfile reads the profile on file.
func (s *Service) GetInvestorProfile(ctx context.Context, tenantID, merchantID string) (*InvestorProfile, error) {
	p := &InvestorProfile{MerchantID: merchantID}
	var b []byte
	var at time.Time
	err := s.pool.QueryRow(ctx, `SELECT profile, answers, updated_at FROM investor_profiles WHERE tenant_id = $1 AND merchant_id = $2`, tenantID, merchantID).Scan(&p.Profile, &b, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: answer the suitability questionnaire first", ErrNoProfile)
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(b, &p.Answers)
	p.UpdatedAt = at.UTC().Format(time.RFC3339)
	return p, nil
}

// InvestmentQuote is an instrument's price with what B3 says about it.
type InvestmentQuote struct {
	Ticker     string    `json:"ticker"`
	Name       string    `json:"name"`
	Kind       string    `json:"kind"` // share, unit or bdr
	Lot        int64     `json:"lot"`
	Last       string    `json:"last"`
	Change     string    `json:"change,omitempty"`
	At         time.Time `json:"at"`
	MarketOpen bool      `json:"market_open"`
	// OpensAt is when the session opens next, while it is closed.
	OpensAt *time.Time `json:"opens_at,omitempty"`
	// Estimate is what an order for the quantity asked about would come to.
	Estimate *OrderEstimate `json:"estimate,omitempty"`
}

// OrderEstimate is an order's amounts at the last price. The order trades at the market, so what
// it comes to can differ.
type OrderEstimate struct {
	Side     string `json:"side"`
	Quantity int64  `json:"quantity"`
	Gross    int64  `json:"gross"`
	Fees     int64  `json:"fees"`
	Total    int64  `json:"total"` // buy: what leaves the wallet; sell: what settlement credits
	// SetAside is what a purchase takes from the wallet until the broker answers.
	SetAside  int64  `json:"set_aside,omitempty"`
	SettlesOn string `json:"settles_on"`
}

// QuoteInstrument returns a B3 instrument's last price, and with a quantity what buying or
// selling so many would come to.
func (s *Service) QuoteInstrument(ctx context.Context, ticker, side string, quantity int64) (*InvestmentQuote, error) {
	if s.broker == nil {
		return nil, ErrInvestDisabled
	}
	in, err := brokerage.Parse(ticker)
	if err != nil {
		return nil, unlisted(err)
	}
	if quantity != 0 {
		if err := checkOrder(side, quantity); err != nil {
			return nil, err
		}
	}
	q, err := s.lastPrice(ctx, in.Ticker)
	if err != nil {
		return nil, err
	}
	out := &InvestmentQuote{Ticker: in.Ticker, Name: q.Name, Kind: in.Kind, Lot: in.Lot, Last: q.Last, Change: q.Change,
		At: q.At.UTC().Truncate(time.Second), MarketOpen: s.marketOpen()} // whole seconds: the iPhone reads no others
	trade := s.cfg.Now()
	if !out.MarketOpen {
		trade = brokerage.DefaultSession.Opens(trade)
		at := trade.UTC()
		out.OpensAt = &at
	}
	if quantity == 0 {
		return out, nil
	}
	out.Estimate, err = estimate(side, quantity, q.Last, trade)
	return out, err
}

// estimate is what an order comes to at a price, on a day.
func estimate(side string, quantity int64, price string, day time.Time) (*OrderEstimate, error) {
	gross, err := brokerage.Cost(quantity, price)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	e := &OrderEstimate{Side: side, Quantity: quantity, Gross: gross, Fees: brokerage.Fees(gross), SettlesOn: brokerage.Settlement(day).Format("2006-01-02")}
	if side == "sell" {
		e.Total = max(0, e.Gross-e.Fees)
		return e, nil
	}
	e.Total = e.Gross + e.Fees
	e.SetAside = e.Total + e.Gross/50 // 2% for the market to move before the order is filled
	return e, nil
}

// checkOrder checks what every order, and every question about one, must say.
func checkOrder(side string, quantity int64) error {
	if side != "buy" && side != "sell" {
		return invalid("side must be buy or sell")
	}
	if quantity <= 0 || quantity > 1_000_000 {
		return invalid("quantity must be between 1 and 1.000.000")
	}
	return nil
}

// lastPrice asks for a ticker's last price.
func (s *Service) lastPrice(ctx context.Context, ticker string) (brokerage.Quote, error) {
	q, err := s.broker.Quote(ctx, ticker)
	switch {
	case errors.Is(err, brokerage.ErrUnlisted):
		return q, unlisted(err)
	case err != nil:
		return q, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return q, nil
}

func unlisted(err error) error { return fmt.Errorf("%w: %v", ErrUnlisted, err) }

// marketOpen is B3's session; the sandbox trades around the clock.
func (s *Service) marketOpen() bool {
	return s.cfg.Env != "production" || brokerage.DefaultSession.IsOpen(s.cfg.Now())
}

// What becomes of an order at B3.
const (
	OrderProcessing = "processing" // placed, and what the broker did is not known yet
	OrderExecuted   = "executed"
	OrderSettled    = "settled"
	OrderFailed     = "failed" // nothing was traded: the merchant has the money, or the shares, back
)

// InvestmentOrder is a buy or sell at B3 and its settlement.
type InvestmentOrder struct {
	ID         string   `json:"id"`
	Object     string   `json:"object"`
	MerchantID string   `json:"merchant_id"`
	Ticker     string   `json:"ticker"`
	Side       string   `json:"side"`
	Quantity   int64    `json:"quantity"`        // what was traded, once that is known
	Price      string   `json:"price,omitempty"` // the average
	Gross      int64    `json:"gross"`
	Fees       int64    `json:"fees"`
	Total      int64    `json:"total"` // buy: what left the wallet; sell: what settlement credits
	Status     string   `json:"status"`
	TradeDate  string   `json:"trade_date"`
	SettlesOn  string   `json:"settles_on"`
	Legs       []string `json:"legs"` // the broker's order IDs: standard lot and fractional market
	// Partial says that only part of the order was traded. The amounts are of that part, and the
	// merchant has the rest back.
	Partial       bool   `json:"partial"`
	FailureReason string `json:"failure_reason,omitempty"`

	tenant, broker string
	taken          int64 // a purchase's reais, or the cost of the shares a sale took
	askedAt        time.Time
	legs           []orderLeg
}

// orderLeg is an order's part on one of B3's markets, and what became of it.
type orderLeg struct {
	ClientID string `json:"client_id"`
	Ticker   string `json:"ticker"`
	Quantity int64  `json:"quantity"`
	State    string `json:"state,omitempty"` // executed or failed; empty while nobody knows
	Ref      string `json:"ref,omitempty"`
	Executed int64  `json:"executed,omitempty"`
	Gross    int64  `json:"gross,omitempty"`
	Fees     int64  `json:"fees,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

const orderCols = `id, tenant_id::text, merchant_id, broker, ticker, side, quantity, COALESCE(price, ''), gross, fees, status, trade_date, settles_on, broker_refs, partial,
	COALESCE(reason, ''), taken, COALESCE(asked_at, created_at), legs`

func scanOrder(row pgx.Row) (*InvestmentOrder, error) {
	o := &InvestmentOrder{Object: "investment_order"}
	var trade, settles time.Time
	var legs []byte
	err := row.Scan(&o.ID, &o.tenant, &o.MerchantID, &o.broker, &o.Ticker, &o.Side, &o.Quantity, &o.Price, &o.Gross, &o.Fees, &o.Status, &trade, &settles, &o.Legs, &o.Partial,
		&o.FailureReason, &o.taken, &o.askedAt, &legs)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	o.TradeDate, o.SettlesOn = trade.Format("2006-01-02"), settles.Format("2006-01-02")
	switch {
	case o.Side == "sell":
		o.Total = o.Gross - o.Fees
	case o.Status == OrderProcessing:
		o.Total = o.taken
	default:
		o.Total = o.Gross + o.Fees
	}
	return o, json.Unmarshal(legs, &o.legs)
}

func (s *Service) investmentOrder(ctx context.Context, tenantID, id string) (*InvestmentOrder, error) {
	return scanOrder(s.pool.QueryRow(ctx, `SELECT `+orderCols+` FROM investment_orders WHERE tenant_id = $1 AND id = $2`, tenantID, id))
}

// InvestmentRequest asks for an order at B3.
type InvestmentRequest struct {
	MerchantID, Ticker, Side string
	Quantity                 int64
	// Key identifies the request (the caller's Idempotency-Key): made again, it finds the first.
	Key string
}

// Invest buys or sells a quantity of a B3 instrument for the merchant, at the market, through
// the broker: whole lots on the standard market, the rest on the fractional one. A purchase is
// paid from the wallet at once (and owed to the broker until D+2); a sale's proceeds arrive
// in the wallet at D+2. What the order may cost, or the shares, leaves the merchant before the
// broker is asked; without an answer the order stays processing, and ResumeInvestments finds out.
func (s *Service) Invest(ctx context.Context, tenantID string, r InvestmentRequest) (*InvestmentOrder, error) {
	if s.broker == nil {
		return nil, ErrInvestDisabled
	}
	if err := checkOrder(r.Side, r.Quantity); err != nil {
		return nil, err
	}
	in, err := brokerage.Parse(r.Ticker)
	if err != nil {
		return nil, unlisted(err)
	}
	o := &InvestmentOrder{ID: requestID("inv", tenantID, r.Key), MerchantID: r.MerchantID, Ticker: in.Ticker, Side: r.Side, Quantity: r.Quantity, tenant: tenantID, broker: s.broker.Name()}
	for i, leg := range in.Legs(r.Quantity) {
		o.legs = append(o.legs, orderLeg{ClientID: fmt.Sprintf("%s-%d", o.ID, i), Ticker: leg.Ticker, Quantity: leg.Quantity})
	}
	was, err := s.investmentOrder(ctx, tenantID, o.ID)
	switch {
	case err == nil && (was.MerchantID != o.MerchantID || was.Ticker != o.Ticker || was.Side != o.Side || was.asked() != o.Quantity):
		return nil, invalid("the Idempotency-Key was used for another order")
	case !errors.Is(err, ErrNotFound):
		return was, err
	}
	m, err := s.GetMerchant(ctx, tenantID, r.MerchantID)
	if err != nil {
		return nil, err
	}
	if err := requireActive(m); err != nil {
		return nil, err
	}
	if !s.marketOpen() {
		return nil, fmt.Errorf("%w: it opens at %s", ErrMarketClosed, brokerage.DefaultSession.Opens(s.cfg.Now()).UTC().Format(time.RFC3339))
	}
	prof, err := s.GetInvestorProfile(ctx, tenantID, m.ID)
	if err != nil {
		return nil, err
	}
	if o.Side == "buy" && prof.Profile == ProfileConservative {
		return nil, fmt.Errorf("%w: a conservative one and variable income (%s); review the questionnaire", ErrProfile, o.Ticker)
	}
	if o.Side == "buy" {
		q, err := s.lastPrice(ctx, o.Ticker)
		if err != nil {
			return nil, err
		}
		e, err := estimate(o.Side, o.Quantity, q.Last, s.cfg.Now())
		if err != nil {
			return nil, err
		}
		o.taken = e.SetAside
	}
	if err := s.takeForOrder(ctx, o); err != nil {
		if was, werr := s.investmentOrder(ctx, tenantID, o.ID); werr == nil {
			return was, nil // a request with the same key was a moment earlier
		}
		return nil, err
	}
	actx, cancel := s.asking(ctx, o.askedAt)
	defer cancel()
	for i, leg := range o.legs {
		e, err := s.broker.Place(actx, o.order(leg))
		if leg = s.legDone(leg, e, err, o.askedAt); leg.State == OrderExecuted {
			s.keepLeg(ctx, o, i, leg)
			continue
		}
		if leg.State != "" {
			s.keepLeg(ctx, o, i, leg)
		}
		for j := i + 1; j < len(o.legs); j++ { // the rest would only add to what went wrong
			next := o.legs[j]
			next.State, next.Reason, next.Detail = OrderFailed, FailedRefused, "not placed: the part before it was not executed"
			s.keepLeg(ctx, o, j, next)
		}
		break
	}
	return s.concludeOrder(ctx, o)
}

// asked is the quantity an order was placed for: what was traded may be less.
func (o *InvestmentOrder) asked() int64 {
	n := int64(0)
	for _, l := range o.legs {
		n += l.Quantity
	}
	if n == 0 { // from before the legs were kept
		return o.Quantity
	}
	return n
}

func (o *InvestmentOrder) order(l orderLeg) brokerage.Order {
	return brokerage.Order{ClientID: l.ClientID, Account: o.MerchantID, Ticker: l.Ticker, Side: o.Side, Quantity: l.Quantity}
}

// takeForOrder takes what an order may cost from the wallet, or the shares it sells from the
// position, together with the note that the broker is being asked.
func (s *Service) takeForOrder(ctx context.Context, o *InvestmentOrder) error {
	o.askedAt = s.cfg.Now()
	trade, settles := pricing.Date(o.askedAt), brokerage.Settlement(o.askedAt)
	note := func(ctx context.Context, tx pgx.Tx) error {
		legs, err := json.Marshal(o.legs)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO investment_orders (id, tenant_id, merchant_id, broker, ticker, side, quantity, status, trade_date, settles_on, taken, legs, asked_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'processing', $8, $9, $10, $11, $12)`, o.ID, o.tenant, o.MerchantID, o.broker, o.Ticker, o.Side, o.Quantity, trade, settles, o.taken, legs, o.askedAt)
		return err
	}
	if o.Side == "sell" {
		return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			var held, cost int64
			err := tx.QueryRow(ctx, `SELECT quantity, cost FROM positions WHERE merchant_id = $1 AND ticker = $2 FOR UPDATE`, o.MerchantID, o.Ticker).Scan(&held, &cost)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if held < o.Quantity {
				return fmt.Errorf("%w: %d %s held, %d to sell", ErrFunds, held, o.Ticker, o.Quantity)
			}
			o.taken = prorate(cost, o.Quantity, held) // the cost of what is sold, at its average
			if _, err := tx.Exec(ctx, `UPDATE positions SET quantity = quantity - $3, cost = cost - $4 WHERE merchant_id = $1 AND ticker = $2`, o.MerchantID, o.Ticker, o.Quantity, o.taken); err != nil {
				return err
			}
			return note(ctx, tx)
		})
	}
	if err := s.ensure(ctx, o.tenant, ordersInTransit(),
		ledger.Account{ID: ledger.BrokerSettlement(o.broker), Code: "liability.broker_settlement", Currency: assets.Base, NormalSide: ledger.Credit}); err != nil {
		return err
	}
	if have, err := s.ledger.Balance(ctx, o.tenant, ledger.MerchantWallet(o.MerchantID)); err != nil || have < o.taken {
		return fmt.Errorf("%w: about %s needed, %s available", ErrFunds, brlText(o.taken), brlText(have))
	}
	posted, err := s.postAlso(ctx, o.tenant, "invest_take:"+o.ID, "investment_buy", o.ID, []ledger.Posting{{Account: ledger.MerchantWallet(o.MerchantID), Direction: ledger.Debit, Amount: o.taken},
		{Account: ledger.AccOrdersInTransit, Direction: ledger.Credit, Amount: o.taken}}, note)
	if err == nil && !posted {
		err = fmt.Errorf("%w: a request at the same moment placed the order", ErrConflict)
	}
	return err
}

// legDone is a leg with what the broker said about it, if that settles what became of it.
func (s *Service) legDone(l orderLeg, e brokerage.Execution, err error, askedAt time.Time) orderLeg {
	if err == nil {
		l.State, l.Ref, l.Executed, l.Gross, l.Fees = OrderExecuted, e.OrderID, e.Quantity, e.GrossCents, e.FeesCents
		return l
	}
	if l.Reason = s.failure(err, askedAt); l.Reason != "" {
		l.State, l.Detail = OrderFailed, err.Error()
	}
	s.log.Warn("an order's part at B3 was not executed", "order", l.ClientID, "ticker", l.Ticker, "reason", nonEmpty(l.Reason, "not known yet"), "err", err)
	return l
}

// noteLeg keeps what became of a leg. The first account of it stands: it reports false when there is
// one already.
func (s *Service) noteLeg(ctx context.Context, o *InvestmentOrder, i int, l orderLeg) (bool, error) {
	b, _ := json.Marshal(l)
	tag, err := s.pool.Exec(ctx, `UPDATE investment_orders SET legs = jsonb_set(legs, ARRAY[$2::text], $3), updated_at = now()
		WHERE id = $1 AND status = 'processing' AND legs->($2::text::int)->>'state' IS NULL`, o.ID, strconv.Itoa(i), b)
	return err == nil && tag.RowsAffected() == 1, err
}

// keepLeg is noteLeg for what the broker said.
func (s *Service) keepLeg(ctx context.Context, o *InvestmentOrder, i int, l orderLeg) {
	if _, err := s.noteLeg(ctx, o, i, l); err != nil {
		s.log.Error("an order's outcome is not kept yet", "order", l.ClientID, "ref", l.Ref, "err", err) // ResumeInvestments asks again
	}
}

// concludeOrder books an order once what became of all its parts is known.
func (s *Service) concludeOrder(ctx context.Context, o *InvestmentOrder) (*InvestmentOrder, error) {
	o, err := s.investmentOrder(ctx, o.tenant, o.ID)
	if err != nil || o.Status != OrderProcessing {
		return o, err
	}
	done := *o
	done.Quantity, done.Legs = 0, []string{}
	reason, detail := "", ""
	for _, l := range o.legs {
		switch l.State {
		case "":
			return o, nil
		case OrderExecuted:
			done.Quantity, done.Gross, done.Fees, done.Legs = done.Quantity+l.Executed, done.Gross+l.Gross, done.Fees+l.Fees, append(done.Legs, l.Ref)
		default:
			reason, detail = nonEmpty(reason, l.Reason), nonEmpty(detail, l.Detail)
		}
	}
	if done.Quantity == 0 {
		err = s.failOrder(ctx, o, reason, detail)
	} else {
		done.Partial, done.Price = done.Quantity < o.Quantity, assets.Price(done.Quantity*100, assetBRL(), done.Gross, assetBRL(), 4)
		err = s.bookOrder(ctx, o, &done)
	}
	if err != nil && !errors.Is(err, ErrConflict) {
		s.log.Error("an order at B3 is not booked yet", "order", o.ID, "err", err) // ResumeInvestments goes on
	}
	return s.investmentOrder(ctx, o.tenant, o.ID)
}

// failOrder gives back what an order took.
func (s *Service) failOrder(ctx context.Context, o *InvestmentOrder, reason, detail string) error {
	end := func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE investment_orders SET status = 'failed', reason = $2, detail = $3, updated_at = now() WHERE id = $1 AND status = 'processing'`, o.ID, reason, detail)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: the order ended meanwhile", ErrConflict)
		}
		return webhooks.Enqueue(ctx, tx, o.tenant, "investment.order.failed", map[string]any{"id": o.ID, "merchant_id": o.MerchantID, "ticker": o.Ticker, "side": o.Side, "reason": reason})
	}
	if o.Side == "sell" {
		return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			if err := end(ctx, tx); err != nil {
				return err
			}
			return o.hold(ctx, tx, o.Quantity, o.taken)
		})
	}
	_, err := s.postAlso(ctx, o.tenant, "invest_back:"+o.ID, "investment_reversed", o.ID, []ledger.Posting{{Account: ledger.AccOrdersInTransit, Direction: ledger.Debit, Amount: o.taken},
		{Account: ledger.MerchantWallet(o.MerchantID), Direction: ledger.Credit, Amount: o.taken}}, end)
	return err
}

// hold adds shares and what they cost to the merchant's position.
func (o *InvestmentOrder) hold(ctx context.Context, tx pgx.Tx, quantity, cost int64) error {
	_, err := tx.Exec(ctx, `INSERT INTO positions (tenant_id, merchant_id, ticker, quantity, cost) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (merchant_id, ticker) DO UPDATE SET quantity = positions.quantity + EXCLUDED.quantity, cost = positions.cost + EXCLUDED.cost`,
		o.tenant, o.MerchantID, o.Ticker, quantity, cost)
	return err
}

// bookOrder books what was traded. A purchase is owed to the broker, and what it did not cost goes
// back to the wallet; one that cost more than was taken for it (the market jumped) takes the rest,
// as far as the wallet has it, and the merchant owes what is missing. A sale's proceeds wait for
// settlement; shares that were not sold go back to the position.
func (s *Service) bookOrder(ctx context.Context, o, done *InvestmentOrder) error {
	end := func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE investment_orders SET status = 'executed', quantity = $2, price = $3, gross = $4, fees = $5, broker_refs = $6, partial = $7, updated_at = now()
			WHERE id = $1 AND status = 'processing'`, o.ID, done.Quantity, done.Price, done.Gross, done.Fees, done.Legs, done.Partial)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if o.Side == "buy" {
			err = o.hold(ctx, tx, done.Quantity, done.Gross+done.Fees)
		} else if rest := o.Quantity - done.Quantity; rest > 0 {
			err = o.hold(ctx, tx, rest, prorate(o.taken, rest, o.Quantity))
		}
		if err != nil {
			return err
		}
		return webhooks.Enqueue(ctx, tx, o.tenant, "investment.order.executed", map[string]any{"id": o.ID, "merchant_id": o.MerchantID, "ticker": o.Ticker, "side": o.Side,
			"quantity": done.Quantity, "partial": done.Partial})
	}
	if o.Side == "sell" {
		return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return end(ctx, tx) })
	}
	wallet, cost := ledger.MerchantWallet(o.MerchantID), done.Gross+done.Fees
	if rest := o.taken - cost; rest > 0 {
		if err := s.post(ctx, o.tenant, "invest_rest:"+o.ID, "investment_reversed", o.ID, []ledger.Posting{{Account: ledger.AccOrdersInTransit, Direction: ledger.Debit, Amount: rest},
			{Account: wallet, Direction: ledger.Credit, Amount: rest}}); err != nil {
			return err
		}
	}
	for attempt := 0; ; attempt++ {
		covered := min(cost, o.taken)
		ps := []ledger.Posting{{Account: ledger.AccOrdersInTransit, Direction: ledger.Debit, Amount: covered}, {Account: ledger.BrokerSettlement(o.broker), Direction: ledger.Credit, Amount: cost}}
		if missing := cost - covered; missing > 0 {
			have, err := s.ledger.Balance(ctx, o.tenant, wallet)
			if err != nil {
				return err
			}
			if w := min(max(have, 0), missing); w > 0 {
				ps = append(ps, ledger.Posting{Account: wallet, Direction: ledger.Debit, Amount: w})
				covered, missing = covered+w, missing-w
			}
			if missing > 0 {
				ps = append(ps, ledger.Posting{Account: ledger.MerchantRecoverable(o.MerchantID), Direction: ledger.Debit, Amount: missing})
			}
		}
		// The last journal ends the order: until it is posted, all of this is done again.
		err := s.postThen(ctx, o.tenant, "invest_buy:"+o.ID, "investment_buy", o.ID, append(ps, ledger.SafeguardRelease(covered)...), end)
		if !errors.Is(err, ErrFunds) || attempt == 2 { // the wallet was spent between the two
			return err
		}
	}
}

// ResumeInvestments finds out what became of orders without an outcome, and books it. An order the
// broker never received is not placed again. It returns how many ended.
func (s *Service) ResumeInvestments(ctx context.Context) (int, error) {
	if s.broker == nil {
		return 0, nil
	}
	return s.resume(ctx, `UPDATE investment_orders SET updated_at = now() WHERE id IN (SELECT id FROM investment_orders WHERE status = 'processing' AND updated_at < now() - interval '1 minute'
		ORDER BY updated_at LIMIT 200 FOR UPDATE SKIP LOCKED) RETURNING tenant_id::text, id`, func(ctx context.Context, x openRow) (bool, error) {
		o, err := s.investmentOrder(ctx, x.tenant, x.id)
		if err != nil || o.Status != OrderProcessing {
			return false, err
		}
		if o.broker != s.broker.Name() {
			return false, fmt.Errorf("the broker %s is not configured", o.broker)
		}
		for i, leg := range o.legs {
			if leg.State != "" {
				continue
			}
			e, err := s.broker.Find(ctx, o.order(leg))
			if leg = s.legDone(leg, e, err, o.askedAt); leg.State != "" {
				s.keepLeg(ctx, o, i, leg)
			}
		}
		o, err = s.concludeOrder(ctx, o)
		return err == nil && o.Status != OrderProcessing, err
	})
}

func assetBRL() assets.Asset { a, _ := assets.Get(assets.Base); return a }

func brlText(c int64) string { return "R$ " + assetBRL().Format(c) }

// SettleInvestments settles the trades due by day: the platform pays the broker for buys,
// and sales' proceeds reach the merchants' wallets.
func (s *Service) SettleInvestments(ctx context.Context, day time.Time) (int, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, tenant_id::text, merchant_id, broker, side, gross, fees FROM investment_orders WHERE status = 'executed' AND settles_on <= $1`, pricing.Date(day))
	if err != nil {
		return 0, err
	}
	type o struct {
		id, tenant, merchant, broker, side string
		gross, fees                        int64
	}
	var os []o
	for rows.Next() {
		var x o
		if err := rows.Scan(&x.id, &x.tenant, &x.merchant, &x.broker, &x.side, &x.gross, &x.fees); err != nil {
			rows.Close()
			return 0, err
		}
		os = append(os, x)
	}
	rows.Close()
	n := 0
	for _, x := range os {
		var ps []ledger.Posting
		if x.side == "buy" {
			ps = []ledger.Posting{{Account: ledger.BrokerSettlement(x.broker), Direction: ledger.Debit, Amount: x.gross + x.fees},
				{Account: ledger.AccSettlementBank, Direction: ledger.Credit, Amount: x.gross + x.fees}}
		} else {
			net := x.gross - x.fees
			ps = append([]ledger.Posting{{Account: ledger.AccSettlementBank, Direction: ledger.Debit, Amount: net},
				{Account: ledger.MerchantWallet(x.merchant), Direction: ledger.Credit, Amount: net}}, ledger.SafeguardTopup(net)...)
		}
		if err := s.postThen(ctx, x.tenant, "invest_settle:"+x.id, "investment_settlement", x.id, ps, func(ctx context.Context, tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE investment_orders SET status = 'settled', updated_at = now() WHERE id = $1 AND status = 'executed'`, x.id)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			return webhooks.Enqueue(ctx, tx, x.tenant, "investment.order.settled", map[string]any{"id": x.id, "merchant_id": x.merchant})
		}); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// Position is what a merchant holds of an instrument, at the last price.
type Position struct {
	Ticker   string `json:"ticker"`
	Name     string `json:"name"`
	Quantity int64  `json:"quantity"`
	Cost     int64  `json:"cost"`
	Last     string `json:"last,omitempty"`
	Value    *int64 `json:"value"`
	Result   *int64 `json:"result"` // value − cost
}

// Positions lists a merchant's holdings at B3 and its last orders.
func (s *Service) Positions(ctx context.Context, tenantID, merchantID string) ([]Position, []InvestmentOrder, error) {
	rows, err := s.pool.Query(ctx, `SELECT ticker, quantity, cost FROM positions WHERE tenant_id = $1 AND merchant_id = $2 AND quantity > 0 ORDER BY ticker`, tenantID, merchantID)
	if err != nil {
		return nil, nil, err
	}
	ps := []Position{}
	for rows.Next() {
		var p Position
		if err := rows.Scan(&p.Ticker, &p.Quantity, &p.Cost); err != nil {
			rows.Close()
			return nil, nil, err
		}
		ps = append(ps, p)
	}
	rows.Close()
	if s.broker != nil {
		s.value(ctx, ps)
	}
	os, err := s.investmentOrders(ctx, tenantID, merchantID)
	return ps, os, err
}

// Invests says whether orders can be placed: the platform has a broker.
func (s *Service) Invests() bool { return s.broker != nil }

// value puts the last price on each position. One whose price does not come in time goes without.
func (s *Service) value(ctx context.Context, ps []Position) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	asking := make(chan struct{}, 8) // so many at a time
	var wg sync.WaitGroup
	for i := range ps {
		wg.Go(func() {
			asking <- struct{}{}
			defer func() { <-asking }()
			q, err := s.broker.Quote(ctx, ps[i].Ticker)
			if err != nil {
				return
			}
			ps[i].Name, ps[i].Last = q.Name, q.Last
			if v, err := brokerage.Cost(ps[i].Quantity, q.Last); err == nil {
				r := v - ps[i].Cost
				ps[i].Value, ps[i].Result = &v, &r
			}
		})
	}
	wg.Wait()
}

func (s *Service) investmentOrders(ctx context.Context, tenantID, merchantID string) ([]InvestmentOrder, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+orderCols+` FROM investment_orders WHERE tenant_id = $1 AND merchant_id = $2 ORDER BY created_at DESC LIMIT 50`, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []InvestmentOrder{}
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}
