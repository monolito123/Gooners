package authswitch

import "testing"

// A decline code says one thing to the customer, whichever response code it came from.
func TestDeclineCodesHaveOneMessage(t *testing.T) {
	for rc, d := range responseCodes {
		if d.CustomerMessage != genericMessage && CustomerMessage(d.Code) != d.CustomerMessage {
			t.Errorf("%s (%s): %q and %q", d.Code, rc, d.CustomerMessage, CustomerMessage(d.Code))
		}
	}
	if CustomerMessage("do_not_honor") != genericMessage || CustomerMessage("insufficient_funds") != "Saldo ou limite insuficiente." || CustomerMessage("a_new_code") != genericMessage {
		t.Error("the wrong words for a decline code")
	}
}
