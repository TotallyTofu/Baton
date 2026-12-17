package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/harbor"
	"baton/internal/telemetry"
	"baton/internal/win"
)

// PIDs far above what Windows hands out: nothing real is ever opened.
const (
	pidServer = 2140000000 + 4*iota
	pidEngine
	pidServer2
	pidEngine2
	pidDesktop
	pidHost
)

// fakeStrata is a Strata server whose state the test controls.
type fakeStrata struct {
	mu      sync.Mutex
	loaded  bool
	state   string // live state: idle, reading, generating
	unload  int    // the status POST /unload answers
	reqs    []map[string]any
	calls   []string // "METHOD path auth content-type"
	srv     *httptest.Server
	port    int
	model   string
	context int
}

func newFakeStrata(t *testing.T, model string) *fakeStrata {
	f := &fakeStrata{state: "idle", unload: 200, model: model, context: 204800}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	_, p, _ := net.SplitHostPort(f.srv.Listener.Addr().String())
	f.port, _ = strconv.Atoi(p)
	return f
}

func (f *fakeStrata) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("Authorization")+" "+r.Header.Get("Content-Type")))
	switch r.URL.Path {
	case "/health":
		fmt.Fprintf(w, `{"status":"ok","loaded":%v,"model":%q,"max_context":%d,"service":"strata"}`, f.loaded, f.model, f.context)
	case "/metrics":
		live := map[string]any{"state": f.state, "queued": 0, "generated": 77, "tok_s": 34.7, "prefill_tok_s_mean": nil}
		if f.state != "idle" {
			live["prefill_tok_s_mean"] = 419.5
		}
		b, _ := json.Marshal(map[string]any{"live": live, "requests": f.reqs})
		w.Write(b)
	case "/slots":
		fmt.Fprintf(w, `[{"id":0,"n_ctx":%d,"is_processing":%v,"n_prompt_tokens":6864}]`, f.context, f.state != "idle")
	case "/unload":
		w.WriteHeader(f.unload)
		if f.unload == 200 {
			f.loaded = false
			fmt.Fprint(w, `{"status":"unloaded"}`)
		} else {
			fmt.Fprint(w, `{"status":"busy"}`)
		}
	case "/load":
		f.loaded = true
		fmt.Fprint(w, `{"status":"loaded"}`)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeStrata) set(fn func(f *fakeStrata)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

func (f *fakeStrata) log() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, "\n")
}

// fakeApp is the Strata app's host. A load it is asked for ends at once in
// end (done, error or cancelled), running onLoad first when it is done.
type fakeApp struct {
	mu     sync.Mutex
	srv    *httptest.Server
	port   int
	end    string
	busy   bool // another operation runs: a load answers 409
	asked  []map[string]any
	jobs   []map[string]any
	onLoad func()
}

func newFakeApp(t *testing.T) *fakeApp {
	f := &fakeApp{end: "done"}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	_, p, _ := net.SplitHostPort(f.srv.Listener.Addr().String())
	f.port, _ = strconv.Atoi(p)
	return f
}

// loads is what the app was asked to load.
func (f *fakeApp) loads() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asked
}

func (f *fakeApp) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == "GET" && r.URL.Path == "/api/native":
		b, _ := json.Marshal(map[string]any{"available": true, "jobs": f.jobs})
		w.Write(b)
	case r.Method == "POST" && r.URL.Path == "/api/native/operations":
		var body struct {
			Kind string         `json:"kind"`
			Args map[string]any `json:"args"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if f.busy {
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":"Finish or cancel the current engine operation first."}`)
			return
		}
		f.asked = append(f.asked, body.Args)
		job := map[string]any{"id": fmt.Sprintf("job%d", len(f.jobs)+1), "kind": body.Kind, "state": "running", "model": body.Args["model"], "summary": "Starting…", "error": nil}
		w.WriteHeader(http.StatusAccepted)
		b, _ := json.Marshal(job)
		w.Write(b)
		ended := map[string]any{}
		for k, v := range job {
			ended[k] = v
		}
		ended["state"] = f.end
		if f.end == "error" {
			ended["error"] = "This model cannot fit its context and runtime in available memory."
		}
		f.jobs = append(f.jobs, ended)
		if f.end == "done" && f.onLoad != nil {
			f.onLoad()
		}
	default:
		http.NotFound(w, r)
	}
}

// strataRig is a strata engine over fake servers, run configs and processes.
type strataRig struct {
	s       *strata
	dir     string // where the run configs are
	mu      sync.Mutex
	snap    *telemetry.Snapshot
	lines   map[int]string // command lines by PID
	reqs    []harbor.Request
	appPort int // where the Strata app's host listens (0: the app is closed)
}

func newStrataRig(t *testing.T) *strataRig {
	r := &strataRig{dir: t.TempDir(), lines: map[int]string{}}
	old := cmdLine
	cmdLine = func(pid int, _ int64) (string, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if l, ok := r.lines[pid]; ok {
			return l, nil
		}
		return "", fmt.Errorf("no such process")
	}
	t.Cleanup(func() { cmdLine = old })
	env := &Env{StateDir: t.TempDir(), Events: events.Open(""), Sample: func() *telemetry.Snapshot {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.snap
	}, Record: func(q harbor.Request) {
		r.mu.Lock()
		r.reqs = append(r.reqs, q)
		r.mu.Unlock()
	}}
	r.s = newStrata(config.Engine{Name: "strata", Kind: "strata", URL: "http://127.0.0.1:8080", GPUs: []int{0, 1}, ReadyTimeout: config.D(10 * time.Second)}, env)
	r.s.runDirs = func() []string { return []string{r.dir} }
	r.s.appDirs = func() []string { return []string{filepath.Join(r.dir, "native-instances")} }
	return r
}

// filetime is t as Windows counts process start times.
func filetime(t time.Time) int64 { return t.UnixNano()/100 + 116444736000000000 }

// runConfig writes a run config like setup's; missing names a model file
// that is not there yet.
func (r *strataRig) runConfig(t *testing.T, path, model string, extra map[string]any, missing bool) string {
	t.Helper()
	gguf := filepath.Join(r.dir, model+".gguf")
	if !missing {
		if err := os.WriteFile(gguf, []byte("GGUF"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := map[string]any{"model_name": model, "port": 8080, "args": []string{"--native", gguf, "--max-context", "204800", "--kv", "int8"}}
	for k, v := range extra {
		cfg[k] = v
	}
	b, _ := json.Marshal(cfg)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// server is a Strata server's processes: its python, and the engine under it
// while a model is loaded, holding mib on GPU 0. With no line its command
// line can't be read (the Strata app's); with closed it has not opened its
// port yet.
type server struct {
	pid, engine int
	line        string
	port        int
	loaded      bool
	closed      bool
	mib         int
	start       int64
}

func (r *strataRig) setProcs(t *testing.T, servers ...server) {
	t.Helper()
	lines := map[int]string{}
	var procs []win.Proc
	byPID := map[int]map[int]telemetry.Use{}
	listen := map[int]int{}
	for i, sv := range servers {
		if sv.line != "" {
			lines[sv.pid] = sv.line
		}
		start := sv.start
		if start == 0 {
			start = int64(1000 + 10*i)
		}
		procs = append(procs, win.Proc{PID: sv.pid, PPID: 1, Name: "python.exe", Start: start})
		if !sv.closed {
			listen[sv.port] = sv.pid
		}
		if sv.loaded {
			procs = append(procs, win.Proc{PID: sv.engine, PPID: sv.pid, Name: "strata.exe", Start: start + 1, WorkingSet: 20 << 30})
			byPID[sv.engine] = map[int]telemetry.Use{0: {Dedicated: uint64(sv.mib) << 20, Util: 3}}
		}
	}
	r.mu.Lock()
	if r.appPort != 0 {
		procs = append(procs, win.Proc{PID: pidDesktop, PPID: 1, Name: "strata-desktop.exe", Start: 900},
			win.Proc{PID: pidHost, PPID: pidDesktop, Name: "node.exe", Start: 901})
		listen[r.appPort] = pidHost
	}
	r.lines = lines
	r.snap = &telemetry.Snapshot{Procs: procs, Tree: win.NewTree(procs), Listeners: listen, ByPID: byPID}
	r.mu.Unlock()
}

func (r *strataRig) probe() Status { return r.s.Probe(context.Background(), r.s.env.Sample()) }

func appLine(cfg string, port int) string {
	return fmt.Sprintf(`D:\Strata\control\python\python.exe D:\Strata\control\serve\server.py --engine strata --config %s --port %d --host 127.0.0.1`, cfg, port)
}

func TestStrataServerCommandLines(t *testing.T) {
	cases := map[string]*strataInst{
		// The Strata app's load.
		appLine(`C:\Users\Minh\.strata\data\native-instances\aabd7aa5.json`, 18500): {config: `C:\Users\Minh\.strata\data\native-instances\aabd7aa5.json`, port: 18500},
		// run-iq3_xxs.bat quotes every argument.
		`"D:\Strata\control\python\python.exe" "D:\Strata\control\serve\server.py" "--engine" "strata" "--config" "C:\Users\Minh\AppData\Local\Strata\install\strata-iq3_xxs.json" "--port" "8080" "--open"`: {config: `C:\Users\Minh\AppData\Local\Strata\install\strata-iq3_xxs.json`, port: 8080},
		`python.exe D:\Strata\control\serve/server.py --config=C:\cfg.json --port=8081`:                                                                                                                      {config: `C:\cfg.json`, port: 8081},
		// Strata's runtime host.
		`D:\Strata\control\python\python.exe -m serve.server --engine strata --config C:\i.json --port 18500 --ready-file C:\r --owner-fd 0`: {config: `C:\i.json`, port: 18500},
		// Basalt forks Strata and runs the same module from its own tree with
		// --engine-bin: its server is Basalt's, not a Strata one.
		`D:\Basalt\basalt\.venv\Scripts\python.exe -m serve.server --engine-bin D:\Basalt\basalt\bin\basalt.exe --config basalt_config.json --api-key local`: nil,
		// A scripted engine for client tests holds no card; other Python isn't Strata.
		`python.exe D:\Strata\control\serve\server.py --engine mock --port 8080`:                     nil,
		`D:\Strata\control\python\python.exe D:\Strata\control\tools\strata_mcp.py --root C:\x`:      nil,
		`D:\Strata\control\python\python.exe D:\Strata\control\setup.py --yes --no-start --gpus 1,0`: nil,
	}
	for line, want := range cases {
		got := parseStrataServer(line)
		switch {
		case want == nil && got != nil:
			t.Errorf("%s: read as a server %+v", line, got)
		case want != nil && (got == nil || got.config != want.config || got.port != want.port):
			t.Errorf("%s: got %+v, want config %q port %d", line, got, want.config, want.port)
		}
	}
}

// The Strata app's server: baton finds its port and key itself, counts its
// processes' memory, sees what it is doing and records its requests once.
func TestStrataFindsAppServer(t *testing.T) {
	r := newStrataRig(t)
	r.runConfig(t, filepath.Join(r.dir, "strata-iq3_xxs.json"), "qwen3.8-flash-next-iq3_xxs", nil, false)
	inst := r.runConfig(t, filepath.Join(r.dir, "native-instances", "aabd7aa5.json"), "qwen3.8-flash-next-iq3_xxs",
		map[string]any{"api_key": "secret", "aliases": []string{"iq3_xxs"}}, false)
	f := newFakeStrata(t, "qwen3.8-flash-next-iq3_xxs")
	f.set(func(f *fakeStrata) {
		f.loaded, f.state = true, "generating"
		f.reqs = []map[string]any{{"id": "b2", "time": 1792700500.0, "duration_s": 43.0, "finish": "stop", "prompt_tokens": 6864, "reused": 0,
			"prompt_read": 6864, "output_tokens": 77, "first_engine_token_s": 40.1, "prompt_ms": 40000.0, "decode_tok_s": 34.7, "hit_rate": 0.79,
			"drafts_offered": 40, "drafts_accepted": 30}}
	})
	r.setProcs(t, server{pid: pidServer, engine: pidEngine, line: appLine(inst, f.port), port: f.port, loaded: true, mib: 14000})

	st := r.probe()
	if !st.Up || !st.Loaded || st.Loading || st.Model != "qwen3.8-flash-next-iq3_xxs" {
		t.Fatalf("status = up %v loaded %v loading %v model %q", st.Up, st.Loaded, st.Loading, st.Model)
	}
	if !st.Busy || !st.BusyExact || !strings.HasPrefix(st.BusyWhy, "generating (77 tokens") {
		t.Fatalf("busy = %v exact %v why %q", st.Busy, st.BusyExact, st.BusyWhy)
	}
	if !strings.Contains(st.Detail, "the Strata app's server") || st.VRAMMiB[0] != 14000 || st.RAMMiB < 20<<10 {
		t.Fatalf("detail %q, vram %v, ram %d", st.Detail, st.VRAMMiB, st.RAMMiB)
	}
	if last, _ := st.Extra["last"].(*TabbyMetrics); last == nil || last.Decode != 34.7 || last.PromptTPS != 171.6 || last.DraftPct != 75 {
		t.Fatalf("last = %+v", st.Extra["last"])
	}
	if st.Extra["expert_hit_pct"] != 79 || st.Placed.IsZero() {
		t.Fatalf("expert hits %v, placed %v", st.Extra["expert_hit_pct"], st.Placed)
	}
	// The request under way has its own rates (Strata's Monitor shows those),
	// beside the last one that finished.
	if now, _ := st.Extra["now"].(map[string]any); now["decode_tps"] != 34.7 || now["prefill_tps"] != 419.5 || now["state"] != "generating" {
		t.Fatalf("now = %v", st.Extra["now"])
	}
	if kv, _ := st.Extra["kv"].(map[string]any); kv["window"] != 204800 {
		t.Fatalf("kv = %v", st.Extra["kv"])
	}
	// The open health check goes without the key, the rest with the app's.
	for _, c := range strings.Split(f.log(), "\n") {
		if strings.HasPrefix(c, "GET /health") != !strings.Contains(c, "Bearer secret") {
			t.Fatalf("auth: %q", c)
		}
	}
	r.probe()
	if len(r.reqs) != 1 || r.reqs[0].Key != "strata|b2" || r.reqs[0].Output != 77 || r.reqs[0].Window != 204800 {
		t.Fatalf("recorded %+v, want request b2 once", r.reqs)
	}
	if base, hdr := r.s.Upstream(); base != fmt.Sprintf("http://127.0.0.1:%d", f.port) || hdr.Get("Authorization") != "Bearer secret" {
		t.Fatalf("upstream %s %v", base, hdr)
	}
	// Loaded here: what comes back after a game.
	if !strings.HasSuffix(r.s.readChosen(), "strata-iq3_xxs.json") {
		t.Fatalf("chosen = %q", r.s.readChosen())
	}
}

// The Strata app's servers can't be queried: baton knows one by its port,
// which the run config the app wrote for that load names, with its key; and
// before it opens its port, by the engine under it.
func TestStrataFindsHiddenAppServer(t *testing.T) {
	r := newStrataRig(t)
	f := newFakeStrata(t, "swift-1.5-iq2_xs")
	inst := r.runConfig(t, filepath.Join(r.dir, "native-instances", "8703cd10.json"), "swift-1.5-iq2_xs",
		map[string]any{"api_key": "secret", "port": f.port, "aliases": "swift-iq2_xs"}, false)
	started := filetime(time.Now())
	r.setProcs(t, server{pid: pidServer, engine: pidEngine, port: f.port, loaded: true, closed: true, mib: 12000, start: started})
	if st := r.probe(); !st.Loading || st.Loaded || st.Model != "swift-1.5-iq2_xs" || !strings.Contains(st.Detail, "loading the model on the Strata app's server") {
		t.Fatalf("starting: loading %v loaded %v model %q detail %q", st.Loading, st.Loaded, st.Model, st.Detail)
	}
	f.set(func(f *fakeStrata) { f.loaded = true })
	r.setProcs(t, server{pid: pidServer, engine: pidEngine, port: f.port, loaded: true, mib: 12000, start: started})
	st := r.probe()
	if !st.Up || !st.Loaded || st.Loading || !st.BusyExact || st.VRAMMiB[0] != 12000 || !strings.Contains(st.Detail, "the Strata app's server") {
		t.Fatalf("up %v loaded %v loading %v exact %v vram %v detail %q", st.Up, st.Loaded, st.Loading, st.BusyExact, st.VRAMMiB, st.Detail)
	}
	if !strings.Contains(f.log(), "GET /metrics Bearer secret") || !r.s.HasLoaded("swift-iq2_xs") {
		t.Fatalf("calls:\n%s", f.log())
	}
	if r.s.current()[0].config != inst {
		t.Fatalf("config = %q", r.s.current()[0].config)
	}
}

// A server Strata's MCP tool started (an AI assistant asked for it) is named
// as such: the tool keeps it in .strata-mcp\server.json.
func TestStrataNamesMCPServer(t *testing.T) {
	r := newStrataRig(t)
	cfg := r.runConfig(t, filepath.Join(r.dir, "strata-q2_0.json"), "q2", nil, false)
	f := newFakeStrata(t, "q2")
	f.set(func(f *fakeStrata) { f.loaded = true })
	if err := os.MkdirAll(filepath.Join(r.dir, ".strata-mcp"), 0o755); err != nil {
		t.Fatal(err)
	}
	rec := fmt.Sprintf(`{"pid": %d, "ident": "p:1", "port": %d, "model": "q2_0"}`, pidServer, f.port)
	if err := os.WriteFile(filepath.Join(r.dir, ".strata-mcp", "server.json"), []byte(rec), 0o644); err != nil {
		t.Fatal(err)
	}
	r.setProcs(t, server{pid: pidServer, engine: pidEngine, line: appLine(cfg, f.port), port: f.port, loaded: true, mib: 8000})
	if st := r.probe(); st.Detail != fmt.Sprintf("the server Strata's MCP tool started (:%d)", f.port) {
		t.Fatalf("detail = %q", st.Detail)
	}
}

// With no server up, baton asks the Strata app to load the model as its Load
// button does (the resource profile it last used) and waits for the app's
// server: baton runs no server of its own, which the app's API can't reach.
func TestStrataLoadsThroughApp(t *testing.T) {
	r := newStrataRig(t)
	cfg := r.runConfig(t, filepath.Join(r.dir, "strata-swift-iq2_xs.json"), "swift-1.5-iq2_xs", map[string]any{"ui_resource_profile": "work"}, false)
	app, f := newFakeApp(t), newFakeStrata(t, "swift-1.5-iq2_xs")
	inst := r.runConfig(t, filepath.Join(r.dir, "native-instances", "99e81e82.json"), "swift-1.5-iq2_xs",
		map[string]any{"api_key": "secret", "port": f.port, "aliases": []string{"swift-iq2_xs"}}, false)
	r.appPort = app.port
	r.setProcs(t)
	if st := r.probe(); st.Up || !st.CanStart || st.Detail != "" {
		t.Fatalf("app open, nothing loaded: up %v can start %v detail %q", st.Up, st.CanStart, st.Detail)
	}
	app.onLoad = func() {
		f.set(func(f *fakeStrata) { f.loaded = true })
		r.setProcs(t, server{pid: pidServer, engine: pidEngine, line: appLine(inst, f.port), port: f.port, loaded: true, mib: 13000})
	}
	if err := r.s.Acquire(context.Background(), "swift-iq2_xs", func(string) {}); err != nil {
		t.Fatal(err)
	}
	if asked := app.loads(); len(asked) != 1 || asked[0]["model"] != "swift-iq2_xs" || asked[0]["resourceProfile"] != "work" || asked[0]["multiple"] != nil {
		t.Fatalf("asked the app %v", asked)
	}
	if !r.s.HasLoaded("swift-iq2_xs") || r.s.readChosen() != cfg {
		t.Fatalf("loaded %v, chosen %q", r.s.HasLoaded("swift-iq2_xs"), r.s.readChosen())
	}
	if base, hdr := r.s.Upstream(); base != fmt.Sprintf("http://127.0.0.1:%d", f.port) || hdr.Get("Authorization") != "Bearer secret" {
		t.Fatalf("upstream %s %v", base, hdr)
	}

	// The app busy loading this model already (Load pressed there): baton
	// waits for that load instead of failing.
	f.set(func(f *fakeStrata) { f.loaded = false })
	r.setProcs(t)
	app.mu.Lock()
	app.busy, app.jobs = true, append(app.jobs, map[string]any{"id": "theirs", "kind": "load", "state": "running", "model": "swift-iq2_xs"})
	app.mu.Unlock()
	go func() {
		time.Sleep(1500 * time.Millisecond)
		app.mu.Lock()
		app.jobs[len(app.jobs)-1]["state"] = "done"
		app.mu.Unlock()
		app.onLoad()
	}()
	if err := r.s.Acquire(context.Background(), "swift-iq2_xs", func(string) {}); err != nil {
		t.Fatal(err)
	}
	if asked := app.loads(); len(asked) != 1 || !r.s.HasLoaded("swift-iq2_xs") {
		t.Fatalf("asked %v, loaded %v", asked, r.s.HasLoaded("swift-iq2_xs"))
	}
}

// With the Strata app closed baton can't load Strata, and says so before a
// switch pushes anything out; a load the app ends badly is its error.
func TestStrataNeedsApp(t *testing.T) {
	r := newStrataRig(t)
	r.runConfig(t, filepath.Join(r.dir, "strata-swift-iq2_xs.json"), "swift-1.5-iq2_xs", nil, false)
	r.setProcs(t)
	if st := r.probe(); st.CanStart || st.Detail != strataAppClosed {
		t.Fatalf("app closed: can start %v detail %q", st.CanStart, st.Detail)
	}
	if err := r.s.Acquire(context.Background(), "swift-iq2_xs", func(string) {}); err == nil || !strings.Contains(err.Error(), "the Strata app is not open") {
		t.Fatalf("acquire with the app closed: %v", err)
	}

	app := newFakeApp(t)
	r.appPort = app.port
	r.setProcs(t)
	for end, want := range map[string]string{
		"error":     "the Strata app could not load swift-1.5-iq2_xs: This model cannot fit",
		"cancelled": "loading swift-1.5-iq2_xs was cancelled in the Strata app",
	} {
		app.mu.Lock()
		app.end = end
		app.mu.Unlock()
		if err := r.s.Acquire(context.Background(), "swift-iq2_xs", func(string) {}); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%s: %v, want %q", end, err, want)
		}
	}
	app.mu.Lock()
	app.busy = true // another operation, not a load of this model
	app.mu.Unlock()
	if err := r.s.Acquire(context.Background(), "swift-iq2_xs", func(string) {}); err == nil || !strings.Contains(err.Error(), "Finish or cancel the current engine operation first.") {
		t.Errorf("busy: %v", err)
	}
}

// Two servers that could take the model: the app's is the one loaded, and
// the one the gateway goes to, even when the other is older.
func TestStrataPrefersAppServer(t *testing.T) {
	r := newStrataRig(t)
	cfg := r.runConfig(t, filepath.Join(r.dir, "strata-swift-iq2_xs.json"), "swift-1.5-iq2_xs", nil, false)
	inst := r.runConfig(t, filepath.Join(r.dir, "native-instances", "99e81e82.json"), "swift-1.5-iq2_xs",
		map[string]any{"api_key": "secret", "aliases": []string{"swift-iq2_xs"}}, false)
	other, mine := newFakeStrata(t, "swift-1.5-iq2_xs"), newFakeStrata(t, "swift-1.5-iq2_xs")
	r.setProcs(t,
		server{pid: pidServer, engine: pidEngine, line: appLine(cfg, other.port), port: other.port, start: 1000},
		server{pid: pidServer2, engine: pidEngine2, line: appLine(inst, mine.port), port: mine.port, start: 2000})
	r.probe()
	if base, _ := r.s.Upstream(); base != fmt.Sprintf("http://127.0.0.1:%d", mine.port) {
		t.Fatalf("upstream %s, want the app's server", base)
	}
	if err := r.s.Acquire(context.Background(), "swift-iq2_xs", func(string) {}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mine.log(), "POST /load") || strings.Contains(other.log(), "POST /load") {
		t.Fatalf("app's:\n%s\nother:\n%s", mine.log(), other.log())
	}
}

// A release unloads the model and leaves the server up.
func TestStrataReleaseUnloads(t *testing.T) {
	r := newStrataRig(t)
	inst := r.runConfig(t, filepath.Join(r.dir, "native-instances", "x.json"), "m", map[string]any{"api_key": "k"}, false)
	f := newFakeStrata(t, "m")
	f.set(func(f *fakeStrata) { f.loaded = true })
	r.setProcs(t, server{pid: pidServer, engine: pidEngine, line: appLine(inst, f.port), port: f.port, loaded: true, mib: 9000})
	st := r.probe()
	if err := r.s.Release(context.Background(), "unload", st); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.log(), "POST /unload?wait=15 Bearer k application/json") {
		t.Fatalf("calls:\n%s", f.log())
	}
	if f.loaded {
		t.Fatal("still loaded")
	}
}

// Loading what a server that is up has unloaded asks it to load, and keeps
// it as the model to bring back.
func TestStrataAcquireLoadsUpServer(t *testing.T) {
	r := newStrataRig(t)
	cfg := r.runConfig(t, filepath.Join(r.dir, "strata-iq3_xxs.json"), "qwen-iq3", nil, false)
	f := newFakeStrata(t, "qwen-iq3")
	r.setProcs(t, server{pid: pidServer, engine: pidEngine, line: appLine(cfg, f.port), port: f.port})
	if st := r.probe(); !st.Up || st.Loaded || st.Detail != "model unloaded; the next request to it loads it again" {
		t.Fatalf("before: up %v loaded %v detail %q", st.Up, st.Loaded, st.Detail)
	}
	if r.s.HasLoaded("") || r.s.HasLoaded("qwen-iq3") {
		t.Fatal("nothing is loaded yet")
	}
	if err := r.s.Acquire(context.Background(), "iq3_xxs", func(string) {}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.log(), "POST /load") || !r.s.HasLoaded("iq3_xxs") || !r.s.HasLoaded("qwen-iq3") {
		t.Fatalf("calls:\n%s", f.log())
	}
	if r.s.readChosen() != cfg {
		t.Fatalf("chosen = %q, want %q", r.s.readChosen(), cfg)
	}
}

func TestStrataModels(t *testing.T) {
	r := newStrataRig(t)
	r.runConfig(t, filepath.Join(r.dir, "strata-iq3_xxs.json"), "qwen3.8-flash-next-iq3_xxs", map[string]any{"aliases": "flash, iq3"}, false)
	r.runConfig(t, filepath.Join(r.dir, "strata-swift-iq2_xs.json"), "swift-qwen3.8-flash-next-iq2_xs", nil, true)
	r.runConfig(t, filepath.Join(r.dir, "strata-iq3_xxs.json.bak"), "old", nil, false)
	r.setProcs(t)
	models := r.s.listModels()
	if len(models) != 2 || models[0].ID != "iq3_xxs" || models[0].Context != 204800 || models[0].Missing != "" || models[1].Missing == "" {
		t.Fatalf("models = %+v", models)
	}
	for _, name := range []string{"iq3_xxs", "IQ3_XXS", "qwen3.8-flash-next-iq3_xxs", "flash"} {
		if ok, up := r.s.Serves(name); !ok || up != "qwen3.8-flash-next-iq3_xxs" {
			t.Errorf("Serves(%q) = %v %q", name, ok, up)
		}
	}
	if ok, _ := r.s.Serves("gpt-4"); ok {
		t.Error("serves a model it doesn't have")
	}
	if _, err := r.s.target("swift-iq2_xs", nil); err == nil || !strings.Contains(err.Error(), "not complete yet") {
		t.Errorf("a model still downloading: %v", err)
	}
	if _, err := r.s.target("nope", nil); err == nil || !strings.Contains(err.Error(), "unknown Strata model") {
		t.Errorf("unknown model: %v", err)
	}
	// Nothing picked yet: the first complete one.
	if m, err := r.s.target("", nil); err != nil || m.ID != "iq3_xxs" {
		t.Errorf("default = %+v, %v", m, err)
	}
	// The Strata app, which loads them, is closed: it can't start, and says why.
	if st := r.probe(); st.CanStart || st.Detail != strataAppClosed {
		t.Errorf("can start %v detail %q", st.CanStart, st.Detail)
	}
}

// The Strata app loading a model while a server started otherwise has one:
// two servers are on the cards, and keeping the newest unloads the other.
func TestStrataKeepsNewestServer(t *testing.T) {
	r := newStrataRig(t)
	own := r.runConfig(t, filepath.Join(r.dir, "strata-a.json"), "a", nil, false)
	app := r.runConfig(t, filepath.Join(r.dir, "native-instances", "b.json"), "b", nil, false)
	fa, fb := newFakeStrata(t, "a"), newFakeStrata(t, "b")
	fa.set(func(f *fakeStrata) { f.loaded = true })
	fb.set(func(f *fakeStrata) { f.loaded = true })
	r.setProcs(t,
		server{pid: pidServer, engine: pidEngine, line: appLine(own, fa.port), port: fa.port, loaded: true, mib: 9000},
		server{pid: pidServer2, engine: pidEngine2, line: appLine(app, fb.port), port: fb.port, loaded: true, mib: 4000})
	r.probe()
	if !r.s.Crowded() {
		t.Fatal("two loaded servers should read as crowded")
	}
	if err := r.s.KeepOne(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fa.log(), "POST /unload") || strings.Contains(fb.log(), "POST /unload") {
		t.Fatalf("older:\n%s\nnewer:\n%s", fa.log(), fb.log())
	}
	// The before_load hook names the server that asks: that one keeps them.
	fa.set(func(f *fakeStrata) { f.loaded, f.calls = true, nil })
	fb.set(func(f *fakeStrata) { f.calls = nil })
	if err := r.s.KeepOne(context.Background(), pidEngine); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fa.log(), "POST /unload") || !strings.Contains(fb.log(), "POST /unload") {
		t.Fatalf("asker:\n%s\nother:\n%s", fa.log(), fb.log())
	}
}

func TestStrataBusy(t *testing.T) {
	cases := map[string]string{ // /metrics' live state -> what baton says
		`{"state":"idle","queued":0}`:                                   "",
		`{"state":"reading","prompt_read":6111,"prompt_total":6864}`:    "reading the prompt (6,111 of 6,864 tokens)",
		`{"state":"generating","generated":12,"tok_s":17.0}`:            "generating (12 tokens, 17 t/s)",
		`{"state":"generating","phase":"thinking","generated":12708}`:   "generating (12,708 tokens)",
		`{"state":"generating","running":2}`:                            "2 requests running",
		`{"state":"generating","running":0}`:                            "",
		`{"state":"unloaded","queued":1}`:                               "1 waiting",
		`{"state":"idle","phase":"saving the session","prompt_read":0}`: "saving the session",
	}
	for live, want := range cases {
		var m strataMetrics
		if err := json.Unmarshal([]byte(`{"live":`+live+`}`), &m); err != nil {
			t.Fatal(err)
		}
		if busy, why := strataBusy(m); why != want || busy != (want != "") {
			t.Errorf("%s: busy %v %q, want %q", live, busy, why, want)
		}
	}
}
