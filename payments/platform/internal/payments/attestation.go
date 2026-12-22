package payments

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/attest"
	"github.com/monolito123/Gooners/payments/platform/internal/mobileauth"
)

// StrictAttestor is an Attestor whose verdict is enforced: devices without verified
// evidence must attest at their first login, and their sessions use the attested key.
type StrictAttestor interface {
	Attestor
	Strict() bool
}

// VerifyingAttestor verifies Apple App Attest (iOS) and Android hardware key attestation
// offline, against the roots and app identities the operator configures.
type VerifyingAttestor struct {
	AppAttest      *attest.AppAttestConfig
	KeyAttestation *attest.KeyAttestationConfig
}

// Strict implements StrictAttestor.
func (VerifyingAttestor) Strict() bool { return true }

func evidenceString(e map[string]any, k string) string { s, _ := e[k].(string); return s }

// Verify implements Attestor. Android's evidence needs no challenge: the attested key signs
// every request of the device's sessions, so a captured chain is useless without it.
func (a VerifyingAttestor) Verify(_ context.Context, platform, devicePubHex, challenge string, e map[string]any) (map[string]any, []string, error) {
	switch typ := evidenceString(e, "type"); {
	case typ == "app_attest" && platform == "ios" && a.AppAttest != nil:
		keyID, err1 := base64.StdEncoding.DecodeString(evidenceString(e, "key_id"))
		obj, err2 := base64.StdEncoding.DecodeString(evidenceString(e, "attestation"))
		if err1 != nil || err2 != nil {
			return nil, nil, fmt.Errorf("app_attest: key_id and attestation are base64")
		}
		if challenge == "" {
			return nil, nil, fmt.Errorf("app_attest: only over the platform's one-time challenge: an enrollment code's, or the one a login refused with attestation_required brings")
		}
		clientData := attest.AppAttestClientData(devicePubHex, challenge)
		if evidenceString(e, "client_data") != clientData {
			return nil, nil, fmt.Errorf("app_attest: the client data must be the device key and the platform's challenge")
		}
		res, err := attest.VerifyAppAttest(*a.AppAttest, keyID, obj, []byte(clientData))
		if err != nil {
			return nil, nil, err
		}
		return map[string]any{"verdict": "verified", "method": "app_attest", "environment": res.Environment,
			"app_attest_key": base64.StdEncoding.EncodeToString(res.PublicKey)}, []string{"tap_to_pay", "pix"}, nil
	case typ == "android_key_attestation" && platform == "android" && a.KeyAttestation != nil:
		raw, _ := e["certificate_chain"].([]any)
		chain := make([][]byte, 0, len(raw))
		for _, c := range raw {
			s, _ := c.(string)
			der, err := base64.StdEncoding.DecodeString(s)
			if err != nil {
				return nil, nil, fmt.Errorf("android_key_attestation: certificates are base64 DER")
			}
			chain = append(chain, der)
		}
		res, err := attest.VerifyKeyAttestation(*a.KeyAttestation, chain, attest.Challenge(devicePubHex))
		if err != nil {
			return nil, nil, err
		}
		jkt := mobileauth.JWK{Kty: "EC", Crv: "P-256", X: res.JWKX, Y: res.JWKY}.Thumbprint()
		// The attested key is the app's DPoP key: sessions of this device must use it.
		return map[string]any{"verdict": "verified", "method": "android_key_attestation", "security_level": res.SecurityLevel,
			"package": res.PackageName, "dpop_jkt": jkt}, []string{"tap_to_pay", "pix"}, nil
	case typ == "" || typ == "none":
		return nil, nil, fmt.Errorf("attestation is required")
	default:
		return nil, nil, fmt.Errorf("unsupported attestation %q for %s", typ, platform)
	}
}

// AssertionVerifier checks App Attest assertions against the key a device attested.
type AssertionVerifier interface {
	VerifyAssertion(publicKey []byte, lastCounter uint32, assertion, clientData []byte) (uint32, error)
}

// VerifyAssertion implements AssertionVerifier.
func (a VerifyingAttestor) VerifyAssertion(publicKey []byte, lastCounter uint32, assertion, clientData []byte) (uint32, error) {
	if a.AppAttest == nil {
		return 0, errors.New("app attest is not configured")
	}
	return attest.VerifyAppAttestAssertion(*a.AppAttest, publicKey, lastCounter, assertion, clientData)
}

// ErrAssertion is a login or a card authorization from an App Attest device without a valid
// assertion.
var ErrAssertion = errors.New("app attest assertion")

// AttestationRequired refuses the login of a device that has not proved itself yet: it logs in
// again with evidence, which on an iPhone covers Challenge.
type AttestationRequired struct{ Challenge string }

func (*AttestationRequired) Error() string {
	return "attestation_required: this device has not attested yet; send its attestation with the login"
}

// Unwrap makes it a refused login.
func (*AttestationRequired) Unwrap() error { return mobileauth.ErrUnauthorized }

// attestationChallengeTTL is how long a phone has to attest and log in again.
const attestationChallengeTTL = 5 * time.Minute

func newAttestationChallenge() (string, error) {
	b := make([]byte, 32)
	_, err := rand.Read(b)
	return hex.EncodeToString(b), err
}

// requireAttestation gives a refused device its one-time challenge.
func (s *Service) requireAttestation(ctx context.Context, deviceID string) error {
	c, err := newAttestationChallenge()
	if err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `UPDATE devices SET attestation_challenge = $2, attestation_challenge_at = $3 WHERE id = $1`, deviceID, c, s.cfg.Now()); err != nil {
		return err
	}
	return &AttestationRequired{Challenge: c}
}

// spendChallenge returns the device's challenge once; "" when it has none, or let it expire.
func (s *Service) spendChallenge(ctx context.Context, deviceID string) (string, error) {
	var c string
	err := s.pool.QueryRow(ctx, `WITH held AS (SELECT id, attestation_challenge FROM devices WHERE id = $1 AND attestation_challenge IS NOT NULL AND attestation_challenge_at > $2 FOR UPDATE)
		UPDATE devices d SET attestation_challenge = NULL, attestation_challenge_at = NULL FROM held WHERE d.id = held.id RETURNING held.attestation_challenge`,
		deviceID, s.cfg.Now().Add(-attestationChallengeTTL)).Scan(&c)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return c, err
}

// CheckAssertion verifies the App Attest assertion over the exact body of a login or a card
// authorization, for a device whose attestation was App Attest: each is signed by the Secure
// Enclave key Apple attested, so a device key copied to another phone neither logs in nor
// sells; the counter only goes up, so a request cannot be replayed either. Devices attested
// otherwise (Android's DPoP key is the attested key) pass.
func (s *Service) CheckAssertion(ctx context.Context, tenantID, deviceID string, body, assertion []byte) error {
	var integrityJSON []byte
	var last int64
	if err := s.pool.QueryRow(ctx, `SELECT integrity, COALESCE(app_attest_counter, 0) FROM devices WHERE tenant_id = $1 AND id = $2`, tenantID, deviceID).
		Scan(&integrityJSON, &last); err != nil {
		return fmt.Errorf("%w: device", ErrNotFound)
	}
	var stored struct {
		Verdict map[string]any `json:"verdict"`
	}
	_ = json.Unmarshal(integrityJSON, &stored)
	key, _ := stored.Verdict["app_attest_key"].(string)
	av, ok := s.attest.(AssertionVerifier)
	if stored.Verdict["method"] != "app_attest" || key == "" || !ok {
		return nil
	}
	if len(assertion) == 0 {
		return fmt.Errorf("%w: required: sign the request body with the App Attest key", ErrAssertion)
	}
	pub, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		return err
	}
	n, err := av.VerifyAssertion(pub, uint32(last), assertion, body) // #nosec G115 -- the column only holds uint32 counters
	if err != nil {
		return fmt.Errorf("%w: %v", ErrAssertion, err)
	}
	tag, err := s.pool.Exec(ctx, `UPDATE devices SET app_attest_counter = $3 WHERE tenant_id = $1 AND id = $2 AND COALESCE(app_attest_counter, 0) < $3`, tenantID, deviceID, int64(n))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: counter %d already used (replayed)", ErrAssertion, n)
	}
	return nil
}

func (s *Service) strictAttestation() bool {
	st, ok := s.attest.(StrictAttestor)
	return ok && st.Strict()
}

// CheckPlayIntegrity verifies the Play Integrity token an Android phone sends with a card
// sale (docs/05 §2.4): requested over this exact body, decoded by Google, and passing the
// policy. Devices attested otherwise (iPhones sign their sales with App Attest) pass, as does
// everything when Play Integrity is not configured.
func (s *Service) CheckPlayIntegrity(ctx context.Context, tenantID, deviceID string, body []byte, token string) error {
	if s.play == nil {
		return nil
	}
	var integrityJSON []byte
	if err := s.pool.QueryRow(ctx, `SELECT integrity FROM devices WHERE tenant_id = $1 AND id = $2`, tenantID, deviceID).Scan(&integrityJSON); err != nil {
		return fmt.Errorf("%w: device", ErrNotFound)
	}
	var stored struct {
		Verdict map[string]any `json:"verdict"`
	}
	_ = json.Unmarshal(integrityJSON, &stored)
	if stored.Verdict["method"] != "android_key_attestation" {
		return nil
	}
	if token == "" {
		return fmt.Errorf("%w: required: request a standard integrity token with requestHash = SHA-256 of the body (hex) and send it in Play-Integrity-Token", attest.ErrIntegrity)
	}
	v, err := s.play.Check(ctx, token, body)
	if err != nil {
		return err
	}
	// Play's own word on the build, whatever the app said it was.
	if code := v.AppIntegrity.VersionCode; code != "" {
		return s.CheckClient(ctx, "android/"+code, true)
	}
	return nil
}
