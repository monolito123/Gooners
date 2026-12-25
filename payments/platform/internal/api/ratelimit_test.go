package api

import (
	"net/http/httptest"
	"testing"
)

func TestClientIP(t *testing.T) {
	for _, tc := range []struct {
		peer, forwarded string
		proxy           bool
		want            string
	}{
		{"203.0.113.7:4711", "", false, "203.0.113.7"},
		{"203.0.113.7:4711", "198.51.100.1", false, "203.0.113.7"}, // anybody can send the header
		{"10.0.0.2:4711", "198.51.100.1", true, "198.51.100.1"},
		{"10.0.0.2:4711", "192.0.2.1, 198.51.100.1", true, "198.51.100.1"}, // the last one is the proxy's own word
		// One line has a whole /64.
		{"[2001:db8:1:2:3:4:5:6]:4711", "", false, "2001:db8:1:2::/64"},
		{"10.0.0.2:4711", "2001:db8:1:2:ffff::1", true, "2001:db8:1:2::/64"},
		{"10.0.0.2:4711", "2001:db8:1:3::1", true, "2001:db8:1:3::/64"},
		{"[fe80::1%eth0]:4711", "", false, "fe80::/64"},
		{"[::ffff:203.0.113.7]:4711", "", false, "::ffff:203.0.113.7"},
		{"unknown", "", false, "unknown"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.peer
		if tc.forwarded != "" {
			r.Header.Set("X-Forwarded-For", tc.forwarded)
		}
		if got := clientIP(r, tc.proxy); got != tc.want {
			t.Errorf("%s forwarded for %q: %q, want %q", tc.peer, tc.forwarded, got, tc.want)
		}
	}
}
