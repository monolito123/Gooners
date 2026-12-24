package e2e

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/payments"
)

// An endpoint whose events are signed with a key that never leaves the platform; one that takes the
// place of another; and how many there can be.
func TestWebhookEndpoints(t *testing.T) {
	st := newStack(t)
	ctx := t.Context()
	merchant, _, till := st.tiered(cnpj("818181810001"), "A")
	st.sale(merchant, till, 10_00) // before the new endpoint exists
	first, err := st.dispatch.Once(ctx)
	if err != nil || first == 0 {
		t.Fatalf("%d events, %v", first, err)
	}
	want := map[string]bool{}
	for range first {
		want[(<-st.hooks).id] = true
	}

	var url string
	if err := st.pool.QueryRow(ctx, `SELECT url FROM webhook_endpoints WHERE tenant_id = $1`, tenant).Scan(&url); err != nil {
		t.Fatal(err)
	}
	st.call("POST", "/v1/webhook-endpoints", map[string]any{"url": url, "events": []string{"*"}, "signature_scheme": "v1a"}, 422)
	_, ep := st.call("POST", "/v1/webhook-endpoints", map[string]any{"url": url, "events": []string{"*"}, "signature_scheme": "v2a"}, 201)
	id, public := ep["id"].(string), ep["public_key"].(string)
	if ep["secret"] != nil || ep["signature_scheme"] != "v2a" || !strings.HasPrefix(public, "whpk_") {
		t.Fatalf("created: %v", ep)
	}
	if _, got := st.call("GET", "/v1/webhook-endpoints/"+id, nil, 200); got["public_key"] != public || got["signature_scheme"] != "v2a" || got["secret"] != nil {
		t.Fatalf("read again: %v", got)
	}
	var stored string
	if err := st.pool.QueryRow(ctx, `SELECT secret FROM webhook_endpoints WHERE id = $1`, id).Scan(&stored); err != nil || !strings.HasPrefix(stored, "sealed.v1.") {
		t.Fatalf("the private key is kept as %q, %v", stored, err)
	}
	signs := func(public string, d delivered) bool {
		key, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(public, "whpk_"))
		hash := sha256.Sum256([]byte(id + "." + d.id + "." + d.ts + "." + string(d.body)))
		for _, s := range strings.Fields(d.sig) {
			if raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(s, "v2a,")); err == nil && ed25519.Verify(key, hash[:], raw) {
				return true
			}
		}
		return false
	}

	// It takes the place of the first one, and gets what that one was sent.
	since := map[string]any{"since": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}
	if _, rp := st.call("POST", "/v1/webhook-endpoints/"+id+"/replay", since, 202); int(num(rp["replayed"])) != first {
		t.Fatalf("%v events are sent again, not %d", rp["replayed"], first)
	}
	if n, err := st.dispatch.Once(ctx); err != nil || n != first {
		t.Fatalf("%d of %d events arrived, %v", n, first, err)
	}
	for range first {
		if d := <-st.hooks; !want[d.id] || !signs(public, d) {
			t.Fatalf("event %s, signed %q", d.id, d.sig)
		}
	}

	// Its key is replaced; for a day both sign.
	_, rot := st.call("POST", "/v1/webhook-endpoints/"+id+"/rotate-secret", nil, 200)
	next := rot["public_key"].(string)
	if _, got := st.call("GET", "/v1/webhook-endpoints/"+id, nil, 200); rot["secret"] != nil || next == public || got["public_key"] != next {
		t.Fatalf("rotated: %v, then %v", rot, got)
	}
	st.call("POST", "/v1/webhook-endpoints/"+id+"/replay", since, 202)
	if n, err := st.dispatch.Once(ctx); err != nil || n != first {
		t.Fatalf("%d of %d events arrived, %v", n, first, err)
	}
	for range first {
		if d := <-st.hooks; !signs(public, d) || !signs(next, d) {
			t.Fatalf("during the rotation: %q", d.sig)
		}
	}

	st.exec(`INSERT INTO webhook_endpoints (id, tenant_id, url, secret, events) SELECT 'we_' || lpad(n::text, 26, '0'), $1, 'https://loja.example/hook', '', '{none}' FROM generate_series(3, 20) n`, tenant)
	if _, p := st.call("POST", "/v1/webhook-endpoints", map[string]any{"url": url, "events": []string{"*"}}, 409); !strings.Contains(p["detail"].(string), "20 webhook endpoints are in use") {
		t.Fatalf("the twenty-first: %v", p)
	}
	st.partner(tenantB).call("POST", "/v1/webhook-endpoints", map[string]any{"url": url, "events": []string{"none"}}, 201) // each partner has its own twenty
	st.call("DELETE", "/v1/webhook-endpoints/we_"+strings.Repeat("0", 25)+"3", nil, 200)
	st.call("POST", "/v1/webhook-endpoints", map[string]any{"url": url, "events": []string{"none"}}, 201)
}

// What is kept no longer is deleted once a night, whatever the minute; one kind that fails does not
// keep the others, and is tried again.
func TestNightlyDeletion(t *testing.T) {
	ck := &clock{}
	st := newStack(t, func(c *payments.Config) { c.Now = ck.now })
	ctx := t.Context()
	merchant, _, till := st.tiered(cnpj("828282820001"), "A")
	st.sale(merchant, till, 10_00)
	if _, err := st.dispatch.Once(ctx); err != nil {
		t.Fatal(err)
	}
	st.exec(`UPDATE webhook_deliveries SET created_at = now() - interval '31 days'`)
	three := time.Now().UTC().Truncate(24 * time.Hour).Add((24 + 3 + 3) * time.Hour) // tomorrow in Brasília, three hours behind UTC
	ck.offset.Store(int64(time.Until(three.Add(-time.Minute))))
	night := func(jobs, webhooks int) {
		t.Helper()
		st.svc.RunPeriodic(ctx, "replica-a")
		var j, w int
		if err := st.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM daily_jobs WHERE job IN ('retention', 'audit-trail')), (SELECT count(*) FROM webhook_deliveries WHERE created_at < now() - interval '30 days')`).Scan(&j, &w); err != nil || j != jobs || w != webhooks {
			t.Fatalf("%d jobs done, not %d; %d old webhooks left, not %d: %v", j, jobs, w, webhooks, err)
		}
	}
	var old int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM webhook_deliveries`).Scan(&old); err != nil || old == 0 {
		t.Fatal(old, err)
	}
	night(0, old)
	ck.advance(41 * time.Minute) // the platform was busy, or down, at three
	st.exec(`ALTER TABLE dispute_files RENAME TO dispute_files_away`)
	night(1, 0) // the audit trail's check, and all that could be deleted
	if log := st.logs.String(); !strings.Contains(log, "job=retention") || !strings.Contains(log, "documents of ended disputes: ") {
		t.Fatal("the log does not say what could not be deleted")
	}
	st.exec(`ALTER TABLE dispute_files_away RENAME TO dispute_files`)
	ck.advance(time.Minute)
	night(2, 0)
}
