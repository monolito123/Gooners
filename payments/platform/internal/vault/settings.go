package vault

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/monolito123/Gooners/payments/platform/internal/awsauth"
)

// What a key in the KMS is for. It is bound into every wrap, so what one part of the platform sealed
// opens in no other, whatever the permissions in the KMS say.
const (
	ForVault  = "goonerspay-vault"
	ForSigner = "goonerspay-signer"
)

// FromEnv opens the KMS the environment names, for the signer (ForSigner) and the operators' commands
// (ForVault). Production has no key in memory.
func FromEnv(purpose string) (KMS, error) {
	provider := os.Getenv("KEK_PROVIDER")
	if (provider == "" || provider == "local") && os.Getenv("PLATFORM_ENV") == "production" {
		return nil, errors.New("production keeps its keys in a KMS: set KEK_PROVIDER to aws-kms or gcp-kms")
	}
	local, _ := hex.DecodeString(os.Getenv("VAULT_KEK_HEX"))
	return FromSettings(purpose, provider, os.Getenv("KEK_KEY_ID"), local, awsauth.Region())
}

// FromSettings opens the KMS a deployment configures, for the platform and the signer alike:
// "local" holds localKey (32 bytes) in memory and is for the sandbox only; "aws-kms" uses the
// key keyID (id, ARN or alias) in region; "gcp-kms" uses the key whose resource name is keyID.
func FromSettings(purpose, provider, keyID string, localKey []byte, region string) (KMS, error) {
	switch provider {
	case "", "local":
		return NewLocalKEK("local-dev", localKey)
	case "aws-kms":
		if keyID == "" || region == "" {
			return nil, errors.New("vault: aws-kms needs KEK_KEY_ID and AWS_REGION")
		}
		return NewAWSKMS(keyID, region, purpose), nil
	case "gcp-kms":
		if !strings.HasPrefix(keyID, "projects/") {
			return nil, errors.New("vault: gcp-kms needs KEK_KEY_ID, the key's resource name (projects/…/cryptoKeys/…)")
		}
		return NewGCPKMS(keyID, purpose)
	}
	return nil, fmt.Errorf("vault: unknown KEK_PROVIDER %q (local, aws-kms or gcp-kms)", provider)
}
