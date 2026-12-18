package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"baton/internal/config"
	"baton/internal/harbor"
	"baton/internal/telemetry"
	"baton/internal/win"
)

// basalt drives Basalt: its server (basalt.exe serve, started by
// Launch-basalt.bat) runs the one model basalt_config.json names. Unlike
// TabbyAPI its server listens before the model is ready, so /health says
// whether a load is under way and how far it has got. The default release
// stops the server: a restart through the bat reloads exactly what
// basalt_config.json says. One Basalt runs at a time; baton's turn-taking
// keeps the cards to it. The API key is the one the running server was
// started with (--api-key or --api-key-file on its command line, so a key
// the bat changes works at once); what baton's config points to
// (api_key_env, api_key_file) is the fallback for a server started
// elsewhere.
type basalt struct {
	base

	fmu      sync.Mutex
	aliases  []string // the names basalt_config.json serves (aliases and pack names)
	model    string   // the model the running server names, as /health says it
	apiKey   string   // the key the running server serves with
	cfgStamp fileStamp

	mmu  sync.Mutex
	seen map[string]bool // requests already recorded
}

func newBasalt(c config.Engine, env *Env) *basalt {
	b := &basalt{base: base{cfg: c, env: env}, seen: map[string]bool{}}
	b.reloadFile()
	return b
}

func (b *basalt) IsLLM() bool { return true }

func (b *basalt) configPath() string {
	if b.cfg.Dir == "" {
		return ""
	}
	return filepath.Join(b.cfg.Dir, "basalt_config.json")
}

// reloadFile reads basalt_config.json again: the model names clients can ask
// for. A start reads them, and refreshFile once the file changes, so a model
// swapped in basalt_config.json is served at once.
func (b *basalt) reloadFile() {
	b.fmu.Lock()
	defer b.fmu.Unlock()
	b.cfgStamp = stampOf(b.configPath())
	b.aliases = nil
	data, err := os.ReadFile(b.configPath())
	if err != nil {
		return
	}
	var raw struct {
		Models []struct {
			Model string `json:"model"`
			Alias string `json:"alias"`
		} `json:"models"`
	}
	if json.Unmarshal(data, &raw) != nil {
		return
	}
	add := func(name string) {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(b.aliases, name) {
			b.aliases = append(b.aliases, name)
		}
	}
	for _, m := range raw.Models {
		add(m.Alias)
		// The pack's own name, with and without its extension: requests name
		// the file the way Basalt's own routes do.
		if base := filepath.Base(m.Model); base != "" && base != "." {
			add(base)
			add(strings.TrimSuffix(base, ".basalt"))
		}
	}
}

// refreshFile reads basalt_config.json again if it changed on disk.
func (b *basalt) refreshFile() {
	stamp := stampOf(b.configPath())
	b.fmu.Lock()
	same := stamp == b.cfgStamp
	b.fmu.Unlock()
	if !same {
		b.reloadFile()
	}
}

// keyFromArgs finds the API key in a Basalt command line: --api-key VALUE,
// --api-key=VALUE, --api-key-file FILE or --api-key-file=FILE.
func keyFromArgs(line string) string {
	args, err := windows.DecomposeCommandLine(line)
	if err != nil {
		return ""
	}
	for i, a := range args {
		switch {
		case a == "--api-key" && i+1 < len(args):
			return strings.TrimSpace(args[i+1])
		case strings.HasPrefix(a, "--api-key="):
			return strings.TrimSpace(strings.TrimPrefix(a, "--api-key="))
		case a == "--api-key-file" && i+1 < len(args):
			return readSecretFile(args[i+1])
		case strings.HasPrefix(a, "--api-key-file="):
			return readSecretFile(strings.TrimPrefix(a, "--api-key-file="))
		}
	}
	return ""
}

// refreshKey reads the key the running Basalt serves with, from its process's
// command line. Without one there it falls back to what baton's config
// points to.
func (b *basalt) refreshKey(procs []win.Proc) {
	key := ""
	for _, p := range procs {
		line, err := cmdLine(p.PID, p.Start)
		if err != nil {
			continue
		}
		if key = keyFromArgs(line); key != "" {
			break
		}
	}
	if key == "" {
		key = b.key()
	}
	b.fmu.Lock()
	b.apiKey = key
	b.fmu.Unlock()
}

func (b *basalt) hdr() http.Header {
	b.fmu.Lock()
	k := b.apiKey
	b.fmu.Unlock()
	h := http.Header{}
	if k != "" {
		h.Set("Authorization", "Bearer "+k)
	}
	return h
}

func (b *basalt) Upstream() (string, http.Header) {
	return strings.TrimRight(b.cfg.URL, "/"), b.hdr()
}

func (b *basalt) Serves(model string) (bool, string) {
	b.refreshFile() // a model swapped in basalt_config.json is served at once
	b.fmu.Lock()
	extra := slices.Clone(b.aliases)
	if b.model != "" {
		extra = append(extra, b.model)
	}
	b.fmu.Unlock()
	return b.servesList(model, extra)
}

func (b *basalt) Probe(ctx context.Context, snap *telemetry.Snapshot) Status {
	b.refreshFile()
	st := Status{URL: b.cfg.URL}
	procs := b.attribute(snap, portOf(b.cfg.URL))
	b.fill(&st, snap, procs)
	b.refreshKey(procs)
	b.fmu.Lock()
	st.Model = b.model
	b.fmu.Unlock()
	b.probeServer(ctx, &st, snap)
	if st.Up {
		b.probeMetrics(ctx, &st)
	}
	return st
}

// basaltHealth is what GET /health says; it answers without a key.
type basaltHealth struct {
	Status     string   `json:"status"`
	MaxContext int      `json:"max_context"`
	Model      string   `json:"model"`
	Loaded     bool     `json:"loaded"`
	Loading    bool     `json:"loading"`
	Percent    *float64 `json:"percent"`
}

// isConnTimeout reports whether the probe timed out, as opposed to being
// refused: a timeout means the server is there and too busy to answer, a
// refusal means nothing listens at the url.
func isConnTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func (b *basalt) probeServer(ctx context.Context, st *Status, snap *telemetry.Snapshot) {
	pctx, cancel := probeCtx(ctx)
	defer cancel()
	var h basaltHealth
	err := doJSON(pctx, "GET", b.cfg.URL+"/health", nil, nil, &h)
	var he *httpError
	switch {
	case err == nil:
		st.Up, st.Loaded, st.Loading = true, h.Loaded, h.Loading
		b.fmu.Lock()
		if h.Model != "" {
			st.Model, b.model = h.Model, h.Model
		}
		b.fmu.Unlock()
		if h.MaxContext > 0 {
			setKV(st, "window", h.MaxContext)
		}
		if h.Loading && h.Percent != nil {
			st.Detail = fmt.Sprintf("loading (%.0f%%)", *h.Percent)
		}
		if st.Up && !st.Loaded && !st.Loading {
			st.Detail = "model unloaded; a request to it loads it again"
		}
	case errors.As(err, &he) && he.Code == http.StatusServiceUnavailable:
		// The server answers 503 while it starts or loads its model
		// (--health-loading 503 keeps a proxy from taking any 200 as ready).
		st.Up, st.Loading = true, true
	case isConnTimeout(err) && snap.Listeners[portOf(b.cfg.URL)] != 0 && len(st.PIDs) > 0:
		// A timeout with one of ours on the port: the server is there but too
		// busy to answer within the probe (a load or a long prompt can do
		// that). A timeout alone proves nothing — on a Tailscale address a dead
		// listener times out instead of refusing, and a stopped Basalt must
		// not read as busy or a switch would wait it out.
		st.Up, st.Loaded, st.Busy, st.BusyWhy = true, true, true, "API not answering (busy)"
	case errors.As(err, &he):
		st.Up = true
		st.Err = err.Error()
		st.Loaded = maxMiB(st.VRAMMiB) > 2048
	default:
		// A refusal means nothing listens where the url points. The port may
		// still be owned by one of ours, bound to another address (Basalt's
		// server.host): that is a config mismatch, not work in flight, and a
		// switch must not wait it out as busy.
		if snap.Listeners[portOf(b.cfg.URL)] != 0 && len(st.PIDs) > 0 {
			st.Err = fmt.Sprintf("%s is not answering on %s: port %d is owned by %s on another address (check the config's server host against url)", b.cfg.Name, b.cfg.URL, portOf(b.cfg.URL), b.cfg.Name)
		} else if b.managedRunning() || len(st.PIDs) > 0 {
			st.Loading = true
			st.Detail = "loading model"
		}
		if gone, msg := b.managedExited(); gone {
			st.Err = "server exited (" + msg + ")"
			if tail := logTail(b.env.StateDir, b.cfg.Name, 3); tail != "" {
				st.Err += ": " + tail
			}
		}
	}
}

// setKV adds one KV pool fact to the status, keeping what is already there.
func setKV(st *Status, k string, v any) {
	kv, _ := st.Extra["kv"].(map[string]any)
	if kv == nil {
		kv = map[string]any{}
	}
	if _, ok := kv[k]; !ok {
		kv[k] = v
	}
	if st.Extra == nil {
		st.Extra = map[string]any{}
	}
	st.Extra["kv"] = kv
}

// basaltLive is the request the server is working on now, as /metrics says it.
type basaltLive struct {
	State     string   `json:"state"` // idle, reading, generating, loading, asleep, unloaded
	Queued    int      `json:"queued"`
	Prompt    int      `json:"prompt_tokens"`
	Generated int      `json:"generated"`
	TokS      float64  `json:"tok_s"`
	Phase     string   `json:"phase"`
	Prefill   *float64 `json:"prefill_tok_s_mean"`
	KV        struct {
		Used     int `json:"used_tokens"`
		Capacity int `json:"capacity_tokens"`
	} `json:"kv"`
}

// basaltMetrics is what baton reads of GET /metrics.
type basaltMetrics struct {
	Engine struct {
		MaxContext int `json:"max_context"`
	} `json:"engine"`
	Live     basaltLive  `json:"live"`
	Requests []basaltReq `json:"requests"`
}

// basaltReq is one finished request as /metrics lists it.
type basaltReq struct {
	ID        string   `json:"id"`
	Time      float64  `json:"time"` // when it started, Unix seconds
	Duration  float64  `json:"duration_s"`
	Finish    string   `json:"finish"`
	Route     string   `json:"path"`
	Prompt    int      `json:"prompt_tokens"`
	Reused    int      `json:"reused"` // from the conversation cache
	Output    int      `json:"output_tokens"`
	PromptMS  float64  `json:"prompt_ms"`
	DecodeTPS float64  `json:"decode_tok_s"`
	HitRate   *float64 `json:"hit_rate"` // experts found in the VRAM cache
	DraftsAll int      `json:"drafts_offered"`
	DraftsOK  int      `json:"drafts_accepted"`
	FirstTok  float64  `json:"ttft_s"`
}

func (r basaltReq) end() time.Time { return time.UnixMilli(int64((r.Time + r.Duration) * 1000)) }

// prefill is the rate the prompt was read at: the tokens the conversation
// cache did not hold, over the time reading took.
func (r basaltReq) prefill() float64 {
	read := r.Prompt - r.Reused
	if read <= 0 || r.PromptMS <= 0 {
		return 0
	}
	return round1(float64(read) / (r.PromptMS / 1000))
}

func (b *basalt) probeMetrics(ctx context.Context, st *Status) {
	mctx, cancel := probeCtx(ctx)
	defer cancel()
	var m basaltMetrics
	if err := doJSON(mctx, "GET", b.cfg.URL+"/metrics", b.hdr(), nil, &m); err != nil {
		return // not answering, or it refused the key: the GPU-load guess stays
	}
	st.Metered, st.BusyExact = true, true
	st.Busy, st.BusyWhy = basaltBusy(m.Live)
	if m.Engine.MaxContext > 0 {
		setKV(st, "window", m.Engine.MaxContext)
	}
	if m.Live.KV.Capacity > 0 {
		setKV(st, "pool", m.Live.KV.Capacity)
	}
	// The request under way, as Basalt's own Monitor shows it.
	if m.Live.State == "reading" || m.Live.State == "generating" {
		now := map[string]any{"state": m.Live.State}
		if m.Live.State == "generating" && m.Live.TokS > 0 {
			now["decode_tps"] = round1(m.Live.TokS)
		}
		if p := m.Live.Prefill; p != nil && *p > 0 {
			now["prefill_tps"] = round1(*p)
		}
		if st.Extra == nil {
			st.Extra = map[string]any{}
		}
		st.Extra["now"] = now
	}
	// The last request that finished, and its expert hit rate.
	var newest *basaltReq
	for i := range m.Requests {
		if newest == nil || m.Requests[i].end().After(newest.end()) {
			newest = &m.Requests[i]
		}
	}
	if newest != nil {
		if st.Extra == nil {
			st.Extra = map[string]any{}
		}
		st.Extra["last"] = basaltLast(*newest)
		if newest.HitRate != nil {
			st.Extra["expert_hit_pct"] = int(*newest.HitRate*100 + 0.5)
		}
	}
	b.record(st, m)
}

// basaltBusy says what the server is doing from its live state.
func basaltBusy(l basaltLive) (bool, string) {
	var why string
	switch {
	case l.State == "reading":
		why = fmt.Sprintf("reading a %s-token prompt", commas(l.Prompt))
	case l.State == "generating":
		why = fmt.Sprintf("generating (%s tokens", commas(l.Generated))
		if l.TokS > 0 {
			why += fmt.Sprintf(", %.0f t/s", l.TokS)
		}
		why += ")"
	case l.Phase != "":
		why = l.Phase // saving or restoring a session
	}
	if l.Queued > 0 {
		if why != "" {
			why += ", "
		}
		why += fmt.Sprintf("%d waiting", l.Queued)
	}
	return why != "", why
}

// basaltLast is a request as the engine card shows the last one.
func basaltLast(r basaltReq) *TabbyMetrics {
	m := &TabbyMetrics{
		At: r.end().Format("15:04:05"), Request: "request " + r.ID, Tokens: r.Output, Decode: r.DecodeTPS,
		Prompt: r.Prompt, PromptTPS: r.prefill(), FirstToken: r.FirstTok, Total: r.Duration,
		DraftOK: r.DraftsOK, DraftAll: r.DraftsAll,
	}
	if r.Prompt > 0 {
		m.CachedPct = r.Reused * 100 / r.Prompt
	}
	if r.DraftsAll > 0 {
		m.DraftPct = r.DraftsOK * 100 / r.DraftsAll
	}
	return m
}

// record hands the requests the server finished to the history, once each:
// Basalt lists them all, sent to it directly or through the gateway.
func (b *basalt) record(st *Status, m basaltMetrics) {
	if b.env.Record == nil {
		return
	}
	b.mmu.Lock()
	defer b.mmu.Unlock()
	for _, r := range m.Requests {
		key := b.cfg.Name + "|" + r.ID
		if r.ID == "" || b.seen[key] {
			continue
		}
		if len(b.seen) > 2000 {
			clear(b.seen) // a record seen again replaces itself in the history
		}
		b.seen[key] = true
		q := harbor.Request{
			Key: key, At: r.end(), Engine: b.cfg.Name, Model: st.Model, Source: "metrics", Status: 200,
			Route: r.Route, Prompt: r.Prompt, Cached: r.Reused, Output: r.Output,
			PromptTPS: r.prefill(), DecodeTPS: r.DecodeTPS, FirstTok: r.FirstTok, Total: r.Duration,
			DraftOK: r.DraftsOK, DraftAll: r.DraftsAll, Window: m.Engine.MaxContext,
		}
		if r.Finish == "error" {
			q.Status, q.Error = 500, "engine error"
		}
		b.env.Record(q)
	}
}

func (b *basalt) Release(ctx context.Context, mode string, st Status) error {
	switch mode {
	case "unload", "free":
		if !st.Up {
			return nil
		}
		// The server ends its engine, which frees its VRAM; it stays up, and
		// the next request (or baton) loads the model again.
		err := doJSON(ctx, "POST", b.cfg.URL+"/v1/unload", b.hdr(), map[string]any{}, nil)
		var he *httpError
		if errors.As(err, &he) && he.Code == http.StatusNotFound {
			return nil // no model loaded
		}
		if err != nil {
			return fmt.Errorf("unload: %w", err)
		}
		return nil
	default:
		return b.stop(st)
	}
}

func (b *basalt) Acquire(ctx context.Context, model string, progress func(string)) error {
	snap := b.env.Sample()
	st := b.Probe(ctx, snap)
	if st.Up && st.Loaded {
		return nil
	}
	b.fmu.Lock()
	name := model
	if name == "" {
		if b.model != "" {
			name = b.model
		} else if len(b.aliases) > 0 {
			name = b.aliases[0]
		}
	}
	b.fmu.Unlock()
	label := firstOf(name, "the model")
	if st.Up && !st.Loaded {
		// The server is up with no model: ask it to load the one it knows.
		if name == "" {
			return errors.New("basalt is up with no model and basalt_config.json names none")
		}
		progress("loading " + label)
		lctx, cancel := context.WithTimeout(ctx, b.cfg.ReadyTimeout.Duration)
		defer cancel()
		// Basalt loads before it answers: the call ends with the model ready.
		if err := doJSON(lctx, "POST", b.cfg.URL+"/v1/load", b.hdr(), map[string]any{"model": name}, nil); err != nil {
			return fmt.Errorf("load %s: %w", label, err)
		}
	} else if !st.Loading {
		if err := b.launch(); err != nil {
			return err
		}
	}
	start := time.Now()
	rctx, cancel := context.WithTimeout(ctx, b.cfg.ReadyTimeout.Duration)
	defer cancel()
	err := waitUntil(rctx, time.Second, func() (bool, error) {
		s := b.Probe(rctx, b.env.Sample())
		if s.Up && s.Loaded {
			return true, nil
		}
		if gone, msg := b.managedExited(); gone {
			e := "basalt exited while loading (" + msg + ")"
			if tail := logTail(b.env.StateDir, b.cfg.Name, 5); tail != "" {
				e += ":\n" + tail
			}
			return false, errors.New(e)
		}
		progress(fmt.Sprintf("loading %s, %ds", label, int(time.Since(start).Seconds())))
		return false, nil
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("basalt did not load %s within %s", label, b.cfg.ReadyTimeout.Duration)
	}
	return err
}
