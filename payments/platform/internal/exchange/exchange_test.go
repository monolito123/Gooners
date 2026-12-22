package exchange

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var ctx = context.Background()

// A venue's answers to one path, set by a test: a body, a status, or none at all (the connection
// breaks after the request arrived).
type canned struct {
	status int
	body   string
	lost   bool
}

// replies are a fake venue's answers by request. A test changes them as it goes.
type replies struct {
	mu sync.Mutex
	m  map[string]canned
}

func (r *replies) set(request string, c canned) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.m[request] = c
}

func (r *replies) get(request string) (canned, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.m[request]
	return c, ok
}

// requests are what a fake was asked for, in order.
type requests struct {
	mu  sync.Mutex
	all []url.Values
}

func (r *requests) add(v url.Values) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.all = append(r.all, v)
}

func (r *requests) list() []url.Values {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.all)
}

func (r *requests) last() url.Values { l := r.list(); return l[len(l)-1] }

func (c canned) write(w http.ResponseWriter) {
	if c.lost {
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
		return
	}
	if c.status != 0 {
		w.WriteHeader(c.status)
	}
	_, _ = w.Write([]byte(c.body))
}

// The Binance fake checks the HMAC over the query exactly as Binance does.
func fakeBinance(t *testing.T, answers *replies) (*Binance, *requests) {
	const key, secret = "k", "s3cret"
	asked := &requests{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.RawQuery
		if strings.Contains(q, "signature=") {
			i := strings.LastIndex(q, "&signature=")
			m := hmac.New(sha256.New, []byte(secret))
			m.Write([]byte(q[:i]))
			if hex.EncodeToString(m.Sum(nil)) != q[i+len("&signature="):] || r.Header.Get("X-MBX-APIKEY") != key {
				canned{status: 401, body: `{"code":-1022,"msg":"Signature for this request is not valid."}`}.write(w)
				return
			}
		} else if r.URL.Path != "/api/v3/ticker/bookTicker" && r.URL.Path != "/api/v3/exchangeInfo" {
			t.Errorf("%s is not signed", r.URL.Path)
		}
		v := r.URL.Query()
		v.Set("path", r.Method+" "+r.URL.Path)
		asked.add(v)
		a, ok := answers.get(strings.TrimSuffix(r.Method+" "+r.URL.Path+" "+v.Get("offset"), " "))
		if !ok {
			t.Errorf("no answer for %s %s", r.Method, r.URL.Path)
		}
		a.write(w)
	}))
	t.Cleanup(srv.Close)
	return &Binance{BaseURL: srv.URL, APIKey: key, SecretKey: secret}, asked
}

func TestBinance(t *testing.T) {
	const post, get = "POST /api/v3/order", "GET /api/v3/order"
	answers := &replies{m: map[string]canned{
		"GET /api/v3/ticker/bookTicker": {body: `{"symbol":"BTCBRL","bidPrice":"349000.00","askPrice":"351000.00"}`},
		"GET /api/v3/exchangeInfo": {body: `{"symbols":[{"symbol":"BTCBRL","filters":[{"filterType":"PRICE_FILTER","tickSize":"1.00000000"},
			{"filterType":"LOT_SIZE","minQty":"0.00001000","maxQty":"9000.00000000","stepSize":"0.00001000"},
			{"filterType":"MARKET_LOT_SIZE","minQty":"0.00000000","maxQty":"3.2","stepSize":"0.00000000"},
			{"filterType":"NOTIONAL","minNotional":"10.00000000","applyMinToMarket":true,"maxNotional":"9000000.00000000","applyMaxToMarket":false,"avgPriceMins":5}]}]}`},
		"GET /sapi/v1/capital/deposit/address": {body: `{"address":"TXyz","coin":"USDT","tag":""}`},
		"GET /api/v3/account": {body: `{"balances":[{"asset":"BTC","free":"0.10000000","locked":"0.00500000"},{"asset":"BRL","free":"1234.56","locked":"0.00"},
			{"asset":"DOGE","free":"100","locked":"0"},{"asset":"ETH","free":"1.123456789123456789","locked":"0"}]}`},
	}}
	b, asked := fakeBinance(t, answers)
	last := asked.last
	book, err := b.Book(ctx, "BTC", "BRL")
	if err != nil || book.Bid != "349000.00" || book.Ask != "351000.00" {
		t.Fatalf("book: %+v %v", book, err)
	}
	// Orders are multiples of 0.00001 BTC worth R$ 10 at least; a zero size is no limit.
	l, err := b.Lot(ctx, "BTC", "BRL")
	if err != nil || l != (Lot{Step: 1_000, Min: 1_000, MinQuote: 10_00}) {
		t.Fatalf("lot: %+v %v", l, err)
	}
	n := len(asked.list())
	if again, err := b.Lot(ctx, "BTC", "BRL"); err != nil || again != l || len(asked.list()) != n {
		t.Fatalf("a lot is read once an hour: %+v %v", again, err)
	}
	if l.Down(150_999) != 150_000 || l.Up(150_001) != 151_000 || l.Up(150_000) != 150_000 || (Lot{}).Down(7) != 7 || (Lot{}).Up(7) != 7 {
		t.Fatal("rounding to the lot")
	}
	answers.set("GET /api/v3/ticker/bookTicker", canned{status: 400, body: `{"code":-1121,"msg":"Invalid symbol."}`})
	answers.set("GET /api/v3/exchangeInfo", canned{status: 400, body: `{"code":-1121,"msg":"Invalid symbol."}`})
	if _, err := b.Book(ctx, "DOGE", "BRL"); err == nil || !strings.Contains(err.Error(), "Invalid symbol") {
		t.Fatalf("an unknown pair: %v", err)
	}
	if _, err := b.Lot(ctx, "DOGE", "BRL"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("an unknown pair's lot: %v", err)
	}

	order := Order{ClientID: "pi_1", Side: Sell, Base: "BTC", Quote: "BRL", BaseUnits: 150_000, PlacedAt: time.Now()}
	full := Fill{Exchange: "binance", OrderID: "7", ClientID: "pi_1", BaseUnits: 150_000, QuoteUnits: 523_50, FeeUnits: 52, FeeAsset: "BRL"}
	part := Fill{Exchange: "binance", OrderID: "7", ClientID: "pi_1", BaseUnits: 50_000, QuoteUnits: 174_50, FeeUnits: 16, FeeAsset: "BRL"}
	const filled = `{"orderId":7,"clientOrderId":"pi_1","status":"FILLED","executedQty":"0.00150000","cummulativeQuoteQty":"523.50000000"`
	const expired = `{"orderId":7,"clientOrderId":"pi_1","status":"EXPIRED","executedQty":"0.00050000","cummulativeQuoteQty":"174.50000000"`
	for name, c := range map[string]struct {
		answer canned
		fill   Fill
		err    error // nil with no fill: any error that is neither a refusal nor "not found"
	}{
		"filled":                          {canned{body: filled + `,"fills":[{"commission":"0.52350000","commissionAsset":"BRL"}]}`}, full, nil},
		"what the book had":               {canned{body: expired + `,"fills":[{"commission":"0.10","commissionAsset":"BRL"},{"commission":"0.06","commissionAsset":"BRL"}]}`}, part, nil},
		"nothing in the book":             {canned{body: `{"orderId":7,"status":"EXPIRED","executedQty":"0.00000000","cummulativeQuoteQty":"0.00000000","fills":[]}`}, Fill{}, ErrRefused},
		"too small":                       {canned{status: 400, body: `{"code":-1013,"msg":"Filter failure: NOTIONAL"}`}, Fill{}, ErrRefused},
		"no balance":                      {canned{status: 400, body: `{"code":-2010,"msg":"Account has insufficient balance for requested action."}`}, Fill{}, ErrRefused},
		"too late":                        {canned{status: 400, body: `{"code":-1021,"msg":"Timestamp for this request is outside of the recvWindow."}`}, Fill{}, ErrRefused},
		"a proxy's 403":                   {canned{status: 403, body: `<html>`}, Fill{}, ErrRefused},
		"status unknown, says Binance":    {canned{status: 408, body: `{"code":-1007,"msg":"Timeout waiting for response from backend server."}`}, Fill{}, nil},
		"an unknown error in a 4xx":       {canned{status: 400, body: `{"code":-1000,"msg":"An unknown error occurred while processing the request."}`}, Fill{}, nil},
		"a 5xx":                           {canned{status: 503, body: `<html>`}, Fill{}, nil},
		"a 5xx with a body":               {canned{status: 500, body: `{"code":-2010,"msg":"x"}`}, Fill{}, nil},
		"the answer never comes":          {canned{lost: true}, Fill{}, nil},
		"an answer that is not an answer": {canned{body: `<html>maintenance</html>`}, Fill{}, nil},
	} {
		answers.set(post, c.answer)
		f, err := b.Market(ctx, order)
		switch {
		case c.err != nil:
			if !errors.Is(err, c.err) {
				t.Errorf("%s: %+v %v", name, f, err)
			}
		case c.fill == Fill{}:
			if err == nil || errors.Is(err, ErrRefused) || errors.Is(err, ErrNotFound) {
				t.Errorf("%s: %+v %v", name, f, err)
			}
		case err != nil || f != c.fill:
			t.Errorf("%s: %+v %v", name, f, err)
		}
	}
	if v := last(); v.Get("quantity") != "0.0015" || v.Get("newClientOrderId") != "pi_1" || v.Get("type") != "MARKET" || v.Get("side") != "SELL" {
		t.Fatalf("the order: %v", v)
	}
	if _, err := (&Binance{BaseURL: "http://127.0.0.1:1"}).Market(ctx, order); !errors.Is(err, ErrRefused) {
		t.Fatalf("no connection: the order was never sent: %v", err)
	}

	// What became of an order: its fees are in its trades.
	answers.set("GET /api/v3/myTrades", canned{body: `[{"commission":"0.10","commissionAsset":"BRL"},{"commission":"0.06","commissionAsset":"BRL"}]`})
	answers.set(get, canned{body: expired + `}`})
	if f, err := b.FindOrder(ctx, order); err != nil || f != part {
		t.Fatalf("find: %+v %v", f, err)
	}
	if v := last(); v.Get("orderId") != "7" {
		t.Fatalf("the trades of the order: %v", v)
	}
	answers.set("GET /api/v3/myTrades", canned{body: `[]`})
	if _, err := b.FindOrder(ctx, order); err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrRefused) {
		t.Fatalf("trades not listed yet: %v", err)
	}
	for name, c := range map[string]struct {
		answer canned
		err    error
	}{
		"never seen":              {canned{status: 400, body: `{"code":-2013,"msg":"Order does not exist."}`}, ErrNotFound},
		"archived, nothing done":  {canned{status: 400, body: `{"code":-2026,"msg":"Order was canceled or expired with no executed qty over 90 days ago and has been archived."}`}, ErrRefused},
		"expired, nothing done":   {canned{body: `{"orderId":7,"status":"EXPIRED","executedQty":"0.00000000","cummulativeQuoteQty":"0.00000000"}`}, ErrRefused},
		"still open":              {canned{body: `{"orderId":7,"status":"PARTIALLY_FILLED","executedQty":"0.00050000","cummulativeQuoteQty":"174.5"}`}, nil},
		"the lookup itself fails": {canned{status: 400, body: `{"code":-1021,"msg":"Timestamp for this request is outside of the recvWindow."}`}, nil},
	} {
		answers.set(get, c.answer)
		_, err := b.FindOrder(ctx, order)
		if c.err != nil && !errors.Is(err, c.err) || c.err == nil && (err == nil || errors.Is(err, ErrRefused) || errors.Is(err, ErrNotFound)) {
			t.Errorf("find, %s: %v", name, err)
		}
	}

	if addr, _, err := b.DepositAddress(ctx, "USDT", "tron"); err != nil || addr != "TXyz" {
		t.Fatalf("address: %s %v", addr, err)
	}
	// Deposits, page by page.
	const hisrec = "GET /sapi/v1/capital/deposit/hisrec"
	const first = `{"id":"d1","amount":"18.523","coin":"USDT","network":"TRX","status":1,"address":"TXyz","txId":"0xab","insertTime":1700000000000}`
	answers.set(hisrec, canned{body: "[" + first + strings.Repeat(","+first, binancePage-1) + "]"})
	answers.set(hisrec+" 1000", canned{body: `[{"id":"d2","amount":"5","coin":"USDT","network":"TRX","status":0,"address":"TXyz","txId":"0xcd","insertTime":1700000001000}]`})
	ds, err := b.Deposits(ctx, "USDT", time.Unix(1699999999, 0))
	if err != nil || len(ds) != binancePage+1 || ds[0].Units != 18_523_000 || !ds[0].Confirmed || ds[0].Network != "tron" || ds[binancePage].ID != "d2" || ds[binancePage].Confirmed {
		t.Fatalf("deposits: %d %v", len(ds), err)
	}
	// Balances: free plus locked, assets the registry knows, extra precision dropped.
	if bs, err := b.Balances(ctx); err != nil || len(bs) != 3 || bs["BTC"] != 10_500_000 || bs["BRL"] != 123456 || bs["ETH"] != 1_123456789 {
		t.Fatalf("balances: %v %v", bs, err)
	}
	if _, err := (&Binance{BaseURL: b.BaseURL, APIKey: "k", SecretKey: "wrong"}).Balances(ctx); err == nil {
		t.Fatal("a bad signature must be refused")
	}
}

func TestBinanceWithdrawals(t *testing.T) {
	const getall, apply, history = "GET /sapi/v1/capital/config/getall", "POST /sapi/v1/capital/withdraw/apply", "GET /sapi/v1/capital/withdraw/history"
	coins := func(enabled string) canned {
		return canned{body: `[{"coin":"BTC","networkList":[{"network":"BTC","withdrawFee":"0.0001","withdrawMin":"0.001","withdrawIntegerMultiple":"0.00000001","withdrawEnable":true}]},
			{"coin":"USDT","networkList":[{"network":"ETH","withdrawFee":"4","withdrawMin":"10","withdrawIntegerMultiple":"0.000001","withdrawEnable":true},
				{"network":"TRX","withdrawFee":"1.5","withdrawMin":"5","withdrawIntegerMultiple":"0.01","withdrawEnable":` + enabled + `}]}]`}
	}
	answers := &replies{m: map[string]canned{getall: coins("true"), apply: {body: `{"id":"w9"}`}}}
	b, asked := fakeBinance(t, answers)
	w := Withdrawal{ClientID: "cw_1", Asset: "USDT", Network: "tron", Address: "TAbc", Units: 100_000_000, FeeUnits: 1_000_000, AskedAt: time.Now()}
	// The fee comes out of the amount: 100 reach the address when 101.5 are asked for.
	tr, err := b.Withdraw(ctx, w)
	if err != nil || tr != (Transfer{ID: "w9", State: Pending, FeeUnits: 1_500_000, HasFee: true}) {
		t.Fatalf("withdraw: %+v %v", tr, err)
	}
	if v := asked.last(); v.Get("amount") != "101.5" || v.Get("withdrawOrderId") != "cw_1" || v.Get("network") != "TRX" || v.Get("address") != "TAbc" {
		t.Fatalf("the withdrawal: %v", v)
	}
	// What Binance would not take is refused before asking.
	n := 0
	for _, v := range asked.list() {
		if v.Get("path") == apply {
			n++
		}
	}
	small, odd, dear := w, w, w
	small.Units, odd.Units, dear.MostFee = 3_000_000, 100_001_000, 1_499_999
	for name, x := range map[string]Withdrawal{"too small": small, "not a multiple": odd, "too dear": dear, "no such network": {Asset: "USDT", Network: "solana", Units: 1}} {
		if _, err := b.Withdraw(ctx, x); !errors.Is(err, ErrRefused) || errors.Is(err, ErrFee) != (name == "too dear") {
			t.Errorf("%s: %v", name, err)
		}
	}
	answers.set(getall, coins("false"))
	if _, err := b.Withdraw(ctx, w); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "suspended") {
		t.Fatalf("suspended: %v", err)
	}
	answers.set(getall, canned{status: 503})
	if _, err := b.Withdraw(ctx, w); !errors.Is(err, ErrRefused) {
		t.Fatalf("a fee nobody knows: nothing was asked for: %v", err)
	}
	for _, v := range asked.list() {
		if v.Get("path") == apply {
			n--
		}
	}
	if n != 0 {
		t.Fatal("a refused withdrawal was asked for")
	}
	answers.set(getall, coins("true"))
	answers.set(apply, canned{lost: true})
	if _, err := b.Withdraw(ctx, w); err == nil || errors.Is(err, ErrRefused) {
		t.Fatalf("a lost answer is no refusal: %v", err)
	}

	row := func(status string) string {
		return `{"id":"w9","amount":"100","transactionFee":"1.5","coin":"USDT","status":` + status + `,"txId":"0xfeed","withdrawOrderId":"cw_1","info":"i"}`
	}
	for body, want := range map[string]Transfer{
		row("0"): {State: Pending}, row("2"): {State: Pending}, row("4"): {State: Pending}, row("6"): {State: Sent}, row("1"): {State: Failed}, row("3"): {State: Failed},
	} {
		answers.set(history, canned{body: "[" + body + "]"})
		want.ID, want.TxID, want.Reason, want.FeeUnits, want.HasFee = "w9", "0xfeed", "i", 1_500_000, true
		if tr, err := b.FindWithdrawal(ctx, w); err != nil || tr != want {
			t.Errorf("%s: %+v %v", body, tr, err)
		}
	}
	v := asked.last()
	from, _ := strconv.ParseInt(v.Get("startTime"), 10, 64)
	to, _ := strconv.ParseInt(v.Get("endTime"), 10, 64)
	if v.Get("withdrawOrderId") != "cw_1" || from >= w.AskedAt.UnixMilli() || to-from >= (7*24*time.Hour).Milliseconds() {
		t.Fatalf("the lookup: %v", v)
	}
	answers.set(history, canned{body: `[]`})
	if _, err := b.FindWithdrawal(ctx, w); !errors.Is(err, ErrNotFound) {
		t.Fatalf("never received: %v", err)
	}
	answers.set(history, canned{status: 429, body: `{"code":-1003,"msg":"Too many requests."}`})
	if _, err := b.FindWithdrawal(ctx, w); err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrRefused) {
		t.Fatalf("a lookup that fails says nothing: %v", err)
	}
}

// The Kraken fake checks API-Sign the way Kraken does. Its answers are by method, or by method
// and cursor for the later pages.
func fakeKraken(t *testing.T, answers *replies) (*Kraken, *requests) {
	secret := base64.StdEncoding.EncodeToString([]byte("kraken secret"))
	asked := &requests{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		name := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/0/public/"), "/0/private/")
		if strings.HasPrefix(r.URL.Path, "/0/private/") {
			sum := sha256.Sum256([]byte(form.Get("nonce") + string(body)))
			raw, _ := base64.StdEncoding.DecodeString(secret)
			m := hmac.New(sha512.New, raw)
			m.Write([]byte(r.URL.Path))
			m.Write(sum[:])
			if r.Header.Get("API-Sign") != base64.StdEncoding.EncodeToString(m.Sum(nil)) {
				_, _ = w.Write([]byte(`{"error":["EAPI:Invalid signature"]}`))
				return
			}
		}
		form.Set("method", name)
		asked.add(form)
		if c := form.Get("cursor"); c != "" && c != "true" {
			name += " " + c
		}
		if _, special := answers.get(name + " " + form.Get("amount")); special {
			name += " " + form.Get("amount")
		}
		a, ok := answers.get(name)
		if !ok {
			t.Errorf("no answer for %s", name)
		}
		if a.body != "" && a.body[0] != '<' && !strings.HasPrefix(a.body, `{"error"`) {
			a.body = `{"error":[],"result":` + a.body + `}`
		}
		a.write(w)
	}))
	t.Cleanup(srv.Close)
	return &Kraken{BaseURL: srv.URL, APIKey: "k", SecretKey: secret, WithdrawKeys: map[string]string{"bc1qmine": "my cold wallet"}}, asked
}

func TestKraken(t *testing.T) {
	answers := &replies{m: map[string]canned{
		"Ticker":           {body: `{"XXBTZUSD":{"a":["65010.0","1","1.000"],"b":["64990.0","2","2.000"]}}`},
		"AssetPairs":       {body: `{"XXBTZUSD":{"altname":"XBTUSD","lot_decimals":5,"ordermin":"0.0001","costmin":"0.5"}}`},
		"DepositAddresses": {body: `[{"address":"bc1qkraken","expiretm":"0","new":true}]`},
		"DepositStatus":    {body: `{"deposit":[{"method":"Bitcoin","refid":"R1","txid":"tx","info":"bc1qkraken","amount":"0.01","time":1700000000,"status":"Success"}],"next_cursor":"p2"}`},
		"DepositStatus p2": {body: `{"deposit":[{"method":"Bitcoin","refid":"R2","txid":"ty","info":"bc1qkraken","amount":"0.02","time":1700000001,"status":"Pending"}],"next_cursor":null}`},
		"Balance":          {body: `{"XXBT":"0.0500000000","XETH":"2.5000000000","ZEUR":"100.0000","USDT":"25.00000000","ETH2.S":"1.0","XXDG":"10"}`},
	}}
	k, asked := fakeKraken(t, answers)
	last := asked.last
	// Kraken's legacy codes map back (XXBT is BTC, ZEUR is EUR); staked products are not custody.
	if bs, err := k.Balances(ctx); err != nil || len(bs) != 4 || bs["BTC"] != 5_000_000 || bs["ETH"] != 2_500_000_000 || bs["EUR"] != 10000 || bs["USDT"] != 25_000_000 {
		t.Fatalf("kraken balances: %v %v", bs, err)
	}
	if b, err := k.Book(ctx, "BTC", "USD"); err != nil || b.Bid != "64990.0" || b.Ask != "65010.0" {
		t.Fatalf("book: %+v %v", b, err)
	}
	if l, err := k.Lot(ctx, "BTC", "USD"); err != nil || l != (Lot{Step: 1_000, Min: 10_000, MinQuote: 50}) {
		t.Fatalf("lot: %+v %v", l, err)
	}
	if a, _, err := k.DepositAddress(ctx, "BTC", "bitcoin"); err != nil || a != "bc1qkraken" {
		t.Fatalf("address: %s %v", a, err)
	}
	ds, err := k.Deposits(ctx, "BTC", time.Unix(0, 0))
	if err != nil || len(ds) != 2 || ds[0].Units != 1_000_000 || ds[0].Network != "bitcoin" || !ds[0].Confirmed || ds[1].ID != "R2" || ds[1].Confirmed {
		t.Fatalf("deposits, page by page: %+v %v", ds, err)
	}
	// Without a cursor in the answer there is one page.
	answers.set("DepositStatus", canned{body: `[{"method":"Bitcoin","refid":"R1","txid":"tx","info":"bc1qkraken","amount":"0.01","time":1700000000,"status":"Success"}]`})
	if ds, err := k.Deposits(ctx, "BTC", time.Unix(0, 0)); err != nil || len(ds) != 1 {
		t.Fatalf("deposits in a plain list: %+v %v", ds, err)
	}

	buy := Order{ClientID: "cv_01JXXXXXXXXXXXXXXXXXXXXXXX", Side: Buy, Base: "BTC", Quote: "USD", QuoteUnits: 100_00, PlacedAt: time.Now()}
	id := clientOrder(buy.ClientID)
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(id) || id == clientOrder("cv_other") {
		t.Fatalf("the client order ID is a UUID of ours: %s", id)
	}
	const done = `"vol_exec":"0.00153846","cost":"100.00","fee":"0.26"`
	answers.set("AddOrder", canned{body: `{"txid":["OABC-1"]}`})
	answers.set("QueryOrders", canned{body: `{"OABC-1":{"status":"closed",` + done + `}}`})
	want := Fill{Exchange: "kraken", OrderID: "OABC-1", ClientID: buy.ClientID, BaseUnits: 153_846, QuoteUnits: 100_00, FeeUnits: 26, FeeAsset: "USD"}
	if f, err := k.Market(ctx, buy); err != nil || f != want {
		t.Fatalf("market: %+v %v", f, err)
	}
	placed := asked.list()[len(asked.list())-2]
	deadline, err := time.Parse(time.RFC3339, placed.Get("deadline"))
	if err != nil || time.Until(deadline) < 2*time.Second || time.Until(deadline) > time.Minute || placed.Get("cl_ord_id") != id ||
		placed.Get("pair") != "XBTUSD" || placed.Get("oflags") != "viqc" || placed.Get("volume") != "100" {
		t.Fatalf("the order: %v", placed)
	}
	if _, err := k.Market(ctx, Order{ClientID: "c2", Side: Sell, Base: "BTC", Quote: "USD", QuoteUnits: 10000}); !errors.Is(err, ErrUnsupported) || !errors.Is(err, ErrRefused) {
		t.Fatalf("a quote-sized sell: %v", err)
	}
	for name, c := range map[string]struct {
		placed, queried canned
		refused         bool
	}{
		"no balance":                {canned{body: `{"error":["EOrder:Insufficient funds"]}`}, canned{}, true},
		"bad arguments":             {canned{body: `{"error":["EGeneral:Invalid arguments:volume"]}`}, canned{}, true},
		"nonce of an older request": {canned{body: `{"error":["EAPI:Invalid nonce"]}`}, canned{}, true},
		"past the deadline":         {canned{body: `{"error":["EService:Deadline elapsed"]}`}, canned{}, false},
		"internal error":            {canned{body: `{"error":["EGeneral:Internal error"]}`}, canned{}, false},
		"the answer never comes":    {canned{lost: true}, canned{}, false},
		"canceled with nothing":     {canned{body: `{"txid":["OABC-1"]}`}, canned{body: `{"OABC-1":{"status":"canceled","reason":"Insufficient liquidity","vol_exec":"0","cost":"0","fee":"0"}}`}, true},
		"still open":                {canned{body: `{"txid":["OABC-1"]}`}, canned{body: `{"OABC-1":{"status":"open","vol_exec":"0","cost":"0","fee":"0"}}`}, false},
		"the second answer is lost": {canned{body: `{"txid":["OABC-1"]}`}, canned{lost: true}, false},
	} {
		answers.set("AddOrder", c.placed)
		answers.set("QueryOrders", c.queried)
		if _, err := k.Market(ctx, buy); err == nil || errors.Is(err, ErrRefused) != c.refused || errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// What became of an order: among the open ones first, then among the closed ones.
	mine := func(status string) string {
		return `{"OABC-1":{"status":"` + status + `","cl_ord_id":"` + id + `",` + done + `}}`
	}
	answers.set("OpenOrders", canned{body: `{"open":{}}`})
	answers.set("ClosedOrders", canned{body: `{"closed":` + mine("closed") + `,"count":1}`})
	if f, err := k.FindOrder(ctx, buy); err != nil || f != want {
		t.Fatalf("find: %+v %v", f, err)
	}
	if v := last(); v.Get("cl_ord_id") != id || v.Get("start") == "" {
		t.Fatalf("the lookup: %v", v)
	}
	answers.set("OpenOrders", canned{body: `{"open":` + mine("open") + `}`})
	if _, err := k.FindOrder(ctx, buy); err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrRefused) {
		t.Fatalf("still open: %v", err)
	}
	answers.set("OpenOrders", canned{body: `{"open":{}}`})
	answers.set("ClosedOrders", canned{body: `{"closed":{"OXYZ-9":{"status":"closed","cl_ord_id":"another",` + done + `}},"count":1}`})
	if _, err := k.FindOrder(ctx, buy); !errors.Is(err, ErrNotFound) {
		t.Fatalf("never seen: %v", err)
	}
	if _, err := (&Kraken{BaseURL: k.BaseURL, SecretKey: base64.StdEncoding.EncodeToString([]byte("x"))}).Deposits(ctx, "BTC", time.Now()); err == nil {
		t.Fatal("a bad signature must be refused")
	}
}

func TestKrakenWithdrawals(t *testing.T) {
	answers := &replies{m: map[string]canned{
		"WithdrawInfo": {body: `{"method":"Bitcoin","limit":"332.0","amount":"0.72485000","fee":"0.00015000"}`},
		"Withdraw":     {body: `{"refid":"W1"}`},
	}}
	k, asked := fakeKraken(t, answers)
	w := Withdrawal{ClientID: "cw_1", Asset: "BTC", Network: "bitcoin", Address: "bc1qmine", Units: 72_485_000, FeeUnits: 15_000, AskedAt: time.Now()}
	tr, err := k.Withdraw(ctx, w)
	if err != nil || tr != (Transfer{ID: "W1", State: Pending, FeeUnits: 15_000, HasFee: true}) {
		t.Fatalf("withdraw: %+v %v", tr, err)
	}
	if v := asked.last(); v.Get("amount") != "0.725" || v.Get("max_fee") != "0.00015" || v.Get("key") != "my cold wallet" || v.Get("address") != "bc1qmine" {
		t.Fatalf("the withdrawal: %v", v)
	}
	// The fee is not the one the merchant pays: the amount is corrected until the address gets
	// what was promised, and nothing is asked for when no amount does that.
	answers.set("WithdrawInfo 0.7249", canned{body: `{"method":"Bitcoin","limit":"332.0","amount":"0.72475000","fee":"0.00015000"}`})
	w.FeeUnits = 5_000
	if tr, err := k.Withdraw(ctx, w); err != nil || tr.FeeUnits != 15_000 {
		t.Fatalf("another fee: %+v %v", tr, err)
	}
	if v := asked.last(); v.Get("amount") != "0.725" {
		t.Fatalf("the corrected withdrawal: %v", v)
	}
	w.FeeUnits, w.Units = 15_000, 72_485_001
	if _, err := k.Withdraw(ctx, w); !errors.Is(err, ErrRefused) {
		t.Fatalf("a net amount that never fits: %v", err)
	}
	w.Units, w.MostFee = 72_485_000, 14_999
	if _, err := k.Withdraw(ctx, w); !errors.Is(err, ErrFee) || !errors.Is(err, ErrRefused) || asked.last().Get("method") == "Withdraw" {
		t.Fatalf("a fee beyond the limit: %v", err)
	}
	w.MostFee = 15_000
	if _, err := k.Withdraw(ctx, Withdrawal{Asset: "BTC", Address: "bc1qstranger", Units: 1000}); !errors.Is(err, ErrUnsupported) || !errors.Is(err, ErrRefused) {
		t.Fatalf("an address without a key: %v", err)
	}
	for body, refused := range map[string]bool{`{"error":["EFunding:Max fee exceeded"]}`: true, `{"error":["EFunding:Insufficient funds"]}`: true, `{"error":["EService:Unavailable"]}`: false} {
		answers.set("Withdraw", canned{body: body})
		if _, err := k.Withdraw(ctx, w); err == nil || errors.Is(err, ErrRefused) != refused {
			t.Errorf("%s: %v", body, err)
		}
	}
	answers.set("WithdrawInfo", canned{lost: true})
	if _, err := k.Withdraw(ctx, w); !errors.Is(err, ErrRefused) {
		t.Fatalf("a fee nobody knows: nothing was asked for: %v", err)
	}

	// Kraken takes no reference: a withdrawal without an answer is matched by key and amount.
	row := func(refid, key, amount, status, prop string) string {
		return `{"refid":"` + refid + `","txid":"0xfeed","amount":"` + amount + `","fee":"0.00015","time":1700000000,"status":"` + status + `","status-prop":"` + prop + `","key":"` + key + `"}`
	}
	list := func(rows ...string) {
		answers.set("WithdrawStatus", canned{body: `{"withdrawals":[` + strings.Join(rows, ",") + `],"next_cursor":""}`})
	}
	other := row("W7", "someone else", "0.72485", "Success", "")
	taken := row("W8", "my cold wallet", "0.72485", "Success", "")
	w.Used = func(id string) bool { return id == "W8" }
	list(other, taken, row("W1", "my cold wallet", "0.72485", "Success", ""))
	sent := Transfer{ID: "W1", State: Sent, TxID: "0xfeed", Reason: "Success", FeeUnits: 15_000, HasFee: true}
	if tr, err := k.FindWithdrawal(ctx, w); err != nil || tr != sent {
		t.Fatalf("found by key and amount: %+v %v", tr, err)
	}
	list(row("W1", "my cold wallet", "0.725", "Success", "")) // the amount with the fee in it
	if tr, err := k.FindWithdrawal(ctx, w); err != nil || tr != sent {
		t.Fatalf("found by the gross amount: %+v %v", tr, err)
	}
	list(other, taken)
	if _, err := k.FindWithdrawal(ctx, w); !errors.Is(err, ErrNotFound) {
		t.Fatalf("never received: %v", err)
	}
	list(row("W1", "my cold wallet", "0.72485", "Success", ""), row("W2", "my cold wallet", "0.72485", "Pending", ""))
	if _, err := k.FindWithdrawal(ctx, w); err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrRefused) {
		t.Fatalf("two fit: a person has to tell: %v", err)
	}
	w.VenueID = "W2"
	for _, c := range []struct{ status, prop, state string }{
		{"Initial", "", Pending}, {"Pending", "onhold", Pending}, {"Settled", "", Pending}, {"Success", "", Sent}, {"Failure", "", Failed}, {"Success", "canceled", Failed}, {"Success", "return", Pending},
	} {
		list(taken, row("W2", "my cold wallet", "0.72485", c.status, c.prop))
		if tr, err := k.FindWithdrawal(ctx, w); err != nil || tr.State != c.state || tr.ID != "W2" {
			t.Errorf("%s %s: %+v %v", c.status, c.prop, tr, err)
		}
	}
	answers.set("WithdrawStatus", canned{body: `{"withdrawals":[],"next_cursor":"more"}`})
	if _, err := k.FindWithdrawal(ctx, w); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("a list cut short is no proof: %v", err)
	}
}

// The Coinbase fake verifies the ES256 JWT: the key, the claims and the request it names.
func TestCoinbase(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	const name = "organizations/o/apiKeys/k"
	var host string
	const filled = `"status":"FILLED","filled_size":"0.001","filled_value":"64.98","total_fees":"0.39"`
	placed, order := canned{body: `{"success":true,"success_response":{"order_id":"O1"}}`}, canned{body: `{"order":{"order_id":"O1",` + filled + `}}`}
	answers := &replies{m: map[string]canned{
		"place": placed, "order": order,
		"batch":    {body: `{"orders":[{"order_id":"O7","client_order_id":"c7","status":"OPEN"}],"has_next":true,"cursor":"p2"}`},
		"batch p2": {body: `{"orders":[{"order_id":"O1","client_order_id":"c1",` + filled + `}],"has_next":false,"cursor":""}`},
	}}
	reply := func(w http.ResponseWriter, request string) {
		c, _ := answers.get(request)
		c.write(w)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		parts := strings.Split(tok, ".")
		var claims struct {
			Sub, Iss, URI string
			Exp, Nbf      int64
		}
		cb, _ := base64.RawURLEncoding.DecodeString(parts[1])
		_ = json.Unmarshal(cb, &claims)
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		ok := len(sig) == 64 && ecdsa.Verify(&key.PublicKey, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
		if !ok || claims.Sub != name || claims.Iss != "cdp" || claims.URI != r.Method+" "+host+r.URL.Path || claims.Exp-claims.Nbf != 120 {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":"UNAUTHENTICATED","message":"bad jwt"}`))
			return
		}
		switch {
		case r.URL.Path == "/api/v3/brokerage/best_bid_ask":
			_, _ = w.Write([]byte(`{"pricebooks":[{"product_id":"BTC-USD","bids":[{"price":"64980","size":"1"}],"asks":[{"price":"65020","size":"1"}]}]}`))
		case r.URL.Path == "/api/v3/brokerage/orders":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["client_order_id"] != "c1" || body["side"] != "SELL" {
				w.WriteHeader(400)
				return
			}
			reply(w, "place")
		case r.URL.Path == "/api/v3/brokerage/orders/historical/O1":
			reply(w, "order")
		case r.URL.Path == "/api/v3/brokerage/orders/historical/batch":
			if q := r.URL.Query(); q.Get("product_ids") != "BTC-USD" || q.Get("start_date") == "" || q.Get("end_date") == "" {
				t.Errorf("the lookup: %v", q)
			}
			reply(w, strings.TrimSpace("batch "+r.URL.Query().Get("cursor")))
		case r.URL.Path == "/api/v3/brokerage/products/BTC-USD":
			_, _ = w.Write([]byte(`{"product_id":"BTC-USD","base_increment":"0.00001","base_min_size":"0.0001","quote_min_size":"1"}`))
		case r.URL.Path == "/api/v3/brokerage/accounts" && r.URL.Query().Get("cursor") == "":
			_, _ = w.Write([]byte(`{"accounts":[{"currency":"BTC","available_balance":{"value":"0.2"},"hold":{"value":"0.05"}}],"has_next":true,"cursor":"p2"}`))
		case r.URL.Path == "/api/v3/brokerage/accounts":
			_, _ = w.Write([]byte(`{"accounts":[{"currency":"USDC","available_balance":{"value":"10.5"},"hold":{"value":"0"}}],"has_next":false,"cursor":""}`))
		}
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	host = u.Host
	c := &Coinbase{BaseURL: srv.URL, KeyName: name, Key: key}
	if b, err := c.Book(ctx, "BTC", "USD"); err != nil || b.Bid != "64980" {
		t.Fatalf("book: %+v %v", b, err)
	}
	if l, err := c.Lot(ctx, "BTC", "USD"); err != nil || l != (Lot{Step: 1_000, Min: 10_000, MinQuote: 100}) {
		t.Fatalf("lot: %+v %v", l, err)
	}
	sell := Order{ClientID: "c1", Side: Sell, Base: "BTC", Quote: "USD", BaseUnits: 100_000, PlacedAt: time.Now()}
	want := Fill{Exchange: "coinbase", OrderID: "O1", ClientID: "c1", BaseUnits: 100_000, QuoteUnits: 64_98, FeeUnits: 39, FeeAsset: "USD"}
	if f, err := c.Market(ctx, sell); err != nil || f != want {
		t.Fatalf("market: %+v %v", f, err)
	}
	if f, err := c.FindOrder(ctx, sell); err != nil || f != want {
		t.Fatalf("find, on the second page: %+v %v", f, err)
	}
	other1 := sell
	other1.ClientID = "c9"
	if _, err := c.FindOrder(ctx, other1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("never seen: %v", err)
	}
	for name, x := range map[string]struct {
		placed, order canned
		refused       bool
	}{
		"no balance":               {canned{body: `{"success":false,"error_response":{"error":"INSUFFICIENT_FUND","message":"no"}}`}, order, true},
		"bad request":              {canned{status: 400, body: `{"error":"INVALID_ARGUMENT","message":"size"}`}, order, true},
		"a 5xx":                    {canned{status: 500, body: `{"error":"INTERNAL","message":"x"}`}, order, false},
		"the answer never comes":   {canned{lost: true}, order, false},
		"canceled with nothing":    {placed, canned{body: `{"order":{"order_id":"O1","status":"CANCELLED","filled_size":"0","filled_value":"0","total_fees":"0"}}`}, true},
		"not finished in a second": {placed, canned{body: `{"order":{"order_id":"O1","status":"OPEN","filled_size":"0","filled_value":"0","total_fees":""}}`}, false},
	} {
		answers.set("place", x.placed)
		answers.set("order", x.order)
		if _, err := c.Market(ctx, sell); err == nil || errors.Is(err, ErrRefused) != x.refused || errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if _, err := (&Coinbase{BaseURL: srv.URL, KeyName: name, Key: other}).Book(ctx, "BTC", "USD"); err == nil {
		t.Fatal("another key must be refused")
	}
	if bs, err := c.Balances(ctx); err != nil || bs["BTC"] != 25_000_000 || bs["USDC"] != 10_500_000 {
		t.Fatalf("coinbase balances, every page: %v %v", bs, err)
	}
	if _, _, err := c.DepositAddress(ctx, "BTC", "bitcoin"); !errors.Is(err, ErrUnsupported) {
		t.Fatal("deposits are not through Advanced Trade")
	}
}

func TestRouterAndMemory(t *testing.T) {
	cheap, dear := NewMemory("cheap"), NewMemory("dear")
	cheap.SetMid("BTC", "BRL", "340000")
	dear.SetMid("BTC", "BRL", "360000")
	r := &Router{Venues: []Exchange{dear, cheap, &Binance{BaseURL: "http://127.0.0.1:1"}}} // the third is down
	if ex, _, err := r.Best(ctx, Buy, "BTC", "BRL"); err != nil || ex.Name() != "cheap" {
		t.Fatalf("buy where it is cheapest: %v %v", ex, err)
	}
	if ex, _, err := r.Best(ctx, Sell, "BTC", "BRL"); err != nil || ex.Name() != "dear" {
		t.Fatalf("sell where it is dearest: %v %v", ex, err)
	}
	if _, _, err := r.Best(ctx, Buy, "BTC", "JPY"); !errors.Is(err, ErrNoVenue) {
		t.Fatalf("no venue: %v", err)
	}
	if len(r.Books(ctx, "BTC", "BRL")) != 2 {
		t.Fatal("books")
	}
	// The memory venue fills at its book and charges its fee.
	f, err := cheap.Market(ctx, Order{ClientID: "x", Side: Buy, Base: "BTC", Quote: "BRL", QuoteUnits: 34068_00})
	if err != nil || f.BaseUnits != 10_000_000 || f.FeeUnits != 3406 {
		t.Fatalf("memory fill: %+v %v", f, err)
	}
	if found, err := cheap.FindOrder(ctx, Order{ClientID: "x"}); err != nil || found != f || cheap.Orders("x") != 1 {
		t.Fatalf("what became of it: %+v %v", found, err)
	}
	if _, err := cheap.FindOrder(ctx, Order{ClientID: "never"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an order it never saw: %v", err)
	}
	a1, _, _ := cheap.DepositAddress(ctx, "USDT", "tron")
	a2, _, _ := cheap.DepositAddress(ctx, "USDT", "tron")
	if a1 != a2 || !strings.HasPrefix(a1, "T") || len(a1) != 34 {
		t.Fatalf("tron address %q", a1)
	}
	if _, _, err := cheap.DepositAddress(ctx, "BTC", "tron"); err == nil {
		t.Fatal("BTC is not on tron")
	}
	d := cheap.SimulateDeposit("USDT", "tron", a1, "", 5_000_000)
	if ds, _ := cheap.Deposits(ctx, "USDT", time.Now().Add(-time.Minute)); len(ds) != 1 || ds[0].ID != d.ID {
		t.Fatalf("deposits %+v", ds)
	}
	if _, err := cheap.Market(ctx, Order{ClientID: "y", Side: Buy, Base: "BTC", Quote: "BRL"}); err == nil {
		t.Fatal("an order without an amount")
	}
}

// The memory venue keeps balances the way an exchange account does, so the custody
// reconciliation can be tested end to end. Asked twice, it trades or sends twice, as Binance does.
func TestMemoryBalances(t *testing.T) {
	m := NewMemory("m")
	m.Fund("BRL", 100_000_00)
	m.SimulateDeposit("USDT", "tron", "T", "", 10_000_000)
	buy, _ := m.Market(ctx, Order{ClientID: "b", Side: Buy, Base: "BTC", Quote: "BRL", QuoteUnits: 350_00})
	again, _ := m.Market(ctx, Order{ClientID: "b", Side: Buy, Base: "BTC", Quote: "BRL", QuoteUnits: 350_00})
	sell, _ := m.Market(ctx, Order{ClientID: "s", Side: Sell, Base: "USDT", Quote: "BRL", BaseUnits: 10_000_000})
	if _, err := m.Withdraw(ctx, Withdrawal{ClientID: "w", Asset: "BTC", Units: 1_000, FeeUnits: 100}); err != nil || m.Orders("b") != 2 {
		t.Fatalf("withdraw: %v", err)
	}
	bs, _ := m.Balances(ctx)
	if bs["BTC"] != 2*buy.BaseUnits-1_100 || again.OrderID == buy.OrderID || bs["BRL"] != 100_000_00-2*(buy.QuoteUnits+buy.FeeUnits)+sell.QuoteUnits-sell.FeeUnits {
		t.Fatalf("balances %v (buy %+v sell %+v)", bs, buy, sell)
	}
	if _, ok := bs["USDT"]; ok {
		t.Fatal("a zero balance is not listed")
	}
}

// What goes wrong at a real venue, on demand.
func TestMemoryTroubles(t *testing.T) {
	m := NewMemory("m")
	o := Order{Side: Sell, Base: "USDT", Quote: "BRL", BaseUnits: 10_000_000}
	market := func(id string, x Trouble) (Fill, error) {
		m.Next(x)
		o.ClientID = id
		return m.Market(ctx, o)
	}
	if _, err := market("a", LoseAnswer); err == nil || errors.Is(err, ErrRefused) || m.Orders("a") != 1 {
		t.Fatalf("a lost answer: %v", err)
	}
	if f, err := m.FindOrder(ctx, o); err != nil || f.BaseUnits != 10_000_000 {
		t.Fatalf("carried out all the same: %+v %v", f, err)
	}
	if _, err := market("b", LoseAsking); err == nil || errors.Is(err, ErrRefused) {
		t.Fatalf("a lost request: %v", err)
	}
	if _, err := m.FindOrder(ctx, o); !errors.Is(err, ErrNotFound) {
		t.Fatalf("it never arrived: %v", err)
	}
	if _, err := market("c", Refuse); !errors.Is(err, ErrRefused) {
		t.Fatalf("a refusal: %v", err)
	}
	if f, err := market("d", Half); err != nil || f.BaseUnits != 5_000_000 {
		t.Fatalf("half: %+v %v", f, err)
	}
	if f, err := market("e", None); err != nil || f.BaseUnits != 10_000_000 {
		t.Fatalf("no trouble: %+v %v", f, err)
	}
	o.BaseUnits = 10_000_001
	if _, err := market("f", None); !errors.Is(err, ErrRefused) {
		t.Fatalf("not a multiple of the lot: %v", err)
	}
	w := Withdrawal{ClientID: "w", Asset: "USDT", Units: 5_000_000, FeeUnits: 1_000_000, MostFee: 2_000_000}
	before, _ := m.Balances(ctx)
	m.Next(Dear)
	if _, err := m.Withdraw(ctx, w); !errors.Is(err, ErrFee) || !errors.Is(err, ErrRefused) || m.Withdrawals("w") != 0 {
		t.Fatalf("a network that charges too much: %v", err)
	}
	for _, state := range []string{Failed, Sent} {
		w.ClientID = state
		m.Next(Hold)
		if tr, err := m.Withdraw(ctx, w); err != nil || tr.State != Pending {
			t.Fatalf("on hold: %+v %v", tr, err)
		}
		m.Decide(w.ClientID, state, 1_200_000)
		if tr, err := m.FindWithdrawal(ctx, w); err != nil || tr.State != state || (tr.TxID != "") != (state == Sent) {
			t.Fatalf("decided: %+v %v", tr, err)
		}
	}
	if after, _ := m.Balances(ctx); after["USDT"] != before["USDT"]-6_200_000 {
		t.Fatalf("one sent, with its fee: %v %v", before, after)
	}
}
