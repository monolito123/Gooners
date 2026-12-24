package vault

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/awsauth"
	"github.com/monolito123/Gooners/payments/platform/internal/gcpauth"
	"github.com/monolito123/Gooners/payments/platform/internal/trace"
)

// The production KEKs: each key lives in a KMS's HSMs (FIPS 140-3 level 3) and never leaves
// them; the platform only asks the KMS to wrap and unwrap 32-byte data keys, and every use is
// logged by the cloud's audit trail (CloudTrail, Cloud Audit Logs). The context bound into
// each wrap means a blob from another purpose or another platform cannot be unwrapped here.
// Both APIs carry bytes as standard base64, which encoding/json produces for []byte.
//
// The platform makes partners' keys itself (partner.go) and needs the right to; whoever approves a
// key's destruction needs the right to destroy, which the platform's servers must not have
// (integration/hsm.md).

// AWSKMS is a KEK in AWS KMS (a symmetric key).
type AWSKMS struct {
	// KeyID is the key's id, ARN or alias ("alias/goonerspay-vault").
	KeyID string
	// Client calls KMS (service "kms").
	Client *awsauth.Client
	// Context is the encryption context of every wrap; it must match to unwrap.
	Context map[string]string
}

// NewAWSKMS returns a KEK that calls KMS in region with the environment's credentials.
func NewAWSKMS(keyID, region, purpose string) *AWSKMS {
	return &AWSKMS{KeyID: keyID, Context: map[string]string{"purpose": purpose},
		Client: &awsauth.Client{Service: "kms", Region: region, Endpoint: "https://kms." + region + ".amazonaws.com", Credentials: awsauth.FromEnvironment()}}
}

const awsPrefix = "aws-kms:"

// ID implements KEK.
func (k *AWSKMS) ID() string { return awsPrefix + k.KeyID }

func (k *AWSKMS) call(ctx context.Context, op string, in map[string]any, out any) error {
	err := k.Client.Do(ctx, "POST", "/", map[string]string{"X-Amz-Target": "TrentService." + op, "Content-Type": "application/x-amz-json-1.1"}, in, out)
	if awsIs(err, "NotFoundException") {
		err = fmt.Errorf("%w: %w", errNotReady, err)
	}
	if err != nil {
		return fmt.Errorf("vault: kms %s: %w", op, err)
	}
	return nil
}

func awsIs(err error, typ string) bool {
	var e *awsauth.Error
	return errors.As(err, &e) && e.Type == typ
}

// Wrap implements KEK (KMS Encrypt).
func (k *AWSKMS) Wrap(ctx context.Context, dek []byte) ([]byte, error) {
	var out struct {
		CiphertextBlob []byte `json:"CiphertextBlob"`
	}
	err := k.call(ctx, "Encrypt", map[string]any{"KeyId": k.KeyID, "Plaintext": dek, "EncryptionContext": k.Context}, &out)
	return out.CiphertextBlob, err
}

// Unwrap implements KEK (KMS Decrypt, pinned to the key so another key's blob is refused).
func (k *AWSKMS) Unwrap(ctx context.Context, wrapped []byte) ([]byte, error) {
	var out struct {
		Plaintext []byte `json:"Plaintext"`
	}
	err := k.call(ctx, "Decrypt", map[string]any{"KeyId": k.KeyID, "CiphertextBlob": wrapped, "EncryptionContext": k.Context}, &out)
	return out.Plaintext, err
}

// Partner implements KMS.
func (k *AWSKMS) Partner(id string) (KEK, error) {
	arn, ok := strings.CutPrefix(id, awsPrefix)
	if !ok {
		return nil, fmt.Errorf("vault: %s is not a key in AWS KMS", id)
	}
	p := *k
	p.KeyID = arn
	return &p, nil
}

// Create implements KMS (CreateKey, then EnableKeyRotation: the key material is replaced every year,
// and what the old one wrapped still opens). The tag names the partner, for the permissions of
// whoever uses or destroys the key and for finding one no row names.
func (k *AWSKMS) Create(ctx context.Context, tenantID string) (string, error) {
	var out struct {
		KeyMetadata struct {
			Arn string `json:"Arn"`
		} `json:"KeyMetadata"`
	}
	err := k.call(ctx, "CreateKey", map[string]any{"Description": "goonersPAY: what is sealed for one partner", "KeyUsage": "ENCRYPT_DECRYPT", "KeySpec": "SYMMETRIC_DEFAULT",
		"Tags": []map[string]string{{"TagKey": "goonerspay-partner", "TagValue": tenantID}}}, &out)
	arn := out.KeyMetadata.Arn
	if err == nil && arn == "" {
		err = errors.New("vault: kms CreateKey answered without the key's ARN")
	}
	if err != nil {
		return "", err
	}
	err = soon(ctx, time.Now(), func() error { return k.call(ctx, "EnableKeyRotation", map[string]any{"KeyId": arn}, nil) })
	if err != nil {
		err = fmt.Errorf("it does not rotate every year yet; run aws kms enable-key-rotation --key-id %s: %w", arn, err)
	}
	return awsPrefix + arn, err
}

// Destroy implements KMS (ScheduleKeyDeletion). aws kms cancel-key-deletion and enable-key bring the
// key back until then.
func (k *AWSKMS) Destroy(ctx context.Context, id string) (time.Time, error) {
	arn, ok := strings.CutPrefix(id, awsPrefix)
	if !ok {
		return time.Time{}, fmt.Errorf("vault: %s is not a key in AWS KMS", id)
	}
	type scheduled struct {
		KeyState     string  `json:"KeyState"`
		DeletionDate float64 `json:"DeletionDate"`
	}
	var out scheduled
	err := k.call(ctx, "ScheduleKeyDeletion", map[string]any{"KeyId": arn, "PendingWindowInDays": int(destroyAfter.Hours() / 24)}, &out)
	if awsIs(err, "KMSInvalidStateException") { // asked before, perhaps
		var d struct {
			KeyMetadata scheduled `json:"KeyMetadata"`
		}
		if e := k.call(ctx, "DescribeKey", map[string]any{"KeyId": arn}, &d); e == nil && d.KeyMetadata.KeyState == "PendingDeletion" {
			out, err = d.KeyMetadata, nil
		}
	}
	if err == nil && out.DeletionDate == 0 {
		err = errors.New("vault: kms did not say when the key is deleted")
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(int64(out.DeletionDate), 0).UTC(), nil
}

// GCPKMS is a KEK in Google Cloud KMS (a symmetric ENCRYPT_DECRYPT key, protection level HSM).
type GCPKMS struct {
	// Name is the key's resource name: projects/…/locations/…/keyRings/…/cryptoKeys/….
	Name string
	// AAD is bound into every wrap; it must match to unwrap.
	AAD      []byte
	Tokens   gcpauth.TokenSource
	Endpoint string // https://cloudkms.googleapis.com
	HTTP     *http.Client
}

// NewGCPKMS returns a KEK that calls Cloud KMS with the environment's credentials.
func NewGCPKMS(name, purpose string) (*GCPKMS, error) {
	ts, err := gcpauth.FromEnvironment("https://www.googleapis.com/auth/cloudkms")
	if err != nil {
		return nil, err
	}
	return &GCPKMS{Name: name, AAD: []byte(purpose), Tokens: ts, Endpoint: "https://cloudkms.googleapis.com"}, nil
}

const gcpPrefix = "gcp-kms:"

// ID implements KEK.
func (k *GCPKMS) ID() string { return gcpPrefix + k.Name }

// Wrap implements KEK (cryptoKeys.encrypt).
func (k *GCPKMS) Wrap(ctx context.Context, dek []byte) ([]byte, error) {
	var out struct {
		Ciphertext []byte `json:"ciphertext"`
	}
	err := k.call(ctx, "POST", k.Name+":encrypt", map[string]any{"plaintext": dek, "additionalAuthenticatedData": k.AAD}, &out)
	return out.Ciphertext, err
}

// Unwrap implements KEK (cryptoKeys.decrypt).
func (k *GCPKMS) Unwrap(ctx context.Context, wrapped []byte) ([]byte, error) {
	var out struct {
		Plaintext []byte `json:"plaintext"`
	}
	err := k.call(ctx, "POST", k.Name+":decrypt", map[string]any{"ciphertext": wrapped, "additionalAuthenticatedData": k.AAD}, &out)
	return out.Plaintext, err
}

// Partner implements KMS.
func (k *GCPKMS) Partner(id string) (KEK, error) {
	name, ok := strings.CutPrefix(id, gcpPrefix)
	if !ok {
		return nil, fmt.Errorf("vault: %s is not a key in Cloud KMS", id)
	}
	p := *k
	p.Name = name
	return &p, nil
}

// Create implements KMS (cryptoKeys.create, in the platform's key ring). The key's name is made from
// the partner's ID, so one that was made and never written down is found again.
func (k *GCPKMS) Create(ctx context.Context, tenantID string) (string, error) {
	ring, _, ok := strings.Cut(k.Name, "/cryptoKeys/")
	if !ok {
		return "", errors.New("vault: the Cloud KMS key name must be projects/…/cryptoKeys/…")
	}
	const year = 365 * 24 * time.Hour
	id := "partner-" + tenantID
	err := k.call(ctx, "POST", ring+"/cryptoKeys?cryptoKeyId="+url.QueryEscape(id), map[string]any{
		"purpose": "ENCRYPT_DECRYPT", "versionTemplate": map[string]string{"protectionLevel": "HSM", "algorithm": "GOOGLE_SYMMETRIC_ENCRYPTION"},
		// The key material is replaced every year, and what the old one wrapped still opens.
		"rotationPeriod": fmt.Sprintf("%ds", int(year.Seconds())), "nextRotationTime": time.Now().Add(year).UTC().Format(time.RFC3339),
		"labels": map[string]string{"goonerspay-partner": tenantID}}, nil)
	var e *gcpError
	if err != nil && (!errors.As(err, &e) || e.code != http.StatusConflict) {
		return "", err
	}
	return gcpPrefix + ring + "/cryptoKeys/" + id, nil
}

// Destroy implements KMS (cryptoKeyVersions.destroy, for every version of the key, once it makes no
// new one). gcloud kms keys versions restore and enable bring them back until then.
func (k *GCPKMS) Destroy(ctx context.Context, id string) (time.Time, error) {
	name, ok := strings.CutPrefix(id, gcpPrefix)
	if !ok {
		return time.Time{}, fmt.Errorf("vault: %s is not a key in Cloud KMS", id)
	}
	if err := k.call(ctx, "PATCH", name+"?updateMask=rotationPeriod,nextRotationTime", map[string]any{}, nil); err != nil {
		return time.Time{}, err
	}
	type version struct {
		Name             string    `json:"name"`
		State            string    `json:"state"`
		DestroyTime      time.Time `json:"destroyTime"`
		DestroyEventTime time.Time `json:"destroyEventTime"`
	}
	var last time.Time
	for page := ""; ; {
		var l struct {
			Versions []version `json:"cryptoKeyVersions"`
			Next     string    `json:"nextPageToken"`
		}
		if err := k.call(ctx, "GET", name+"/cryptoKeyVersions?pageSize=100&pageToken="+url.QueryEscape(page), nil, &l); err != nil {
			return last, err
		}
		for _, v := range l.Versions {
			if v.State != "DESTROY_SCHEDULED" && v.State != "DESTROYED" {
				if err := k.call(ctx, "POST", v.Name+":destroy", map[string]any{}, &v); err != nil {
					return last, err
				}
			}
			for _, t := range []time.Time{v.DestroyTime, v.DestroyEventTime} {
				if t.After(last) {
					last = t
				}
			}
		}
		if page = l.Next; page == "" {
			break
		}
	}
	if last.IsZero() {
		return last, errors.New("vault: cloud kms did not say when the key is destroyed")
	}
	return last.UTC(), nil
}

// gcpError is a refusal by Cloud KMS.
type gcpError struct {
	code int
	body string
}

func (e *gcpError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.code, e.body) }

// call asks for a resource, or for something to be done to it ("projects/…:encrypt").
func (k *GCPKMS) call(ctx context.Context, method, path string, in, out any) error {
	if !strings.HasPrefix(path, "projects/") || strings.Contains(path, "..") {
		return errors.New("vault: the Cloud KMS key name must be projects/…/cryptoKeys/…")
	}
	tok, err := k.Tokens.Token(ctx)
	if err != nil {
		return err
	}
	var body []byte
	if in != nil {
		body, _ = json.Marshal(in)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(k.Endpoint, "/")+"/v1/"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	hc := k.HTTP
	if hc == nil {
		hc = trace.HTTP(10 * time.Second)
	}
	what := method + " " + path
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("vault: cloud kms: %w", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		e := &gcpError{code: resp.StatusCode, body: strings.TrimSpace(string(b))}
		if e.code == http.StatusNotFound || strings.Contains(e.body, "FAILED_PRECONDITION") { // its first version is still being made
			return fmt.Errorf("vault: cloud kms %s: %w: %w", what, errNotReady, e)
		}
		return fmt.Errorf("vault: cloud kms %s: %w", what, e)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}
