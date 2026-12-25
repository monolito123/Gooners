package pixout

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Only an answer about the transfer itself says that it was refused. Anything else leaves its
// outcome open, and the platform asks again before it gives anybody money back.
func TestWhatAnAnswerSays(t *testing.T) {
	var status int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	bank := NewHTTPSender(HTTPConfig{BaseURL: srv.URL})
	pay := Transfer{IdempotencyKey: "po_1", Amount: 100, KeyType: "EMAIL", Key: "loja@example.com"}
	for _, c := range []struct {
		status         int
		body           string
		refused, words string
	}{
		{400, `{"motivo":"Valor inválido"}`, "yes", "Valor inválido"},
		{404, `{"title":"Chave não encontrada","detail":"A chave não está no DICT"}`, "yes", "A chave não está no DICT"},
		{422, `<html>`, "yes", ""},
		{401, `{}`, "no", ""},
		{403, `{"detail":"escopo ausente"}`, "no", ""},
		{408, ``, "no", ""},
		{409, `{"motivo":"em processamento"}`, "no", ""},
		{425, ``, "no", ""},
		{429, ``, "no", ""},
		{500, ``, "no", ""},
		{503, `{"motivo":"manutenção"}`, "no", ""},
		{200, `not json`, "no", ""},
	} {
		status, body = c.status, c.body
		_, err := bank.Send(context.Background(), pay)
		var r *Rejection
		if err == nil || errors.As(err, &r) != (c.refused == "yes") || r != nil && (r.Reason != c.words || r.HTTP != c.status) {
			t.Errorf("a transfer answered %d %s: %v", c.status, c.body, err)
		}
	}
	status, body = 404, "not found"
	if _, err := bank.Get(context.Background(), "po_1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a transfer the bank never received: %v", err)
	}
	status = 503
	if _, err := bank.Get(context.Background(), "po_1"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("a bank that is down: %v", err)
	}
	status, body = 200, `{"id":"po_1","endToEndId":"E1","status":"NAO_REALIZADO","motivo":"Conta encerrada"}`
	if res, err := bank.Get(context.Background(), "po_1"); err != nil || res != (Result{ID: "po_1", EndToEndID: "E1", Status: StatusFailed, Reason: "Conta encerrada"}) {
		t.Errorf("a refused transfer: %+v %v", res, err)
	}
	if _, err := bank.Send(context.Background(), Transfer{Amount: 100, Key: "k"}); err == nil {
		t.Error("a transfer without an idempotency key was sent")
	}
}
