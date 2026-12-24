package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/taxid"
	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
)

const eventScheduleEnded = "payout_schedule.ended"

// How a standing payout ends (docs/02 §7.3).
const (
	ScheduleCanceled       = "canceled"
	ScheduleReplaced       = "replaced"            // by a new one
	ScheduleDeviceRevoked  = "device_revoked"      // the phone that set it up no longer speaks for the merchant
	ScheduleRefused        = "destination_refused" // maxRefusals of its payouts in a row
	ScheduleMerchantClosed = "merchant_closed"
)

const (
	// scheduleMinimum is the least a standing payout sends unless it says otherwise.
	scheduleMinimum = 100
	// maxRefusals is how many of a standing payout's Pix the bank refuses in a row before it ends:
	// most often the key is gone, and more of the same would only move the money back and forth.
	maxRefusals = 3
)

// PayoutScheduleInput is a standing payout as somebody asks for it: at a time of the day in
// Brasília, on every day, one weekday or one day of the month, all that the balance has above
// keep goes to destination, unless it is less than minimum.
type PayoutScheduleInput struct {
	AccountID   string      `json:"account_id"`
	Frequency   string      `json:"frequency"`
	Weekday     int         `json:"weekday"` // weekly: 1 (Monday) to 7
	Day         int         `json:"day"`     // monthly: 1 to 31, or the last one of a shorter month
	Time        string      `json:"time"`    // HH:MM
	Keep        int64       `json:"keep"`
	Minimum     int64       `json:"minimum"`
	Destination Destination `json:"destination"`
}

// PayoutSchedule is a merchant's standing payout. It sends what is available and advances nothing,
// so it costs nothing.
type PayoutSchedule struct {
	ID           string             `json:"id"`
	Object       string             `json:"object"`
	MerchantID   string             `json:"merchant_id"`
	Status       string             `json:"status"` // active, ended
	Frequency    string             `json:"frequency"`
	Weekday      int                `json:"weekday,omitempty"`
	Day          int                `json:"day,omitempty"`
	Time         string             `json:"time"`
	Keep         int64              `json:"keep"`
	Minimum      int64              `json:"minimum"`
	Currency     string             `json:"currency"`
	Destination  Destination        `json:"destination"`
	NextPayoutAt string             `json:"next_payout_at,omitempty"`
	LastRun      *PayoutScheduleRun `json:"last_run,omitempty"`
	CreatedBy    string             `json:"created_by"`
	CreatedAt    string             `json:"created_at"`
	EndedAt      string             `json:"ended_at,omitempty"`
	EndedReason  string             `json:"ended_reason,omitempty"`

	next time.Time
}

// PayoutScheduleRun is what became of a standing payout's last date.
type PayoutScheduleRun struct {
	At       string `json:"at"`
	Result   string `json:"result"` // the payout's status, or skipped
	Reason   string `json:"reason,omitempty"`
	Amount   int64  `json:"amount,omitempty"`
	PayoutID string `json:"payout_id,omitempty"`
}

const scheduleCols = `s.id, s.merchant_id, s.frequency, COALESCE(s.weekday, 0), COALESCE(s.day, 0), s.at, s.keep, s.minimum, s.destination, s.next_at, s.last_at, COALESCE(s.skipped, ''),
	COALESCE(p.id, ''), COALESCE(p.status, ''), COALESCE(p.amount, 0), s.created_by, s.created_at, s.ended_at, COALESCE(s.ended_reason, '')
	FROM payout_schedules s LEFT JOIN payouts p ON p.id = s.last_payout_id`

func (s *Service) schedule(row pgx.Row) (*PayoutSchedule, error) {
	p := &PayoutSchedule{Object: "payout_schedule", Status: "active", Currency: s.cfg.Currency}
	var to []byte
	var next, last, ended *time.Time
	var created time.Time
	var run PayoutScheduleRun
	err := row.Scan(&p.ID, &p.MerchantID, &p.Frequency, &p.Weekday, &p.Day, &p.Time, &p.Keep, &p.Minimum, &to, &next, &last, &run.Reason,
		&run.PayoutID, &run.Result, &run.Amount, &p.CreatedBy, &created, &ended, &p.EndedReason)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	p.CreatedAt = created.UTC().Format(time.RFC3339)
	if next != nil {
		p.next, p.NextPayoutAt = *next, next.UTC().Format(time.RFC3339)
	}
	if ended != nil {
		p.Status, p.EndedAt = "ended", ended.UTC().Format(time.RFC3339)
	}
	if last != nil {
		run.At = last.UTC().Format(time.RFC3339)
		if run.Reason != "" {
			run.Result = "skipped"
		}
		p.LastRun = &run
	}
	return p, json.Unmarshal(to, &p.Destination)
}

// date is the standing payout's moment on a day, and whether that day is one of its own.
func (p *PayoutSchedule) date(day time.Time) (time.Time, bool) {
	at, _ := time.ParseInLocation("2006-01-02 15:04", day.Format("2006-01-02 ")+p.Time, brt)
	switch p.Frequency {
	case "weekly":
		return at, (int(day.Weekday())+6)%7+1 == p.Weekday
	case "monthly":
		last := time.Date(day.Year(), day.Month()+1, 0, 0, 0, 0, 0, brt).Day()
		return at, day.Day() == min(p.Day, last)
	}
	return at, true
}

// after is the standing payout's first moment after t.
func (p *PayoutSchedule) after(t time.Time) time.Time {
	for day := businessDay(t); ; day = day.AddDate(0, 0, 1) {
		if at, own := p.date(day); own && at.After(t) {
			return at
		}
	}
}

// when says it as a person does: "toda sexta-feira às 18:00".
func (p *PayoutSchedule) when() string {
	switch p.Frequency {
	case "weekly":
		return [...]string{"toda segunda-feira", "toda terça-feira", "toda quarta-feira", "toda quinta-feira", "toda sexta-feira", "todo sábado", "todo domingo"}[p.Weekday-1] + " às " + p.Time
	case "monthly":
		or := ""
		if p.Day > 28 {
			or = " (ou no último dia do mês)"
		}
		return fmt.Sprintf("todo mês, no dia %d%s, às %s", p.Day, or, p.Time)
	}
	return "todo dia às " + p.Time
}

// Words says what a standing payout does, as the merchant reads it everywhere: "toda sexta-feira às
// 18:00, o que passar de R$ 200,00 vai para a chave Pix CNPJ 11.222.333/0001-81". The web console
// and both apps write the same sentence (payout_schedules in mobile/conformance/vectors.json).
func (p *PayoutSchedule) Words() string {
	amount, least := "todo o saldo disponível", ""
	if p.Keep > 0 {
		amount = "o que passar de " + reais(p.Keep)
	}
	if p.Minimum > scheduleMinimum {
		least = ", se der pelo menos " + reais(p.Minimum)
	}
	return p.when() + ", " + amount + " vai para a chave Pix " + p.Destination.words() + least
}

// ScheduledMerchant returns the merchant of a standing payout.
func (s *Service) ScheduledMerchant(ctx context.Context, tenantID, id string) (string, error) {
	var m string
	err := s.pool.QueryRow(ctx, `SELECT merchant_id FROM payout_schedules WHERE tenant_id = $1 AND id = $2`, tenantID, id).Scan(&m)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return m, err
}

// PayoutSchedules lists standing payouts, the newest first: a merchant's own, or without a merchant
// all of the partner's.
func (s *Service) PayoutSchedules(ctx context.Context, tenantID, merchantID, status, startingAfter string, limit int) ([]*PayoutSchedule, bool, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	if status != "" && status != "active" && status != "ended" {
		return nil, false, invalid("status is active or ended")
	}
	rows, err := s.pool.Query(ctx, `SELECT `+scheduleCols+` WHERE s.tenant_id = $1 AND ($2 = '' OR s.merchant_id = $2) AND ($3 = '' OR (s.ended_at IS NULL) = ($3 = 'active'))
		AND ($4 = '' OR (s.created_at, s.id) < (SELECT created_at, id FROM payout_schedules WHERE tenant_id = $1 AND id = $4))
		ORDER BY s.created_at DESC, s.id DESC LIMIT $5`, tenantID, merchantID, status, startingAfter, limit+1)
	if err != nil {
		return nil, false, err
	}
	ps, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*PayoutSchedule, error) { return s.schedule(r) })
	if err != nil {
		return nil, false, err
	}
	if len(ps) > limit {
		return ps[:limit], true, nil
	}
	return ps, false, nil
}

// SchedulePayouts gives a merchant its standing payout, in the place of the one it had. The
// merchant is told, for whoever sets one up says where all its money goes from then on.
func (s *Service) SchedulePayouts(ctx context.Context, tenantID string, in PayoutScheduleInput, by Order) (*PayoutSchedule, error) {
	if s.payout == nil {
		return nil, fmt.Errorf("%w: payout bank", ErrDisabled)
	}
	p := &PayoutSchedule{ID: ids.New("psch"), Frequency: in.Frequency, Weekday: in.Weekday, Day: in.Day, Time: in.Time, Keep: in.Keep, Minimum: in.Minimum, Destination: in.Destination}
	if p.Minimum == 0 {
		p.Minimum = scheduleMinimum
	}
	switch _, err := time.Parse("15:04", p.Time); {
	case p.Frequency != "daily" && p.Frequency != "weekly" && p.Frequency != "monthly":
		return nil, invalid("frequency is daily, weekly or monthly")
	case (p.Frequency == "weekly") != (p.Weekday != 0) || p.Weekday < 0 || p.Weekday > 7:
		return nil, invalid("weekday, 1 (Monday) to 7 (Sunday), goes with a weekly payout and with no other")
	case (p.Frequency == "monthly") != (p.Day != 0) || p.Day < 0 || p.Day > 31:
		return nil, invalid("day, 1 to 31, goes with a monthly payout and with no other")
	case err != nil || len(p.Time) != 5:
		return nil, invalid("time is HH:MM, in Brasília")
	case p.Keep < 0 || p.Keep > MaxAmount || p.Minimum < 0 || p.Minimum > MaxAmount:
		return nil, invalid("keep and minimum are amounts in centavos")
	case p.Destination.Type != "pix":
		return nil, invalid("destination must be a Pix key with key_type")
	}
	var err error
	if p.Destination.KeyType, p.Destination.Key, err = normalizePixKey(p.Destination.KeyType, p.Destination.Key); err != nil {
		return nil, err
	}
	m, err := s.merchantByAccount(ctx, tenantID, in.AccountID)
	if err != nil {
		return nil, err
	}
	if err := requireMoneyOut(m); err != nil {
		return nil, err
	}
	now := s.cfg.Now()
	next := p.after(now)
	to, _ := json.Marshal(p.Destination)
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM merchants WHERE id = $1 FOR UPDATE`, m.ID); err != nil { // two at once: the later one stays
			return err
		}
		var old string
		err := tx.QueryRow(ctx, `UPDATE payout_schedules SET next_at = NULL, ended_at = $2, ended_reason = $3 WHERE merchant_id = $1 AND ended_at IS NULL RETURNING id`, m.ID, now, ScheduleReplaced).Scan(&old)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO payout_schedules (id, tenant_id, merchant_id, frequency, weekday, day, at, keep, minimum, destination, created_by, created_at, next_at)
			VALUES ($1, $2, $3, $4, NULLIF($5, 0), NULLIF($6, 0), $7, $8, $9, $10, $11, $12, $13)`,
			p.ID, tenantID, m.ID, p.Frequency, p.Weekday, p.Day, p.Time, p.Keep, p.Minimum, to, by.Actor, now, next); err != nil {
			return err
		}
		data := map[string]any{"id": p.ID, "object": "payout_schedule", "merchant_id": m.ID, "frequency": p.Frequency, "next_payout_at": next.UTC().Format(time.RFC3339)}
		detail := map[string]any{"merchant_id": m.ID, "frequency": p.Frequency, "time": p.Time, "keep": p.Keep, "minimum": p.Minimum}
		what := "a loja tem um saque programado: "
		if old != "" {
			data["replaces"], detail["replaces"], what = old, old, "o saque programado da loja mudou: "
		}
		if err := audit(ctx, tx, tenantID, by.Actor, "payout_schedule.create", p.ID, by.detail(detail)); err != nil {
			return err
		}
		return s.tell(ctx, tx, tenantID, m.ID, "payout_schedule.created", data,
			what+p.Words()+". O próximo é em "+deadline(next)+". Se não foi você, avise o seu atendimento já.")
	})
	if err != nil {
		return nil, err
	}
	return s.schedule(s.pool.QueryRow(ctx, `SELECT `+scheduleCols+` WHERE s.id = $1`, p.ID))
}

// words writes a Pix key as its holder does.
func (d Destination) words() string {
	switch {
	case d.KeyType == "cnpj":
		return "CNPJ " + taxid.FormatCNPJ(d.Key)
	case d.KeyType == "cpf" && len(d.Key) == 11:
		return "CPF " + d.Key[:3] + "." + d.Key[3:6] + "." + d.Key[6:9] + "-" + d.Key[9:]
	case d.KeyType == "phone":
		return "do telefone " + d.Key
	}
	return d.Key
}

// CancelPayoutSchedule ends a standing payout: the money stays in the balance.
func (s *Service) CancelPayoutSchedule(ctx context.Context, tenantID, id, reason, actor string) (*PayoutSchedule, error) {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		n, err := s.endSchedules(ctx, tx, `tenant_id = $3 AND id = $4`, ScheduleCanceled, "o saque programado da loja foi cancelado, e o dinheiro fica no saldo. Se não foi você, avise o seu atendimento.", tenantID, id)
		if err != nil {
			return err
		}
		if n == 0 {
			var known bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payout_schedules WHERE tenant_id = $1 AND id = $2)`, tenantID, id).Scan(&known); err != nil {
				return err
			}
			if known {
				return fmt.Errorf("%w: this standing payout has already ended", ErrConflict)
			}
			return ErrNotFound
		}
		return audit(ctx, tx, tenantID, actor, "payout_schedule.cancel", id, map[string]any{"reason": reason})
	})
	if err != nil {
		return nil, err
	}
	return s.schedule(s.pool.QueryRow(ctx, `SELECT `+scheduleCols+` WHERE s.tenant_id = $1 AND s.id = $2`, tenantID, id))
}

// endSchedules ends the standing payouts that match (its arguments start at $3) and says so to the
// partners and, in the words of text if there is any, to the merchants.
func (s *Service) endSchedules(ctx context.Context, tx pgx.Tx, match, reason, text string, args ...any) (int, error) {
	rows, err := tx.Query(ctx, `UPDATE payout_schedules SET next_at = NULL, ended_at = $1, ended_reason = $2 WHERE ended_at IS NULL AND `+match+` RETURNING tenant_id::text, id, merchant_id`,
		append([]any{s.cfg.Now(), reason}, args...)...)
	if err != nil {
		return 0, err
	}
	type gone struct{ Tenant, ID, Merchant string }
	ended, err := pgx.CollectRows(rows, pgx.RowToStructByPos[gone])
	if err != nil {
		return 0, err
	}
	for _, x := range ended {
		data := map[string]any{"id": x.ID, "object": "payout_schedule", "merchant_id": x.Merchant, "reason": reason}
		if text == "" {
			err = webhooks.Enqueue(ctx, tx, x.Tenant, eventScheduleEnded, data)
		} else {
			err = s.tell(ctx, tx, x.Tenant, x.Merchant, eventScheduleEnded, data, text)
		}
		if err != nil {
			return 0, err
		}
	}
	return len(ended), nil
}

// endSchedulesOf ends the standing payout a phone set up, when the phone leaves the merchant or its
// key may have been copied: whoever had it may have said where the money goes.
func (s *Service) endSchedulesOf(ctx context.Context, tx pgx.Tx, merchantID, deviceID string) error {
	_, err := s.endSchedules(ctx, tx, `merchant_id = $3 AND created_by = 'device:' || $4`, ScheduleDeviceRevoked,
		"o saque programado parou, porque o aparelho que o programou não fala mais pela loja. O dinheiro fica no saldo; programe de novo se ainda quiser.", merchantID, deviceID)
	return err
}

// RunPayoutSchedules sends the standing payouts whose time has come. A date sends once: what it
// takes from the wallet and the move to the next date are one transaction. Dates the platform was
// down for are not made up one by one, since the next payout takes all there is.
func (s *Service) RunPayoutSchedules(ctx context.Context, now time.Time) (int, error) {
	if s.payout == nil {
		return 0, nil
	}
	return s.resume(ctx, `SELECT tenant_id::text, id FROM payout_schedules WHERE ended_at IS NULL AND next_at <= $1 ORDER BY next_at, id LIMIT 1000`, func(ctx context.Context, x openRow) (bool, error) {
		return s.runSchedule(ctx, x.tenant, x.id, now)
	}, now)
}

// errMoved says that a standing payout is no longer due: another replica was faster, or it ended.
var errMoved = errors.New("no longer due")

func (s *Service) runSchedule(ctx context.Context, tenantID, id string, now time.Time) (bool, error) {
	p, err := s.schedule(s.pool.QueryRow(ctx, `SELECT `+scheduleCols+` WHERE s.id = $1`, id))
	if err != nil {
		return false, err
	}
	m, err := s.GetMerchant(ctx, tenantID, p.MerchantID)
	if err != nil {
		return false, err
	}
	avail, err := s.ledger.Balance(ctx, tenantID, ledger.MerchantWallet(m.ID))
	if err != nil {
		return false, err
	}
	amount, skipped := min(avail-p.Keep, MaxAmount), ""
	switch out := requireMoneyOut(m); {
	case errors.Is(out, ErrPayoutsFrozen):
		skipped = "payouts_frozen"
	case out != nil:
		skipped = "merchant_not_active"
	case amount < p.Minimum:
		skipped = "below_minimum"
	}
	// move goes in the transaction that takes the money, and only from the date that was due.
	move := func(ctx context.Context, tx pgx.Tx, payout string) error {
		tag, err := tx.Exec(ctx, `UPDATE payout_schedules SET next_at = $3, last_at = $4, skipped = NULLIF($5, ''), last_payout_id = NULLIF($6, '') WHERE id = $1 AND ended_at IS NULL AND next_at = $2`,
			id, p.next, p.after(now), now, skipped, payout)
		if err == nil && tag.RowsAffected() == 0 {
			err = errMoved
		}
		return err
	}
	if skipped != "" {
		err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return move(ctx, tx, "") })
	} else {
		quote, to := ids.New("pq"), []byte(nil)
		if to, err = json.Marshal(p.Destination); err != nil {
			return false, err
		}
		_, err = s.pay(ctx, tenantID, m.ID, amount, func(ctx context.Context, tx pgx.Tx, payout string) error {
			if _, err := tx.Exec(ctx, `INSERT INTO payout_quotes (id, tenant_id, merchant_id, amount, fee_total, detail, destination, expires_at, used) VALUES ($1, $2, $3, $4, 0, '[]', $5, $6, true)`,
				quote, tenantID, m.ID, amount, to, now); err != nil {
				return err
			}
			if err := s.keepPayout(ctx, tx, payout, tenantID, m.ID, quote, id, amount, Order{Actor: "schedule:" + id}); err != nil {
				return err
			}
			return move(ctx, tx, payout)
		})
	}
	if errors.Is(err, errMoved) {
		return false, nil
	}
	return err == nil && skipped == "", err
}

// scheduleOutcome counts the payouts of a standing one that the bank refused in a row, and ends it
// when they are too many.
func (s *Service) scheduleOutcome(ctx context.Context, tx pgx.Tx, id, reason string) error {
	if reason != FailedRefused {
		if reason == "" {
			_, err := tx.Exec(ctx, `UPDATE payout_schedules SET refusals = 0 WHERE id = $1`, id)
			return err
		}
		return nil // it never reached the bank, which says nothing of the key
	}
	if _, err := tx.Exec(ctx, `UPDATE payout_schedules SET refusals = refusals + 1 WHERE id = $1`, id); err != nil {
		return err
	}
	_, err := s.endSchedules(ctx, tx, `id = $3 AND refusals >= $4`, ScheduleRefused,
		fmt.Sprintf("o saque programado parou, porque o banco não aceitou os últimos %d. O dinheiro fica no saldo: confira a chave Pix e programe de novo.", maxRefusals), id, maxRefusals)
	return err
}
