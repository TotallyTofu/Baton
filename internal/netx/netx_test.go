package netx

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// The Tailscale listener lets in Tailscale devices that name this PC, and
// nothing from the LAN or a DNS-rebinding page.
func TestGuard(t *testing.T) {
	ip := net.ParseIP("100.101.102.103").To4()
	name, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	name = strings.ToLower(name)
	var trusted bool
	h := guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { trusted = Trusted(r) }), ip)
	cases := []struct {
		remote, host string
		ok           bool
	}{
		{"100.90.1.2:50000", "100.101.102.103:9797", true},
		{"[fd7a:115c:a1e0::1]:50000", "100.101.102.103:9797", true},
		{"100.90.1.2:50000", name + ":9797", true},
		{"100.90.1.2:50000", name + ".tail1234.ts.net:9797", true},
		{"100.90.1.2:50000", name + ".tail1234.ts.net.:9797", true},
		{"127.0.0.1:50000", "100.101.102.103:9797", true},
		{"192.168.1.20:50000", "100.101.102.103:9797", false},   // the LAN
		{"100.63.255.255:50000", "100.101.102.103:9797", false}, // just below 100.64.0.0/10
		{"100.128.0.1:50000", "100.101.102.103:9797", false},    // just above it
		{"100.90.1.2:50000", "evil.example:9797", false},        // DNS rebinding
		{"100.90.1.2:50000", name + ".evil.example:9797", false},
		{"100.90.1.2:50000", "100.101.102.104:9797", false},
	}
	for _, c := range cases {
		trusted = false
		r := httptest.NewRequest("GET", "/api/status", nil)
		r.RemoteAddr, r.Host = c.remote, c.host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if got := w.Code == http.StatusOK && trusted; got != c.ok {
			t.Errorf("from %s as %s: let in %v (HTTP %d), want %v", c.remote, c.host, got, w.Code, c.ok)
		}
	}
}

// A request that did not come through the guard is never trusted.
func TestUntrustedByDefault(t *testing.T) {
	if Trusted(httptest.NewRequest("GET", "/", nil)) {
		t.Fatal("a plain request reads as trusted")
	}
}
