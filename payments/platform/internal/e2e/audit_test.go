package e2e

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/transparency"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// auditCheck verifies the audit trail and expects this many published heads, and one problem that
// says this, or none.
func (st *stack) auditCheck(anchors int, problem string) *payments.AuditCheck {
	st.t.Helper()
	c, err := st.svc.VerifyAuditChain(st.t.Context())
	if err != nil {
		st.t.Fatal(err)
	}
	if c.Anchors != anchors || problem == "" && !c.OK() || problem != "" && (len(c.Problems) != 1 || !strings.Contains(c.Problems[0], problem)) {
		st.t.Fatalf("want %d heads and problem %q: %+v", anchors, problem, c)
	}
	return c
}

// rechain recomputes every hash of the trail, as somebody would who hides a change to it.
func (st *stack) rechain() {
	st.t.Helper()
	st.exec(`DO $$
		DECLARE r RECORD; prev TEXT := repeat('0', 64);
		BEGIN
			FOR r IN SELECT seq FROM ops_audit ORDER BY seq LOOP
				UPDATE ops_audit SET prev_hash = prev WHERE seq = r.seq;
				UPDATE ops_audit SET hash = ops_audit_digest(salt, prev_hash, seq, tenant_id, actor, action, target, detail, at) WHERE seq = r.seq RETURNING hash INTO prev;
			END LOOP;
		END $$`)
}

// The audit trail is a hash chain whose head is signed and published every hour, and with each day's
// root (runbook §6): an edit inside the database breaks the chain, and a chain rewritten to hide it
// lacks what was published, on relays that whoever has the database cannot change.
func TestAuditTrailIsTamperEvident(t *testing.T) {
	mirror := newRelay(t)
	st := newStack(t, func(c *payments.Config) { c.RootMirrors = []string{mirror.url} })
	ctx := t.Context()
	_, m := st.call("POST", "/v1/merchants", map[string]any{
		"legal": map[string]any{"document": map[string]any{"type": "cnpj", "number": cnpj("456456450001")}, "legal_name": "Loja Auditada Ltda", "trade_name": "Loja Auditada", "mcc": "5812", "city": "Natal"},
		"plan":  map[string]any{"CreditBps": 319, "DebitBps": 137, "InstallmentBps": 499, "PixBps": 0, "Tier": "A", "Instant": true},
	}, 201)
	merchant := m["id"].(string)
	act := func(status, reason string) {
		t.Helper()
		if _, err := st.svc.SetMerchantStatus(ctx, tenant, merchant, status, reason, "ana@goonerspay.example"); err != nil {
			t.Fatal(err)
		}
	}
	act(payments.MerchantRestricted, "chargeback ratio")
	act(payments.MerchantActive, "reviewed | não é o caso")
	var endpoint string
	_ = st.pool.QueryRow(ctx, `SELECT id FROM webhook_endpoints WHERE tenant_id = $1 LIMIT 1`, tenant).Scan(&endpoint)
	st.call("POST", "/v1/webhook-endpoints/"+endpoint+"/rotate-secret", nil, 200)
	c := st.auditCheck(0, "")
	if c.Rows < 3 {
		t.Fatalf("a fresh trail: %+v", c)
	}

	// The application cannot change or remove a row.
	if _, err := st.pool.Exec(ctx, `UPDATE ops_audit SET actor = 'someone else' WHERE seq = 1`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("an update went through: %v", err)
	}
	if _, err := st.pool.Exec(ctx, `DELETE FROM ops_audit WHERE seq = 2`); err == nil {
		t.Fatal("a delete went through")
	}
	st.exec(`ALTER TABLE ops_audit DISABLE TRIGGER ops_audit_append_only`) // from here on, somebody has the database

	// Nothing of the running hour is published. Once it is over, the head goes to the platform's
	// relays and to the mirrors, with neither the rows nor how many there are.
	head := func(now time.Time) *nostr.Event {
		t.Helper()
		ev, err := st.svc.PublishAuditHead(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		st.sendNostr()
		return ev
	}
	hour := time.Now().Truncate(time.Hour)
	st.exec(`UPDATE ops_audit SET at = $1::timestamptz + seq * interval '1 second'`, hour)
	st.rechain()
	if ev := head(hour.Add(59 * time.Minute)); ev != nil {
		t.Fatalf("published while the hour ran: %+v", ev)
	}
	first := head(hour.Add(time.Hour))
	if ev := head(hour.Add(time.Hour)); ev != nil {
		t.Fatalf("published twice: %+v", ev)
	}
	c = st.auditCheck(1, "")
	if want := `{"head":"` + c.Head + `","log":"goonerspay-audit-v1","prev":null,"v":1}`; first.Content != want || first.Kind != 7716 || first.PubKey != st.transparencyKey.PubHex {
		t.Fatalf("the head %+v, want %s", first, want)
	}
	if exp, _ := strconv.ParseInt(first.Tag("expiration")[1], 10, 64); time.Until(time.Unix(exp, 0)).Round(24*time.Hour) != 31*24*time.Hour {
		t.Fatalf("relays keep it until %v", time.Unix(exp, 0))
	}
	for _, url := range []string{st.relayURL, mirror.url} {
		if evs := read(t, url, nil, map[string]any{"kinds": []int{7716}}); len(evs) != 1 || evs[0].ID != first.ID {
			t.Fatalf("%s holds %d heads", url, len(evs))
		}
	}
	if len(c.Relays) != 2 || c.Relays[0].Heads != 1 || c.Relays[1].Heads != 1 {
		t.Fatalf("read from relays: %+v", c.Relays)
	}

	// The next head names the one before. The day's root publishes the trail's head too.
	unpublished := func() string { return st.metric("goonerspay_audit_unpublished_seconds") }
	if m := unpublished(); m != "goonerspay_audit_unpublished_seconds 0" {
		t.Fatalf("all is published, and yet %s", m)
	}
	act(payments.MerchantRestricted, "again")
	act(payments.MerchantActive, "reviewed again")
	st.exec(`UPDATE ops_audit SET at = at - interval '90 minutes' WHERE seq > $1`, c.Rows)
	st.rechain()
	if m := unpublished(); !strings.HasPrefix(m, "goonerspay_audit_unpublished_seconds 54") {
		t.Fatalf("90 minutes without a head: %s", m)
	}
	later := time.Now().Add(2 * time.Hour)
	second := head(later)
	if e := second.Tag("e"); e[1] != first.ID || e[3] != "prev" || !strings.Contains(second.Content, `"prev":"`+first.ID+`"`) {
		t.Fatalf("the next head: %+v", second)
	}
	root, err := st.svc.CloseDay(ctx, time.Now().AddDate(0, 0, -1))
	if err != nil {
		t.Fatal(err)
	}
	st.sendNostr()
	if got := transparency.AuditHeadIn(root.Event); got != transparency.AuditHeadIn(second) {
		t.Fatalf("the root publishes %s", got)
	}
	st.auditCheck(3, "")

	// An edited row breaks the chain.
	st.exec(`CREATE TABLE saved AS SELECT * FROM ops_audit`)
	restore := func() {
		t.Helper()
		st.exec(`TRUNCATE ops_audit`)
		st.exec(`ALTER TABLE ops_audit DISABLE TRIGGER ops_audit_chain`)
		st.exec(`INSERT INTO ops_audit SELECT * FROM saved`)
		st.exec(`ALTER TABLE ops_audit ENABLE TRIGGER ops_audit_chain`)
	}
	st.exec(`UPDATE ops_audit SET detail = '{"reason": "nothing to see"}' WHERE seq = 1`)
	st.auditCheck(3, "row 1 was changed")
	// Even when the database's own digest function lies about it.
	st.exec(`ALTER FUNCTION ops_audit_digest RENAME TO honest_digest`)
	st.exec(`CREATE FUNCTION ops_audit_digest(salt TEXT, prev TEXT, s BIGINT, tenant UUID, actor TEXT, action TEXT, target TEXT, detail JSONB, at TIMESTAMPTZ) RETURNS TEXT LANGUAGE sql STABLE
		AS 'SELECT hash FROM ops_audit WHERE seq = s'`)
	st.auditCheck(3, "row 1 was changed")
	st.exec(`DROP FUNCTION ops_audit_digest`)
	st.exec(`ALTER FUNCTION honest_digest RENAME TO ops_audit_digest`)

	// Recomputing every hash after the edit makes the chain consistent again, but it lacks what was
	// published. Taking the published heads out of the database does not help: relays have them.
	st.rechain()
	st.auditCheck(3, "lacks the rows of 3 published heads")
	st.exec(`DELETE FROM audit_heads`)
	st.exec(`DELETE FROM transparency_roots`)
	st.auditCheck(3, "lacks the rows of 3 published heads")
	mirror.down.Store(true)
	if c := st.auditCheck(3, "lacks the rows of 3 published heads"); c.Relays[1].Error == "" || c.Relays[1].Heads != 0 || c.Relays[0].Heads != 3 {
		t.Fatalf("a mirror that does not answer: %+v", c.Relays)
	}
	mirror.down.Store(false)
	restore()

	// A head that somebody else signed is not the platform's.
	thief, _ := nostr.GenerateKeys()
	forged, _ := transparency.AuditHeadEvent(c.Head, "", "", time.Now(), later)
	_ = forged.Sign(thief, nil)
	raw, _ := json.Marshal(forged)
	st.exec(`INSERT INTO nostr_events (id, kind, event) VALUES ($1, 7716, $2)`, forged.ID, raw)
	st.exec(`INSERT INTO audit_heads (seq, head, event_id) VALUES (1, $1, $2)`, c.Head, forged.ID)
	st.auditCheck(3, "the head of row 1 in the database is not one the platform signed")
	st.exec(`DELETE FROM audit_heads`)
	st.auditCheck(3, "")

	// The hourly job notices a trail that does not go on from the last head, and signs nothing.
	last := transparency.AuditHeadIn(second)
	st.exec(`INSERT INTO audit_heads (seq, head, event_id) SELECT seq, hash, $2 FROM ops_audit WHERE hash = $1`, last, second.ID)
	if ev := head(later); ev != nil {
		t.Fatalf("signed again: %+v", ev)
	}
	for what, change := range map[string]func(){
		"cut short":             func() { st.exec(`DELETE FROM ops_audit WHERE seq > 1`) },
		"changed and rechained": func() { st.exec(`UPDATE ops_audit SET actor = 'nobody' WHERE seq = 1`); st.rechain() },
		"a new row changed": func() {
			act(payments.MerchantRestricted, "once more")
			st.exec(`UPDATE ops_audit SET actor = 'nobody' WHERE seq = (SELECT max(seq) FROM ops_audit)`)
		},
	} {
		change()
		if ev, err := st.svc.PublishAuditHead(ctx, later); err == nil || !strings.Contains(err.Error(), "altered") {
			t.Fatalf("%s: %+v %v", what, ev, err)
		}
		restore()
	}

	// A restored backup is older than the last heads. The operator who knows why says so, in the
	// trail; that covers these heads and no other.
	st.exec(`DELETE FROM audit_heads`)
	st.exec(`DELETE FROM ops_audit WHERE seq > (SELECT seq FROM ops_audit WHERE hash = $1)`, transparency.AuditHeadIn(first))
	c = st.auditCheck(3, "lacks the rows of 2 published heads")
	var lost []string
	for _, ev := range c.Missing {
		lost = append(lost, ev.ID)
	}
	if !slices.Contains(lost, second.ID) || !slices.Contains(lost, root.Event.ID) {
		t.Fatalf("missing %v", lost)
	}
	if err := st.svc.AcceptAuditHeads(ctx, []string{first.ID}, "restored", "ana@goonerspay.example"); err == nil {
		t.Fatal("accepted a head that is not missing")
	}
	if err := st.svc.AcceptAuditHeads(ctx, lost[:1], "restored the backup of 14:00", "ana@goonerspay.example"); err != nil {
		t.Fatal(err)
	}
	st.auditCheck(3, "lacks the rows of 1 published heads")
	if err := st.svc.AcceptAuditHeads(ctx, lost[1:], "restored the backup of 14:00", "ana@goonerspay.example"); err != nil {
		t.Fatal(err)
	}
	if c := st.auditCheck(3, ""); c.Accepted != 2 || len(c.Missing) != 0 {
		t.Fatalf("accepted: %+v", c)
	}
}

// Rows from before they had a salt keep the digest they were written with. None may follow one that
// has a salt, and the hourly heads begin after them.
func TestAuditTrailFromBefore(t *testing.T) {
	st := newStack(t)
	ctx := t.Context()
	for _, target := range []string{"a", "b", "c", "d"} {
		if err := st.svc.AuditOperator(ctx, "ana", "test.row", target, map[string]any{"n": 1, "text": "ção | <&>"}); err != nil {
			t.Fatal(err)
		}
	}
	st.exec(`ALTER TABLE ops_audit DISABLE TRIGGER ops_audit_append_only`)
	st.exec(`ALTER TABLE ops_audit DISABLE TRIGGER ops_audit_chain`)
	st.exec(`UPDATE ops_audit SET salt = NULL WHERE seq <= (SELECT seq FROM ops_audit WHERE target = 'b')`)
	st.rechain()
	last := st.auditCheck(0, "").Rows
	st.exec(`CREATE TABLE salted AS SELECT * FROM ops_audit WHERE target IN ('c', 'd')`)

	st.exec(`UPDATE ops_audit SET salt = NULL WHERE target = 'd'`)
	st.rechain()
	st.auditCheck(0, "row "+strconv.FormatInt(last, 10)+" was changed")

	st.exec(`DELETE FROM ops_audit WHERE target IN ('c', 'd')`)
	next := time.Now().Add(time.Hour)
	if ev, err := st.svc.PublishAuditHead(ctx, next); ev != nil || err != nil {
		t.Fatalf("a head over a row that can be guessed: %+v %v", ev, err)
	}
	st.exec(`INSERT INTO ops_audit SELECT * FROM salted`)
	if ev, err := st.svc.PublishAuditHead(ctx, next); ev == nil || err != nil {
		t.Fatalf("the first head: %v", err)
	}
	st.sendNostr()
	st.auditCheck(1, "")
}
