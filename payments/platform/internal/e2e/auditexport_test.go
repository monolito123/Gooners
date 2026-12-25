package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/worm"
)

// readCopy verifies one copy of the audit trail by itself, from the hash before its first row, and
// returns its lines and the hash of the last.
func readCopy(t *testing.T, key string, body []byte, head string) ([]map[string]any, string) {
	t.Helper()
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var lines []map[string]any
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		lines = append(lines, m)
	}
	if len(lines) < 3 {
		t.Fatalf("%s: %d lines", key, len(lines))
	}
	first, rows, end := lines[0], lines[1:len(lines)-1], lines[len(lines)-1]
	if first["type"] != "header" || first["prev_hash"] != head || first["first_seq"] != rows[0]["seq"] {
		t.Fatalf("%s: header %v, want it after %s", key, first, head)
	}
	for _, l := range rows {
		fields := []string{l["prev_hash"].(string), strconv.FormatInt(int64(l["seq"].(float64)), 10), l["tenant_id"].(string), l["actor"].(string),
			l["action"].(string), l["target"].(string), l["detail"].(string), l["at"].(string)}
		text := strings.Join(fields, "|")
		if salt, ok := l["salt"].(string); ok {
			text = ""
			for _, f := range append([]string{salt}, fields...) {
				text += fmt.Sprintf("%d:%s", len(f), f)
			}
		}
		sum := sha256.Sum256([]byte(text))
		if l["prev_hash"] != head || hex.EncodeToString(sum[:]) != l["hash"] {
			t.Fatalf("%s: row %v does not verify", key, l["seq"])
		}
		head = l["hash"].(string)
	}
	if end["type"] != "end" || end["last_hash"] != head || int(end["rows"].(float64)) != len(rows) || end["last_seq"] != rows[len(rows)-1]["seq"] {
		t.Fatalf("%s: end %v", key, end)
	}
	return rows, head
}

// Every hour, the audit trail's new rows go to WORM storage. The copies verify without the database
// and follow one another without a gap, whatever happened to the process between writing one and
// recording it (integration point 33).
func TestAuditExport(t *testing.T) {
	store := worm.NewMemory()
	st := newStack(t, func(d *payments.Deps) { d.Audit = store })
	ctx := context.Background()
	merchant, _ := st.merchant(st.key)
	_, term := st.call("POST", "/v1/terminals", map[string]any{"merchant_id": merchant}, 201)
	st.call("POST", "/v1/terminals/"+term["terminal_id"].(string)+"/revoke", map[string]any{"reason": "device lost | não está na loja"}, 200)
	c, err := st.svc.RegisterOAuthClient(ctx, tenant, "ERP", []string{"payments:read"}, []string{strings.Repeat("A", 43)}, "ops:alice")
	if err != nil {
		t.Fatal(err)
	}
	export := func(now time.Time, want int64) {
		t.Helper()
		if n, err := st.svc.ExportAudit(ctx, now); err != nil || n != want {
			t.Fatalf("copied %d rows, want %d: %v", n, want, err)
		}
	}
	count := func() (n int64) {
		_ = st.pool.QueryRow(ctx, `SELECT count(*) FROM ops_audit`).Scan(&n)
		return n
	}

	// Nothing is copied before its hour is over, and nothing twice. The first row is of yesterday, with
	// the digest from before rows had a salt.
	had := count()
	if had < 2 {
		t.Fatalf("%d rows", had)
	}
	hour := time.Now().Truncate(time.Hour)
	st.exec(`ALTER TABLE ops_audit DISABLE TRIGGER ops_audit_append_only`)
	st.exec(`UPDATE ops_audit SET at = at - interval '1 day', salt = NULL WHERE seq = 1`)
	st.exec(`UPDATE ops_audit SET at = $1::timestamptz + seq * interval '1 second' WHERE seq > 1`, hour)
	st.rechain()
	export(hour.Add(59*time.Minute), 1)
	export(hour.Add(time.Hour), had-1)
	export(hour.Add(time.Hour), 0)
	if err := st.svc.RevokeOAuthClient(ctx, tenant, c.ID, "rotated", "ops:alice"); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(2 * time.Hour)
	export(later, 1)
	if len(store.Objects) != 3 {
		t.Fatalf("%d objects", len(store.Objects))
	}

	// Every copy verifies by itself, and starts where the one before ends. Its key is the day of its
	// last row and the rows in it.
	rows, _ := st.pool.Query(ctx, `SELECT object_key, first_seq, last_seq, last_hash, sha256 FROM audit_exports ORDER BY first_seq`)
	head, next := strings.Repeat("0", 64), int64(1)
	var last string
	for rows.Next() {
		var key, hash, sum string
		var from, to int64
		if err := rows.Scan(&key, &from, &to, &hash, &sum); err != nil {
			t.Fatal(err)
		}
		var lines []map[string]any
		lines, head = readCopy(t, key, store.Objects[key], head)
		at := lines[len(lines)-1]["at"].(string)
		if want := fmt.Sprintf("audit/%s/%s/%s/%012d-%012d.jsonl", at[:4], at[5:7], at[8:10], from, to); key != want || from != next || hash != head || int64(len(lines)) != to-from+1 {
			t.Fatalf("copy %s of rows %d to %d, want %s from %d", key, from, to, want, next)
		}
		if got := sha256.Sum256(store.Objects[key]); hex.EncodeToString(got[:]) != sum {
			t.Fatalf("%s: checksum %s", key, sum)
		}
		next, last = to+1, key
	}
	rows.Close()
	if next != count()+1 {
		t.Fatalf("copied up to row %d of %d", next-1, count())
	}

	// A run that wrote its copy and stopped before recording it: the next one finds the same bytes
	// there and records them. If there are more rows by then, a longer copy covers them all.
	st.exec(`DELETE FROM audit_exports WHERE object_key = $1`, last)
	export(later, 1)
	st.exec(`DELETE FROM audit_exports WHERE object_key = $1`, last)
	if err := st.svc.AuditOperator(ctx, "ana", "test.row", "x", nil); err != nil {
		t.Fatal(err)
	}
	export(later, 2)
	if len(store.Objects) != 4 {
		t.Fatalf("%d objects", len(store.Objects))
	}

	// A trail that does not go on from the last copy is not copied, and nor is one over a copy that
	// somebody else wrote.
	st.exec(`UPDATE ops_audit SET actor = 'nobody' WHERE seq = 1`)
	st.rechain()
	if _, err := st.svc.ExportAudit(ctx, later); err == nil || !strings.Contains(err.Error(), "altered") {
		t.Fatalf("copied an altered trail: %v", err)
	}
	st.exec(`DELETE FROM audit_exports`)
	store.Objects = map[string][]byte{}
	var day string
	_ = st.pool.QueryRow(ctx, `SELECT to_char(at AT TIME ZONE 'UTC', 'YYYY/MM/DD') FROM ops_audit ORDER BY seq DESC LIMIT 1`).Scan(&day)
	key := fmt.Sprintf("audit/%s/%012d-%012d.jsonl", day, 1, count())
	if _, err := store.PutLocked(ctx, key, []byte("something else"), "text/plain", later); err != nil {
		t.Fatal(err)
	}
	if _, err := st.svc.ExportAudit(ctx, later); err == nil || !strings.Contains(err.Error(), "with other content") {
		t.Fatalf("over a foreign object: %v", err)
	}
}
