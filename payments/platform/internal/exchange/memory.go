package exchange

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sync"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/assets"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
)

// Memory is an exchange in memory: mid prices set by the operator, a spread around them, a
// taker fee, deposit addresses per asset and network, and deposits the sandbox simulates.
// It refuses to run in production (the platform wires it only in the sandbox).
type Memory struct {
	ExchangeName string
	SpreadBps    int  // half on each side of the mid
	FeeBps       int  // taker fee, charged in the quote asset
	FeeInCoins   bool // a purchase's fee comes out of the coins, as at Binance
	Now          func() time.Time

	mu       sync.Mutex
	mids     map[string]string // "BTC/BRL" → decimal
	fills    map[string][]Fill // by client ID: like Binance, it trades again when asked again
	refused  map[string]bool   // orders and withdrawals it refused, by client ID
	deposits []Deposit
	sent     map[string][]Transfer // withdrawals by client ID
	outgoing map[string]Withdrawal
	next     []Trouble         // what goes wrong with the next requests
	down     bool              // its deposits cannot be read
	balances map[string]int64  // what the platform holds here, as a real account would show
	senders  map[string]string // who sent each simulated deposit, by txid
}

// Trouble is what goes wrong with an order or a withdrawal.
type Trouble string

// The troubles a real venue gives.
const (
	None       Trouble = ""
	LoseAnswer Trouble = "lose_answer" // it is carried out, and the answer never comes
	LoseAsking Trouble = "lose_asking" // it never arrives
	Refuse     Trouble = "refuse"
	Half       Trouble = "half" // the book has half of it
	Hold       Trouble = "hold" // a withdrawal waits for the venue's approval: see Decide
	Dear       Trouble = "dear" // the network's fee has risen beyond any limit
)

// Next sets what goes wrong with the next orders and withdrawals, in order.
func (m *Memory) Next(ts ...Trouble) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next = append(m.next, ts...)
}

// Down makes its deposits unreadable, or readable again.
func (m *Memory) Down(down bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.down = down
}

func (m *Memory) trouble() Trouble {
	if len(m.next) == 0 {
		return None
	}
	t := m.next[0]
	m.next = m.next[1:]
	return t
}

var errNoAnswer = errors.New("sandbox: no answer")

// Orders is how many times an order was carried out.
func (m *Memory) Orders(clientID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.fills[clientID])
}

// Withdrawals is how many times a withdrawal was taken.
func (m *Memory) Withdrawals(clientID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sent[clientID])
}

// NewMemory returns an exchange with the sandbox's reference prices.
func NewMemory(name string) *Memory {
	return &Memory{ExchangeName: name, SpreadBps: 40, FeeBps: 10, Now: time.Now, fills: map[string][]Fill{}, refused: map[string]bool{}, sent: map[string][]Transfer{},
		outgoing: map[string]Withdrawal{}, balances: map[string]int64{}, senders: map[string]string{}, mids: map[string]string{
			"BTC/BRL": "350000", "ETH/BRL": "12000", "USDT/BRL": "5.40", "USDC/BRL": "5.40",
			"BTC/USD": "65000", "ETH/USD": "2200", "USDT/USD": "1", "USDC/USD": "1",
			"BTC/EUR": "60000", "ETH/EUR": "2030",
		}}
}

// SetMid sets a pair's mid price.
func (m *Memory) SetMid(base, quote, mid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mids[base+"/"+quote] = mid
}

// Name implements Exchange.
func (m *Memory) Name() string { return m.ExchangeName }

// Book implements Exchange.
func (m *Memory) Book(_ context.Context, base, quote string) (Book, error) {
	m.mu.Lock()
	mid, ok := m.mids[base+"/"+quote]
	m.mu.Unlock()
	if !ok {
		return Book{}, fmt.Errorf("%w: %s/%s", ErrUnsupported, base, quote)
	}
	bid, _ := assets.ApplyBps(mid, -m.SpreadBps/2)
	ask, _ := assets.ApplyBps(mid, m.SpreadBps/2)
	return Book{Exchange: m.ExchangeName, Base: base, Quote: quote, Bid: bid, Ask: ask, At: m.Now()}, nil
}

// sandboxLots are the sizes Binance takes its BRL pairs in, for a sandbox that behaves like it.
var sandboxLots = map[string]Lot{
	"BTC": {Step: 1_000, Min: 1_000}, "ETH": {Step: 100_000, Min: 100_000}, // 0.00001 BTC, 0.0001 ETH
	"USDT": {Step: 100_000, Min: 100_000}, "USDC": {Step: 100_000, Min: 100_000}, // 0.1
}

// Lot implements Exchange: orders of 10 of the quote currency at least.
func (m *Memory) Lot(_ context.Context, base, quote string) (Lot, error) {
	l, ok := sandboxLots[base]
	if !ok {
		return Lot{}, fmt.Errorf("%w: %s/%s", ErrUnsupported, base, quote)
	}
	l.MinQuote = 10_00
	return l, nil
}

// Market implements Exchange.
func (m *Memory) Market(ctx context.Context, o Order) (Fill, error) {
	if err := o.validate(); err != nil {
		return Fill{}, err
	}
	m.mu.Lock()
	trouble := m.trouble()
	m.mu.Unlock()
	b, err := m.Book(ctx, o.Base, o.Quote)
	if err != nil {
		return Fill{}, refused("%w", err)
	}
	if l := sandboxLots[o.Base]; o.BaseUnits%max(l.Step, 1) != 0 {
		return Fill{}, refused("sandbox: %s %s is not a multiple of %s", trimmed(o.BaseUnits, o.Base), o.Base, trimmed(l.Step, o.Base))
	}
	price := b.Ask
	if o.Side == Sell {
		price = b.Bid
	}
	base, quote := asset(o.Base), asset(o.Quote)
	f := Fill{Exchange: m.ExchangeName, OrderID: ids.New("mem"), ClientID: o.ClientID, FeeAsset: o.Quote}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch trouble {
	case LoseAsking:
		return Fill{}, errNoAnswer
	case Refuse:
		m.refused[o.ClientID] = true
		return Fill{}, refused("sandbox: the order was refused")
	case Half:
		o.BaseUnits, o.QuoteUnits = o.BaseUnits/2, o.QuoteUnits/2
	}
	if o.BaseUnits > 0 {
		f.BaseUnits = o.BaseUnits
		if f.QuoteUnits, err = assets.Convert(o.BaseUnits, base, quote, price); err != nil {
			return Fill{}, err
		}
	} else {
		f.QuoteUnits = o.QuoteUnits
		// base = quote / price, exactly, then down to whole base units.
		v := new(big.Rat).SetFrac(big.NewInt(o.QuoteUnits), quote.Scale())
		v.Quo(v, rat(price))
		v.Mul(v, new(big.Rat).SetInt(base.Scale()))
		f.BaseUnits = new(big.Int).Quo(v.Num(), v.Denom()).Int64()
	}
	f.FeeUnits = f.QuoteUnits * int64(m.FeeBps) / 10000
	if m.FeeInCoins && o.Side == Buy {
		f.FeeUnits, f.FeeAsset = f.BaseUnits*int64(m.FeeBps)/10000, o.Base
	}
	m.fills[o.ClientID] = append(m.fills[o.ClientID], f)
	if o.Side == Buy {
		m.balances[o.Base] += f.BaseUnits
		m.balances[o.Quote] -= f.QuoteUnits
	} else {
		m.balances[o.Base] -= f.BaseUnits
		m.balances[o.Quote] += f.QuoteUnits
	}
	m.balances[f.FeeAsset] -= f.FeeUnits
	if trouble == LoseAnswer {
		return Fill{}, errNoAnswer
	}
	return f, nil
}

// FindOrder implements Exchange.
func (m *Memory) FindOrder(_ context.Context, o Order) (Fill, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if fs := m.fills[o.ClientID]; len(fs) > 0 {
		return fs[len(fs)-1], nil
	}
	if m.refused[o.ClientID] {
		return Fill{}, refused("sandbox: the order was refused")
	}
	return Fill{}, ErrNotFound
}

func rat(s string) *big.Rat { r, _ := new(big.Rat).SetString(s); return r }

// DepositAddress implements Exchange: one address per asset and network, derived from the
// venue's name so it is stable across restarts.
func (m *Memory) DepositAddress(_ context.Context, code, network string) (string, string, error) {
	a, err := assets.Get(code)
	if err != nil || !a.OnNetwork(network) {
		return "", "", fmt.Errorf("%w: %s on %s", ErrUnsupported, code, network)
	}
	h := sha256.Sum256([]byte(m.ExchangeName + "/" + code + "/" + network))
	switch network {
	case "bitcoin":
		return "bc1q" + hex.EncodeToString(h[:19]), "", nil
	case "tron":
		return "T" + base58(h[:])[:33], "", nil
	case "solana":
		return base58(h[:32]), "", nil
	default: // ethereum, polygon
		return "0x" + hex.EncodeToString(h[:20]), "", nil
	}
}

// SandboxSenders are the wallets simulated deposits come from unless the test names another:
// synthetic addresses on no sanctions list.
var SandboxSenders = map[string]string{
	"bitcoin": "bc1qsandboxcustomerwallet", "ethereum": "0x00000000000000000000000000000000000c0ffe",
	"polygon": "0x00000000000000000000000000000000000c0ffe", "tron": "TSandboxCustomerWalletAddress0001", "solana": "SandboxCustomerWa11et",
}

// SimulateDeposit records an incoming, confirmed transfer (the sandbox's "the customer paid")
// from the network's sandbox customer wallet.
func (m *Memory) SimulateDeposit(code, network, address, memo string, units int64) Deposit {
	return m.SimulateDepositFrom(SandboxSenders[network], code, network, address, memo, units)
}

// SimulateDepositFrom records a deposit sent from a given address, so the sandbox can show
// what screening does with a sanctioned sender.
func (m *Memory) SimulateDepositFrom(sender, code, network, address, memo string, units int64) Deposit {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.arrive(sender, Deposit{Asset: code, Network: network, Address: address, Memo: memo, Units: units, Confirmed: true})
}

// SimulateUnconfirmed records a transfer the network has not confirmed yet: see Confirm.
func (m *Memory) SimulateUnconfirmed(code, network, address, memo string, units int64) Deposit {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.arrive(SandboxSenders[network], Deposit{Asset: code, Network: network, Address: address, Memo: memo, Units: units})
}

// Confirm confirms a transfer that was not. When replaced, another transaction arrives in its place:
// the customer's wallet sent it again with a higher network fee.
func (m *Memory) Confirm(id string, replaced bool) Deposit {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.deposits, func(d Deposit) bool { return d.ID == id && !d.Confirmed })
	if i < 0 {
		return Deposit{}
	}
	d := m.deposits[i]
	if replaced {
		m.deposits = slices.Delete(m.deposits, i, i+1)
		d.Confirmed = true
		return m.arrive(m.senders[d.TxID], d)
	}
	m.deposits[i].Confirmed = true
	m.balances[d.Asset] += d.Units
	return m.deposits[i]
}

func (m *Memory) arrive(sender string, d Deposit) Deposit {
	tx := make([]byte, 32)
	_, _ = rand.Read(tx)
	d.ID, d.TxID, d.At = ids.New("dep"), hex.EncodeToString(tx), m.Now()
	m.deposits = append(m.deposits, d)
	if d.Confirmed {
		m.balances[d.Asset] += d.Units
	}
	m.senders[d.TxID] = sender
	return d
}

// Senders answers who sent a simulated deposit: the sandbox's stand-in for reading the
// blockchain (chain.Lookup).
func (m *Memory) Senders(_ context.Context, _, _, txid, _ string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.senders[txid]
	if !ok || s == "" {
		return nil, fmt.Errorf("sandbox: no simulated deposit has transaction %s", txid)
	}
	return []string{s}, nil
}

// Fund adds to the platform's balance here, as a treasury transfer to the venue would.
func (m *Memory) Fund(code string, units int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.balances[code] += units
}

// Balances implements Exchange.
func (m *Memory) Balances(context.Context) (map[string]int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]int64, len(m.balances))
	for k, v := range m.balances {
		if v != 0 {
			out[k] = v
		}
	}
	return out, nil
}

// Deposits implements Exchange.
func (m *Memory) Deposits(_ context.Context, code string, since time.Time) ([]Deposit, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down {
		return nil, errNoAnswer
	}
	var out []Deposit
	for _, d := range m.deposits {
		if d.Asset == code && !d.At.Before(since) {
			out = append(out, d)
		}
	}
	return out, nil
}

// Withdraw implements Exchange. The sandbox sends at once and charges the fee expected of it.
func (m *Memory) Withdraw(_ context.Context, w Withdrawal) (Transfer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := Transfer{ID: ids.New("wd"), State: Sent, FeeUnits: w.FeeUnits, HasFee: true}
	trouble := m.trouble()
	switch trouble {
	case LoseAsking:
		return Transfer{}, errNoAnswer
	case Refuse:
		m.refused[w.ClientID] = true
		return Transfer{}, refused("sandbox: the withdrawal was refused")
	case Dear:
		if err := w.dear(w.MostFee + 1); err != nil {
			m.refused[w.ClientID] = true
			return Transfer{}, err
		}
	case Hold:
		t.State = Pending
	}
	if t.State == Sent {
		t.TxID = sandboxTx(t.ID)
	}
	m.sent[w.ClientID] = append(m.sent[w.ClientID], t)
	m.outgoing[w.ClientID] = w
	m.balances[w.Asset] -= w.Units + w.FeeUnits
	if trouble == LoseAnswer {
		return Transfer{}, errNoAnswer
	}
	return t, nil
}

func sandboxTx(id string) string {
	h := sha256.Sum256([]byte(id))
	return hex.EncodeToString(h[:])
}

// FindWithdrawal implements Exchange.
func (m *Memory) FindWithdrawal(_ context.Context, w Withdrawal) (Transfer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ts := m.sent[w.ClientID]; len(ts) > 0 && (w.Used == nil || !w.Used(ts[len(ts)-1].ID)) {
		return ts[len(ts)-1], nil
	}
	if m.refused[w.ClientID] {
		return Transfer{}, refused("sandbox: the withdrawal was refused")
	}
	return Transfer{}, ErrNotFound
}

// Decide ends a withdrawal on hold: Sent, charging feeUnits, or Failed, with the coins back in
// the balance.
func (m *Memory) Decide(clientID, state string, feeUnits int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, ts := m.outgoing[clientID], m.sent[clientID]
	t := &ts[len(ts)-1]
	t.State = state
	if state == Failed {
		t.Reason = "canceled by the venue"
		m.balances[w.Asset] += w.Units + w.FeeUnits
		return
	}
	t.TxID, t.FeeUnits = sandboxTx(t.ID), feeUnits
	m.balances[w.Asset] += w.FeeUnits - feeUnits
}

const b58 = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func base58(b []byte) string {
	n := new(big.Int).SetBytes(b)
	var out []byte
	mod := new(big.Int)
	for n.Sign() > 0 {
		n.DivMod(n, big.NewInt(58), mod)
		out = append([]byte{b58[mod.Int64()]}, out...)
	}
	return string(out)
}
