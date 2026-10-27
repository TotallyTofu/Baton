package server

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"baton/internal/config"
)

func serve(s *Server, method, path, host string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.Host = host
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

// Changes need the dashboard's own header and no foreign Origin, so another
// page in the browser cannot hold the GPUs or quit baton; and the dashboard
// answers only to this PC's names (DNS rebinding).
func TestGuard(t *testing.T) {
	s := &Server{cfg: config.Default()}
	cases := []struct {
		name, method, path, host string
		hdr                      map[string]string
	}{
		{"a POST without X-Baton", "POST", "/api/hold", "127.0.0.1:9797", nil},
		{"a POST from another site", "POST", "/api/quit", "127.0.0.1:9797", map[string]string{"X-Baton": "dashboard", "Origin": "http://evil.example"}},
		{"a POST from a look-alike origin", "POST", "/api/quit", "127.0.0.1:9797", map[string]string{"X-Baton": "dashboard", "Origin": "http://127.0.0.1:9797.evil.example"}},
		{"a rebinding host", "GET", "/api/status", "evil.example:9797", nil},
		{"a rebinding host posting", "POST", "/api/hold", "evil.example:9797", map[string]string{"X-Baton": "dashboard"}},
	}
	for _, c := range cases {
		if w := serve(s, c.method, c.path, c.host, c.hdr); w.Code != http.StatusForbidden {
			t.Errorf("%s: HTTP %d, want 403", c.name, w.Code)
		}
	}
	// The dashboard's own POST gets past the guard (to the route; an unknown
	// one answers 404, so no broker is needed here).
	w := serve(s, "POST", "/api/nope", "127.0.0.1:9797", map[string]string{"X-Baton": "dashboard", "Origin": "http://127.0.0.1:9797"})
	if w.Code == http.StatusForbidden {
		t.Fatalf("the dashboard's own POST was refused: %s", w.Body.String())
	}
}

// The page loads, with its content security policy, and every stylesheet and
// script it names is in the binary with the right type.
func TestPageAndAssets(t *testing.T) {
	s := &Server{cfg: config.Default()}
	w := serve(s, "GET", "/", "127.0.0.1:9797", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "<html") {
		t.Fatalf("index: HTTP %d", w.Code)
	}
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Fatalf("index CSP = %q", csp)
	}
	refs := regexp.MustCompile(`(?:src|href)="(/assets/[^"]+)"`).FindAllStringSubmatch(w.Body.String(), -1)
	if len(refs) < 5 {
		t.Fatalf("index names %d assets, want the stylesheet and the scripts", len(refs))
	}
	for _, m := range refs {
		a := serve(s, "GET", m[1], "127.0.0.1:9797", nil)
		ct := a.Header().Get("Content-Type")
		want := "text/javascript"
		if strings.HasSuffix(m[1], ".css") {
			want = "text/css"
		}
		if a.Code != 200 || !strings.HasPrefix(ct, want) || a.Body.Len() == 0 {
			t.Errorf("%s: HTTP %d, %q, %d bytes", m[1], a.Code, ct, a.Body.Len())
		}
	}
	for _, p := range []string{"/assets/missing.js", "/assets/../server.go", "/assets/web/app.js", "/assets/index.html"} {
		if a := serve(s, "GET", p, "127.0.0.1:9797", nil); a.Code != 404 {
			t.Errorf("%s: HTTP %d, want 404", p, a.Code)
		}
	}
}
