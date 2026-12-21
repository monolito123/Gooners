package carddata

import (
	"context"
	"crypto/des" // #nosec G502 -- TDES PIN blocks (ISO 9564-1 format 0) are what networks still carry in DE 52
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/monolito123/Gooners/payments/platform/pkg/pinblock"
)

// The formats readers encrypt the cardholder's PIN in when the card asks for it online: the
// ISO 9564-1 PIN block under the transaction's DUKPT PIN-encryption key. The card data's formats
// say how the card was read; these say how its PIN was entered.
const (
	// PINFormatDUKPTTDES is a format 0 PIN block, TDES-ECB under the TDES DUKPT PIN-encryption key
	// (ANSI X9.24-1:2009: the transaction key with the PIN variant), with a 10-byte KSN.
	PINFormatDUKPTTDES = "dukpt-tdes-iso0-v1"
	// PINFormatDUKPTAES128 is a format 4 PIN block (ISO 9564-1's AES format) under the AES-128
	// DUKPT PIN-encryption key (ANSI X9.24-3:2017), with a 12-byte KSN. Only a payment HSM
	// translates it.
	PINFormatDUKPTAES128 = "dukpt-aes128-iso4-v1"
)

// EncryptedPIN is the PIN block a reader sends beside the card when the cardholder entered the
// PIN. Its KSN is the reader's for that PIN entry: usually the card data's own, but readers
// with separate PIN and data keys send two.
type EncryptedPIN struct {
	Format string
	KSN    string
	Block  []byte
}

// PINTranslator moves a reader's PIN block to the PIN-encryption key the acquirer shares with
// the network (a zone PIN key; AWS Payment Cryptography calls it a PEK): a format 0 block under
// TDES, in hex, as DE 52 carries it. The PAN binds the block to the card. Production translates
// inside the payment HSM, so the clear PIN exists nowhere else.
type PINTranslator interface {
	TranslatePIN(ctx context.Context, pin EncryptedPIN, pan string) (string, error)
}

// PINFormats sends each PIN format to its translator.
type PINFormats map[string]PINTranslator

// TranslatePIN implements PINTranslator.
func (f PINFormats) TranslatePIN(ctx context.Context, pin EncryptedPIN, pan string) (string, error) {
	t, ok := f[pin.Format]
	if !ok {
		return "", fmt.Errorf("carddata: PIN format %q is not accepted here", pin.Format)
	}
	return t.TranslatePIN(ctx, pin, pan)
}

// TranslatePIN implements PINTranslator for PINFormatDUKPTTDES with the BDK and the network's PIN
// key in process memory: the sandbox's and certification's stand-in for the payment HSM.
// Production refuses it.
func (s SoftwareDUKPT) TranslatePIN(_ context.Context, p EncryptedPIN, pan string) (string, error) {
	if p.Format != PINFormatDUKPTTDES {
		return "", fmt.Errorf("carddata: PIN format %q needs a payment HSM", p.Format)
	}
	if len(s.NetworkPINKey) != 16 {
		return "", errors.New("carddata: no PIN key is shared with the network")
	}
	ksn, err := hex.DecodeString(p.KSN)
	if err != nil {
		return "", errors.New("carddata: the PIN's KSN is not hex")
	}
	if len(p.Block) != 8 {
		return "", errors.New("carddata: a TDES PIN block is 8 bytes")
	}
	key, err := PINKey(s.BDK, ksn)
	if err != nil {
		return "", err
	}
	blk := tdesDecrypt(key, p.Block)
	defer clear(blk)
	clear(key)
	return reencryptPIN(blk, pan, s.NetworkPINKey)
}

// reencryptPIN checks that a clear format 0 block belongs to the card, then encrypts it under
// the network's PIN key.
func reencryptPIN(blk []byte, pan string, networkKey []byte) (string, error) {
	if _, err := pinblock.PINFromFormat0(blk, pan); err != nil {
		return "", fmt.Errorf("carddata: %w", err)
	}
	return strings.ToUpper(hex.EncodeToString(tdesEncrypt(networkKey, blk))), nil
}

// EncryptPINDUKPT produces a PINFormatDUKPTTDES block, as a reader's PIN pad would (terminal
// emulators and tests).
func EncryptPINDUKPT(bdk []byte, ksnHex, pin, pan string) ([]byte, error) {
	ksn, err := hex.DecodeString(ksnHex)
	if err != nil {
		return nil, err
	}
	key, err := PINKey(bdk, ksn)
	if err != nil {
		return nil, err
	}
	blk, err := pinblock.Format0(pin, pan)
	if err != nil {
		return nil, err
	}
	defer clear(blk)
	return tdesEncrypt(key, blk), nil
}

func tdesDecrypt(k16, block []byte) []byte {
	b, _ := des.NewTripleDESCipher(tdesKey(k16)) // #nosec G405 -- TDES DUKPT (ANSI X9.24-1) is what certified readers send
	out := make([]byte, 8)
	b.Decrypt(out, block)
	return out
}
