package payments

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/mobileauth"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// Attestor checks a device's platform attestation evidence (Android key attestation, Apple
// App Attest) and returns the integrity verdict and what the device may do. challenge is the
// one-time value the platform gave the phone, "" when it gave none. Production needs a real
// one; the sandbox records the evidence unverified.
type Attestor interface {
	Verify(ctx context.Context, platform, devicePubHex, challenge string, evidence map[string]any) (integrity map[string]any, capabilities []string, err error)
}

// SandboxAttestor accepts any evidence and says so.
type SandboxAttestor struct{}

// Verify implements Attestor.
func (SandboxAttestor) Verify(_ context.Context, platform, _, _ string, evidence map[string]any) (map[string]any, []string, error) {
	return map[string]any{"verdict": "unverified", "reason": "sandbox: attestation is recorded, not verified", "evidence_type": evidence["type"]},
		[]string{"sandbox_reader", "pix"}, nil
}

// Device is the API view of a merchant device (docs/02 §8.2).
type Device struct {
	ID           string         `json:"id"`
	Object       string         `json:"object"`
	MerchantID   string         `json:"merchant_id"`
	DeviceNpub   string         `json:"device_npub"`
	Platform     string         `json:"platform"`
	Label        string         `json:"label,omitempty"`
	Model        string         `json:"model,omitempty"`
	Status       string         `json:"status"`
	Integrity    map[string]any `json:"integrity"`
	Capabilities []string       `json:"capabilities"`
	TerminalID   string         `json:"terminal_id,omitempty"`
	CreatedAt    string         `json:"created_at"`
	// LastSeenAt is its last login.
	LastSeenAt string `json:"last_seen_at,omitempty"`
	// MessageKey is what its app gets the messages of the shop's other phones with, as long as its
	// device key vouches for it (docs/03 §4.6).
	MessageKey *mobileauth.MessageKey `json:"message_key,omitempty"`
	// Listed says whether the merchant's device list names it. A phone stopped while the list
	// still does waits for the root key: to be taken off, or brought back.
	Listed bool `json:"listed"`
	// RevokedBy is who stopped it (StoppedBy…), and RevokedByDevice the phone that asked: another
	// one of the merchant's, or itself when it was unpaired.
	RevokedAt       string `json:"revoked_at,omitempty"`
	RevokedBy       string `json:"revoked_by,omitempty"`
	RevokedByDevice string `json:"revoked_by_device,omitempty"`
}

// Who can stop a phone.
const (
	StoppedByRootKey  = "root_key" // a device list that no longer names it
	StoppedByDevice   = "device"   // another phone of the merchant's, or itself
	StoppedByPartner  = "partner"
	StoppedByOperator = "operator"
)

// Stop is who takes a phone out of its merchant, and why.
type Stop struct {
	By     string // StoppedBy…
	Device string // the phone that asks, with StoppedByDevice
	Reason string
	Actor  string // for the audit trail
}

// DeviceInput registers a device.
type DeviceInput struct {
	DeviceNpub         string         `json:"device_npub"`
	Platform           string         `json:"platform"`
	Model              string         `json:"model"`
	Attestation        map[string]any `json:"attestation"`
	AuthorizationEvent nostr.Event    `json:"authorization_event"`
}

func (s *Service) attestor() (Attestor, error) {
	if s.attest != nil {
		return s.attest, nil
	}
	if s.cfg.Env == "production" {
		return nil, fmt.Errorf("%w: device attestation verifier", ErrDisabled)
	}
	return SandboxAttestor{}, nil
}

// RegisterDevice binds a device key to a merchant. The request carries the merchant root
// key's kind 17710 device list, which must name the device and be newer than the list the
// platform holds. Devices missing from the new list are revoked at once, with their
// terminals and sessions. Each phone gets its own terminal ID.
func (s *Service) RegisterDevice(ctx context.Context, tenantID, merchantID string, in DeviceInput, actor string) (*Device, error) {
	return s.registerDevice(ctx, tenantID, merchantID, in, actor, nil)
}

// registerDevice also takes the enrollment code a phone registers itself with (nil without
// one): the list's signer becomes the root key when the merchant has none yet, and when the
// code belongs to an approved replacement of the one it had (rootkeys.go).
func (s *Service) registerDevice(ctx context.Context, tenantID, merchantID string, in DeviceInput, actor string, code *enrollmentCode) (*Device, error) {
	m, err := s.GetMerchant(ctx, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	if m.Status == MerchantClosed {
		return nil, fmt.Errorf("%w: merchant %s is closed", ErrMerchantInactive, m.ID)
	}
	root := m.rootPubHex
	switch {
	case code != nil && (root == "" || code.rebind != ""):
		root = in.AuthorizationEvent.PubKey
	case root == "":
		return nil, fmt.Errorf("%w: the merchant has no root key (root_npub); enroll the owner's phone first", ErrConflict)
	}
	now := s.cfg.Now()
	listed, err := mobileauth.VerifyDeviceList(&in.AuthorizationEvent, root, m.ID, now)
	if err != nil {
		return nil, invalid("authorization_event: %v", err)
	}
	pub, err := nostr.DecodeNpub(in.DeviceNpub)
	if err != nil {
		return nil, invalid("device_npub: %v", err)
	}
	var tag *mobileauth.DeviceTag
	for i := range listed {
		if listed[i].PubKey == pub {
			tag = &listed[i]
		}
	}
	if tag == nil {
		return nil, invalid("the device list does not name %s", in.DeviceNpub)
	}
	if in.Platform != tag.Platform {
		return nil, invalid("platform %q differs from the device list (%s)", in.Platform, tag.Platform)
	}
	att, err := s.attestor()
	if err != nil {
		return nil, err
	}
	var integrity map[string]any
	var caps []string
	challenge := "" // only a phone enrolling itself was given one
	if code != nil {
		challenge = code.challenge
	}
	if len(in.Attestation) == 0 && s.strictAttestation() {
		// A phone the owner adds by its npub sends nothing here: it attests at its first login.
		integrity, caps = map[string]any{"verdict": "pending", "reason": "attests at its first login"}, []string{}
	} else if integrity, caps, err = att.Verify(ctx, in.Platform, pub, challenge, in.Attestation); err != nil {
		return nil, invalid("attestation: %v", err)
	}
	evJSON, _ := json.Marshal(in.AuthorizationEvent)
	integrityJSON, _ := json.Marshal(map[string]any{"verdict": integrity, "capabilities": caps})
	attJSON, _ := json.Marshal(in.Attestation)
	stillListed := make([]string, len(listed))
	for i, d := range listed {
		stillListed[i] = d.PubKey
	}
	var deviceID string
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var heldAt *int64
		var heldID, heldRoot string
		if err := tx.QueryRow(ctx, `SELECT device_list_at, COALESCE(device_list->>'id', ''), COALESCE(root_pubkey, '') FROM merchants WHERE id = $1 FOR UPDATE`, m.ID).Scan(&heldAt, &heldID, &heldRoot); err != nil {
			return err
		}
		if code != nil && code.rebind != "" {
			if err := s.completeRebind(ctx, tx, tenantID, m.ID, code.rebind, root, actor); err != nil {
				return err
			}
			heldAt = nil // the new key's first list follows none of the old key's
		} else if heldRoot != m.rootPubHex {
			// Another phone brought the root key, or it was replaced, since the merchant was read.
			return errRootChanged
		} else if r, err := openRebind(ctx, tx, m.ID); err != nil {
			return err
		} else if err := r.blocksDevices(); err != nil {
			return err
		}
		switch {
		case heldAt == nil:
		case in.AuthorizationEvent.CreatedAt < *heldAt, in.AuthorizationEvent.CreatedAt == *heldAt && in.AuthorizationEvent.ID != heldID:
			return fmt.Errorf("%w: a newer device list (created_at %d) is already in force", ErrConflict, *heldAt)
		}
		if _, err := tx.Exec(ctx, `UPDATE merchants SET device_list = $2, device_list_at = $3, root_pubkey = COALESCE(root_pubkey, $4) WHERE id = $1`,
			m.ID, evJSON, in.AuthorizationEvent.CreatedAt, root); err != nil {
			return err
		}
		// Devices the root key dropped from the list lose access now (docs/03 §4.2 rule 2).
		revoked, err := s.revokeDevices(ctx, tx, tenantID, m.ID, "", stillListed, Stop{By: StoppedByRootKey, Actor: actor})
		if err != nil {
			return err
		}
		// The phone may be selling already: the owner's own, when it sends a list with another one
		// taken off. Nothing about it changes, and what it attested stands unless it attests anew.
		var known bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM devices WHERE merchant_id = $1 AND pubkey = $2 AND status = 'active')`, m.ID, pub).Scan(&known); err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `INSERT INTO devices (id, tenant_id, merchant_id, pubkey, platform, label, model, integrity, attestation)
			VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), NULLIF($7, ''), $8, $9)
			ON CONFLICT (merchant_id, pubkey) DO UPDATE SET status = 'active', revoked_at = NULL, revoked_by = NULL, revoked_by_device = NULL, revoked_reason = NULL,
				platform = EXCLUDED.platform, label = EXCLUDED.label, model = COALESCE(EXCLUDED.model, devices.model),
				integrity = CASE WHEN $10 THEN devices.integrity ELSE EXCLUDED.integrity END,
				attestation = CASE WHEN $10 THEN devices.attestation ELSE EXCLUDED.attestation END,
				app_attest_counter = CASE WHEN $10 THEN devices.app_attest_counter END
			RETURNING id`, ids.New("dev"), tenantID, m.ID, pub, tag.Platform, tag.Label, in.Model, integrityJSON, attJSON, known && len(in.Attestation) == 0).Scan(&deviceID)
		if err != nil {
			return err
		}
		// One terminal per phone, created on first registration and revived on re-registration.
		var terminal *string
		if err := tx.QueryRow(ctx, `SELECT terminal_id FROM devices WHERE id = $1`, deviceID).Scan(&terminal); err != nil {
			return err
		}
		if terminal == nil && tag.Platform != "web" {
			for i := 0; ; i++ {
				u := ids.ULID()
				tid := "T" + u[len(u)-7:]
				res, err := tx.Exec(ctx, `INSERT INTO terminals (id, tenant_id, merchant_id, type, device_id) VALUES ($1, $2, $3, 'mpoc_cots', $4) ON CONFLICT (id) DO NOTHING`,
					tid, tenantID, m.ID, deviceID)
				if err != nil {
					return err
				}
				if res.RowsAffected() == 1 {
					terminal = &tid
					break
				}
				if i == 4 {
					return errors.New("could not allocate a terminal ID")
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE devices SET terminal_id = $2 WHERE id = $1`, deviceID, *terminal); err != nil {
				return err
			}
		} else if terminal != nil {
			if _, err := tx.Exec(ctx, `UPDATE terminals SET status = 'active', revoked_at = NULL, revoked_reason = NULL WHERE id = $1 AND revoked_reason = $2`, *terminal, revokedWithDevice); err != nil {
				return err
			}
		}
		action := "device.register"
		if known {
			action = "device.list"
		}
		if err := audit(ctx, tx, tenantID, actor, action, deviceID, map[string]any{"merchant_id": m.ID, "platform": tag.Platform, "revoked": revoked}); err != nil || known {
			return err
		}
		return s.tell(ctx, tx, tenantID, m.ID, "device.registered", map[string]any{"id": deviceID, "object": "device", "merchant_id": m.ID},
			"um aparelho novo pode vender pela loja: "+cmp.Or(tag.Label, in.Model, tag.Platform)+". Se não foi você, avise o seu atendimento já.")
	})
	if err != nil {
		return nil, err
	}
	return s.GetDevice(ctx, tenantID, deviceID)
}

// revokedWithDevice is why a terminal was revoked when only its phone was: adding the phone
// again brings the terminal back.
const revokedWithDevice = "device removed from the device list"

// StopDevice takes a phone out of its merchant at once, whatever the merchant's device list says
// (docs/03 §4.2): its sessions end, its terminal takes no more sales, and the enrollment codes it
// made are void. merchantID is empty when operations ask.
//
// Stopped from another phone, it also makes the merchant's money wait for the root key (stopFreeze):
// somebody who got hold of one unlocked phone cannot shut the others out and empty the account
// before the owner, or the partner, does something about it.
func (s *Service) StopDevice(ctx context.Context, tenantID, merchantID, deviceID string, by Stop) (*Device, error) {
	if by.Reason = strings.TrimSpace(by.Reason); by.Reason == "" || utf8.RuneCountInString(by.Reason) > 200 {
		return nil, invalid("a reason is required, of 200 characters at most")
	}
	d, err := s.GetDevice(ctx, tenantID, deviceID)
	if err != nil {
		return nil, err
	}
	if merchantID != "" && d.MerchantID != merchantID {
		return nil, ErrNotFound
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The merchant's row first, as every change of its phones takes it.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM merchants WHERE id = $1 FOR UPDATE`, d.MerchantID); err != nil {
			return err
		}
		if by.Device != "" { // two phones stopping each other: the first one did
			var active bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM devices WHERE id = $1 AND merchant_id = $2 AND status = 'active')`, by.Device, d.MerchantID).Scan(&active); err != nil {
				return err
			}
			if !active {
				return fmt.Errorf("%w: this device was revoked", mobileauth.ErrUnauthorized)
			}
		}
		n, err := s.revokeDevices(ctx, tx, tenantID, d.MerchantID, d.ID, nil, by)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: the device is already revoked", ErrConflict)
		}
		return audit(ctx, tx, tenantID, by.Actor, "device.revoke", d.ID, map[string]any{"merchant_id": d.MerchantID, "reason": by.Reason})
	})
	if err != nil {
		return nil, err
	}
	return s.GetDevice(ctx, tenantID, d.ID)
}

// revokeDevices revokes a merchant's active device only, or without one those whose keys keep does
// not name, with their sessions, terminals and unused enrollment codes. It returns how many.
func (s *Service) revokeDevices(ctx context.Context, tx pgx.Tx, tenantID, merchantID, only string, keep []string, by Stop) (int, error) {
	if keep == nil {
		keep = []string{} // NULL would keep every device
	}
	now := s.cfg.Now()
	rows, err := tx.Query(ctx, `UPDATE devices SET status = 'revoked', revoked_at = $4, revoked_by = $5, revoked_by_device = NULLIF($6, ''), revoked_reason = NULLIF($7, '')
		WHERE merchant_id = $1 AND status = 'active' AND CASE WHEN $2 = '' THEN NOT (pubkey = ANY($3)) ELSE id = $2 END
		RETURNING id, COALESCE(terminal_id, ''), COALESCE(label, model, platform)`, merchantID, only, keep, now, by.By, by.Device, by.Reason)
	if err != nil {
		return 0, err
	}
	type gone struct{ ID, Terminal, Name string }
	revoked, err := pgx.CollectRows(rows, pgx.RowToStructByPos[gone])
	if err != nil {
		return 0, err
	}
	for _, g := range revoked {
		if _, err := tx.Exec(ctx, `UPDATE sessions SET revoked_at = now() WHERE device_id = $1 AND revoked_at IS NULL`, g.ID); err != nil {
			return 0, err
		}
		// A code it made a moment ago would enroll another phone in its place.
		if _, err := tx.Exec(ctx, `UPDATE enrollment_codes SET used_at = now() WHERE merchant_id = $1 AND created_by = 'device:' || $2 AND used_at IS NULL`, merchantID, g.ID); err != nil {
			return 0, err
		}
		if err := s.endSchedulesOf(ctx, tx, merchantID, g.ID); err != nil {
			return 0, err
		}
		if g.Terminal != "" {
			// Only an active terminal: one already revoked (lost, forked journal) or frozen
			// by a risk review keeps its state, which re-adding the phone must not undo.
			if _, err := tx.Exec(ctx, `UPDATE terminals SET status = 'revoked', revoked_at = now(), revoked_reason = $2 WHERE id = $1 AND status = 'active'`, g.Terminal, revokedWithDevice); err != nil {
				return 0, err
			}
		}
		if err := s.tellStopped(ctx, tx, tenantID, merchantID, g.ID, g.Name, by, now); err != nil {
			return 0, err
		}
	}
	return len(revoked), nil
}

// tellStopped says that a phone no longer sells for a merchant, and who stopped it.
func (s *Service) tellStopped(ctx context.Context, tx pgx.Tx, tenantID, merchantID, deviceID, name string, by Stop, now time.Time) error {
	data := map[string]any{"id": deviceID, "object": "device", "merchant_id": merchantID, "revoked_by": by.By}
	text := "um aparelho não vende mais pela loja: " + name + "."
	switch {
	case by.By == StoppedByDevice && by.Device == deviceID:
		text = "um aparelho saiu da loja e não vende mais por ela: " + name + "."
	case by.By == StoppedByDevice:
		var other string
		var listed bool
		if err := tx.QueryRow(ctx, `SELECT (SELECT COALESCE(label, model, platform) FROM devices WHERE id = $1), `+listedDevice+` FROM devices WHERE id = $2`, by.Device, deviceID).Scan(&other, &listed); err != nil {
			return err
		}
		data["revoked_by_device"] = by.Device
		text += " Quem o retirou foi outro aparelho da loja: " + other + "."
		if listed {
			until := now.Add(s.cfg.RebindHold)
			data["payouts_frozen"] = PayoutFreeze{Reason: FrozenDeviceStopped, Until: until.UTC().Format(time.RFC3339)}
			text += " Os saques esperam o dono confirmar na aba Aparelhos, ou até " + deadline(until) + ". Se não foi ninguém da loja, avise o seu atendimento já."
		}
	case by.By != StoppedByRootKey:
		text += " Quem o retirou foi o seu atendimento."
	}
	return s.tell(ctx, tx, tenantID, merchantID, "device.revoked", data, text)
}

// listedDevice is whether the merchant's device list names the row of devices at hand.
const listedDevice = `EXISTS (SELECT 1 FROM merchants m WHERE m.id = devices.merchant_id AND m.device_list->'tags' @> jsonb_build_array(jsonb_build_array('device', devices.pubkey::text)))`

const deviceCols = `id, merchant_id, pubkey, platform, COALESCE(label, ''), COALESCE(model, ''), status, integrity, COALESCE(terminal_id, ''), created_at,
	app_seen_at, revoked_at, COALESCE(revoked_by, ''), COALESCE(revoked_by_device, ''), CASE WHEN status = 'active' THEN message_key END, ` + listedDevice

// GetDevice loads a device.
func (s *Service) GetDevice(ctx context.Context, tenantID, id string) (*Device, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+deviceCols+` FROM devices WHERE tenant_id = $1 AND id = $2`, tenantID, id)
	if err != nil {
		return nil, err
	}
	d, err := pgx.CollectExactlyOneRow(rows, s.scanDevice)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// MerchantDevices lists a merchant's phones: the ones that sell, newest first, then the last twenty
// that no longer do.
func (s *Service) MerchantDevices(ctx context.Context, tenantID, merchantID string) ([]Device, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+deviceCols+` FROM devices WHERE tenant_id = $1 AND merchant_id = $2
		ORDER BY status, COALESCE(revoked_at, created_at) DESC, id LIMIT $3`, tenantID, merchantID, mobileauth.MaxDevices+20)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, s.scanDevice)
	if out == nil {
		out = []Device{}
	}
	return out, err
}

func (s *Service) scanDevice(row pgx.CollectableRow) (Device, error) {
	d := Device{Object: "device"}
	var pub string
	var integrity, message []byte
	var created time.Time
	var seen, revoked *time.Time
	if err := row.Scan(&d.ID, &d.MerchantID, &pub, &d.Platform, &d.Label, &d.Model, &d.Status, &integrity, &d.TerminalID, &created,
		&seen, &revoked, &d.RevokedBy, &d.RevokedByDevice, &message, &d.Listed); err != nil {
		return d, err
	}
	var v struct {
		Verdict      map[string]any `json:"verdict"`
		Capabilities []string       `json:"capabilities"`
	}
	_ = json.Unmarshal(integrity, &v)
	d.Integrity, d.Capabilities = v.Verdict, v.Capabilities
	d.DeviceNpub, _ = nostr.EncodeNpub(pub)
	d.CreatedAt = created.UTC().Format(time.RFC3339)
	if seen != nil {
		d.LastSeenAt = seen.UTC().Format(time.RFC3339)
	}
	if revoked != nil {
		d.RevokedAt = revoked.UTC().Format(time.RFC3339)
	}
	var k mobileauth.MessageKey
	if json.Unmarshal(message, &k) == nil && k.Verify(pub, s.cfg.Now()) == nil {
		d.MessageKey = &k
	}
	return d, nil
}

// ---------------------------------------------------------------- enrollment codes

// EnrollmentCode lets one phone enroll itself for a merchant.
type EnrollmentCode struct {
	Code       string `json:"code"`
	MerchantID string `json:"merchant_id"`
	ExpiresAt  string `json:"expires_at"`
}

// EnrollmentTTL is how long an enrollment code is valid.
const EnrollmentTTL = 15 * time.Minute

// CreateEnrollmentCode issues a single-use code for a merchant's next phone. While the
// merchant's root key is replaced, only the replacement's own code enrolls one.
func (s *Service) CreateEnrollmentCode(ctx context.Context, tenantID, merchantID string, by Order) (*EnrollmentCode, error) {
	m, err := s.GetMerchant(ctx, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	if m.Status == MerchantClosed {
		return nil, fmt.Errorf("%w: merchant %s is closed", ErrMerchantInactive, m.ID)
	}
	if r, err := openRebind(ctx, s.pool, m.ID); err != nil {
		return nil, err
	} else if err := r.blocksDevices(); err != nil {
		return nil, err
	}
	return s.newEnrollmentCode(ctx, tenantID, m.ID, "", by)
}

// newEnrollmentCode makes a single-use code (12 base-32 characters, 60 bits), of which only
// the hash is stored. A replacement's code voids the one before it.
func (s *Service) newEnrollmentCode(ctx context.Context, tenantID, merchantID, rebind string, by Order) (*EnrollmentCode, error) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	enc := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw)[:12]
	code := enc[:4] + "-" + enc[4:8] + "-" + enc[8:]
	exp := s.cfg.Now().Add(EnrollmentTTL)
	challenge, err := newAttestationChallenge()
	if err != nil {
		return nil, err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		detail := map[string]any{"expires_at": exp.UTC().Format(time.RFC3339)}
		if rebind != "" {
			detail["rebind"] = rebind
			if _, err := tx.Exec(ctx, `UPDATE enrollment_codes SET used_at = now() WHERE rebind_id = $1 AND used_at IS NULL`, rebind); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO enrollment_codes (code_hash, tenant_id, merchant_id, expires_at, created_by, rebind_id, attestation_challenge) VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), $7)`,
			hashCode(code), tenantID, merchantID, exp, by.Actor, rebind, challenge); err != nil {
			return err
		}
		return audit(ctx, tx, tenantID, by.Actor, "enrollment_code.create", merchantID, by.detail(detail))
	})
	if err != nil {
		return nil, err
	}
	return &EnrollmentCode{Code: code, MerchantID: merchantID, ExpiresAt: exp.UTC().Format(time.RFC3339)}, nil
}

// readAloud undoes what people do to a code they read or hear. Base 32 has no 0, 1 or 8, so
// one of them is always the letter it looks like.
var readAloud = strings.NewReplacer("-", "", " ", "", "0", "O", "1", "I", "8", "B")

func hashCode(code string) string {
	norm := readAloud.Replace(strings.ToUpper(code))
	h := sha256.Sum256([]byte("enrollment:" + norm))
	return hex.EncodeToString(h[:])
}

// Enrollment is what the app learns from a valid code before it builds the device list.
type Enrollment struct {
	MerchantID string `json:"merchant_id"`
	TradeName  string `json:"trade_name"`
	RootNpub   string `json:"root_npub,omitempty"` // empty: this phone creates the merchant's root key
	ExpiresAt  string `json:"expires_at"`
	// AttestationChallenge is what an iPhone attests, with its device key (docs/05 §3.6).
	AttestationChallenge string `json:"attestation_challenge"`
	// Devices are the merchant's phones now. An owner's new phone (with the root key they
	// wrote down, or bringing the one that replaces it) signs a list that keeps some of them.
	Devices []EnrolledDevice `json:"devices,omitempty"`
}

// EnrolledDevice is a phone as a device list names it.
type EnrolledDevice struct {
	DeviceNpub string `json:"device_npub"`
	Platform   string `json:"platform"`
	Label      string `json:"label,omitempty"`
}

// enrollmentCode is an unused, unexpired code: whose it is, the root key replacement it
// completes, if any, and the challenge an iPhone attests with it.
type enrollmentCode struct {
	tenant, merchant, rebind, challenge string
	expires                             time.Time
}

func (s *Service) enrollmentCode(ctx context.Context, code string) (*enrollmentCode, error) {
	c := &enrollmentCode{}
	err := s.pool.QueryRow(ctx, `SELECT tenant_id::text, merchant_id, COALESCE(rebind_id, ''), COALESCE(attestation_challenge, ''), expires_at FROM enrollment_codes WHERE code_hash = $1 AND used_at IS NULL AND expires_at > $2`,
		hashCode(code), s.cfg.Now()).Scan(&c.tenant, &c.merchant, &c.rebind, &c.challenge, &c.expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: unknown, used or expired enrollment code", mobileauth.ErrUnauthorized)
	}
	return c, err
}

// LookupEnrollment tells a phone what it needs to enroll with a code.
func (s *Service) LookupEnrollment(ctx context.Context, code string) (*Enrollment, error) {
	c, err := s.enrollmentCode(ctx, code)
	if err != nil {
		return nil, err
	}
	m, err := s.GetMerchant(ctx, c.tenant, c.merchant)
	if err != nil {
		return nil, err
	}
	e := &Enrollment{MerchantID: m.ID, TradeName: m.TradeName, RootNpub: m.RootNpub, ExpiresAt: c.expires.UTC().Format(time.RFC3339), AttestationChallenge: c.challenge}
	if c.rebind != "" {
		e.RootNpub = "" // this phone brings the new one
	}
	rows, err := s.pool.Query(ctx, `SELECT `+deviceCols+` FROM devices WHERE merchant_id = $1 AND status = 'active' ORDER BY created_at`, m.ID)
	if err != nil {
		return nil, err
	}
	devices, err := pgx.CollectRows(rows, s.scanDevice)
	for _, d := range devices {
		e.Devices = append(e.Devices, EnrolledDevice{DeviceNpub: d.DeviceNpub, Platform: d.Platform, Label: d.Label})
	}
	return e, err
}

// Enroll registers the phone presenting an enrollment code and spends the code. On the
// merchant's first enrollment, and with the code of an approved root key replacement, the
// device list's signer becomes the merchant's root key.
func (s *Service) Enroll(ctx context.Context, code string, in DeviceInput) (*Device, error) {
	c, err := s.enrollmentCode(ctx, code)
	if err != nil {
		return nil, err
	}
	// Spend the code first so two phones racing with it cannot both enroll.
	tag, err := s.pool.Exec(ctx, `UPDATE enrollment_codes SET used_at = now() WHERE code_hash = $1 AND used_at IS NULL`, hashCode(code))
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, fmt.Errorf("%w: the enrollment code was just used", mobileauth.ErrUnauthorized)
	}
	d, err := s.registerDevice(ctx, c.tenant, c.merchant, in, "enrollment:"+hashCode(code)[:12], c)
	if err != nil {
		// Give the code back when the request was wrong, so the owner can fix it and retry.
		_, _ = s.pool.Exec(ctx, `UPDATE enrollment_codes SET used_at = NULL WHERE code_hash = $1`, hashCode(code))
		return nil, err
	}
	return d, nil
}

// ---------------------------------------------------------------- sessions

// Session is the API view of a new session (docs/02 §3.2).
type Session struct {
	Token      string `json:"session_token"`
	TokenType  string `json:"token_type"`
	ExpiresIn  int    `json:"expires_in"`
	MerchantID string `json:"merchant_id"`
	DeviceID   string `json:"device_id"`
	TerminalID string `json:"terminal_id,omitempty"`
	AccountID  string `json:"account_id"`
	// RootNpub is the merchant's root key now: a phone that outlived a change of it names
	// the new one in its journal from here on.
	RootNpub string   `json:"root_npub,omitempty"`
	Scopes   []string `json:"scopes"`
	// Relays are where the shop's phones reach each other (docs/03 §4.6).
	Relays []string `json:"relays,omitempty"`
	// Restrictions are what this version of the app may not do (versions.go): no_card.
	Restrictions []string `json:"restrictions,omitempty"`
}

// SessionScopes are what a merchant app may do.
var SessionScopes = []string{"payments:write", "payments:read", "refunds:write", "accounts:read", "settlements:read", "payouts:write", "assets:read", "assets:write"}

// SessionTTL is a session's lifetime.
const SessionTTL = 15 * time.Minute

// ConsumeNonce accepts a one-time value (a NIP-98 event ID, a DPoP jti) once across all
// replicas, for ttl.
func (s *Service) ConsumeNonce(ctx context.Context, nonce string, ttl time.Duration) (bool, error) {
	tag, err := s.pool.Exec(ctx, `INSERT INTO auth_nonces (nonce, expires_at) VALUES ($1, $2) ON CONFLICT (nonce) DO NOTHING`, nonce, s.cfg.Now().Add(ttl))
	return err == nil && tag.RowsAffected() == 1, err
}

// LoginInput is a login whose NIP-98 event was verified.
type LoginInput struct {
	Event    *nostr.Event
	DeviceID string // "" for the device's newest merchant
	DPoPJWK  mobileauth.JWK
	Evidence map[string]any // its attestation, when the last login was refused for lack of it
	// MessageKey is what the app gets its shop's messages with from now on; nil when it takes none.
	MessageKey *mobileauth.MessageKey
	// Client is what the phone runs (GoonersPay-App): it is kept with the device, and a
	// stopped version is refused.
	Client string
	// Body is the request as received, which Assertion signs on an iPhone attested with App
	// Attest (App-Attest-Assertion).
	Body, Assertion []byte
}

// Login turns a verified NIP-98 login event into a session bound to the DPoP key. The
// signer must be an active, registered device of a merchant that is not closed.
func (s *Service) Login(ctx context.Context, in LoginInput) (*Session, error) {
	ev, deviceID, jwk, client := in.Event, in.DeviceID, in.DPoPJWK, in.Client
	if _, err := jwk.PublicKey(); err != nil {
		return nil, err
	}
	var message []byte
	if in.MessageKey != nil {
		if err := in.MessageKey.Verify(ev.PubKey, s.cfg.Now()); err != nil {
			return nil, invalid("message_key: %v", err)
		}
		message, _ = json.Marshal(in.MessageKey)
	}
	if ok, err := s.ConsumeNonce(ctx, "nip98:"+ev.ID, 2*mobileauth.MaxSkew); err != nil || !ok {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: this login event was already used", mobileauth.ErrUnauthorized)
	}
	var tenantID, merchantID, terminal, account, platform, root string
	var integrityJSON []byte
	err := s.pool.QueryRow(ctx, `SELECT d.id, d.tenant_id::text, d.merchant_id, COALESCE(d.terminal_id, ''), m.account_id, d.platform, d.integrity, COALESCE(m.root_pubkey, '')
		FROM devices d JOIN merchants m ON m.id = d.merchant_id
		WHERE d.pubkey = $1 AND ($2 = '' OR d.id = $2) AND d.status = 'active' AND m.status <> 'closed' ORDER BY d.created_at DESC LIMIT 1`,
		ev.PubKey, deviceID).Scan(&deviceID, &tenantID, &merchantID, &terminal, &account, &platform, &integrityJSON, &root)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notActive(ctx, ev.PubKey, deviceID)
	}
	if err != nil {
		return nil, err
	}
	if len(clientComponents(client)) == 0 {
		client = "" // unreadable: as if it had not said
	}
	if _, err := s.pool.Exec(ctx, `UPDATE devices SET app_versions = NULLIF($2, ''), app_seen_at = $3 WHERE id = $1`, deviceID, client, s.cfg.Now()); err != nil {
		return nil, err
	}
	restrictions, err := s.restrictions(ctx, client)
	if err != nil {
		return nil, err
	}
	var stored struct {
		Verdict map[string]any `json:"verdict"`
	}
	_ = json.Unmarshal(integrityJSON, &stored)
	if s.strictAttestation() && stored.Verdict["verdict"] != "verified" {
		if len(in.Evidence) == 0 {
			return nil, s.requireAttestation(ctx, deviceID)
		}
		challenge, err := s.spendChallenge(ctx, deviceID)
		if err != nil {
			return nil, err
		}
		verdict, caps, err := s.attest.Verify(ctx, platform, ev.PubKey, challenge, in.Evidence)
		if err != nil {
			return nil, fmt.Errorf("%w: attestation: %v", mobileauth.ErrUnauthorized, err)
		}
		b, _ := json.Marshal(map[string]any{"verdict": verdict, "capabilities": caps})
		ab, _ := json.Marshal(in.Evidence)
		if _, err := s.pool.Exec(ctx, `UPDATE devices SET integrity = $2, attestation = $3, app_attest_counter = NULL WHERE id = $1`, deviceID, b, ab); err != nil {
			return nil, err
		}
		stored.Verdict = verdict
	} else if err := s.CheckAssertion(ctx, tenantID, deviceID, in.Body, in.Assertion); err != nil {
		// An iPhone signs each later login, DPoP key included, with the key Apple attested.
		return nil, err
	}
	// A device whose DPoP key was attested in hardware (Android) logs in with that key only.
	// Either way a copied device key alone cannot open a session from another phone.
	if jkt, _ := stored.Verdict["dpop_jkt"].(string); jkt != "" && jkt != jwk.Thumbprint() {
		return nil, fmt.Errorf("%w: the DPoP key is not the device's attested hardware key", mobileauth.ErrUnauthorized)
	}
	// One session for each device key: a copy of it that logs in puts the phone out, which puts the
	// copy out in turn, and the shop notices. The one before has a minute to finish what it is doing.
	token := randomToken(s.cfg.Env)
	if _, err := s.pool.Exec(ctx, `WITH before AS (UPDATE sessions SET expires_at = $9 WHERE device_id = $5 AND revoked_at IS NULL AND expires_at > $9),
			hears AS (UPDATE devices SET message_key = $10 WHERE id = $5)
		INSERT INTO sessions (token_hash, id, tenant_id, merchant_id, device_id, jkt, scopes, expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		hashToken(token), ids.New("ses"), tenantID, merchantID, deviceID, jwk.Thumbprint(), SessionScopes, s.cfg.Now().Add(SessionTTL), s.cfg.Now().Add(time.Minute), message); err != nil {
		return nil, err
	}
	sess := &Session{Token: token, TokenType: "DPoP", ExpiresIn: int(SessionTTL.Seconds()), MerchantID: merchantID, DeviceID: deviceID,
		TerminalID: terminal, AccountID: account, Scopes: SessionScopes, Relays: s.cfg.PublicRelays, Restrictions: restrictions}
	if root != "" {
		sess.RootNpub, _ = nostr.EncodeNpub(root)
	}
	return sess, nil
}

// DeviceStopped refuses the login of a phone that was taken out of its merchant. The phone signed
// it, so it is told when and by whom (StoppedBy…, empty when that was not kept).
type DeviceStopped struct {
	At time.Time
	By string
}

func (e *DeviceStopped) Error() string {
	return fmt.Sprintf("%v: the signing key is not an active device: it was revoked on %s", mobileauth.ErrUnauthorized, e.At.UTC().Format(time.RFC3339))
}

// Unwrap makes it an ErrUnauthorized.
func (e *DeviceStopped) Unwrap() error { return mobileauth.ErrUnauthorized }

// notActive says why a key opens no session: nobody added it to a merchant, or it was taken out.
func (s *Service) notActive(ctx context.Context, pub, deviceID string) error {
	stopped := &DeviceStopped{}
	err := s.pool.QueryRow(ctx, `SELECT revoked_at, COALESCE(revoked_by, '') FROM devices WHERE pubkey = $1 AND ($2 = '' OR id = $2) AND status = 'revoked' AND revoked_at IS NOT NULL
		ORDER BY revoked_at DESC LIMIT 1`, pub, deviceID).Scan(&stopped.At, &stopped.By)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: the signing key is not an active device", mobileauth.ErrUnauthorized)
	}
	if err != nil {
		return err
	}
	return stopped
}

// SessionInfo is an authenticated session.
type SessionInfo struct {
	ID, TenantID, MerchantID, DeviceID, DevicePub, TerminalID, JKT string
	Scopes                                                         []string
	// Forked says that the phone signed two different journals (docs/03 §7.1): its key may have been
	// copied, and what it signs proves nothing until it is paired anew, with another key.
	Forked bool
}

// SessionByToken finds a live session whose device is still active.
func (s *Service) SessionByToken(ctx context.Context, token string) (*SessionInfo, error) {
	si := &SessionInfo{}
	err := s.pool.QueryRow(ctx, `SELECT s.id, s.tenant_id::text, s.merchant_id, s.device_id, d.pubkey, COALESCE(d.terminal_id, ''), s.jkt, s.scopes,
			EXISTS (SELECT 1 FROM journal_forks f WHERE f.device_id = d.id)
		FROM sessions s JOIN devices d ON d.id = s.device_id JOIN merchants m ON m.id = s.merchant_id
		WHERE s.token_hash = $1 AND s.revoked_at IS NULL AND s.expires_at > $2 AND d.status = 'active' AND m.status <> 'closed'`,
		hashToken(token), s.cfg.Now()).Scan(&si.ID, &si.TenantID, &si.MerchantID, &si.DeviceID, &si.DevicePub, &si.TerminalID, &si.JKT, &si.Scopes, &si.Forked)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: unknown, expired or revoked session", mobileauth.ErrUnauthorized)
	}
	return si, err
}

// IdempotencyTTL is how long an Idempotency-Key and the response to its request are kept
// (docs/02 §1.4). Some responses carry a secret shown only once, so not longer.
const IdempotencyTTL = 24 * time.Hour

// PurgeAuthState removes expired nonces, sessions expired for a day, and expired idempotency
// keys with their stored responses.
func (s *Service) PurgeAuthState(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM auth_nonces WHERE expires_at < now()`); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM idempotency_keys WHERE created_at < now() - make_interval(secs => $1)`, IdempotencyTTL.Seconds()); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE expires_at < now() - interval '1 day'`)
	return err
}

func randomToken(env string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	var sb strings.Builder
	if env == "production" {
		sb.WriteString("sess_live_")
	} else {
		sb.WriteString("sess_test_")
	}
	for i := 0; i < 32; i++ {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		sb.WriteByte(alphabet[n.Int64()])
	}
	return sb.String()
}

func hashToken(t string) string { h := sha256.Sum256([]byte(t)); return hex.EncodeToString(h[:]) }
