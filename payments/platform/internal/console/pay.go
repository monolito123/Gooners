package console

import (
	"bytes"
	_ "embed"
	"html/template"
	"net/http"
)

// PayPage is the page behind a payment link (docs/02 §4.8): what the server knows of it. Its script
// asks for the Pix charge once the customer wants to pay, and follows it.
type PayPage struct {
	// State is open, paid, expired, closed or idle: the shop takes no payments. Without a Shop there
	// is no such link.
	State            string
	Shop, CNPJ, City string
	Title, Price     string
	Until            string // when it ends, if it does
	URL              string
	ReceiptURL       string // of one that is paid once, when it was
	Receiver         string // whom the customer's bank names as the receiver
	Sandbox          bool
}

//go:embed pay.html
var payHTML string

var payTemplate = template.Must(template.New("pay").Parse(payHTML))

const payPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// Render writes the page.
func (p PayPage) Render(w http.ResponseWriter) error {
	var b bytes.Buffer
	if err := payTemplate.Execute(&b, p); err != nil {
		http.Error(w, "Não conseguimos abrir a página agora. Tente de novo daqui a pouco.", http.StatusInternalServerError)
		return err
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", payPolicy)
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	h.Set("X-Robots-Tag", "noindex")
	if p.Shop == "" {
		w.WriteHeader(http.StatusNotFound)
	}
	_, err := w.Write(b.Bytes())
	return err
}

// PayAssets serves the page's scripts and styles at /l/…: these files and nothing else. Links have
// two parts after /l, so no name of a shop meets one of them.
func PayAssets() http.Handler {
	assets := map[string]string{
		"/l/pay.js": "pay/pay.js", "/l/pay.css": "pay/pay.css", "/l/qr.js": "qr.js", "/l/qrcode.js": "vendor/qrcode.js",
		"/l/claim.css": "claim/claim.css", "/l/tokens.css": "tokens.css",
	}
	static := http.FileServer(http.FS(Files()))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := assets[r.URL.Path]
		if !ok {
			_ = PayPage{}.Render(w)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/" + name
		static.ServeHTTP(w, r2)
	})
}
