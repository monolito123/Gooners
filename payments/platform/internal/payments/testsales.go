package payments

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/authswitch"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/trace"
)

// A TestSale is a sale that nobody makes: a test card of the scheme or the sponsor, sent through each
// site of a route and undone at once, so that a route that stopped working is known before a
// customer stands in front of it (docs/04 §5.3). It is an authorization of the platform's own: no
// payment, merchant or ledger account has part in it.
type TestSale struct {
	Route      string
	Sites      []string        // the route's sessions, by name
	Card       authswitch.Card // PANRef is filled in when it is used
	Merchant   authswitch.Merchant
	TerminalID string
	Amount     int64    // centavos; 0 only asks whether the card is good, and leaves nothing to undo
	Expect     []string // the response codes of a route that works
}

// How a test sale ends. Everything but testOK is for somebody to look at.
const (
	testOK        = "ok"
	testRefused   = "refused"    // an answer, but not the expected one
	testTimedOut  = "timed_out"  // no answer; its reversal is queued
	testNotSent   = "not_sent"   // the site is not signed on
	testNotUndone = "not_undone" // approved, but its reversal was not answered; it is queued
	testError     = "error"      // the platform's own fault
)

// testSaleRetention is how long test sales are kept, for the day the sponsor asks about one.
const testSaleRetention = 30 * 24 * time.Hour

var mTestSales = metrics.Default.Counter("goonerspay_test_sales_total", "Test sales by site and outcome (ok, refused, timed_out, not_sent, not_undone, error).", "route", "site", "result")

// testSales is what this process knows of its own test sales.
type testSales struct {
	mu     sync.Mutex
	worked map[string]time.Time // by site; the start, until one has
	broken map[string]bool
}

// MakeTestSales makes one test sale through every site of every route that has one, all at the same
// time, and returns when they have ended. Call it every minute from each replica: each has
// connections of its own.
func (s *Service) MakeTestSales(ctx context.Context) {
	var wg sync.WaitGroup
	for i := range s.cfg.TestSales {
		t := &s.cfg.TestSales[i]
		for _, site := range t.Sites {
			wg.Go(func() { s.makeTestSale(ctx, t, site) })
		}
	}
	wg.Wait()
}

func (s *Service) makeTestSale(ctx context.Context, t *TestSale, site string) {
	ctx, sp := trace.Begin(ctx, "test sale", trace.Internal, "")
	defer sp.End()
	sp.Keep()
	result, code, err := s.testSale(ctx, t, site)
	if ctx.Err() != nil {
		return // this process is stopping
	}
	mTestSales.Inc(t.Route, site, result)
	sp.Set("goonerspay.route", t.Route)
	sp.Set("goonerspay.site", site)
	sp.Set("goonerspay.outcome", result)
	s.tests.mu.Lock()
	was := s.tests.broken[site]
	if s.tests.broken[site] = result != testOK; result == testOK {
		s.tests.worked[site] = time.Now()
	}
	s.tests.mu.Unlock()
	switch {
	case result != testOK:
		sp.Fail(result)
		s.log.Error("test sale failed", "route", t.Route, "site", site, "result", result, "response_code", code, "err", err, trace.Attr(ctx))
	case was:
		s.log.Info("test sales work again", "route", t.Route, "site", site)
	}
}

func (s *Service) testSale(ctx context.Context, t *TestSale, site string) (result, code string, err error) {
	card := t.Card
	stored, err := s.vault.Store(ctx, PlatformTenant, card.PAN)
	if err != nil {
		return testError, "", err
	}
	card.PANRef = stored.Token
	kind := authswitch.Purchase
	if t.Amount == 0 {
		kind = authswitch.Verification
	}
	// The terminal's number tells a sale from its repetition. Of the platform's own there are few
	// enough that two sales of a day meet now and then: the next one has another.
	for range 5 {
		id := ids.New("auth")
		sale, undone, err := s.sw.Try(ctx, t.Route, site, authswitch.Request{
			AuthID: id, TenantID: PlatformTenant, Kind: kind, Amount: t.Amount, CurrencyNumeric: s.cfg.CurrencyNumeric,
			Channel: "card_present", TerminalID: t.TerminalID, TerminalSTAN: platformSTAN(id), AcquirerID: s.cfg.AcquirerID, Card: card, Merchant: t.Merchant,
		})
		switch {
		case errors.Is(err, authswitch.ErrInFlight), errors.Is(err, authswitch.ErrSTANReused), err == nil && sale.Replayed:
			continue
		case err != nil:
			return testError, sale.ResponseCode, err
		case sale.Status == authswitch.StatusTimedOut:
			return testTimedOut, "", nil
		case sale.ResponseCode == "":
			return testNotSent, "", nil
		case !slices.Contains(t.Expect, sale.ResponseCode):
			return testRefused, sale.ResponseCode, nil
		case undone.Status == authswitch.StatusReversalPending:
			return testNotUndone, sale.ResponseCode, nil
		}
		return testOK, sale.ResponseCode, nil
	}
	return testError, "", errors.New("no terminal number is free today")
}

// testSaleAges is how long ago the last test sale of each site worked.
func (s *Service) testSaleAges(context.Context) ([]metrics.Sample, error) {
	s.tests.mu.Lock()
	defer s.tests.mu.Unlock()
	var out []metrics.Sample
	for _, t := range s.cfg.TestSales {
		for _, site := range t.Sites {
			out = append(out, metrics.Sample{Labels: map[string]string{"route": t.Route, "site": site}, Value: time.Since(s.tests.worked[site]).Seconds()})
		}
	}
	return out, nil
}

// PurgeTestSales deletes the test sales of over 30 days ago, but for one whose reversal is still on
// its way.
func (s *Service) PurgeTestSales(ctx context.Context, now time.Time) (int64, error) {
	const old = ` tenant_id = $1 AND payment_intent_id IS NULL AND created_at < $2`
	before := now.Add(-testSaleRetention)
	if _, err := s.pool.Exec(ctx, `DELETE FROM reversal_queue WHERE done AND auth_id IN (SELECT auth_id FROM authorizations WHERE`+old+`)`, PlatformTenant, before); err != nil {
		return 0, err
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM authorizations a WHERE`+old+` AND NOT EXISTS (SELECT 1 FROM reversal_queue q WHERE q.auth_id = a.auth_id)`, PlatformTenant, before)
	return tag.RowsAffected(), err
}
