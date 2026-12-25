package payments

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// Replacing a merchant's root key (docs/03 §4.4). The root key authorizes the merchant's
// phones, so whoever replaces it takes the account over. Two operators agree on it after
// identifying the legal representative again; the new key comes only from the phone that
// enrolls with the code they hand over; and money waits RebindHold before it can leave, so
// the real owner has time to object.

// Why a root key is replaced. A lost one leaves the merchant's phones working until the new
// key lists the ones it keeps. A compromised one may have authorized an attacker's phone:
// payouts stop when it is reported, and every phone is revoked when the change is approved.
const (
	RootLost        = "lost"
	RootCompromised = "compromised"
)

const (
	rebindRequested = "requested"
	rebindApproved  = "approved"
	rebindRejected  = "rejected"
	rebindCompleted = "completed"
)

// Reasons money may not leave a merchant.
const (
	FrozenRootCompromised = "root_key_compromised"
	FrozenRootChanged     = "root_key_changed"
	FrozenDeviceStopped   = "device_stopped"
)

// ErrPayoutsFrozen refuses to send money out of a merchant whose payouts are frozen.
var ErrPayoutsFrozen = errors.New("payouts are frozen")

// PayoutFreeze is why money may not leave a merchant now, and until when. Without Until it
// lasts until operations end it.
type PayoutFreeze struct {
	Reason string `json:"reason"`
	Until  string `json:"until,omitempty"`
}

func freezeInForce(reason *string, until *time.Time, now time.Time) *PayoutFreeze {
	if reason == nil || until != nil && !now.Before(*until) {
		return nil
	}
	f := &PayoutFreeze{Reason: *reason}
	if until != nil {
		f.Until = until.UTC().Format(time.RFC3339)
	}
	return f
}

// stoppedDevice is when a phone of the merchants row at hand was last stopped from another one while
// the device list still names it: the root key has not said yet whether it stays out.
const stoppedDevice = `(SELECT max(d.revoked_at) FROM devices d WHERE d.merchant_id = merchants.id AND d.status = 'revoked' AND d.revoked_by_device <> d.id
	AND merchants.device_list->'tags' @> jsonb_build_array(jsonb_build_array('device', d.pubkey::text)))`

// stopFreeze is the wait that follows (StopDevice), until the root key signs a list without the
// phone or brings it back, for RebindHold at most. The longer of it and what freezes payouts
// already is in force.
func (s *Service) stopFreeze(already *PayoutFreeze, stopped *time.Time) *PayoutFreeze {
	if stopped == nil {
		return already
	}
	reason, until := FrozenDeviceStopped, stopped.Add(s.cfg.RebindHold)
	f := freezeInForce(&reason, &until, s.cfg.Now())
	if f == nil || already != nil && (already.Until == "" || already.Until >= f.Until) { // RFC 3339 in UTC: they compare as text
		return already
	}
	return f
}

// requireMoneyOut lets money leave only an active merchant (a restricted one's balance is
// held) whose payouts are not frozen.
func requireMoneyOut(m *Merchant) error {
	if err := requireActive(m); err != nil {
		return err
	}
	switch f := m.PayoutsFrozen; {
	case f == nil:
		return nil
	case f.Reason == FrozenDeviceStopped:
		return fmt.Errorf("%w until %s, or until the owner's phone confirms that another one was stopped", ErrPayoutsFrozen, f.Until)
	case f.Until != "":
		return fmt.Errorf("%w until %s: the merchant's root key changed", ErrPayoutsFrozen, f.Until)
	default:
		return fmt.Errorf("%w while the merchant's root key is replaced", ErrPayoutsFrozen)
	}
}

// RootRebind is the replacement of a merchant's root key.
type RootRebind struct {
	ID           string `json:"id"`
	Object       string `json:"object"`
	MerchantID   string `json:"merchant_id"`
	TradeName    string `json:"trade_name"`
	Cause        string `json:"cause"`
	Status       string `json:"status"`
	OldRootNpub  string `json:"old_root_npub"`
	NewRootNpub  string `json:"new_root_npub,omitempty"`
	Verification string `json:"verification"`
	RequestedBy  string `json:"requested_by"`
	RequestedAt  string `json:"requested_at"`
	DecidedBy    string `json:"decided_by,omitempty"`
	DecidedAt    string `json:"decided_at,omitempty"`
	DecisionNote string `json:"decision_note,omitempty"`
	CompletedAt  string `json:"completed_at,omitempty"`
}

const rebindCols = `r.id, r.merchant_id, m.trade_name, r.cause, r.status, r.old_root, COALESCE(r.new_root, ''), r.verification, r.requested_by, r.requested_at,
	COALESCE(r.decided_by, ''), r.decided_at, COALESCE(r.decision_note, ''), r.completed_at`

func scanRebind(row pgx.CollectableRow) (RootRebind, error) {
	r := RootRebind{Object: "root_rebind"}
	var oldRoot, newRoot string
	var requested time.Time
	var decided, completed *time.Time
	err := row.Scan(&r.ID, &r.MerchantID, &r.TradeName, &r.Cause, &r.Status, &oldRoot, &newRoot, &r.Verification, &r.RequestedBy, &requested,
		&r.DecidedBy, &decided, &r.DecisionNote, &completed)
	if err != nil {
		return r, err
	}
	r.OldRootNpub, _ = nostr.EncodeNpub(oldRoot)
	if newRoot != "" {
		r.NewRootNpub, _ = nostr.EncodeNpub(newRoot)
	}
	stamp := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	}
	r.RequestedAt, r.DecidedAt, r.CompletedAt = stamp(&requested), stamp(decided), stamp(completed)
	return r, nil
}

func (s *Service) rebind(ctx context.Context, tenantID, id string) (*RootRebind, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+rebindCols+` FROM root_rebinds r JOIN merchants m ON m.id = r.merchant_id WHERE r.tenant_id = $1 AND r.id = $2`, tenantID, id)
	if err != nil {
		return nil, err
	}
	r, err := pgx.CollectExactlyOneRow(rows, scanRebind)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: root key replacement %s", ErrNotFound, id)
	}
	return &r, err
}

// RootRebinds lists a tenant's root key replacements that wait for someone, oldest first, or
// every one of a merchant's, newest first.
func (s *Service) RootRebinds(ctx context.Context, tenantID, merchantID string) ([]RootRebind, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+rebindCols+` FROM root_rebinds r JOIN merchants m ON m.id = r.merchant_id
		WHERE r.tenant_id = $1 AND (r.merchant_id = $2 OR $2 = '' AND r.status IN ('requested', 'approved'))
		ORDER BY CASE WHEN $2 = '' THEN r.requested_at END, r.requested_at DESC`, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, scanRebind)
	if out == nil {
		out = []RootRebind{}
	}
	return out, err
}

// RequestRootRebind asks for a merchant's root key to be replaced, once an operator has
// identified the legal representative again (verification says how). Another operator decides.
// A key reported compromised freezes the merchant's payouts at once.
func (s *Service) RequestRootRebind(ctx context.Context, tenantID, merchantID, cause, verification, actor string) (*RootRebind, error) {
	if cause != RootLost && cause != RootCompromised {
		return nil, invalid("cause is lost or compromised")
	}
	if strings.TrimSpace(verification) == "" {
		return nil, invalid("say how the legal representative was identified again (liveness, document, one-time code)")
	}
	m, err := s.GetMerchant(ctx, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	if m.Status == MerchantClosed {
		return nil, fmt.Errorf("%w: merchant %s is closed", ErrMerchantInactive, m.ID)
	}
	if m.rootPubHex == "" {
		return nil, fmt.Errorf("%w: the merchant has no root key: the first phone to enroll brings it", ErrConflict)
	}
	id, now := ids.New("rkr"), s.cfg.Now()
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO root_rebinds (id, tenant_id, merchant_id, cause, old_root, verification, requested_by, requested_at)
			SELECT $1, tenant_id, id, $3, root_pubkey, $4, $5, $6 FROM merchants WHERE id = $2 AND root_pubkey = $7`, id, m.ID, cause, verification, actor, now, m.rootPubHex)
		var pge *pgconn.PgError
		switch {
		case errors.As(err, &pge) && pge.ConstraintName == "root_rebinds_open":
			return fmt.Errorf("%w: a replacement of this merchant's root key is already open", ErrConflict)
		case err != nil:
			return err
		case tag.RowsAffected() == 0:
			return errRootChanged
		}
		if cause == RootCompromised {
			if _, err := tx.Exec(ctx, `UPDATE merchants SET payouts_frozen_reason = $2, payouts_frozen_until = NULL WHERE id = $1`, m.ID, FrozenRootCompromised); err != nil {
				return err
			}
		}
		if err := audit(ctx, tx, tenantID, actor, "merchant.root_rebind.request", m.ID, map[string]any{"rebind": id, "cause": cause, "verification": verification}); err != nil {
			return err
		}
		return s.rebindEvent(ctx, tx, tenantID, m.ID, cause, rebindRequested, nil)
	})
	if err != nil {
		return nil, err
	}
	return s.rebind(ctx, tenantID, id)
}

var errRootChanged = fmt.Errorf("%w: the merchant's root key just changed; read the merchant again", ErrConflict)

// rebindEvent tells the partner how far a replacement is. Its phones are told by what they
// can no longer do.
func (s *Service) rebindEvent(ctx context.Context, tx pgx.Tx, tenantID, merchantID, cause, status string, extra map[string]any) error {
	body := map[string]any{"id": merchantID, "object": "merchant", "cause": cause, "status": status}
	for k, v := range extra {
		body[k] = v
	}
	const alarm = " Se não foi você, avise o seu atendimento já."
	return s.tell(ctx, tx, tenantID, merchantID, "merchant.root_key_rebind", body, map[string]string{
		rebindRequested: "foi pedida a troca da chave principal da loja, que decide quais celulares vendem por ela." + alarm,
		rebindApproved:  "a troca da chave principal da loja foi aprovada, e falta o dono confirmar no celular." + alarm,
		rebindRejected:  "a troca da chave principal da loja foi recusada: continua valendo a de antes.",
		rebindCompleted: "a chave principal da loja foi trocada, e os saques ficam parados por enquanto." + alarm}[status])
}

// DecideRootRebind approves or rejects a replacement. The operator who asked for it can
// withdraw it (reject), never approve it. Approving a compromised key's replacement removes
// the key and every phone it authorized; a lost key's leaves them working until the new key
// lists the ones it keeps. Rejecting ends the freeze the request put in place, and brings
// back what was left of the one it took the place of.
func (s *Service) DecideRootRebind(ctx context.Context, tenantID, id string, approve bool, note, actor string) (*RootRebind, error) {
	if strings.TrimSpace(note) == "" {
		return nil, invalid("a note is required")
	}
	if actor == "" {
		return nil, invalid("an actor is required")
	}
	r, err := s.rebind(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	to := rebindRejected
	if approve {
		to = rebindApproved
		if strings.EqualFold(strings.TrimSpace(actor), strings.TrimSpace(r.RequestedBy)) {
			return nil, fmt.Errorf("%w: another operator has to approve what %s asked for", ErrConflict, r.RequestedBy)
		}
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The merchant's row first, as every change of its phones takes it.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM merchants WHERE id = $1 FOR UPDATE`, r.MerchantID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE root_rebinds SET status = $2, decided_by = $3, decided_at = $4, decision_note = $5 WHERE id = $1 AND status = 'requested'`,
			id, to, actor, s.cfg.Now(), note)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: the replacement is already %s", ErrConflict, r.Status)
		}
		detail := map[string]any{"rebind": id, "cause": r.Cause, "note": note, "requested_by": r.RequestedBy}
		if approve {
			// Codes handed out before the decision could enroll whoever holds the old key.
			if _, err := tx.Exec(ctx, `UPDATE enrollment_codes SET used_at = now() WHERE merchant_id = $1 AND used_at IS NULL`, r.MerchantID); err != nil {
				return err
			}
			if r.Cause == RootCompromised {
				n, err := s.revokeDevices(ctx, tx, tenantID, r.MerchantID, "", nil, Stop{By: StoppedByOperator, Reason: "root key compromised", Actor: actor})
				if err != nil {
					return err
				}
				detail["revoked_devices"] = n
				if _, err := tx.Exec(ctx, `UPDATE merchants SET root_pubkey = NULL, device_list = NULL, device_list_at = NULL WHERE id = $1`, r.MerchantID); err != nil {
					return err
				}
			}
		} else if r.Cause == RootCompromised {
			reason, until, err := s.holdLeft(ctx, tx, r.MerchantID)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE merchants SET payouts_frozen_reason = $3, payouts_frozen_until = $4 WHERE id = $1 AND payouts_frozen_reason = $2`,
				r.MerchantID, FrozenRootCompromised, reason, until); err != nil {
				return err
			}
		}
		action := map[bool]string{true: "merchant.root_rebind.approve", false: "merchant.root_rebind.reject"}[approve]
		if err := audit(ctx, tx, tenantID, actor, action, r.MerchantID, detail); err != nil {
			return err
		}
		return s.rebindEvent(ctx, tx, tenantID, r.MerchantID, r.Cause, to, nil)
	})
	if err != nil {
		return nil, err
	}
	return s.rebind(ctx, tenantID, id)
}

// holdLeft is the hold on money after a merchant's last completed replacement, while it still
// runs: nil when it is over, or there was none.
func (s *Service) holdLeft(ctx context.Context, tx pgx.Tx, merchantID string) (*string, *time.Time, error) {
	var changed *time.Time
	if err := tx.QueryRow(ctx, `SELECT max(completed_at) FROM root_rebinds WHERE merchant_id = $1`, merchantID).Scan(&changed); err != nil || changed == nil {
		return nil, nil, err
	}
	reason, until := FrozenRootChanged, changed.Add(s.cfg.RebindHold)
	if !s.cfg.Now().Before(until) {
		return nil, nil, nil
	}
	return &reason, &until, nil
}

// RootRebindCode issues the enrollment code for the phone that brings the new root key: for
// the representative an operator just identified, and nobody else. A new code voids the last.
func (s *Service) RootRebindCode(ctx context.Context, tenantID, id, actor string) (*EnrollmentCode, error) {
	r, err := s.rebind(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if r.Status != rebindApproved {
		return nil, fmt.Errorf("%w: a replacement gets its code once approved; this one is %s", ErrConflict, r.Status)
	}
	return s.newEnrollmentCode(ctx, tenantID, r.MerchantID, id, Order{Actor: actor})
}

// openRebind is a merchant's replacement in progress, nil when there is none.
func openRebind(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, merchantID string) (*RootRebind, error) {
	r := &RootRebind{MerchantID: merchantID}
	err := q.QueryRow(ctx, `SELECT id, cause, status FROM root_rebinds WHERE merchant_id = $1 AND status IN ('requested', 'approved')`, merchantID).Scan(&r.ID, &r.Cause, &r.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// blocksDevices says why a replacement in progress keeps phones from being added other than
// through its own code: the old key is not to be trusted, or no longer authorizes anything.
func (r *RootRebind) blocksDevices() error {
	switch {
	case r == nil:
		return nil
	case r.Status == rebindApproved:
		return fmt.Errorf("%w: the merchant's root key is being replaced; phones enroll with the code operations give out", ErrConflict)
	case r.Cause == RootCompromised:
		return fmt.Errorf("%w: the merchant's root key was reported compromised; no phone can be added until it is replaced", ErrConflict)
	}
	return nil
}

// completeRebind makes newRoot the merchant's root key: the phone that enrolled with the
// replacement's code signed its device list with it. Payouts wait RebindHold from now.
func (s *Service) completeRebind(ctx context.Context, tx pgx.Tx, tenantID, merchantID, id, newRoot, actor string) error {
	r, err := openRebind(ctx, tx, merchantID)
	if err != nil {
		return err
	}
	if r == nil || r.ID != id || r.Status != rebindApproved {
		return fmt.Errorf("%w: this replacement of the merchant's root key is no longer open", ErrConflict)
	}
	var used bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM root_rebinds WHERE merchant_id = $1 AND $2 IN (old_root, new_root))`, merchantID, newRoot).Scan(&used); err != nil {
		return err
	}
	if used {
		return invalid("authorization_event: the root key is being replaced; sign with a new one, not one the merchant already used")
	}
	now := s.cfg.Now()
	until := now.Add(s.cfg.RebindHold)
	if _, err := tx.Exec(ctx, `UPDATE root_rebinds SET status = 'completed', new_root = $2, completed_at = $3 WHERE id = $1`, id, newRoot, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE merchants SET root_pubkey = $2, payouts_frozen_reason = $3, payouts_frozen_until = $4 WHERE id = $1`,
		merchantID, newRoot, FrozenRootChanged, until); err != nil {
		return err
	}
	npub, _ := nostr.EncodeNpub(newRoot)
	freeze := PayoutFreeze{Reason: FrozenRootChanged, Until: until.UTC().Format(time.RFC3339)}
	if err := audit(ctx, tx, tenantID, actor, "merchant.root_rebind.complete", merchantID, map[string]any{"rebind": id, "cause": r.Cause, "root_npub": npub, "payouts_frozen_until": freeze.Until}); err != nil {
		return err
	}
	return s.rebindEvent(ctx, tx, tenantID, merchantID, r.Cause, rebindCompleted, map[string]any{"root_npub": npub, "payouts_frozen": freeze})
}

// pastRoots are the root keys a merchant's journals may still name: the one replaced lives on
// in entries a phone wrote before it learned of the change.
func (s *Service) pastRoots(ctx context.Context, merchantID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT old_root FROM root_rebinds WHERE merchant_id = $1 AND status IN ('approved', 'completed')`, merchantID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// MerchantRoot is what operators see about a merchant's root key and the phones it authorizes.
type MerchantRoot struct {
	Npub          string        `json:"npub,omitempty"`
	PayoutsFrozen *PayoutFreeze `json:"payouts_frozen,omitempty"`
	Devices       []Device      `json:"devices"`
	Rebinds       []RootRebind  `json:"rebinds"`
}

// MerchantRootKey loads it: active phones first, then the last twenty revoked.
func (s *Service) MerchantRootKey(ctx context.Context, tenantID, merchantID string) (*MerchantRoot, error) {
	m, err := s.GetMerchant(ctx, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	out := &MerchantRoot{Npub: m.RootNpub, PayoutsFrozen: m.PayoutsFrozen}
	if out.Devices, err = s.MerchantDevices(ctx, tenantID, m.ID); err != nil {
		return nil, err
	}
	out.Rebinds, err = s.RootRebinds(ctx, tenantID, m.ID)
	return out, err
}
