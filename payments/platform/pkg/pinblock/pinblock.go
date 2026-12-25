// Package pinblock builds and reads ISO 9564-1 PIN blocks in format 0 (ANSI X9.8): the PIN
// field XOR the PAN field, the clear block a TDES PIN key encrypts and ISO 8583 DE 52 carries.
//
// Production never holds a clear PIN block: the payment HSM translates PIN blocks from the
// reader's key to the network's without them leaving it. Only the sandbox's software stand-ins
// and the scheme simulator, playing the issuer, use this package.
package pinblock

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// Format0 returns the clear format 0 block for pin (4 to 12 digits) and the card's PAN.
func Format0(pin, pan string) ([]byte, error) {
	if len(pin) < 4 || len(pin) > 12 || !digits(pin) {
		return nil, errors.New("pinblock: a PIN is 4 to 12 digits")
	}
	pf, err := panField(pan)
	if err != nil {
		return nil, err
	}
	field, _ := hex.DecodeString(fmt.Sprintf("0%X%s%s", len(pin), pin, strings.Repeat("F", 14-len(pin))))
	return xor(field, pf), nil
}

// PINFromFormat0 reads the PIN from a clear format 0 block, checking that the block was built
// for pan. A block for another card, or in another format, is refused without saying more.
func PINFromFormat0(block []byte, pan string) (string, error) {
	if len(block) != 8 {
		return "", errors.New("pinblock: a format 0 block is 8 bytes")
	}
	pf, err := panField(pan)
	if err != nil {
		return "", err
	}
	f := xor(block, pf)
	n := int(f[0] & 0x0F) // the PIN's length; the high nibble is the format, 0
	field := strings.ToUpper(hex.EncodeToString(f))
	if f[0]>>4 != 0 || n < 4 || n > 12 || !digits(field[2:2+n]) || strings.Trim(field[2+n:], "F") != "" {
		return "", errors.New("pinblock: not a format 0 PIN block for this card")
	}
	return field[2 : 2+n], nil
}

// panField is four zero digits, then the twelve rightmost digits of the PAN without its check
// digit, zero-filled on the left for short PANs.
func panField(pan string) ([]byte, error) {
	if len(pan) < 12 || len(pan) > 19 || !digits(pan) {
		return nil, errors.New("pinblock: a PAN is 12 to 19 digits")
	}
	body := pan[:len(pan)-1]
	if len(body) > 12 {
		body = body[len(body)-12:]
	}
	b, _ := hex.DecodeString("0000" + strings.Repeat("0", 12-len(body)) + body)
	return b, nil
}

func digits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

func xor(a, b []byte) []byte {
	out := make([]byte, len(a))
	for i := range a {
		out[i] = a[i] ^ b[i]
	}
	return out
}
