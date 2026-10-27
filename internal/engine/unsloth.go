package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"baton/internal/config"
	"baton/internal/harbor"
	"baton/internal/telemetry"
	"baton/internal/win"
)

// unsloth drives Unsloth Studio. Studio stays up (its desktop app owns it);
// baton unloads and reloads the model over Studio's API, which needs an API
// key made in Studio (Settings > API keys). Without a key baton can still free
// the card by stopping the llama-server Studio runs the model in, but it
// cannot load the model back.
type unsloth struct {
	base
	smu       sync.Mutex
	loaded    []string             // identifiers loaded at last probe
	current   map[string]any       // last status of a loaded model, for restoring it
	known     map[int]int64        // model servers Studio has reported, PID -> start
	placedFor string               // the model placedAt belongs to
	placedAt  time.Time            // when Studio fitted it to the free memory
	own       map[string]time.Time // models Studio ran itself (base id) -> last seen
	seen      map[string]string    // monitor rows recorded -> what they said then
}

func newUnsloth(c config.Engine, env *Env) *unsloth {
	u := &unsloth{base: base{cfg: c, env: env}, known: map[int]int64{}, own: map[string]time.Time{}, seen: map[string]string{}}
	u.current = u.readSaved()
	return u
}

// cmdLine reads a process's command line; tests replace it.
var cmdLine = win.CommandLine

var (
	aliasArg   = regexp.MustCompile(`(?:^|\s)--alias(?:=|\s+)("[^"]*"|\S+)`)
	keyFileArg = regexp.MustCompile(`(?:^|\s)--api-key-file(?:=|\s+)("[^"]*"|\S+)`)
	keyArg     = regexp.MustCompile(`(?:^|\s)--api-key(?:=|\s+)("[^"]*"|\S+)`)
)

// modelServer is a llama-server Studio runs a chat model in, and the model.
type modelServer struct {
	proc    win.Proc
	model   string
	key     string // its API key, given on the command line
	keyFile string // or the file Studio wrote it to
}

func (s modelServer) apiKey() string {
	if s.key != "" {
		return s.key
	}
	return readSecretFile(s.keyFile)
}

// modelServers finds the llama-servers among procs that serve a chat model.
// Studio starts that one with --alias (the model's public id); the others it
// runs (RAG embeddings, the FLUX prompt upsampler, speech) have none.
func modelServers(procs []win.Proc) []modelServer {
	var out []modelServer
	for _, p := range procs {
		if !strings.HasPrefix(strings.ToLower(p.Name), "llama-server") {
			continue
		}
		line, err := cmdLine(p.PID, p.Start)
		if err != nil {
			continue
		}
		m := aliasArg.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		s := modelServer{proc: p, model: strings.Trim(m[1], `"`)}
		if k := keyFileArg.FindStringSubmatch(line); k != nil {
			s.keyFile = strings.Trim(k[1], `"`)
		} else if k := keyArg.FindStringSubmatch(line); k != nil {
			s.key = strings.Trim(k[1], `"`)
		}
		out = append(out, s)
	}
	return out
}

// place returns when Studio fitted model to the cards. It measures the free
// memory just before it starts the model's first llama-server and a retry
// after a crash keeps that plan, so this is the earliest server start seen
// while model stays the one loading or loaded.
func (u *unsloth) place(model string, servers []modelServer) time.Time {
	u.smu.Lock()
	defer u.smu.Unlock()
	if !strings.EqualFold(model, u.placedFor) {
		u.placedFor, u.placedAt = model, time.Time{}
	}
	if model == "" {
		return time.Time{}
	}
	for _, s := range servers {
		// The alias is the id Studio reports; one server is the model's anyway.
		if len(servers) > 1 && !strings.EqualFold(s.model, model) {
			continue
		}
		if t := fileTime(s.proc.Start); !t.IsZero() && (u.placedAt.IsZero() || t.Before(u.placedAt)) {
			u.placedAt = t
		}
	}
	return u.placedAt
}

// unregistered returns the models of servers Studio has not reported while
// it reports nothing loaded or loading: loads its model auto-switch (Settings
// > API) started for an OpenAI request, which skip the registry its status
// reads. While it reports a model, its servers are noted as known, so one
// that is shutting down after an unload never reads as a new load.
func (u *unsloth) unregistered(servers []modelServer, reported bool) []string {
	u.smu.Lock()
	defer u.smu.Unlock()
	alive := map[int]bool{}
	var out []string
	for _, s := range servers {
		alive[s.proc.PID] = true
		start, ok := u.known[s.proc.PID]
		switch {
		case reported:
			u.known[s.proc.PID] = s.proc.Start
		case !ok || start != s.proc.Start:
			out = append(out, s.model)
		}
	}
	for pid := range u.known {
		if !alive[pid] {
			delete(u.known, pid)
		}
	}
	return out
}

func (u *unsloth) IsLLM() bool { return true }

func (u *unsloth) key() string { return u.base.key() }

func (u *unsloth) hdr() http.Header {
	h := http.Header{}
	if k := u.key(); k != "" {
		h.Set("Authorization", "Bearer "+k)
	}
	return h
}

func (u *unsloth) Upstream() (string, http.Header) { return strings.TrimRight(u.cfg.URL, "/"), u.hdr() }

func (u *unsloth) Serves(model string) (bool, string) {
	u.smu.Lock()
	extra := append([]string(nil), u.loaded...)
	u.smu.Unlock()
	return u.servesList(model, extra)
}

func (u *unsloth) savedPath() string {
	return filepath.Join(u.env.StateDir, u.cfg.Name+"-last-model.json")
}

func (u *unsloth) readSaved() map[string]any {
	b, err := os.ReadFile(u.savedPath())
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m
}

func (u *unsloth) save(m map[string]any) {
	_ = os.MkdirAll(u.env.StateDir, 0o755)
	b, _ := json.MarshalIndent(m, "", "  ")
	_ = os.WriteFile(u.savedPath(), b, 0o600)
}

// ids reads model identifiers out of Studio's loaded/loading arrays, whose
// entries may be plain strings or objects.
func ids(v any) []string {
	arr, _ := v.([]any)
	var out []string
	for _, e := range arr {
		switch x := e.(type) {
		case string:
			out = append(out, x)
		case map[string]any:
			for _, k := range []string{"model_identifier", "model_path", "id", "model", "name"} {
				if s, ok := x[k].(string); ok && s != "" {
					out = append(out, s)
					break
				}
			}
		}
	}
	return out
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func (u *unsloth) status(ctx context.Context) (map[string]any, error) {
	var m map[string]any
	err := doJSON(ctx, "GET", u.cfg.URL+"/api/inference/status", u.hdr(), nil, &m)
	return m, err
}

func (u *unsloth) Probe(ctx context.Context, snap *telemetry.Snapshot) Status {
	st := Status{URL: u.cfg.URL}
	u.fill(&st, snap, u.attribute(snap, portOf(u.cfg.URL)))
	pctx, cancel := probeCtx(ctx)
	defer cancel()
	var health map[string]any
	if err := doJSON(pctx, "GET", u.cfg.URL+"/api/health", nil, nil, &health); err != nil {
		if isConnRefused(err) {
			st.Detail = "Studio not running"
		} else {
			st.Err = err.Error()
		}
		return st
	}
	st.Up = true
	if u.key() == "" {
		st.Loaded = maxMiB(st.VRAMMiB) > 1024
		st.Detail = "no API key: baton can free the GPU but not reload the model"
		if u.cfg.APIKeyEnv != "" {
			st.Detail += " (set " + u.cfg.APIKeyEnv + ")"
		}
		return st
	}
	m, err := u.status(pctx)
	if err != nil {
		st.Err = "status: " + err.Error()
		st.Loaded = maxMiB(st.VRAMMiB) > 1024
		return st
	}
	loaded, loading := ids(m["loaded"]), ids(m["loading"])
	reported := len(loaded) > 0 || len(loading) > 0
	servers := modelServers(st.procs)
	auto := u.unregistered(servers, reported)
	if !reported {
		loading = auto
	}
	st.Loaded, st.Loading = len(loaded) > 0, len(loading) > 0
	st.Model = str(m, "active_model")
	if st.Model == "" && len(loaded) > 0 {
		st.Model = loaded[0]
	}
	var fitting string
	switch {
	case st.Loaded:
		fitting = st.Model
	case st.Loading:
		fitting = loading[0]
	}
	st.Placed = u.place(fitting, servers)
	if st.Loading && !st.Loaded {
		st.Detail = "loading " + strings.Join(loading, ", ")
		if !reported {
			st.Detail += " for an API request (Studio's model auto-switch)"
		}
	}
	if ctx := m["context_length"]; ctx != nil {
		st.Extra = map[string]any{"context": ctx}
	}
	u.smu.Lock()
	u.loaded = loaded
	if st.Loaded && str(m, "model_identifier") != "" {
		u.current = m
	}
	u.smu.Unlock()

	ran := append(append(append([]string(nil), loaded...), loading...), st.Model)
	for _, s := range servers {
		ran = append(ran, s.model)
	}
	st.Metered = u.monitor(pctx, ran)

	// Every request, from Studio's chat or its OpenAI API, runs in a slot.
	if st.Loaded {
		if sl := slotsOf(pctx, snap, servers); len(sl) > 0 {
			if st.Extra == nil {
				st.Extra = map[string]any{}
			}
			st.Extra["slots"] = sl
			n := 0
			for _, s := range sl {
				if s.Busy {
					n++
				}
			}
			if n > 0 {
				st.Busy, st.BusyWhy = true, fmt.Sprintf("%d request(s) generating", n)
			}
		}
	}
	return st
}

// Slot is one llama.cpp server slot: a context window and what fills it.
type Slot struct {
	ID     int  `json:"id"`
	Window int  `json:"window"`
	Used   int  `json:"used"`   // prompt tokens in the slot
	Cached int  `json:"cached"` // of those, reused from the cache
	Busy   bool `json:"busy"`
}

// slotsOf reads /slots from the llama-server Studio runs its model in. It
// listens on loopback and wants the API key Studio gave it on its command
// line. Anything unreadable is no slot data, not an error.
func slotsOf(ctx context.Context, snap *telemetry.Snapshot, servers []modelServer) []Slot {
	for _, srv := range servers {
		port := 0
		for p, pid := range snap.Listeners {
			if pid == srv.proc.PID {
				port = p
				break
			}
		}
		if port == 0 {
			continue
		}
		hdr := http.Header{}
		if k := srv.apiKey(); k != "" {
			hdr.Set("Authorization", "Bearer "+k)
		}
		var raw []struct {
			ID           int  `json:"id"`
			State        any  `json:"state"`
			IsProcessing bool `json:"is_processing"`
			NCtx         int  `json:"n_ctx"`
			NPrompt      int  `json:"n_prompt_tokens"`
			NCache       int  `json:"n_prompt_tokens_cache"`
		}
		sctx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
		err := doJSON(sctx, "GET", fmt.Sprintf("http://127.0.0.1:%d/slots", port), hdr, nil, &raw)
		cancel()
		if err != nil || len(raw) == 0 {
			continue
		}
		out := make([]Slot, 0, len(raw))
		for _, s := range raw {
			busy := s.IsProcessing
			switch v := s.State.(type) {
			case string:
				busy = busy || v == "processing"
			case float64:
				busy = busy || v != 0
			}
			out = append(out, Slot{ID: s.ID, Window: s.NCtx, Used: s.NPrompt, Cached: s.NCache, Busy: busy})
		}
		return out
	}
	return nil
}

// monitorRow is a row of Studio's API monitor (/api/inference/monitor): the
// last 50 OpenAI-compatible requests it took, and the model loads between.
type monitorRow struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"` // "request", or "lifecycle" for a load
	Endpoint   string   `json:"endpoint"`
	Model      string   `json:"model"`
	Status     string   `json:"status"` // running, completed, error, cancelled
	Finished   *float64 `json:"finished_at"`
	DurMS      *float64 `json:"duration_ms"`
	Window     *int     `json:"context_length"`
	Prompt     *int     `json:"prompt_tokens"`
	Output     *int     `json:"completion_tokens"`
	Error      string   `json:"error"`
	FirstMS    *float64 `json:"ttft_ms"`
	DecodeTPS  *float64 `json:"tok_per_sec"`
	PromptTPS  *float64 `json:"prompt_tok_per_sec"`
	PromptProg *struct {
		Cached *int `json:"cached"`
	} `json:"prompt_progress"`
}

// baseModel is a model id without its GGUF variant: Studio loads
// "org/Model-GGUF:UD-Q4_K_XL" and requests name "org/Model-GGUF".
func baseModel(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if i := strings.LastIndexByte(id, ':'); i > strings.LastIndexAny(id, `/\`) {
		id = id[:i]
	}
	return id
}

// monitor hands the requests Studio finished to the history, once each, and
// reports whether its monitor answered: then Studio counts every request,
// sent through the gateway or straight to it. Studio also lists requests it
// passed on to another provider (TabbyAPI's, say), which that engine counts
// itself; only rows for models Studio ran are kept. ran is what it runs now.
func (u *unsloth) monitor(ctx context.Context, ran []string) bool {
	if u.env.Record == nil {
		return false
	}
	var m struct {
		Logging bool         `json:"logging_enabled"`
		Entries []monitorRow `json:"entries"`
	}
	mctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	err := doJSON(mctx, "GET", u.cfg.URL+"/api/inference/monitor", u.hdr(), nil, &m)
	cancel()
	if err != nil || !m.Logging {
		return false
	}
	now := time.Now()
	u.smu.Lock()
	for _, id := range ran {
		if id != "" {
			u.own[baseModel(id)] = now
		}
	}
	for _, r := range m.Entries {
		if r.Kind == "lifecycle" && r.Model != "" {
			u.own[baseModel(r.Model)] = now
		}
	}
	for id, t := range u.own {
		if now.Sub(t) > 7*24*time.Hour {
			delete(u.own, id)
		}
	}
	var out []harbor.Request
	for i := len(m.Entries) - 1; i >= 0; i-- { // oldest first
		r := m.Entries[i]
		if r.Kind != "request" || r.ID == "" || r.Status == "running" || r.Finished == nil {
			continue
		}
		if _, ok := u.own[baseModel(r.Model)]; !ok {
			continue
		}
		key := u.cfg.Name + "|" + r.ID
		q := harbor.Request{
			Key: key, At: unixTime(*r.Finished), Engine: u.cfg.Name, Model: r.Model, Source: "monitor",
			Route: strings.TrimPrefix(r.Endpoint, "/v1/"), Status: http.StatusOK,
			Prompt: deref(r.Prompt), Output: deref(r.Output), Window: deref(r.Window),
			PromptTPS: derefF(r.PromptTPS), DecodeTPS: derefF(r.DecodeTPS),
			FirstTok: derefF(r.FirstMS) / 1000, Total: derefF(r.DurMS) / 1000,
		}
		if r.PromptProg != nil {
			q.Cached = min(deref(r.PromptProg.Cached), q.Prompt)
		}
		switch r.Status {
		case "completed":
		case "cancelled":
			q.Status, q.Error = 499, "cancelled"
		default:
			q.Status, q.Error = http.StatusInternalServerError, r.Error
			if q.Error == "" {
				q.Error = r.Status
			}
		}
		// Usage can land after the row finished: a changed row is recorded again
		// and replaces itself.
		said := fmt.Sprint(q.Status, q.Prompt, q.Cached, q.Output, q.DecodeTPS)
		if u.seen[key] == said {
			continue
		}
		if len(u.seen) > 2000 {
			clear(u.seen)
		}
		u.seen[key] = said
		out = append(out, q)
	}
	u.smu.Unlock()
	for _, q := range out {
		u.env.Record(q)
	}
	return true
}

func deref(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func derefF(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func unixTime(s float64) time.Time {
	sec := int64(s)
	return time.Unix(sec, int64((s-float64(sec))*1e9))
}

func (u *unsloth) Release(ctx context.Context, mode string, st Status) error {
	if mode == "stop" {
		u.env.Events.Warnf("release", u.cfg.Name, "stopping Unsloth Studio itself; reopen it to use it again")
		return u.stop(st)
	}
	if !st.Up {
		return nil
	}
	if u.key() == "" {
		return u.killRuntime(st)
	}
	m, err := u.status(ctx)
	if err != nil {
		return fmt.Errorf("status: %w", err)
	}
	if str(m, "model_identifier") != "" {
		u.save(m)
		u.smu.Lock()
		u.current = m
		u.smu.Unlock()
	}
	loaded := ids(m["loaded"])
	if len(loaded) == 0 && str(m, "model_identifier") != "" {
		loaded = []string{str(m, "model_identifier")}
	}
	for _, id := range loaded {
		u.env.Events.Infof("release", u.cfg.Name, "unloading %s", id)
		uctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		err := doJSON(uctx, "POST", u.cfg.URL+"/api/inference/unload", u.hdr(), map[string]any{"model_path": id, "force_cancel_active": true}, nil)
		cancel()
		if err != nil {
			return fmt.Errorf("unload %s: %w", id, err)
		}
	}
	return nil
}

// killRuntime frees the card without an API key by stopping the processes
// Studio spawned that hold VRAM (its llama-server), leaving Studio up.
func (u *unsloth) killRuntime(st Status) error {
	snap := u.env.Sample()
	port := portOf(u.cfg.URL)
	root := snap.Listeners[port]
	var victims []int
	for _, p := range st.Procs() {
		if p.PID == root {
			continue
		}
		vram, _ := snap.VRAM([]int{p.PID})
		var total uint64
		for _, v := range vram {
			total += v
		}
		if total > 256<<20 {
			victims = append(victims, snap.Tree.Descendants(p.PID)...)
		}
	}
	if len(victims) == 0 {
		if v, _ := snap.VRAM([]int{root}); len(v) > 0 {
			return errors.New("Studio holds the model in its own process; set an API key so baton can unload it")
		}
		return nil
	}
	procs := make([]win.Proc, 0, len(victims))
	for _, pid := range victims {
		procs = append(procs, snap.Tree.ByPID[pid])
	}
	u.env.Events.Infof("release", u.cfg.Name, "no API key: stopping Studio's runtime (%d process(es))", len(procs))
	return win.Kill(procs, 15*time.Second)
}

// loadRequest builds a load from a configured model, else from what was
// loaded last.
func (u *unsloth) loadRequest(model string) (map[string]any, string) {
	for _, m := range u.cfg.Models {
		if strings.EqualFold(m.Name, model) || (model != "" && strings.EqualFold(m.ModelPath, model)) {
			req := map[string]any{"model_path": m.ModelPath}
			if m.GGUFVariant != "" {
				req["gguf_variant"] = m.GGUFVariant
			}
			if m.MaxSeqLength > 0 {
				req["max_seq_length"] = m.MaxSeqLength
			}
			for k, v := range m.Extra {
				req[k] = v
			}
			return req, m.ModelPath
		}
	}
	u.smu.Lock()
	cur := u.current
	u.smu.Unlock()
	if cur == nil {
		return nil, ""
	}
	id := str(cur, "model_identifier")
	if id == "" || (model != "" && !strings.EqualFold(model, id) && !strings.EqualFold(model, str(cur, "active_model"))) {
		return nil, ""
	}
	req := map[string]any{"model_path": id}
	copyIf := func(to, from string) {
		if v, ok := cur[from]; ok && v != nil {
			if s, isStr := v.(string); isStr && s == "" {
				return
			}
			req[to] = v
		}
	}
	copyIf("gguf_variant", "gguf_variant")
	copyIf("max_seq_length", "requested_context_length")
	copyIf("cache_type_kv", "cache_type_kv")
	copyIf("gpu_ids", "requested_gpu_ids")
	copyIf("tensor_split", "tensor_split")
	copyIf("n_parallel", "requested_parallel_slots")
	copyIf("speculative_type", "speculative_type")
	copyIf("spec_draft_n_max", "spec_draft_n_max")
	copyIf("gpu_memory_mode", "gpu_memory_mode")
	copyIf("n_cpu_moe", "n_cpu_moe")
	copyIf("llama_extra_args", "requested_llama_extra_args")
	copyIf("chat_template_override", "chat_template_override")
	copyIf("disable_vision", "disable_vision")
	copyIf("engine", "engine")
	copyIf("load_mode", "requested_load_mode")
	copyIf("n_batch", "requested_n_batch")
	copyIf("n_ubatch", "requested_n_ubatch")
	copyIf("ctx_checkpoints", "requested_ctx_checkpoints")
	copyIf("cache_ram", "requested_cache_ram")
	copyIf("spec_draft_cache_type", "requested_spec_draft_cache_type")
	copyIf("reasoning_budget", "requested_reasoning_budget")
	copyIf("reasoning_budget_message", "requested_reasoning_budget_message")
	if str(cur, "gpu_memory_mode") == "manual" {
		copyIf("gpu_layers", "gpu_layers")
	}
	return req, id
}

func (u *unsloth) Acquire(ctx context.Context, model string, progress func(string)) error {
	st := u.Probe(ctx, u.env.Sample())
	if !st.Up {
		if !st.CanStart {
			return errors.New("Unsloth Studio is not running; open it (or give the engine a start command)")
		}
		if err := u.launch(); err != nil {
			return err
		}
		rctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		err := waitUntil(rctx, time.Second, func() (bool, error) {
			progress("starting Unsloth Studio")
			return u.Probe(rctx, u.env.Sample()).Up, nil
		})
		cancel()
		if err != nil {
			return fmt.Errorf("Unsloth Studio did not come up: %w", err)
		}
		st = u.Probe(ctx, u.env.Sample())
	}
	if u.key() == "" {
		if !st.Loaded {
			u.env.Events.Infof("start", u.cfg.Name, "GPUs are free for Unsloth Studio; load a model there (with an API key baton could load it for you)")
		}
		return nil
	}
	if st.Loaded && (model == "" || strings.EqualFold(model, st.Model) || u.isLoaded(model)) {
		return nil
	}
	req, id := u.loadRequest(model)
	if req == nil {
		if st.Loaded {
			return nil
		}
		if model == "" {
			u.env.Events.Infof("start", u.cfg.Name, "GPUs are free for Unsloth Studio; load a model there")
			return nil
		}
		return fmt.Errorf("unknown Unsloth model %q (add it as [[engine.model]] in baton.toml)", model)
	}
	progress("loading " + id)
	u.env.Events.Infof("start", u.cfg.Name, "loading %s", id)
	lctx, cancel := context.WithTimeout(ctx, u.cfg.ReadyTimeout.Duration)
	defer cancel()
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		var resp map[string]any
		done <- doJSON(lctx, "POST", u.cfg.URL+"/api/inference/load", u.hdr(), req, &resp)
	}()
	for {
		select {
		case err := <-done:
			if err != nil {
				return fmt.Errorf("load %s: %w", id, err)
			}
			return waitUntil(lctx, time.Second, func() (bool, error) {
				return u.Probe(lctx, u.env.Sample()).Loaded, nil
			})
		case <-time.After(2 * time.Second):
			progress(fmt.Sprintf("loading %s, %ds", id, int(time.Since(start).Seconds())))
		case <-lctx.Done():
			return lctx.Err()
		}
	}
}

// Preflight refuses, before anything is released, a request for a model
// baton could not load.
func (u *unsloth) Preflight(model string, st Status) error {
	if model == "" || (st.Loaded && (strings.EqualFold(model, st.Model) || u.isLoaded(model))) {
		return nil
	}
	if u.key() == "" {
		return fmt.Errorf("%s: no Unsloth API key, so baton cannot load %q", u.cfg.Name, model)
	}
	if req, _ := u.loadRequest(model); req == nil {
		return fmt.Errorf("unknown Unsloth model %q (add it as [[engine.model]] in baton.toml)", model)
	}
	return nil
}

func (u *unsloth) isLoaded(model string) bool {
	u.smu.Lock()
	defer u.smu.Unlock()
	for _, l := range u.loaded {
		if strings.EqualFold(l, model) {
			return true
		}
	}
	return false
}
