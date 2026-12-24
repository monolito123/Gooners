package pan

import (
	"encoding/json"
	"fmt"
	"log/slog"
)

// Hide masks card numbers in whatever is logged: the message, the errors, the values. It is a
// slog.HandlerOptions.ReplaceAttr. Nothing should log one to begin with; this is for the day
// something does.
func Hide(_ []string, a slog.Attr) slog.Attr {
	switch a.Value.Kind() {
	case slog.KindString:
		a.Value = slog.StringValue(Mask(a.Value.String()))
	case slog.KindAny:
		switch v := a.Value.Any().(type) {
		case error:
			a.Value = slog.StringValue(Mask(v.Error()))
		case fmt.Stringer:
			a.Value = slog.StringValue(Mask(v.String()))
		default:
			if b, err := json.Marshal(v); err == nil {
				if s := Mask(string(b)); s != string(b) {
					a.Value = slog.StringValue(s)
				}
			}
		}
	}
	return a
}
