package webhooks

import (
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/netguard"
	"github.com/monolito123/Gooners/payments/platform/internal/trace"
	"github.com/monolito123/Gooners/payments/platform/internal/vault"
)

const (
	timeout = 10 * time.Second // for the partner's server to answer
	lease   = time.Minute      // in which nobody else sends what a lane has taken
	begin   = lease - timeout - 5*time.Second
	maxAge  = 72 * time.Hour // after which a delivery that keeps failing is given up

	// An endpoint gets its events one after another. When batchSize of them are waiting it is
	// behind, and gets atOnce at the same time.
	batchSize = 25
	atOnce    = 8

	maxLanes = 256
	// statements is how many of the sender's run at once. The pool's other connections are for the
	// sales, however many webhooks are waiting.
	statements = 2
)

// schedule is the time from each failure of a delivery to its next try.
var schedule = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour, 3 * time.Hour}

// pause is how long an endpoint whose server did not answer n times in a row is left alone.
func pause(n int) time.Duration { return min(time.Second<<min(n-1, 6), time.Minute) }

var mSeconds = metrics.Default.Histogram("goonerspay_webhook_delivery_seconds",
	"Time from an event to the partner's server having it, not counting the endpoint's other events that went before it. attempt is first, or later when that server had refused it or was not answering.",
	[]float64{0.5, 1, 2, 5, 10, 30, 60, 300, 1800, 10800}, "attempt")

// Dispatcher sends due deliveries. Each endpoint has a lane of its own, so one whose server is slow
// or away holds up nobody else's events.
type Dispatcher struct {
	Pool *pgxpool.Pool
	// Client overrides the HTTP client. By default deliveries use a netguard client: public
	// addresses only (unless Policy allows private ones), no redirects.
	Client *http.Client
	Policy netguard.Policy
	// Secrets opens signing secrets stored sealed (vault.SealSecret). Secrets stored before
	// sealing was introduced are used as they are.
	Secrets SecretOpener
	Logger  *slog.Logger

	begin time.Duration // begin and maxLanes, unless a test sets its own
	most  int

	once sync.Once
	gate chan struct{}
	sent atomic.Int64
	open sync.WaitGroup // the lanes

	mu    sync.Mutex
	lanes map[string]*lane // by endpoint: the open ones, and those of servers that did not answer
}

type lane struct {
	open     bool
	failures int       // times in a row that the server did not answer
	rests    time.Time // until then the endpoint is left alone
}

// SecretOpener decrypts a sealed signing secret; aad is the endpoint ID.
type SecretOpener interface {
	OpenSecret(ctx context.Context, sealed, aad string) (string, error)
}

func (d *Dispatcher) log() *slog.Logger { return cmp.Or(d.Logger, slog.Default()) }

func (d *Dispatcher) prepare() {
	d.once.Do(func() {
		if d.Client == nil { // one for all, so that a delivery finds the last one's connection still open
			d.Client = d.Policy.Client(timeout)
		}
		d.gate = make(chan struct{}, statements)
		d.lanes = map[string]*lane{}
	})
}

// Run delivers until ctx ends. It returns once the deliveries on their way have been answered and
// written down.
func (d *Dispatcher) Run(ctx context.Context, every time.Duration) {
	d.prepare()
	defer d.open.Wait()
	t := time.NewTicker(every)
	defer t.Stop()
	var swept time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		var err error
		if time.Since(swept) > time.Minute {
			if err = d.giveUp(ctx); err == nil {
				swept = time.Now()
			}
		}
		if err = errors.Join(err, d.pass(ctx, false)); err != nil && ctx.Err() == nil {
			d.log().Error("webhook dispatch", "err", err)
		}
	}
}

// Once sends what is due now, whether or not its endpoint's server answered the last time, and
// returns the number of successful deliveries.
func (d *Dispatcher) Once(ctx context.Context) (int, error) {
	d.prepare()
	before := d.sent.Load()
	err := errors.Join(d.giveUp(ctx), d.pass(ctx, true))
	d.open.Wait()
	return int(d.sent.Load() - before), err
}

func (d *Dispatcher) exec(ctx context.Context, sql string, args ...any) error {
	d.gate <- struct{}{}
	defer func() { <-d.gate }()
	_, err := d.Pool.Exec(ctx, sql, args...)
	return err
}

func query[T any](ctx context.Context, d *Dispatcher, row pgx.RowToFunc[T], sql string, args ...any) ([]T, error) {
	d.gate <- struct{}{}
	defer func() { <-d.gate }()
	rows, err := d.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, row)
}

// giveUp abandons the deliveries that kept failing for maxAge: the partner replays them.
func (d *Dispatcher) giveUp(ctx context.Context) error {
	return d.exec(ctx, `UPDATE webhook_deliveries SET abandoned_at = now()
		WHERE delivered_at IS NULL AND abandoned_at IS NULL AND COALESCE(replayed_at, created_at) < now() - make_interval(secs => $1)`, maxAge.Seconds())
}

// pass opens a lane for each endpoint that has something due, those that have waited longest first.
// One whose server did not answer rests for a while, unless all is set.
func (d *Dispatcher) pass(ctx context.Context, all bool) error {
	skip, free := []string{}, cmp.Or(d.most, maxLanes)
	d.mu.Lock()
	for endpoint, l := range d.lanes {
		if l.open {
			free--
		}
		if l.open || !all && time.Now().Before(l.rests) {
			skip = append(skip, endpoint)
		}
	}
	d.mu.Unlock()
	if free <= 0 {
		return nil
	}
	due, err := query(ctx, d, pgx.RowTo[string], `SELECT e.id FROM webhook_endpoints e CROSS JOIN LATERAL (SELECT next_at FROM webhook_deliveries
			WHERE endpoint_id = e.id AND delivered_at IS NULL AND abandoned_at IS NULL AND next_at <= now() ORDER BY next_at LIMIT 1) w
		WHERE e.disabled_at IS NULL AND e.id <> ALL($1) ORDER BY w.next_at LIMIT $2`, skip, free)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, endpoint := range due {
		l := d.lanes[endpoint]
		if l == nil {
			l = &lane{}
			d.lanes[endpoint] = l
		}
		l.open = true
		d.open.Go(func() { d.serve(ctx, endpoint, l) })
	}
	return nil
}

// An outcome is what is known of a partner's server after sending to it.
type outcome int

const (
	unknown  outcome = iota // nothing was sent
	answered                // it answers, whatever it says
	away                    // it does not
)

// serve is a lane: it sends an endpoint what is due until nothing is left, or until its server does
// not answer. What is left then waits, and has not used up a try.
func (d *Dispatcher) serve(ctx context.Context, endpoint string, l *lane) {
	began, last := time.Now(), unknown
	for ctx.Err() == nil && last != away {
		b, err := d.take(ctx, endpoint)
		if err != nil && ctx.Err() == nil {
			d.log().Error("take webhooks to send", "endpoint", endpoint, "err", err)
		}
		if err != nil || len(b.deliveries) == 0 {
			break
		}
		b.began, b.wasAway = began, l.failures > 0
		last = cmp.Or(d.send(ctx, b), last)
	}
	if last == answered && l.failures > 1 {
		// It is back. What it missed may be due in hours only.
		if err := d.exec(ctx, `UPDATE webhook_deliveries SET next_at = now()
			WHERE endpoint_id = $1 AND delivered_at IS NULL AND abandoned_at IS NULL AND next_at > now() + make_interval(secs => $2)`, endpoint, lease.Seconds()); err != nil && ctx.Err() == nil {
			d.log().Error("send what an endpoint missed", "endpoint", endpoint, "err", err)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	l.open = false
	switch last {
	case answered:
		delete(d.lanes, endpoint)
	case away:
		l.failures++
		l.rests = time.Now().Add(pause(l.failures))
	}
}

type batch struct {
	endpoint, url string
	keys          []string // the old one too, during a rotation's overlap
	unsigned      error    // why they do not open
	began         time.Time
	wasAway       bool // the server did not answer before this lane was opened
	until         time.Time
	deliveries    []delivery
}

type delivery struct {
	id                 int64
	message, typ, body string
	attempts           int
	queued, due        time.Time
	trace              string // of the request that queued it
}

// take leases an endpoint's next deliveries. None is begun after until: its answer could come when
// the lease is over, and somebody else has sent it again.
func (d *Dispatcher) take(ctx context.Context, endpoint string) (*batch, error) {
	b := &batch{endpoint: endpoint, until: time.Now().Add(cmp.Or(d.begin, begin))}
	var err error
	if b.deliveries, err = query(ctx, d, func(r pgx.CollectableRow) (delivery, error) {
		var x delivery
		err := r.Scan(&x.id, &x.message, &x.typ, &x.body, &x.attempts, &x.queued, &x.due, &x.trace)
		return x, err
	}, `WITH due AS (SELECT id, next_at FROM webhook_deliveries
				WHERE endpoint_id = $1 AND delivered_at IS NULL AND abandoned_at IS NULL AND next_at <= now() ORDER BY next_at, id LIMIT $2 FOR UPDATE SKIP LOCKED),
			taken AS (UPDATE webhook_deliveries w SET next_at = now() + make_interval(secs => $3) FROM due WHERE w.id = due.id
				RETURNING w.id, w.message_id, w.type, w.body, w.attempts, COALESCE(w.replayed_at, w.created_at) AS queued, due.next_at AS due, COALESCE(w.traceparent, '') AS trace)
		SELECT id, message_id, type, body, attempts, queued, due, trace FROM taken ORDER BY due, id`, endpoint, batchSize, lease.Seconds()); err != nil || len(b.deliveries) == 0 {
		return b, err
	}
	stored, err := query(ctx, d, pgx.RowTo[[]string], `SELECT ARRAY[url, secret, CASE WHEN previous_until > now() THEN COALESCE(previous_secret, '') ELSE '' END] FROM webhook_endpoints WHERE id = $1`, endpoint)
	if err != nil {
		return b, err // what was taken is due again when the lease is over
	}
	b.url = stored[0][0]
	for _, s := range stored[0][1:] {
		if s == "" {
			continue
		}
		if vault.IsSealed(s) {
			if d.Secrets == nil {
				b.unsigned = errors.New("a sealed secret, and no SecretOpener is configured")
				break
			}
			if s, b.unsigned = d.Secrets.OpenSecret(ctx, s, endpoint); b.unsigned != nil {
				break
			}
		}
		b.keys = append(b.keys, s)
	}
	return b, nil
}

// send sends a batch. What it does not begin is due again.
func (d *Dispatcher) send(ctx context.Context, b *batch) outcome {
	begun := context.WithoutCancel(ctx) // what was begun is finished, and written down
	queue := make(chan delivery, len(b.deliveries))
	for _, x := range b.deliveries {
		queue <- x
	}
	close(queue)
	var some, none atomic.Bool // answers
	work := func(most int) {
		for ; most > 0 && !none.Load() && ctx.Err() == nil && time.Now().Before(b.until); most-- {
			x, more := <-queue
			if !more {
				return
			}
			if d.deliver(begun, b, x) {
				some.Store(true)
			} else {
				none.Store(true)
			}
		}
	}
	work(1) // alone: a server that is away costs one try, not several
	workers := 1
	if len(b.deliveries) == batchSize {
		workers = atOnce
	}
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() { work(batchSize) })
	}
	wg.Wait()
	var left []int64
	var due []time.Time
	for x := range queue {
		left, due = append(left, x.id), append(due, x.due)
	}
	if len(left) > 0 {
		if err := d.exec(begun, `UPDATE webhook_deliveries w SET next_at = x.due FROM unnest($1::bigint[], $2::timestamptz[]) AS x (id, due) WHERE w.id = x.id`, left, due); err != nil {
			d.log().Error("give webhooks back", "endpoint", b.endpoint, "err", err) // they are due when the lease is over
		}
	}
	switch {
	case none.Load():
		return away
	case some.Load():
		return answered
	}
	return unknown
}

// deliver sends one delivery and writes down what became of it. It reports whether the partner's
// server answers. One that says that it has too much to do, or whose proxy says that it is not
// there, does not.
func (d *Dispatcher) deliver(ctx context.Context, b *batch, x delivery) bool {
	start := time.Now()
	status, err := d.post(ctx, b, x)
	failed, about := "", []any{"goonerspay.webhook", x.message, "goonerspay.attempt", x.attempts + 1}
	if err != nil {
		failed = trace.Why(err)
	} else {
		about = append(about, "http.response.status_code", status)
		if status < 200 || status > 299 {
			failed = "the partner's server did not take it"
		}
	}
	trace.Queued(x.trace, "webhook "+x.typ, trace.Client, x.queued, start, failed, about...)
	if failed == "" {
		d.sent.Add(1)
		attempt := "first"
		if x.attempts > 0 || b.wasAway {
			attempt = "later"
		}
		mSeconds.Observe((max(b.began.Sub(x.queued), 0) + time.Since(start)).Seconds(), attempt)
		d.record(ctx, x, `UPDATE webhook_deliveries SET delivered_at = now(), attempts = attempts + 1, last_status = $2 WHERE id = $1`, status)
		return true
	}
	d.log().Warn("webhook delivery failed", "endpoint", b.endpoint, "url", b.url, "type", x.typ, "status", status, "err", err)
	d.record(ctx, x, `UPDATE webhook_deliveries SET attempts = attempts + 1, last_status = $2, next_at = now() + make_interval(secs => $3) WHERE id = $1`,
		status, schedule[min(x.attempts, len(schedule)-1)].Seconds())
	switch status {
	case 0, http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return false
	}
	return true
}

func (d *Dispatcher) record(ctx context.Context, x delivery, sql string, args ...any) {
	if err := d.exec(ctx, sql, append([]any{x.id}, args...)...); err != nil {
		d.log().Error("write down a webhook's delivery", "webhook", x.message, "err", err) // it goes again when the lease is over
	}
}

// post signs a delivery, sends it and returns the status of the answer.
func (d *Dispatcher) post(ctx context.Context, b *batch, x delivery) (int, error) {
	if b.unsigned != nil {
		return 0, b.unsigned
	}
	ts := time.Now().Unix()
	// During a rotation's overlap the delivery carries both signatures (space-separated, as Standard
	// Webhooks allows): a receiver with either key accepts it.
	var sigs []string
	for _, key := range b.keys {
		s, err := signature(key, b.endpoint, x.message, ts, []byte(x.body))
		if err != nil {
			return 0, err
		}
		sigs = append(sigs, s)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, strings.NewReader(x.body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", x.message)
	req.Header.Set("webhook-timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("webhook-signature", strings.Join(sigs, " "))
	resp, err := d.Client.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10)) // read to its end, the connection serves the next one
	resp.Body.Close()
	return resp.StatusCode, nil
}
