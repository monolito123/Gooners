package webhooks

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/netguard"
	"github.com/monolito123/Gooners/payments/platform/internal/testpg"
)

func TestMain(m *testing.M) { testpg.Main(m) }

const partnerA, partnerB = "00000000-0000-4000-8000-00000000000a", "00000000-0000-4000-8000-00000000000b"

type rig struct {
	*testing.T
	pool *pgxpool.Pool
	d    *Dispatcher
}

func newRig(t *testing.T) *rig {
	t.Parallel()
	r := &rig{T: t, pool: testpg.Pool(t)}
	r.d = r.sender()
	return r
}

func (r *rig) sender() *Dispatcher {
	return &Dispatcher{Pool: r.pool, Policy: netguard.Policy{AllowPrivate: true}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func (r *rig) connect(cfg *pgxpool.Config) *pgxpool.Pool {
	r.Helper()
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		r.Fatal(err)
	}
	r.Cleanup(pool.Close)
	return pool
}

func (r *rig) exec(sql string, args ...any) {
	r.Helper()
	if _, err := r.pool.Exec(context.Background(), sql, args...); err != nil {
		r.Fatal(err)
	}
}

// release opens a gate that servers wait at when the function it returns is called, at the latest when the test ends:
// a server that still waits then would keep it from ending. Call it once the servers are there.
func (r *rig) release(gate chan struct{}) func() {
	open := sync.OnceFunc(func() { close(gate) })
	r.Cleanup(open)
	return open
}

func (r *rig) count(where string, args ...any) (n int) {
	r.Helper()
	if err := r.pool.QueryRow(context.Background(), `SELECT count(*) FROM webhook_deliveries w JOIN webhook_endpoints e ON e.id = w.endpoint_id WHERE `+where, args...).Scan(&n); err != nil {
		r.Fatal(err)
	}
	return n
}

// endpoint registers one whose server answers with h.
func (r *rig) endpoint(partner string, h http.HandlerFunc, events ...string) string {
	r.Helper()
	srv := httptest.NewServer(h)
	r.Cleanup(srv.Close)
	id := ids.New("we")
	if len(events) == 0 {
		events = []string{"*"}
	}
	r.exec(`INSERT INTO webhook_endpoints (id, tenant_id, url, secret, events) VALUES ($1, $2, $3, $4, $5)`, id, partner, srv.URL, NewSecret(), events)
	return id
}

// events queues n events of a partner's, one after another, and returns their IDs.
func (r *rig) events(partner, typ string, n int) []string {
	r.Helper()
	out := make([]string, n)
	for i := range out {
		if err := pgx.BeginFunc(context.Background(), r.pool, func(tx pgx.Tx) error { return Enqueue(context.Background(), tx, partner, typ, i) }); err != nil {
			r.Fatal(err)
		}
		if err := r.pool.QueryRow(context.Background(), `SELECT message_id FROM webhook_deliveries ORDER BY id DESC LIMIT 1`).Scan(&out[i]); err != nil {
			r.Fatal(err)
		}
	}
	return out
}

func (r *rig) once(want int) {
	r.Helper()
	if n, err := r.d.Once(context.Background()); err != nil || n != want {
		r.Fatalf("%d events arrived, not %d: %v", n, want, err)
	}
}

// run starts the sender as the platform does. The function it returns ends it, and waits for it.
func (r *rig) run() func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.d.Run(ctx, 10*time.Millisecond) }()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			r.Error("the sender does not end")
		}
	}
	r.Cleanup(stop)
	return stop
}

func (r *rig) until(what string, ok func() bool) {
	r.Helper()
	for range 500 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.Fatal("still waiting: ", what)
}

// An inbox is a receiver that notes what it got, and how many requests came at the same time.
type inbox struct {
	mu        sync.Mutex
	got       []string
	now, most int
	answer    func(id string) int // under no lock; 200 when nil
}

func (b *inbox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	id := r.Header.Get("webhook-id")
	b.mu.Lock()
	b.got = append(b.got, id)
	b.now++
	b.most = max(b.most, b.now)
	b.mu.Unlock()
	status := http.StatusOK
	if b.answer != nil {
		status = b.answer(id)
	}
	b.mu.Lock()
	b.now--
	b.mu.Unlock()
	w.WriteHeader(status)
	_, _ = io.WriteString(w, "thank you")
}

func (b *inbox) list() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.got)
}

func TestSlowServerHoldsUpNobodyElse(t *testing.T) {
	r := newRig(t)
	gate := make(chan struct{})
	slow := &inbox{answer: func(string) int { <-gate; return 200 }}
	fast := &inbox{}
	r.endpoint(partnerA, slow.ServeHTTP)
	r.endpoint(partnerB, fast.ServeHTTP)
	release := r.release(gate)
	first := r.events(partnerA, "a.happened", 3)
	stop := r.run()
	r.until("the slow server's first event", func() bool { return len(slow.list()) == 1 })
	first = append(first, r.events(partnerA, "a.happened", 1)...) // waits like the others

	for i := range 3 { // each while the slow server still thinks about its first
		r.events(partnerB, "b.happened", 1)
		r.until("the fast server's events", func() bool { return len(fast.list()) == i+1 })
	}
	if got := slow.list(); len(got) != 1 {
		t.Fatalf("a server that keeps up is sent one event at a time: %q", got)
	}
	release()
	r.until("the slow server's other events", func() bool { return r.count("w.delivered_at IS NULL") == 0 })
	stop()
	if got := slow.list(); !slices.Equal(got, first) || slow.most != 1 {
		t.Fatalf("%q in place of %q, %d at a time", got, first, slow.most)
	}
}

// Fewer than a full batch go one at a time and in order. More, and the endpoint is behind.
func TestOneAtATimeUnlessBehind(t *testing.T) {
	r := newRig(t)
	keeps := &inbox{}
	r.endpoint(partnerA, keeps.ServeHTTP)
	want := r.events(partnerA, "a.happened", batchSize-1)
	r.once(batchSize - 1)
	if got := keeps.list(); !slices.Equal(got, want) || keeps.most != 1 {
		t.Fatalf("%d at a time: %q in place of %q", keeps.most, got, want)
	}

	behind := &inbox{answer: func(string) int { time.Sleep(20 * time.Millisecond); return 200 }}
	var connections atomic.Int32
	srv := httptest.NewUnstartedServer(behind)
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			connections.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	r.exec(`INSERT INTO webhook_endpoints (id, tenant_id, url, secret, events) VALUES ('we_behind', $1, $2, $3, '{*}')`, partnerB, srv.URL, NewSecret())
	want = r.events(partnerB, "b.happened", 4*batchSize)
	r.once(4 * batchSize)
	got := behind.list()
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) || behind.most < 2 || behind.most > atOnce {
		t.Fatalf("%d of %d arrived, %d at a time", len(got), len(want), behind.most)
	}
	if n := connections.Load(); n > atOnce+1 {
		t.Errorf("%d connections for %d events", n, len(want))
	}
}

// Of an endpoint that is far behind, the events that have been due longest go first.
func TestLongestWaitingFirst(t *testing.T) {
	r := newRig(t)
	endpoint := r.endpoint(partnerA, (&inbox{}).ServeHTTP)
	all := r.events(partnerA, "a.happened", 2*batchSize)
	longest := all[batchSize:]
	r.exec(`UPDATE webhook_deliveries SET next_at = now() - interval '1 hour' WHERE message_id = ANY($1)`, longest)
	cfg := r.pool.Config() // the order must not be an index's
	for _, scan := range []string{"index", "indexonly", "bitmap"} {
		cfg.ConnConfig.RuntimeParams["enable_"+scan+"scan"] = "off"
	}
	r.d.Pool = r.connect(cfg)
	r.d.prepare()
	b, err := r.d.take(t.Context(), endpoint)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, x := range b.deliveries {
		got = append(got, x.message)
	}
	if !slices.Equal(got, longest) {
		t.Fatalf("%q were taken, not %q", got, longest)
	}
}

// A server that is not there costs one event one try. When it is back, everything arrives.
func TestServerThatIsAway(t *testing.T) {
	r := newRig(t)
	var status atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	box := &inbox{answer: func(string) int { return int(status.Load()) }}
	endpoint := r.endpoint(partnerA, box.ServeHTTP)
	all := r.events(partnerA, "a.happened", batchSize+5)
	r.once(0)
	if tried, untouched := r.count("w.attempts = 1 AND w.last_status = 503 AND w.next_at > now()"), r.count("w.attempts = 0 AND w.next_at <= now()"); len(box.list()) != 1 || tried != 1 || untouched != len(all)-1 {
		t.Fatalf("%d requests, %d tried, %d untouched", len(box.list()), tried, untouched)
	}
	if err := r.d.pass(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	r.d.open.Wait()
	if n := len(box.list()); n != 1 {
		t.Fatalf("it is asked again at once: %d requests", n)
	}
	r.d.lanes[endpoint].rests = time.Now() // a second later
	if err := r.d.pass(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	r.d.open.Wait()
	if l := r.d.lanes[endpoint]; len(box.list()) != 2 || l.failures != 2 || time.Until(l.rests) < time.Second || time.Until(l.rests) > 2*time.Second {
		t.Fatalf("after its rest: %d requests, %+v", len(box.list()), l)
	}
	if n := r.count("w.attempts = 1"); n != 2 {
		t.Fatalf("%d events have used up a try, not one each time", n)
	}

	status.Store(http.StatusOK)
	r.exec(`UPDATE webhook_deliveries SET next_at = now() + interval '3 hours', attempts = 6 WHERE attempts = 1`)
	leased := r.events(partnerA, "a.happened", 1)[0] // another replica is sending this one
	r.exec(`UPDATE webhook_deliveries SET next_at = now() + interval '50 seconds' WHERE message_id = $1`, leased)
	r.once(len(all) - 2)
	if n := r.count("w.delivered_at IS NULL AND w.next_at <= now()"); n != 2 {
		t.Fatalf("%d of the 2 events that it missed are due", n)
	}
	r.once(2)
	got := box.list()[2:]
	slices.Sort(got)
	if slices.Sort(all); !slices.Equal(got, all) {
		t.Fatalf("%d of %d arrived", len(got), len(all))
	}
	r.exec(`UPDATE webhook_deliveries SET next_at = now() WHERE message_id = $1`, leased)
	r.once(1)

	// What a single event of a server that answers waits for is left to its own schedule.
	r.events(partnerA, "a.happened", 1)
	status.Store(http.StatusBadGateway)
	r.once(0)
	r.exec(`UPDATE webhook_deliveries SET next_at = now() + interval '3 hours' WHERE delivered_at IS NULL`)
	status.Store(http.StatusOK)
	r.events(partnerA, "a.happened", 1)
	r.once(1)
	if n := r.count("w.delivered_at IS NULL AND w.next_at > now()"); n != 1 {
		t.Fatal("one failure is taken for a server that was away")
	}
}

func TestAnswers(t *testing.T) {
	r := newRig(t)
	var requests atomic.Int32
	for status, away := range map[int]bool{400: false, 404: false, 410: false, 500: false, 307: false, 429: true, 502: true, 503: true, 504: true, 0: true} {
		box := &inbox{answer: func(string) int { requests.Add(1); return status }}
		h := box.ServeHTTP
		if status == 0 { // hangs up
			h = func(w http.ResponseWriter, _ *http.Request) {
				box.mu.Lock()
				box.got = append(box.got, "")
				box.mu.Unlock()
				c, _, _ := w.(http.Hijacker).Hijack()
				c.Close()
			}
		}
		endpoint := r.endpoint(partnerA, h)
		r.events(partnerA, "a.happened", 3)
		r.once(0)
		tried := 3
		if away {
			tried = 1
		}
		if got := r.count("w.endpoint_id = $1 AND w.attempts = 1 AND w.last_status = $2", endpoint, status); got != tried || len(box.list()) != tried {
			t.Errorf("a server that answers %d: %d of 3 events were tried in %d requests, not %d", status, got, len(box.list()), tried)
		}
		r.exec(`UPDATE webhook_endpoints SET disabled_at = now()`)
	}
	// Nothing goes to an endpoint that was stopped, not even what was queued at that very moment.
	r.exec(`UPDATE webhook_deliveries SET next_at = now()`)
	n := requests.Load()
	if r.once(0); requests.Load() != n {
		t.Fatalf("%d events went to endpoints that were stopped", requests.Load()-n)
	}
}

// However many events are waiting, the sales find a free connection to the database.
func TestDatabaseIsLeftToTheSales(t *testing.T) {
	r := newRig(t)
	cfg := r.pool.Config()
	cfg.MaxConns = 20
	pool := r.connect(cfg)
	r.d.Pool = pool
	var most atomic.Int32
	box := &inbox{answer: func(string) int { most.Store(max(most.Load(), pool.Stat().AcquiredConns())); return 200 }}
	for range 8 {
		r.endpoint(partnerA, box.ServeHTTP)
	}
	r.exec(`INSERT INTO webhook_deliveries (endpoint_id, message_id, type, body) SELECT e.id, 'msg_' || n, 'a.happened', '{}' FROM webhook_endpoints e, generate_series(1, 100) n`)
	r.once(800)
	if n := most.Load(); n < 1 || n > 2 {
		t.Fatalf("%d connections were in use at the same time", n)
	}
}

func TestRetriesFollowTheSchedule(t *testing.T) {
	r := newRig(t)
	r.endpoint(partnerA, (&inbox{answer: func(string) int { return 500 }}).ServeHTTP)
	r.events(partnerA, "a.happened", 1)
	for i, want := range []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour, 3 * time.Hour, 3 * time.Hour} {
		r.once(0)
		if r.count("w.attempts = $1 AND w.next_at BETWEEN now() + make_interval(secs => $2 - 3) AND now() + make_interval(secs => $2)", i+1, want.Seconds()) != 1 {
			t.Fatalf("after failure %d the next try is not in %s", i+1, want)
		}
		r.exec(`UPDATE webhook_deliveries SET next_at = now()`)
	}
	// It is given up after three days, counted from the replay if there was one.
	r.exec(`UPDATE webhook_deliveries SET created_at = now() - interval '73 hours', replayed_at = now() - interval '71 hours'`)
	r.once(0)
	if r.count("w.abandoned_at IS NOT NULL") != 0 {
		t.Fatal("given up 71 hours after its replay")
	}
	r.exec(`UPDATE webhook_deliveries SET next_at = now(), replayed_at = NULL`)
	r.once(0)
	if r.count("w.abandoned_at IS NOT NULL AND w.attempts = 8") != 1 {
		t.Fatal("not given up after 73 hours, or tried once more")
	}
	for n, want := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 6: 32 * time.Second, 7: time.Minute, 5000: time.Minute} {
		if got := pause(n); got != want {
			t.Errorf("the rest after %d failures is %s, not %s", n, got, want)
		}
	}
}

// Nothing is begun so late that its answer could come after the lease, when another replica sends it too.
func TestNothingOutlivesItsLease(t *testing.T) {
	r := newRig(t)
	r.d.begin = 300 * time.Millisecond
	var shortest atomic.Int64
	shortest.Store(int64(time.Hour))
	box := &inbox{answer: func(id string) int {
		var left float64
		if err := r.pool.QueryRow(context.Background(), `SELECT extract(epoch FROM next_at - now())::float8 FROM webhook_deliveries WHERE message_id = $1`, id).Scan(&left); err != nil {
			t.Error(err)
		}
		shortest.Store(min(shortest.Load(), int64(left*float64(time.Second))))
		time.Sleep(100 * time.Millisecond)
		return 200
	}}
	r.endpoint(partnerA, box.ServeHTTP)
	want := r.events(partnerA, "a.happened", 10)
	r.once(10)
	if got := box.list(); !slices.Equal(got, want) {
		t.Fatalf("%q in place of %q", got, want)
	}
	if left := time.Duration(shortest.Load()); left < lease-450*time.Millisecond {
		t.Fatalf("an event was begun with %s of its lease left, %s after it was taken", left, lease-left)
	}
	if begin+timeout >= lease {
		t.Fatalf("begun after %s, an answer that takes %s comes after the lease of %s", begin, timeout, lease)
	}
}

// Two replicas send each event once.
func TestReplicasShareTheWork(t *testing.T) {
	r := newRig(t)
	box := &inbox{answer: func(string) int { time.Sleep(time.Millisecond); return 200 }}
	r.endpoint(partnerA, box.ServeHTTP)
	r.exec(`INSERT INTO webhook_deliveries (endpoint_id, message_id, type, body) SELECT e.id, 'msg_' || n, 'a.happened', '{}' FROM webhook_endpoints e, generate_series(1, 300) n`)
	other := r.sender()
	var sent atomic.Int64
	var wg sync.WaitGroup
	for _, d := range []*Dispatcher{r.d, other} {
		wg.Go(func() {
			n, err := d.Once(context.Background())
			if err != nil {
				t.Error(err)
			}
			sent.Add(int64(n))
		})
	}
	wg.Wait()
	got := box.list()
	slices.Sort(got)
	if n := len(slices.Compact(got)); sent.Load() != 300 || n != 300 || len(box.list()) != 300 {
		t.Fatalf("%d sent, %d requests, %d events", sent.Load(), len(box.list()), n)
	}
}

func TestEndWhileSending(t *testing.T) {
	r := newRig(t)
	gate, arrived := make(chan struct{}), make(chan struct{}, 10)
	box := &inbox{answer: func(string) int { arrived <- struct{}{}; <-gate; return 200 }}
	r.endpoint(partnerA, box.ServeHTTP)
	release := r.release(gate)
	r.events(partnerA, "a.happened", 3)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.d.Run(ctx, 10*time.Millisecond) }()
	<-arrived
	cancel()
	select {
	case <-done:
		t.Fatal("the sender ended with an event on its way")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	<-done
	if delivered, untouched := r.count("w.delivered_at IS NOT NULL"), r.count("w.delivered_at IS NULL AND w.attempts = 0 AND w.next_at <= now()"); delivered != 1 || untouched != 2 || len(box.list()) != 1 {
		t.Fatalf("%d written down as delivered, %d left for the next process, %d requests", delivered, untouched, len(box.list()))
	}
}

func TestLanesAreLimited(t *testing.T) {
	r := newRig(t)
	r.d.most = 2
	gate := make(chan struct{})
	box := &inbox{answer: func(string) int { <-gate; return 200 }}
	for range 5 {
		r.endpoint(partnerA, box.ServeHTTP)
	}
	release := r.release(gate)
	r.events(partnerA, "a.happened", 1)
	r.run()
	r.until("two lanes", func() bool { return len(box.list()) == 2 })
	time.Sleep(50 * time.Millisecond)
	if n := len(box.list()); n != 2 {
		t.Fatalf("%d endpoints at the same time", n)
	}
	release()
	r.until("the others", func() bool { return r.count("w.delivered_at IS NULL") == 0 })
}

type opener struct{}

func (opener) OpenSecret(_ context.Context, sealed, aad string) (string, error) {
	if key, ok := strings.CutPrefix(sealed, "sealed.v1."+aad+"."); ok {
		return key, nil
	}
	return "", fmt.Errorf("sealed for somebody else")
}

func TestSignatures(t *testing.T) {
	r := newRig(t)
	r.d.Secrets = opener{}
	type request struct{ id, ts, signatures, body string }
	var last request
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, q *http.Request) {
		b, _ := io.ReadAll(q.Body)
		last = request{q.Header.Get("webhook-id"), q.Header.Get("webhook-timestamp"), q.Header.Get("webhook-signature"), string(b)}
	}))
	t.Cleanup(srv.Close)
	for _, scheme := range []string{HMAC, Ed25519} {
		id := ids.New("we")
		key, public, err := NewKey(scheme)
		if err != nil {
			t.Fatal(err)
		}
		old, oldPublic, _ := NewKey(scheme)
		check := func(key, public, endpoint string) bool {
			if scheme == HMAC {
				return Verify(key, last.id, last.ts, last.signatures, []byte(last.body), time.Minute, time.Now()) == nil
			}
			pub, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(public, "whpk_"))
			hash := sha256.Sum256([]byte(endpoint + "." + last.id + "." + last.ts + "." + last.body))
			for _, s := range strings.Fields(last.signatures) {
				raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(s, "v2a,"))
				if err == nil && strings.HasPrefix(s, "v2a,") && ed25519.Verify(pub, hash[:], raw) {
					return true
				}
			}
			return false
		}
		r.exec(`INSERT INTO webhook_endpoints (id, tenant_id, url, secret, previous_secret, previous_until, public_key, events) VALUES ($1, $2, $3, $4, $5, now() + interval '1 hour', NULLIF($6, ''), '{*}')`,
			id, partnerA, srv.URL, "sealed.v1."+id+"."+key, "sealed.v1."+id+"."+old, public)
		r.events(partnerA, "a.happened", 1)
		r.once(1)
		if !check(key, public, id) || !check(old, oldPublic, id) || len(strings.Fields(last.signatures)) != 2 {
			t.Fatalf("%s, during a rotation: %q", scheme, last.signatures)
		}
		if scheme == Ed25519 && check(key, public, "we_another") {
			t.Fatal("the signature does not name the endpoint")
		}
		r.exec(`UPDATE webhook_endpoints SET previous_until = now()`)
		r.events(partnerA, "a.happened", 1)
		r.once(1)
		if !check(key, public, id) || check(old, oldPublic, id) || len(strings.Fields(last.signatures)) != 1 {
			t.Fatalf("%s, after the rotation: %q", scheme, last.signatures)
		}
		r.exec(`UPDATE webhook_endpoints SET disabled_at = now()`)
	}
	if _, _, err := NewKey("v1a"); err == nil {
		t.Fatal("v1a is no scheme")
	}
	if _, err := signature("whsk_AAAA", "we_1", "msg_1", 1, nil); err == nil {
		t.Fatal("signed with a key that is none")
	}
}

// A key that does not open is like a server that does not answer: nothing is lost, and nobody else waits.
func TestKeyThatDoesNotOpen(t *testing.T) {
	r := newRig(t)
	box := &inbox{}
	shut := r.endpoint(partnerA, box.ServeHTTP)
	r.events(partnerA, "a.happened", 3)
	good := &inbox{}
	r.endpoint(partnerB, good.ServeHTTP)
	r.events(partnerB, "b.happened", 2)
	r.exec(`UPDATE webhook_endpoints SET secret = 'sealed.v1.x' WHERE id = $1`, shut)
	r.once(2) // no opener at all
	r.d.Secrets = opener{}
	r.once(0) // one that does not open it
	if len(box.list()) != 0 || len(good.list()) != 2 || r.count("w.endpoint_id = $1 AND w.attempts = 0", shut) != 1 {
		t.Fatalf("%d and %d requests, %d events untouched", len(box.list()), len(good.list()), r.count("w.endpoint_id = $1 AND w.attempts = 0", shut))
	}
}

func TestReplay(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	box := &inbox{}
	old := r.endpoint(partnerA, box.ServeHTTP)
	r.endpoint(partnerA, box.ServeHTTP, "sale.paid") // gets a copy of some
	r.endpoint(partnerB, box.ServeHTTP)
	paid := r.events(partnerA, "sale.paid", 2)
	other := r.events(partnerA, "payout.paid", 2)
	r.events(partnerB, "sale.paid", 1)
	r.once(7)
	r.exec(`UPDATE webhook_endpoints SET disabled_at = now() WHERE id = $1`, old)

	got := &inbox{}
	replay := func(partner, endpoint string, since, until time.Time, want int64) {
		t.Helper()
		if n, err := Replay(ctx, r.pool, partner, endpoint, since, until); err != nil || n != want {
			t.Fatalf("%d events to send, not %d: %v", n, want, err)
		}
	}
	hourAgo, soon := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	heir := r.endpoint(partnerA, got.ServeHTTP) // takes the place of the old one
	replay(partnerA, heir, hourAgo, soon, 4)
	r.once(4)
	if want := slices.Concat(paid, other); !slices.Equal(got.list(), want) {
		t.Fatalf("the new endpoint got %q, not %q", got.list(), want)
	}
	replay(partnerA, heir, hourAgo, soon, 4) // again, with the same IDs
	r.once(4)
	if n := r.count("w.endpoint_id = $1", heir); n != 4 || len(got.list()) != 8 {
		t.Fatalf("%d deliveries, %d requests", n, len(got.list()))
	}
	few := r.endpoint(partnerA, got.ServeHTTP, "payout.paid")
	replay(partnerA, few, hourAgo, soon, 2)
	r.once(2)
	if !slices.Equal(got.list()[8:], other) {
		t.Fatalf("an endpoint that takes payout.paid got %q, not %q", got.list()[8:], other)
	}
	replay(partnerB, heir, hourAgo, soon, 0) // not that partner's endpoint
	replay(partnerA, heir, hourAgo, hourAgo.Add(time.Minute), 0)
}

func TestPurge(t *testing.T) {
	r := newRig(t)
	r.endpoint(partnerA, (&inbox{}).ServeHTTP)
	r.events(partnerA, "a.happened", 4)
	r.exec(`UPDATE webhook_deliveries w SET created_at = now() - x.age, delivered_at = x.delivered, abandoned_at = x.abandoned FROM
		(VALUES (1, interval '29 days', now(), NULL), (2, interval '31 days', now(), NULL), (3, interval '31 days', NULL, now()), (4, interval '31 days', NULL::timestamptz, NULL::timestamptz)) x (n, age, delivered, abandoned)
		WHERE w.id = (SELECT min(id) FROM webhook_deliveries) + x.n - 1`)
	if n, err := Purge(t.Context(), r.pool, time.Now()); err != nil || n != 2 {
		t.Fatalf("%d deleted, not the 2 that have ended and can be replayed no more: %v", n, err)
	}
	if young, waiting := r.count("w.created_at > now() - interval '30 days'"), r.count("w.delivered_at IS NULL"); young != 1 || waiting != 1 {
		t.Fatalf("left: %d young, %d waiting", young, waiting)
	}
}

// What an event waited for apart from the platform, its partner's server, is not the platform's delay.
func TestMeasuredTime(t *testing.T) {
	r := &rig{T: t, pool: testpg.Pool(t)} // not beside the others: they measure too
	r.d = r.sender()
	read := func(attempt string) (n int, sum float64) {
		var b bytes.Buffer
		metrics.Default.Write(t.Context(), &b)
		for line := range strings.Lines(b.String()) {
			_, _ = fmt.Sscanf(line, "goonerspay_webhook_delivery_seconds_count{attempt="+fmt.Sprintf("%q", attempt)+"} %d", &n)
			_, _ = fmt.Sscanf(line, "goonerspay_webhook_delivery_seconds_sum{attempt="+fmt.Sprintf("%q", attempt)+"} %g", &sum)
		}
		return n, sum
	}
	measure := func(what string, first, later int, firstSum, laterSum float64) {
		t.Helper()
		n1, s1 := read("first")
		n2, s2 := read("later")
		r.once(first + later)
		m1, z1 := read("first")
		m2, z2 := read("later")
		if m1-n1 != first || m2-n2 != later || z1-s1 < firstSum || z1-s1 > firstSum+0.8 || z2-s2 < laterSum || z2-s2 > laterSum+0.8 {
			t.Errorf("%s: %d first attempts took %.2f s, %d later ones %.2f s; not %d, %.2f, %d and %.2f", what, m1-n1, z1-s1, m2-n2, z2-s2, first, firstSum, later, laterSum)
		}
	}
	status := 200
	r.endpoint(partnerA, (&inbox{answer: func(string) int { time.Sleep(100 * time.Millisecond); return status }}).ServeHTTP)
	r.events(partnerA, "a.happened", 10)
	measure("a slow server", 10, 0, 1, 0) // 5.5 with what each waited for the ones before it
	r.events(partnerA, "a.happened", 1)
	r.exec(`UPDATE webhook_deliveries SET created_at = now() - interval '7 seconds' WHERE delivered_at IS NULL`)
	measure("a sender that is late", 1, 0, 7.1, 0)
	r.events(partnerA, "a.happened", 2)
	status = 503
	r.once(0)
	status = 200
	r.exec(`UPDATE webhook_deliveries SET created_at = now() - interval '9 seconds', next_at = now() WHERE delivered_at IS NULL`)
	measure("a server that was away", 0, 2, 0, 18.2)
}
