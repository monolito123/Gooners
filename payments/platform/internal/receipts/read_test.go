package receipts

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// pagingRelay answers each REQ with what answer returns, and then with end.
func pagingRelay(t *testing.T, answer func(until int64) []*nostr.Event, end func(sub string) []any) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		put := func(v ...any) { b, _ := json.Marshal(v); _ = ws.Write(r.Context(), websocket.MessageText, b) }
		put("AUTH", "who are you?") // a relay may ask at once
		for {
			_, data, err := ws.Read(r.Context())
			if err != nil {
				return
			}
			var f []json.RawMessage
			_ = json.Unmarshal(data, &f)
			if string(f[0]) != `"REQ"` {
				continue
			}
			var sub string
			filter := struct {
				Until int64 `json:"until"`
			}{1 << 40}
			_ = json.Unmarshal(f[1], &sub)
			_ = json.Unmarshal(f[2], &filter)
			put("NOTICE", "hello")
			for _, ev := range answer(filter.Until) {
				put("EVENT", sub, ev)
			}
			if e := end(sub); e != nil {
				put(e...)
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

// A relay that gives a few events at a time is asked until it has no more, and what it was not asked
// for or cannot be what it says is left out.
func TestRead(t *testing.T) {
	ours, _ := nostr.GenerateKeys()
	theirs, _ := nostr.GenerateKeys()
	sign := func(k nostr.Keys, kind int, at int64, content string) *nostr.Event {
		ev := &nostr.Event{CreatedAt: at, Kind: kind, Tags: [][]string{}, Content: content}
		if err := ev.Sign(k, nil); err != nil {
			t.Fatal(err)
		}
		return ev
	}
	var held []*nostr.Event // newest first
	for i := range 7 {
		held = append(held, sign(ours, 7716, int64(100-i/2), fmt.Sprint(i))) // two of the same second
	}
	changed := *held[0]
	changed.Content = "changed"
	junk := []*nostr.Event{&changed, sign(theirs, 7716, 99, "theirs"), sign(ours, 7711, 99, "a receipt")}
	pages := func(until int64) (out []*nostr.Event) {
		out = append(out, junk...)
		for _, ev := range held {
			if ev.CreatedAt <= until && len(out) < len(junk)+3 {
				out = append(out, ev)
			}
		}
		return out
	}
	done := func(sub string) []any { return []any{"EOSE", sub} }
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	got, err := Read(ctx, nil, pagingRelay(t, pages, done), []string{ours.PubHex}, 7715, 7716)
	if err != nil || len(got) != len(held) {
		t.Fatalf("read %d of %d: %v", len(got), len(held), err)
	}
	for i, ev := range got {
		if ev.ID != held[i].ID {
			t.Fatalf("event %d is %q", i, ev.Content)
		}
	}

	// A relay that refuses, or stops halfway, has given what it has given.
	refuses := func(sub string) []any { return []any{"CLOSED", sub, "restricted: pay first"} }
	if got, err := Read(ctx, nil, pagingRelay(t, pages, refuses), []string{ours.PubHex}, 7716); err == nil || !strings.Contains(err.Error(), "pay first") || len(got) != 3 {
		t.Fatalf("refused: %d events, %v", len(got), err)
	}
	short, stop := context.WithTimeout(ctx, 300*time.Millisecond)
	defer stop()
	if got, err := Read(short, nil, pagingRelay(t, pages, func(string) []any { return nil }), []string{ours.PubHex}, 7716); err == nil || len(got) != 3 {
		t.Fatalf("a relay that stops: %d events, %v", len(got), err)
	}
	if _, err := Read(ctx, nil, "ws://127.0.0.1:1", []string{ours.PubHex}, 7716); err == nil {
		t.Fatal("read from nobody")
	}
}
