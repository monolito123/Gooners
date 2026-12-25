package payments

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/worm"
)

// The audit trail in WORM storage (integration point 33): once an hour is over, its rows go there as
// JSON lines, locked for the retention period. Each object is a stretch of the chain that starts
// where the one before ends, and holds the very strings each hash covers, so the copies verify
// without the database.

var mAuditExports = metrics.Default.Counter("goonerspay_audit_exports_total", "Copies of the audit trail to WORM storage, by result (exported, error).", "result").Known("exported", "error")

// AuditExportRetention is how long the copies stay locked: ten years (Circular BCB 3.978/2020,
// art. 67), and PCI DSS 10.5.1's one year many times over.
const AuditExportRetention = 10 * 366 * 24 * time.Hour

// auditFormat says in each object how to recompute a hash.
const auditFormat = "SHA-256 of the line's own strings salt, prev_hash, seq, tenant_id, actor, action, target, detail, at, each written as its length in bytes, a colon and itself; without a salt, of prev_hash|seq|tenant_id|actor|action|target|detail|at"

// ExportAudit copies the rows written before the running hour that no copy has yet, and returns how
// many there were.
func (s *Service) ExportAudit(ctx context.Context, now time.Time) (int64, error) {
	if s.worm == nil {
		return 0, nil
	}
	n, err := s.exportAudit(ctx, now)
	switch {
	case err != nil:
		mAuditExports.Inc("error")
		return 0, fmt.Errorf("audit export: %w", err)
	case n > 0:
		mAuditExports.Inc("exported")
	}
	return n, nil
}

func (s *Service) exportAudit(ctx context.Context, now time.Time) (int64, error) {
	var after int64
	head := noHash
	if err := s.pool.QueryRow(ctx, `SELECT last_seq, last_hash FROM audit_exports WHERE last_seq IS NOT NULL ORDER BY last_seq DESC LIMIT 1`).Scan(&after, &head); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{"type": "header", "first_seq": after + 1, "prev_hash": head, "hash": auditFormat})
	var day string
	last, head, err := s.auditSince(ctx, after, head, now.Truncate(time.Hour), func(l *AuditLine) {
		day = strings.ReplaceAll(l.At[:len("2006-01-02")], "-", "/")
		_ = enc.Encode(l)
	})
	if err != nil || last == after {
		return 0, err
	}
	n := last - after
	_ = enc.Encode(map[string]any{"type": "end", "rows": n, "last_seq": last, "last_hash": head})

	// The key says which rows are in the object: a run that stopped before recording what it wrote
	// finds it again, or leaves it there beside a longer one.
	body := buf.Bytes()
	sum := sha256.Sum256(body)
	key := fmt.Sprintf("%saudit/%s/%012d-%012d.jsonl", s.cfg.AuditExportPrefix, day, after+1, last)
	retain := now.Add(AuditExportRetention)
	version, err := s.worm.PutLocked(ctx, key, body, "application/x-ndjson", retain)
	if errors.Is(err, worm.ErrExists) {
		stored, v, cerr := s.worm.Checksum(ctx, key)
		if cerr != nil {
			return 0, cerr
		}
		if stored != base64.StdEncoding.EncodeToString(sum[:]) {
			return 0, fmt.Errorf("%s already exists in %s with other content: compare it with the chain (runbook §6)", key, s.worm.Name())
		}
		version, err = v, nil
	}
	if err != nil {
		return 0, err
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO audit_exports (object_key, store, version, first_seq, last_seq, last_hash, rows, sha256, retain_until)
		VALUES ($1, $2, NULLIF($3, ''), $4, $5, $6, $7, $8, $9)`, key, s.worm.Name(), version, after+1, last, head, n, hex.EncodeToString(sum[:]), retain)
	return n, err
}
