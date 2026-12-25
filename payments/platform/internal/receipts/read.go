package receipts

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"github.com/coder/websocket"

	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// Read returns the events of these authors and kinds that a relay holds, and what it had given when
// it failed. It takes the relay's word for nothing: an event that is not what was asked for, or whose
// signature does not hold, is left out.
func Read(ctx context.Context, client *http.Client, url string, authors []string, kinds ...int) (out []*nostr.Event, err error) {
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		return nil, err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	put := func(v ...any) error {
		msg, _ := json.Marshal(v)
		return conn.Write(ctx, websocket.MessageText, msg)
	}
	filter := map[string]any{"authors": authors, "kinds": kinds, "limit": 500}
	seen := map[string]bool{}
	// A relay gives the newest events, and no more than it likes: then it is asked for older ones.
	for page := 0; ; page++ {
		sub, had := strconv.Itoa(page), len(out)
		if err := put("REQ", sub, filter); err != nil {
			return out, err
		}
		for more := true; more; {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return out, err
			}
			var f []json.RawMessage
			var typ, id, reason string
			if json.Unmarshal(data, &f) != nil || len(f) < 2 || json.Unmarshal(f[0], &typ) != nil || json.Unmarshal(f[1], &id) != nil || id != sub {
				continue
			}
			switch typ {
			case "EVENT":
				var ev nostr.Event
				if len(f) < 3 || json.Unmarshal(f[2], &ev) != nil || seen[ev.ID] || !slices.Contains(authors, ev.PubKey) || !slices.Contains(kinds, ev.Kind) || ev.Verify() != nil {
					continue
				}
				seen[ev.ID], out = true, append(out, &ev)
				if until, ok := filter["until"].(int64); !ok || ev.CreatedAt < until {
					filter["until"] = ev.CreatedAt
				}
			case "EOSE":
				more = false
			case "CLOSED":
				if len(f) > 2 {
					_ = json.Unmarshal(f[2], &reason)
				}
				return out, fmt.Errorf("the relay refused to answer: %s", reason)
			}
		}
		if len(out) == had {
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return out, nil
		}
		if err := put("CLOSE", sub); err != nil {
			return out, err
		}
	}
}
