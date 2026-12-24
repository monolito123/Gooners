package payments

import (
	"regexp"
	"strings"

	"github.com/monolito123/Gooners/payments/platform/internal/taxid"
)

var (
	pixPhone = regexp.MustCompile(`^\+(?:55[1-9]{2}[0-9]{8,9}|(?:[1-46-9][0-9]|5[0-46-9])[0-9]{6,13})$`) // +55: an area code, then eight or nine digits
	pixEmail = regexp.MustCompile(`^[a-z0-9.!#$%&'*+/=?^_{|}~-]+@[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$`)
	pixEVP   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// normalizePixKey checks a Pix key the way DICT stores it and returns the canonical form:
// key_type lowercase (as in the API), CPF and CNPJ without punctuation and with valid check
// digits (a CNPJ's letters in capitals), e-mail lowercase (at most 77 characters), phone in
// E.164, EVP a lowercase UUID. A key that cannot exist never reaches the PSP, where it would
// cost a refused transfer.
func normalizePixKey(keyType, key string) (string, string, error) {
	kt := strings.ToLower(strings.TrimSpace(keyType))
	k := strings.TrimSpace(key)
	switch kt {
	case "cpf", "cnpj":
		k = taxid.Clean(k)
		if (kt == "cpf" && !taxid.CPF(k)) || (kt == "cnpj" && !taxid.CNPJ(k)) {
			return "", "", invalid("destination.key is not a valid %s", strings.ToUpper(kt))
		}
		return kt, k, nil
	case "email":
		k = strings.ToLower(k)
		if len(k) > 77 || !pixEmail.MatchString(k) {
			return "", "", invalid("destination.key is not a valid e-mail Pix key")
		}
		return kt, k, nil
	case "phone":
		k = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "").Replace(k)
		if !pixPhone.MatchString(k) {
			return "", "", invalid("destination.key must be a phone number in E.164 (+5511987654321)")
		}
		return kt, k, nil
	case "evp":
		k = strings.ToLower(k)
		if !pixEVP.MatchString(k) {
			return "", "", invalid("destination.key is not a random (EVP) Pix key")
		}
		return kt, k, nil
	}
	return "", "", invalid("destination.key_type must be cpf, cnpj, email, phone or evp")
}
