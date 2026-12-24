package vault

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/awsauth"
	"github.com/monolito123/Gooners/payments/platform/internal/gcpauth"
)

const (
	fakeAccount = "arn:aws:kms:sa-east-1:111122223333:key/"
	fakeRing    = "projects/p/locations/southamerica-east1/keyRings/r"
)

// fakeKMS is AWS KMS and Cloud KMS as far as the platform uses them. It checks what they check: the
// operation, the key and what state it is in, the binding context, and that the request is signed
// (AWS) or carries a token (Google).
type fakeKMS struct {
	t *testing.T

	mu         sync.Mutex
	keys       map[string]*fakeKey // by ARN or alias, or by resource name
	creates    int
	unknownFor int  // how many uses of a new key find a machine that has not heard of it
	noRotation bool // the caller may not have keys rotate
}

type fakeKey struct {
	*LocalKEK
	partner string
	rotates bool
	unknown int
	deleted time.Time // when it will be, once that is asked for
	uses    int
}

func newFake(t *testing.T) *fakeKMS {
	f := &fakeKMS{t: t, keys: map[string]*fakeKey{}}
	f.add("alias/goonerspay-vault", "")
	f.add(fakeRing+"/cryptoKeys/vault", "")
	return f
}

func (f *fakeKMS) add(name, partner string) *fakeKey {
	b := make([]byte, 32)
	rand.Read(b)
	l, _ := NewLocalKEK("hsm", b)
	k := &fakeKey{LocalKEK: l, partner: partner, unknown: f.unknownFor}
	f.keys[name] = k
	return k
}

func (f *fakeKMS) key(id string) *fakeKey {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, name, _ := strings.Cut(id, ":")
	return f.keys[name]
}

// bringBack is an operator canceling a key's deletion and enabling it.
func (f *fakeKMS) bringBack(id string) { f.key(id).deleted = time.Time{} }

func (f *fakeKMS) aws(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIA/") || !strings.Contains(auth, "/sa-east-1/kms/aws4_request") {
		w.WriteHeader(403)
		return
	}
	refuse := func(typ string) {
		w.WriteHeader(400)
		fmt.Fprintf(w, `{"__type":%q,"message":"no"}`, typ)
	}
	var in struct {
		KeyID               string            `json:"KeyId"`
		Plaintext           []byte            `json:"Plaintext"`
		CiphertextBlob      []byte            `json:"CiphertextBlob"`
		EncryptionContext   map[string]string `json:"EncryptionContext"`
		KeySpec, KeyUsage   string
		Tags                []struct{ TagKey, TagValue string }
		PendingWindowInDays int
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		f.t.Errorf("a request that is not JSON: %v", err)
	}
	op := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "TrentService.")
	if op == "CreateKey" {
		if in.KeySpec != "SYMMETRIC_DEFAULT" || in.KeyUsage != "ENCRYPT_DECRYPT" || len(in.Tags) != 1 || in.Tags[0].TagKey != "goonerspay-partner" {
			f.t.Errorf("CreateKey: %+v", in)
		}
		f.creates++
		arn := fmt.Sprintf("%s%08d", fakeAccount, f.creates)
		f.add(arn, in.Tags[0].TagValue)
		json.NewEncoder(w).Encode(map[string]any{"KeyMetadata": map[string]any{"Arn": arn, "KeyState": "Enabled"}})
		return
	}
	k := f.keys[in.KeyID]
	if k == nil || k.unknown > 0 {
		if k != nil {
			k.unknown--
		}
		refuse("NotFoundException")
		return
	}
	state := map[string]any{"KeyState": "Enabled"}
	if !k.deleted.IsZero() {
		state = map[string]any{"KeyState": "PendingDeletion", "DeletionDate": float64(k.deleted.UnixMilli()) / 1000}
		if op != "DescribeKey" {
			refuse("KMSInvalidStateException")
			return
		}
	}
	k.uses++
	aad := []byte(in.EncryptionContext["purpose"])
	switch op {
	case "Encrypt":
		ct, _ := seal(k.aead, in.Plaintext, aad)
		json.NewEncoder(w).Encode(map[string]any{"CiphertextBlob": ct, "KeyId": in.KeyID})
	case "Decrypt":
		pt, err := open(k.aead, in.CiphertextBlob, aad)
		if err != nil {
			refuse("InvalidCiphertextException")
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"Plaintext": pt})
	case "EnableKeyRotation":
		if f.noRotation {
			refuse("AccessDeniedException")
			return
		}
		k.rotates = true
	case "DescribeKey":
		json.NewEncoder(w).Encode(map[string]any{"KeyMetadata": state})
	case "ScheduleKeyDeletion":
		if in.PendingWindowInDays != 30 {
			f.t.Errorf("deletion after %d days", in.PendingWindowInDays)
		}
		k.deleted = time.Now().Add(30 * 24 * time.Hour)
		json.NewEncoder(w).Encode(map[string]any{"KeyState": "PendingDeletion", "DeletionDate": float64(k.deleted.UnixMilli()) / 1000})
	default:
		f.t.Errorf("AWS KMS has no use here for %s", op)
		refuse("UnknownOperationException")
	}
}

func (f *fakeKMS) gcp(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path, ours := strings.CutPrefix(r.URL.Path, "/v1/"+fakeRing+"/cryptoKeys")
	if r.Header.Get("Authorization") != "Bearer ya29.t" || !ours {
		w.WriteHeader(403)
		return
	}
	refuse := func(code int, status string) {
		w.WriteHeader(code)
		fmt.Fprintf(w, `{"error": {"code": %d, "status": %q}}`, code, status)
	}
	var in struct {
		Plaintext        []byte `json:"plaintext"`
		Ciphertext       []byte `json:"ciphertext"`
		AAD              []byte `json:"additionalAuthenticatedData"`
		Purpose          string
		RotationPeriod   string
		NextRotationTime time.Time
		VersionTemplate  struct{ ProtectionLevel, Algorithm string }
		Labels           map[string]string
	}
	if r.Method != "GET" {
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			f.t.Errorf("a request that is not JSON: %v", err)
		}
	}
	if path == "" { // cryptoKeys.create
		id := r.URL.Query().Get("cryptoKeyId")
		name := fakeRing + "/cryptoKeys/" + id
		if f.keys[name] != nil {
			refuse(409, "ALREADY_EXISTS")
			return
		}
		if next := time.Until(in.NextRotationTime); r.Method != "POST" || in.Purpose != "ENCRYPT_DECRYPT" || in.VersionTemplate.ProtectionLevel != "HSM" || in.RotationPeriod != "31536000s" ||
			next < 364*24*time.Hour || next > 365*24*time.Hour || id != "partner-"+in.Labels["goonerspay-partner"] {
			f.t.Errorf("cryptoKeys.create: %s %+v", id, in)
		}
		f.creates++
		f.add(name, in.Labels["goonerspay-partner"]).rotates = true
		json.NewEncoder(w).Encode(map[string]any{"name": name})
		return
	}
	path, verb, _ := strings.Cut(strings.TrimPrefix(path, "/"), ":")
	id, version, _ := strings.Cut(path, "/cryptoKeyVersions")
	name := fakeRing + "/cryptoKeys/" + id
	k := f.keys[name]
	if k == nil {
		refuse(404, "NOT_FOUND")
		return
	}
	k.uses++
	gone := !k.deleted.IsZero()
	switch {
	case verb == "encrypt" || verb == "decrypt":
		if k.unknown > 0 || gone { // no version is enabled (yet)
			k.unknown--
			refuse(400, "FAILED_PRECONDITION")
			return
		}
		if verb == "encrypt" {
			ct, _ := seal(k.aead, in.Plaintext, in.AAD)
			json.NewEncoder(w).Encode(map[string]any{"ciphertext": ct})
			return
		}
		pt, err := open(k.aead, in.Ciphertext, in.AAD)
		if err != nil {
			refuse(400, "INVALID_ARGUMENT")
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"plaintext": pt})
	case r.Method == "PATCH" && r.URL.Query().Get("updateMask") == "rotationPeriod,nextRotationTime":
		k.rotates = in.RotationPeriod != ""
		json.NewEncoder(w).Encode(map[string]any{"name": name})
	case r.Method == "GET" && version == "": // two versions, a page each
		v := map[string]any{"name": name + "/cryptoKeyVersions/1", "state": "DESTROYED", "destroyEventTime": "2026-01-02T03:04:05Z"}
		out := map[string]any{"cryptoKeyVersions": []any{v}, "nextPageToken": "two/2+"}
		if r.URL.Query().Get("pageToken") == "two/2+" {
			v = map[string]any{"name": name + "/cryptoKeyVersions/2", "state": "ENABLED"}
			if gone {
				v["state"], v["destroyTime"] = "DESTROY_SCHEDULED", k.deleted.UTC().Format(time.RFC3339Nano)
			}
			out = map[string]any{"cryptoKeyVersions": []any{v}}
		}
		json.NewEncoder(w).Encode(out)
	case verb == "destroy" && version == "/2" && !gone:
		if k.rotates {
			f.t.Error("a key that still makes new versions was destroyed")
		}
		k.deleted = time.Now().Add(30 * 24 * time.Hour)
		json.NewEncoder(w).Encode(map[string]any{"name": name + "/cryptoKeyVersions/2", "state": "DESTROY_SCHEDULED", "destroyTime": k.deleted.UTC().Format(time.RFC3339Nano)})
	default:
		f.t.Errorf("Cloud KMS has no use here for %s %s", r.Method, r.URL)
		refuse(400, "INVALID_ARGUMENT")
	}
}

// clouds are the platform's key in both clouds, which the fake stands for.
func (f *fakeKMS) clouds() (*AWSKMS, *GCPKMS) {
	a, g := httptest.NewServer(http.HandlerFunc(f.aws)), httptest.NewServer(http.HandlerFunc(f.gcp))
	f.t.Cleanup(a.Close)
	f.t.Cleanup(g.Close)
	aws := NewAWSKMS("alias/goonerspay-vault", "sa-east-1", ForVault)
	aws.Client.Endpoint, aws.Client.Credentials = a.URL, awsauth.Static{AccessKeyID: "AKIA", SecretAccessKey: "s"}
	return aws, &GCPKMS{Name: fakeRing + "/cryptoKeys/vault", AAD: []byte(ForVault), Tokens: gcpauth.Static("ya29.t"), Endpoint: g.URL}
}
