package console

import (
	"io"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// The page behind a payment link: what each state says, with what a shop typed shown as text.
func TestPayPage(t *testing.T) {
	shop := PayPage{Shop: `Bar "do" <script>alert(1)</script>`, CNPJ: "11.222.333/0001-81", City: "Recife", Title: `</title><img src=x onerror=alert(1)>`, Price: "R$\u00a045,00",
		URL: "https://pay.goonerspay.com.br/l/bar-do/x", Receiver: "goonersPAY Pagamentos Ltda"}
	for state, words := range map[string][]string{
		"open":    {`id="start"`, "Pagar com Pix", "/l/pay.js", "/l/qrcode.js", "Dá para pagar até 31/12/2026 às 18:00."},
		"paid":    {"Já foi pago", `href="https://r.goonerspay.com.br/c#k=abc"`},
		"expired": {"Este link venceu", "31/12/2026 às 18:00"},
		"closed":  {"A loja encerrou este link"},
		"idle":    {"A loja não está recebendo pagamentos"},
	} {
		p := shop
		p.State = state
		if state == "open" || state == "expired" {
			p.Until = "31/12/2026 às 18:00"
		}
		if state == "paid" {
			p.ReceiptURL = "https://r.goonerspay.com.br/c#k=abc"
		}
		rec := httptest.NewRecorder()
		if err := p.Render(rec); err != nil || rec.Code != 200 {
			t.Fatalf("%s: %d %v", state, rec.Code, err)
		}
		html := rec.Body.String()
		for _, w := range append(words, "CNPJ 11.222.333/0001-81 · Recife", "R$\u00a045,00", "<strong>goonersPAY Pagamentos Ltda</strong>", "&lt;script&gt;") {
			if !strings.Contains(html, w) {
				t.Errorf("%s does not say %q:\n%s", state, w, html)
			}
		}
		if state != "open" && strings.Contains(html, "<script") || strings.Contains(html, "<img") || strings.Contains(html, "alert(1)</script>") || strings.Contains(html, "Ambiente de testes") {
			t.Errorf("%s:\n%s", state, html)
		}
		p.Shop, p.Title = "Café Aurora", "Cappuccino"
		rec = httptest.NewRecorder()
		if err := p.Render(rec); err != nil || regexp.MustCompile(`<script(?:\s[^>]*)?>\s*[^<\s]|<style|\sstyle=|\son[a-z]+=`).MatchString(rec.Body.String()) {
			t.Errorf("%s has inline script, style or an event handler attribute (%v)", state, err)
		}
	}
	// No such link.
	rec := httptest.NewRecorder()
	if err := (PayPage{Sandbox: true}).Render(rec); err != nil || rec.Code != 404 || !strings.Contains(rec.Body.String(), "Link não encontrado") || !strings.Contains(rec.Body.String(), "Ambiente de testes") {
		t.Fatalf("%d %v %s", rec.Code, err, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "og:") || rec.Header().Get("X-Robots-Tag") != "noindex" || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "form-action 'none'") {
		t.Fatalf("%v %s", rec.Header(), rec.Body)
	}
}

// Its files, and nothing else of the console, are served beside the links.
func TestPayAssets(t *testing.T) {
	h := PayAssets()
	get := func(path string) (int, string, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		b, _ := io.ReadAll(rec.Body)
		return rec.Code, rec.Header().Get("Content-Type"), string(b)
	}
	for _, p := range []string{"/l/pay.js", "/l/qr.js", "/l/qrcode.js"} {
		if code, typ, _ := get(p); code != 200 || !strings.Contains(typ, "javascript") {
			t.Errorf("%s: %d %s", p, code, typ)
		}
	}
	for _, p := range []string{"/l/pay.css", "/l/claim.css", "/l/tokens.css"} {
		if code, typ, _ := get(p); code != 200 || !strings.HasPrefix(typ, "text/css") {
			t.Errorf("%s: %d %s", p, code, typ)
		}
	}
	for _, p := range []string{"/l/app.js", "/l/", "/l/pay.html", "/l/index.html"} {
		if code, _, _ := get(p); code != 404 {
			t.Errorf("%s: %d, want 404", p, code)
		}
	}
	_, _, js := get("/l/pay.js")
	for _, bad := range []string{"eval(", "new Function", "document.write", "localStorage", "document.cookie"} {
		if strings.Contains(js, bad) {
			t.Errorf("pay.js uses %q", bad)
		}
	}
	// The one innerHTML puts back what the server drew.
	if n := strings.Count(js, "innerHTML"); n != 2 || !strings.Contains(js, "card.innerHTML = begun;") || !strings.Contains(js, "const begun = card.innerHTML;") {
		t.Errorf("pay.js uses innerHTML %d times", n)
	}
}
