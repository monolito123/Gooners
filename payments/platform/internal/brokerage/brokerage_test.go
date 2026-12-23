package brokerage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTickersAndLots(t *testing.T) {
	for ticker, kind := range map[string]string{"PETR4": "share", "vale3": "share", "BOVA11": "unit", "HGLG11": "unit", "AAPL34": "bdr", "PETR4F": "share",
		"B3SA3": "share", "M1TA34": "bdr", "B5P211": "unit", "KLBN11F": "unit"} {
		in, err := Parse(ticker)
		if err != nil || in.Kind != kind {
			t.Errorf("%s: %+v %v", ticker, in, err)
		}
	}
	for _, bad := range []string{"PETR", "PETR2", "PETR44", "XX4", "BITCOIN"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	petr, _ := Parse("PETR4")
	legs := petr.Legs(250)
	if len(legs) != 2 || legs[0] != (Order{Ticker: "PETR4", Quantity: 200}) || legs[1] != (Order{Ticker: "PETR4F", Quantity: 50}) {
		t.Fatalf("legs %+v", legs)
	}
	if l := petr.Legs(40); len(l) != 1 || l[0].Ticker != "PETR4F" {
		t.Fatalf("fractional only %+v", l)
	}
	bova, _ := Parse("BOVA11")
	if l := bova.Legs(130); len(l) != 1 || l[0] != (Order{Ticker: "BOVA11", Quantity: 130}) {
		t.Fatalf("a fund's %+v", l)
	}
	klbn, _ := Parse("KLBN11")
	if l := klbn.Legs(130); len(l) != 2 || l[0] != (Order{Ticker: "KLBN11", Quantity: 100}) || l[1] != (Order{Ticker: "KLBN11F", Quantity: 30}) {
		t.Fatalf("a unit's %+v", l)
	}
	// The sandbox's broker takes what B3 would.
	m := NewMemory()
	for i, x := range []struct {
		ticker   string
		quantity int64
		ok       bool
	}{{"KLBN11", 100, true}, {"KLBN11", 130, false}, {"KLBN11F", 30, true}, {"KLBN11F", 100, false}, {"KLBN11", 30, false}, {"BOVA11", 130, true}, {"BOVA11F", 1, false}} {
		if _, err := m.Place(t.Context(), Order{ClientID: fmt.Sprint(i), Ticker: x.ticker, Side: "buy", Quantity: x.quantity}); (err == nil) != x.ok {
			t.Errorf("%d %s: %v", x.quantity, x.ticker, err)
		}
	}
}

func TestCalendar(t *testing.T) {
	at := func(s string) time.Time { v, _ := time.ParseInLocation("2006-01-02 15:04", s, brt); return v }
	if !DefaultSession.IsOpen(at("2026-10-30 10:00")) || DefaultSession.IsOpen(at("2026-10-30 09:59")) || DefaultSession.IsOpen(at("2026-10-30 18:00")) {
		t.Fatal("session hours")
	}
	// The close follows New York's clocks: 16:55 while it keeps daylight time, 17:55 after.
	for when, open := range map[string]bool{"2026-10-30 16:54": true, "2026-10-30 17:00": false, "2026-11-03 17:30": true, "2026-11-03 17:55": false,
		"2026-03-06 17:30": true, "2026-03-09 17:30": false, "2026-03-09 16:54": true} {
		if DefaultSession.IsOpen(at(when)) != open {
			t.Errorf("open at %s: want %v", when, open)
		}
	}
	if DefaultSession.IsOpen(at("2026-10-31 12:00")) || DefaultSession.IsOpen(at("2026-12-24 12:00")) || DefaultSession.IsOpen(at("2026-11-20 12:00")) {
		t.Fatal("Saturday, 24 December and Consciência Negra are closed")
	}
	// The next session: later today, tomorrow once it has begun, and after what is closed.
	for when, opens := range map[string]string{"2026-10-30 09:59": "2026-10-30 10:00", "2026-10-30 10:00": "2026-11-03 10:00", "2026-10-31 12:00": "2026-11-03 10:00",
		"2026-11-03 18:00": "2026-11-04 10:00", "2026-12-23 20:00": "2026-12-28 10:00", "2026-12-30 23:59": "2027-01-04 10:00"} {
		if got := DefaultSession.Opens(at(when).UTC()); !got.Equal(at(opens)) {
			t.Errorf("after %s it opens at %s, want %s", when, got, opens)
		}
	}
	// Thursday 29 October 2026 settles on Monday 2 November? No: 2 November is a holiday, so Tuesday 3.
	if s := Settlement(at("2026-10-29 11:00")).Format("2006-01-02"); s != "2026-11-03" {
		t.Fatalf("D+2 over a weekend and Finados: %s", s)
	}
	if g, _ := Cost(150, "38.505"); g != 577575 {
		t.Fatalf("cost %d", g)
	}
	if f := Fees(577575); f != 174 {
		t.Fatalf("fees %d", f)
	}
}

func TestMemoryAndHTTP(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	e, err := m.Place(ctx, Order{ClientID: "o1", Ticker: "PETR4", Side: "buy", Quantity: 100})
	if err != nil || e.GrossCents != 385000 || e.FeesCents != 116 {
		t.Fatalf("fill %+v %v", e, err)
	}
	if again, _ := m.Place(ctx, Order{ClientID: "o1", Ticker: "VALE3", Quantity: 1}); again != e {
		t.Fatal("idempotent")
	}
	if _, err := m.Quote(ctx, "ZZZZ3"); !errors.Is(err, ErrUnlisted) {
		t.Fatalf("an unknown ticker: %v", err)
	}
	if _, err := m.Place(ctx, Order{ClientID: "o2", Ticker: "ZZZZ3", Side: "buy", Quantity: 1}); !errors.Is(err, ErrRefused) {
		t.Fatalf("an order for one is refused: %v", err)
	}
	for _, x := range []struct {
		trouble     Trouble
		place, find error
	}{{LoseAnswer, errNoAnswer, nil}, {LoseAsking, errNoAnswer, ErrNotFound}, {Refuse, ErrRefused, ErrRefused}} {
		o := Order{ClientID: string(x.trouble), Ticker: "PETR4", Side: "buy", Quantity: 100}
		m.Next(x.trouble)
		if _, err := m.Place(ctx, o); !errors.Is(err, x.place) {
			t.Errorf("%s: %v", x.trouble, err)
		}
		if e, err := m.Find(ctx, o); !errors.Is(err, x.find) || err == nil && e.GrossCents != 385000 {
			t.Errorf("%s, looked for: %+v %v", x.trouble, e, err)
		}
	}
	if n := m.Orders(); n != 2 {
		t.Fatalf("%d orders carried out, want 2", n)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/quote/PETR4":
			if r.URL.Query().Get("token") != "tk" {
				w.WriteHeader(401)
				_, _ = w.Write([]byte(`{"error":true,"message":"token"}`))
				return
			}
			_, _ = w.Write([]byte(`{"results":[{"symbol":"PETR4","shortName":"PETROBRAS PN","regularMarketPrice":38.62,"regularMarketChangePercent":1.15,"regularMarketTime":"2026-10-30T20:07:00Z"}]}`))
		case "/orders":
			if r.Header.Get("Authorization") != "Bearer bt" {
				w.WriteHeader(401)
				return
			}
			var o Order
			_ = json.NewDecoder(r.Body).Decode(&o)
			_ = json.NewEncoder(w).Encode(Execution{OrderID: "B1", ClientID: o.ClientID, Ticker: o.Ticker, Side: o.Side, Quantity: o.Quantity, Price: "38.62", GrossCents: 3862, FeesCents: 2})
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "bt", BrokerName: "partner", Quotes: &Brapi{BaseURL: srv.URL, Token: "tk"}}
	if q, err := c.Quote(ctx, "PETR4"); err != nil || q.Last != "38.62" || q.Name != "PETROBRAS PN" {
		t.Fatalf("brapi quote %+v %v", q, err)
	}
	if e, err := c.Place(ctx, Order{ClientID: "c1", Ticker: "PETR4F", Side: "buy", Quantity: 1}); err != nil || e.OrderID != "B1" {
		t.Fatalf("place %+v %v", e, err)
	}
	if _, err := (&Brapi{BaseURL: srv.URL}).Quote(ctx, "PETR4"); err == nil {
		t.Fatal("brapi without a token")
	}
}

// What brapi.dev answers (as seen on 2026-12-23, and as its OpenAPI documents), as a quote.
func TestBrapi(t *testing.T) {
	status, body := 200, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	b := &Brapi{BaseURL: srv.URL, Token: "tk"}
	petr := func(price, change, more string) string {
		return `{"results":[{"symbol":"PETR4","shortName":"PETR4","longName":"Petroleo Brasileiro SA Pfd","currency":"BRL","regularMarketPrice":` + price +
			`,"regularMarketChangePercent":` + change + `,"regularMarketTime":"2026-12-22T21:00:00.000Z"` + more + `}]}`
	}
	at := time.Date(2026, 12, 22, 21, 0, 0, 0, time.UTC)
	for _, x := range []struct {
		status int
		body   string
		want   Quote
		err    error // nil with an empty want: any other error
	}{
		{200, petr("40.8", "-1.85", ""), Quote{"PETR4", "Petroleo Brasileiro SA Pfd", "40.80", "-1.85", at}, nil}, // the short name is only the ticker
		{200, petr("0.123456", "-1e-7", `,"shortName":"PETROBRAS PN"`), Quote{"PETR4", "PETROBRAS PN", "0.1235", "0.00", at}, nil},
		{200, petr("41", "null", ""), Quote{"PETR4", "Petroleo Brasileiro SA Pfd", "41.00", "", at}, nil},
		{200, petr("null", "null", ""), Quote{}, nil}, // it has not traded
		{200, petr("7.5", "0", `,"currency":"USD"`), Quote{}, nil},
		{200, `{"results":[{"symbol":"PETR4","longName":"Petroleo Brasileiro SA Pfd","currency":"BRL","regularMarketPrice":7.5,"regularMarketTime":null}]}`, Quote{}, nil}, // a price of nobody knows when
		{200, `{"results":[]}`, Quote{}, ErrUnlisted},
		{404, `{"error":true,"message":"Recurso não encontrado","code":"NOT_FOUND"}`, Quote{}, ErrUnlisted},
		{401, `{"error":true,"message":"Token de autenticação não fornecido.","code":"MISSING_TOKEN"}`, Quote{}, nil},
		{429, `{"error":true,"message":"Limite de requisições excedido","code":"RATE_LIMIT"}`, Quote{}, nil},
	} {
		status, body = x.status, x.body
		got, err := b.Quote(t.Context(), "petr4f")
		if got != x.want || (err == nil) != (x.want != Quote{}) || errors.Is(err, ErrUnlisted) != (x.err != nil) {
			t.Errorf("%d %s:\n%+v %v", x.status, x.body, got, err)
		}
	}
	status, body = 404, `{"error":"unknown"}`
	if _, err := (&Client{BaseURL: srv.URL}).Quote(t.Context(), "ZZZZ3"); !errors.Is(err, ErrUnlisted) {
		t.Errorf("a broker that does not know it: %v", err)
	}
	status = 500
	if _, err := (&Client{BaseURL: srv.URL}).Quote(t.Context(), "PETR4"); err == nil || errors.Is(err, ErrUnlisted) {
		t.Errorf("a broker in trouble: %v", err)
	}
}

// A broker's answers: which of them say that nothing was traded.
func TestOrderAnswers(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	status, body, asked := 200, "", ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		asked = r.Method + " " + r.URL.Path
		if status == 0 {
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/", Token: "bt", BrokerName: "partner"}
	o := Order{ClientID: "inv_1-0", Ticker: "PETR4", Side: "buy", Quantity: 100}
	const good = `{"order_id":"B1","client_id":"inv_1-0","ticker":"PETR4","side":"buy","quantity":100,"price":"38.50","gross":385000,"fees":116}`
	for _, x := range []struct {
		status      int
		body        string
		place, find error // nil: neither of the two known ones
	}{
		{422, "suspended", ErrRefused, ErrRefused}, {403, "", ErrRefused, nil}, {404, "", ErrRefused, ErrNotFound},
		{409, "open", nil, nil}, {408, "", nil, nil}, {500, "", nil, nil}, {0, "", nil, nil},
		{200, `{}`, nil, nil}, {200, strings.Replace(good, "PETR4", "VALE3", 1), nil, nil}, {200, strings.Replace(good, `"quantity":100`, `"quantity":200`, 1), nil, nil},
	} {
		mu.Lock()
		status, body = x.status, x.body
		mu.Unlock()
		for call, want := range map[string]error{"POST /orders": x.place, "GET /orders/inv_1-0": x.find} {
			do := c.Place
			if strings.HasPrefix(call, "GET") {
				do = c.Find
			}
			_, err := do(ctx, o)
			if err == nil || errors.Is(err, ErrRefused) != (want == ErrRefused) || errors.Is(err, ErrNotFound) != (want == ErrNotFound) {
				t.Errorf("%s answered %d %s: %v", call, x.status, x.body, err)
			}
			mu.Lock()
			if asked != call {
				t.Errorf("asked %s, want %s", asked, call)
			}
			mu.Unlock()
		}
	}
	mu.Lock()
	status, body = 200, good
	mu.Unlock()
	if e, err := c.Find(ctx, o); err != nil || e.OrderID != "B1" || e.GrossCents != 385000 {
		t.Fatalf("found %+v %v", e, err)
	}
	if _, err := (&Client{BaseURL: "http://127.0.0.1:1"}).Place(ctx, o); !errors.Is(err, ErrRefused) {
		t.Fatalf("no connection: it was never placed: %v", err)
	}
}
