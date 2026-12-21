package carddata

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/monolito123/Gooners/payments/platform/internal/awsauth"
)

// AWSPaymentCryptography decrypts readers' DUKPT data in AWS Payment Cryptography, a managed
// payment HSM (PCI PTS HSM certified): the base derivation key is imported once, through a
// key ceremony with the reader vendor, and never leaves it. The platform sends the KSN and
// the ciphertext and receives the card's TLV, inside the CDE only.
type AWSPaymentCryptography struct {
	// KeyARN names the BDK (or its alias).
	KeyARN string
	// PINKeyARN names the PIN-encryption key (PEK) shared with the network, imported through
	// the sponsor's key ceremony; PIN blocks are translated to it. Empty refuses PIN blocks.
	PINKeyARN string
	// Client calls the data plane (service "payment-cryptography").
	Client *awsauth.Client
}

// NewAWSPaymentCryptography returns the adapter for region with the environment's credentials.
func NewAWSPaymentCryptography(keyARN, region string) *AWSPaymentCryptography {
	return &AWSPaymentCryptography{KeyARN: keyARN, Client: &awsauth.Client{Service: "payment-cryptography", Region: region,
		Endpoint: "https://dataplane.payment-cryptography." + region + ".amazonaws.com", Credentials: awsauth.FromEnvironment()}}
}

// Decrypt implements Decryptor (DecryptData with DUKPT attributes).
func (a *AWSPaymentCryptography) Decrypt(ctx context.Context, format, ksn string, ct []byte) (Card, error) {
	derivation, ksnLen := "", 0
	switch format {
	case FormatDUKPTTDES:
		derivation, ksnLen = "TDES_2KEY", 20
	case FormatDUKPTAES128:
		derivation, ksnLen = "AES_128", 24
	default:
		return Card{}, fmt.Errorf("carddata: format %q is not a DUKPT format", format)
	}
	ksn = strings.ToUpper(ksn)
	if len(ksn) != ksnLen || strings.Trim(ksn, "0123456789ABCDEF") != "" {
		return Card{}, fmt.Errorf("carddata: a %s KSN is %d hex digits", derivation, ksnLen)
	}
	in := map[string]any{
		"CipherText": strings.ToUpper(hex.EncodeToString(ct)),
		"DecryptionAttributes": map[string]any{"Dukpt": map[string]any{
			"KeySerialNumber": ksn, "Mode": "CBC", "DukptKeyDerivationType": derivation, "DukptKeyVariant": "REQUEST",
		}},
	}
	var out struct {
		PlainText string `json:"PlainText"`
	}
	if err := a.Client.Do(ctx, "POST", "/keys/"+url.PathEscape(a.KeyARN)+"/decrypt", nil, in, &out); err != nil {
		return Card{}, fmt.Errorf("carddata: payment HSM: %w", err)
	}
	pt, err := hex.DecodeString(out.PlainText)
	if err != nil {
		return Card{}, fmt.Errorf("carddata: payment HSM answer: %w", err)
	}
	defer clear(pt)
	return FromTLV(pt)
}

// TranslatePIN implements PINTranslator (TranslatePinData): the reader's PIN block, under the
// DUKPT key the BDK derives for its KSN, becomes a format 0 block under the network's PEK
// inside the HSM. AWS translates format 4 blocks built from the PAN's legacy 12 digits.
func (a *AWSPaymentCryptography) TranslatePIN(ctx context.Context, p EncryptedPIN, pan string) (string, error) {
	if a.PINKeyARN == "" {
		return "", errors.New("carddata: no PIN key is shared with the network")
	}
	derivation, iso, ksnLen, blockLen := "", "", 0, 0
	switch p.Format {
	case PINFormatDUKPTTDES:
		derivation, iso, ksnLen, blockLen = "TDES_2KEY", "IsoFormat0", 20, 8
	case PINFormatDUKPTAES128:
		derivation, iso, ksnLen, blockLen = "AES_128", "IsoFormat4", 24, 16
	default:
		return "", fmt.Errorf("carddata: PIN format %q is not a DUKPT PIN format", p.Format)
	}
	ksn := strings.ToUpper(p.KSN)
	if len(ksn) != ksnLen || strings.Trim(ksn, "0123456789ABCDEF") != "" {
		return "", fmt.Errorf("carddata: a %s KSN is %d hex digits", derivation, ksnLen)
	}
	if len(p.Block) != blockLen {
		return "", fmt.Errorf("carddata: a %s PIN block is %d bytes", derivation, blockLen)
	}
	in := map[string]any{
		"EncryptedPinBlock":             strings.ToUpper(hex.EncodeToString(p.Block)),
		"IncomingKeyIdentifier":         a.KeyARN,
		"IncomingTranslationAttributes": map[string]any{iso: map[string]any{"PrimaryAccountNumber": pan}},
		"IncomingDukptAttributes":       map[string]any{"KeySerialNumber": ksn, "DukptKeyDerivationType": derivation},
		"OutgoingKeyIdentifier":         a.PINKeyARN,
		"OutgoingTranslationAttributes": map[string]any{"IsoFormat0": map[string]any{"PrimaryAccountNumber": pan}},
	}
	var out struct {
		PinBlock string `json:"PinBlock"`
	}
	if err := a.Client.Do(ctx, "POST", "/pindata/translate", nil, in, &out); err != nil {
		return "", fmt.Errorf("carddata: payment HSM: %w", err)
	}
	blk := strings.ToUpper(out.PinBlock)
	if len(blk) != 16 || strings.Trim(blk, "0123456789ABCDEF") != "" {
		return "", errors.New("carddata: payment HSM answer: not a TDES PIN block")
	}
	return blk, nil
}
