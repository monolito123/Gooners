package exchange

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/trace"
)

func httpClient(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return trace.HTTP(15 * time.Second)
}

// statusError is an answer without an error body the adapter can read.
type statusError struct {
	Status       int
	Method, Path string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d", e.Method, e.Path, e.Status)
}

// doJSON sends req and decodes a 2xx body into out; apiErr turns an error body into the
// venue's error when it can.
func doJSON(c *http.Client, req *http.Request, out any, apiErr func(status int, body []byte) error) error {
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20)) // Binance lists all its coins at once
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		if e := apiErr(resp.StatusCode, body); e != nil {
			return e
		}
		return &statusError{resp.StatusCode, req.Method, req.URL.Path}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}

// notSent reports whether a request failed before it left: no connection was made.
func notSent(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && (op.Op == "dial" || op.Op == "proxyconnect")
}

// verdict tells the error of a request that did nothing from one that leaves its outcome open:
// one that never left, or that the venue answered with a 4xx, did nothing. A 5xx, a timeout or a
// broken connection says nothing about what the venue did.
func verdict(err error) error {
	var st *statusError
	switch {
	case err == nil, errors.Is(err, ErrRefused), errors.Is(err, ErrUnsupported):
		return err
	case notSent(err), errors.As(err, &st) && st.Status/100 == 4 && st.Status != http.StatusRequestTimeout:
		return refused("%w", err)
	}
	return err
}

// lotCache keeps a venue's lots for an hour: they change a few times a year.
type lotCache struct {
	mu   sync.Mutex
	kept map[string]keptLot
}

type keptLot struct {
	lot   Lot
	until time.Time
}

func (c *lotCache) get(pair string, read func() (Lot, error)) (Lot, error) {
	c.mu.Lock()
	x, ok := c.kept[pair]
	c.mu.Unlock()
	if ok && time.Now().Before(x.until) {
		return x.lot, nil
	}
	l, err := read()
	if err != nil {
		return Lot{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.kept == nil {
		c.kept = map[string]keptLot{}
	}
	c.kept[pair] = keptLot{l, time.Now().Add(time.Hour)}
	return l, nil
}

// size reads a venue's decimal size into units of code; an absent or zero one is no limit.
func size(s, code string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	return decimal(s, code)
}
