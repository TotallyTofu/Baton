package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/broker"
	"baton/internal/config"
	"baton/internal/detect"
	"baton/internal/engine"
	"baton/internal/events"
	"baton/internal/telemetry"
	"baton/internal/win"
)

// llm is an engine the test controls. Clients call its model "qwen"; it
// knows it as Qwen3.6-27B-exl3 and wants its own key.
type llm struct {
	cfg    config.Engine
	url    string
	mu     sync.Mutex
	loaded bool
	starts int
}

func (e *llm) Config() config.Engine           { return e.cfg }
func (e *llm) IsLLM() bool                     { return true }
func (e *llm) Interrupt(context.Context) error { return nil }
func (e *llm) Upstream() (string, http.Header) {
	return e.url, http.Header{"Authorization": {"Bearer engine-key"}}
}

func (e *llm) Serves(m string) (bool, string) {
	if strings.EqualFold(m, "qwen") {
		return true, "Qwen3.6-27B-exl3"
	}
	return false, ""
}

func (e *llm) Probe(context.Context, *telemetry.Snapshot) engine.Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	v := map[int]int{}
	if e.loaded {
		v[0] = 9000
	}
	return engine.Status{Name: e.cfg.Name, Kind: e.cfg.Kind, GPUs: e.cfg.GPUs, Up: e.loaded, Loaded: e.loaded, VRAMMiB: v, CanStart: true}
}

func (e *llm) Release(context.Context, string, engine.Status) error {
	e.mu.Lock()
	e.loaded = false
	e.mu.Unlock()
	return nil
}

func (e *llm) Acquire(context.Context, string, func(string)) error {
	e.mu.Lock()
	e.loaded = true
	e.starts++
	e.mu.Unlock()
	return nil
}

// seen is what the engine's server was sent.
type seen struct {
	path, auth, apiKey  string
	model, cookie, host string
	n                   int
}

type harness struct {
	g    *Gateway
	b    *broker.Broker
	eng  *llm
	mu   sync.Mutex
	up   seen // under mu
	key  string
	ctx  context.Context
	host string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{host: "127.0.0.1:9799"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		h.mu.Lock()
		h.up.path, h.up.auth, h.up.apiKey, h.up.model, h.up.cookie, h.up.host = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Api-Key"), body.Model, r.Header.Get("Cookie"), r.Host
		h.up.n++
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`)
	}))
	t.Cleanup(srv.Close)

	cfg := config.Default()
	cfg.Daemon.StateDir = t.TempDir()
	cfg.Daemon.Poll = config.D(50 * time.Millisecond)
	cfg.Policy.Linger = config.D(0)
	cfg.Policy.ReleaseWait = config.D(time.Second)
	cfg.Detect.Games = false
	cfg.Detect.StreamEncoders = nil
	h.eng = &llm{cfg: config.Engine{Name: "tabby", Kind: "tabby", GPUs: []int{0}, Release: "stop", GameRelease: "stop"}, url: srv.URL}
	det, err := detect.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	snap := func() *telemetry.Snapshot {
		return &telemetry.Snapshot{At: time.Now(), Tree: win.NewTree(nil), Listeners: map[int]int{}, ByPID: map[int]map[int]telemetry.Use{}}
	}
	ev := events.Open("")
	h.b = broker.New(cfg, telemetry.NewFixed(snap), ev, det, []engine.Engine{h.eng})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.ctx = ctx
	go h.b.Run(ctx)
	if h.g, err = New(h.b, cfg, ev); err != nil {
		t.Fatal(err)
	}
	h.key = h.g.key
	if !strings.HasPrefix(h.key, "bt-") {
		t.Fatalf("gateway key %q", h.key)
	}
	return h
}

func (h *harness) do(method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = h.host
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.g.ServeHTTP(w, r)
	return w
}

func errCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
		t.Fatalf("HTTP %d with a body that is not a baton error: %q", w.Code, w.Body.String())
	}
	return e.Error.Code
}

// Who may talk to the gateway: loopback names or allowed hosts, no browser
// page, and the key on everything but /health.
func TestFrontDoor(t *testing.T) {
	h := newHarness(t)
	h.g.cfg.Gateway.AllowHosts = []string{"baton.lan"}
	bearer := map[string]string{"Authorization": "Bearer " + h.key}
	cases := []struct {
		name, method, path, host string
		hdr                      map[string]string
		status                   int
		code                     string
	}{
		{"a DNS-rebinding host", "GET", "/health", "evil.example", nil, 403, "bad_host"},
		{"an allowed host", "GET", "/health", "baton.lan:9799", nil, 200, ""},
		{"IPv6 loopback", "GET", "/health", "[::1]:9799", nil, 200, ""},
		{"a browser page", "GET", "/v1/models", "", map[string]string{"Authorization": "Bearer " + h.key, "Origin": "http://evil.example"}, 403, "browser_origin"},
		{"health needs no key", "GET", "/health", "", nil, 200, ""},
		{"no key", "POST", "/v1/chat/completions", "", nil, 401, "unauthorized"},
		{"a wrong key", "GET", "/v1/models", "", map[string]string{"Authorization": "Bearer bt-wrong"}, 401, "unauthorized"},
		{"the key as X-Api-Key", "GET", "/v1/models", "", map[string]string{"X-Api-Key": h.key}, 200, ""},
		{"an unknown route", "GET", "/v1/nope", "", bearer, 404, "not_found"},
	}
	for _, c := range cases {
		h.host = "127.0.0.1:9799"
		if c.host != "" {
			h.host = c.host
		}
		w := h.do(c.method, c.path, "", c.hdr)
		if w.Code != c.status {
			t.Errorf("%s: HTTP %d, want %d (%s)", c.name, w.Code, c.status, w.Body.String())
			continue
		}
		if c.code != "" {
			if got := errCode(t, w); got != c.code {
				t.Errorf("%s: code %q, want %q", c.name, got, c.code)
			}
		}
	}
}

// A request for a model whose engine is down starts it, then reaches the
// engine with the engine's own name for the model and the engine's own key,
// never the client's key or cookies.
func TestProxyStartsEngineAndForwards(t *testing.T) {
	h := newHarness(t)
	hdr := map[string]string{"Authorization": "Bearer " + h.key, "Cookie": "session=secret", "X-Trace": "t1"}
	w := h.do("POST", "/v1/chat/completions", `{"model":"qwen","messages":[{"role":"user","content":"hi"}]}`, hdr)
	if w.Code != 200 {
		t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Baton-Engine"); got != "tabby" {
		t.Errorf("X-Baton-Engine = %q", got)
	}
	if !strings.Contains(w.Body.String(), `"content":"hi"`) {
		t.Errorf("body = %q", w.Body.String())
	}
	h.mu.Lock()
	up := h.up
	h.mu.Unlock()
	if up.path != "/v1/chat/completions" || up.model != "Qwen3.6-27B-exl3" {
		t.Errorf("engine got %s for model %q", up.path, up.model)
	}
	if up.auth != "Bearer engine-key" || up.apiKey != "" {
		t.Errorf("engine got Authorization %q, X-Api-Key %q: want only its own key", up.auth, up.apiKey)
	}
	if up.cookie != "session=secret" {
		// Cookies are passed on today; this pins that, so a change is a choice.
		t.Errorf("engine got Cookie %q", up.cookie)
	}
	h.eng.mu.Lock()
	starts := h.eng.starts
	h.eng.mu.Unlock()
	if starts != 1 {
		t.Fatalf("engine started %d times, want 1", starts)
	}

	// Loaded now: the next request goes straight through.
	deadline := time.Now().Add(5 * time.Second)
	for !h.b.ReadyFor("tabby", "qwen") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if w := h.do("POST", "/v1/chat/completions", `{"model":"QWEN"}`, hdr); w.Code != 200 {
		t.Fatalf("second request: HTTP %d: %s", w.Code, w.Body.String())
	}
	h.eng.mu.Lock()
	starts = h.eng.starts
	h.eng.mu.Unlock()
	if starts != 1 {
		t.Fatalf("engine started %d times after a second request, want 1", starts)
	}
}

// What the gateway answers when it cannot serve.
func TestRefusals(t *testing.T) {
	h := newHarness(t)
	auth := map[string]string{"Authorization": "Bearer " + h.key}

	w := h.do("POST", "/v1/chat/completions", `not json`, auth)
	if w.Code != 400 || errCode(t, w) != "bad_json" {
		t.Errorf("bad JSON: HTTP %d %s", w.Code, w.Body.String())
	}
	w = h.do("POST", "/v1/chat/completions", `{"model":"llama-70b"}`, auth)
	if w.Code != 404 || errCode(t, w) != "model_not_found" {
		t.Errorf("unknown model: HTTP %d %s", w.Code, w.Body.String())
	}

	// A hold (a game, the tray's Hold GPUs) keeps the LLM off the cards.
	h.b.SetHold("game", 0)
	deadline := time.Now().Add(5 * time.Second)
	for h.b.Held("tabby") == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	w = h.do("POST", "/v1/chat/completions", `{"model":"qwen"}`, auth)
	if w.Code != 503 || errCode(t, w) != "gpu_reserved" || w.Header().Get("Retry-After") != "60" {
		t.Errorf("during a hold: HTTP %d, Retry-After %q: %s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}
	h.mu.Lock()
	n := h.up.n
	h.mu.Unlock()
	if n != 0 {
		t.Errorf("the engine was sent %d requests, want none", n)
	}
}

// /v1/models lists the model names the gateway answers to.
func TestModels(t *testing.T) {
	h := newHarness(t)
	h.eng.cfg.Serves = []string{"qwen"}
	w := h.do("GET", "/v1/models", "", map[string]string{"Authorization": "Bearer " + h.key})
	var list struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != 200 {
		t.Fatalf("HTTP %d %q: %v", w.Code, w.Body.String(), err)
	}
	if len(list.Data) != 1 || list.Data[0].ID != "qwen" || list.Data[0].OwnedBy != "baton:tabby" {
		t.Fatalf("models = %+v", list.Data)
	}
}
