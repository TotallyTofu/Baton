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

// pidBasalt is far above what Windows hands out: nothing real is ever opened.
const pidBasalt = 2140000900

// fakeBasalt is a Basalt server whose state the test controls. /health
// answers without a key, as Basalt's does; the calls carry the key each
// request came with.
type fakeBasalt struct {
	mu         sync.Mutex
	loaded     bool
	loading    bool
	percent    *float64
	state      string // live state: idle, reading, generating
	reqs       []map[string]any
	calls      []string
	srv        *httptest.Server
	port       int
	model      string
	context    int
	loadCode   int // the status POST /v1/load answers (0: 200 and it loads)
	unloadCode int // the status POST /v1/unload answers (0: 200 and it unloads)
	loadBody   map[string]any
	slow       bool // answers after the probe timeout: the server is too busy to answer
}

func newFakeBasalt(t *testing.T) *fakeBasalt {
	f := &fakeBasalt{state: "idle", model: "qwen4", context: 1048576}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	_, p, _ := net.SplitHostPort(f.srv.Listener.Addr().String())
	f.port, _ = strconv.Atoi(p)
	return f
}

func (f *fakeBasalt) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization")))
	if f.slow {
		time.Sleep(3 * time.Second) // past the probe's 1.5 s
	}
	switch r.URL.Path {
	case "/health":
		pct := "null"
		if f.percent != nil {
			pct = strconv.FormatFloat(*f.percent, 'g', -1, 64)
		}
		fmt.Fprintf(w, `{"status":"ok","max_context":%d,"model":%q,"loaded":%v,"loading":%v,"percent":%s,"service":"basalt"}`,
			f.context, f.model, f.loaded, f.loading, pct)
	case "/metrics":
		live := map[string]any{"state": f.state, "queued": 0, "kv": map[string]any{"used_tokens": 100, "capacity_tokens": 466944}}
		b, _ := json.Marshal(map[string]any{"engine": map[string]any{"max_context": f.context}, "live": live, "requests": f.reqs})
		w.Write(b)
	case "/v1/load":
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.loadBody = body
		code := f.loadCode
		if code == 0 {
			code, f.loaded = 200, true
		}
		w.WriteHeader(code)
		fmt.Fprint(w, `{"status":"loaded"}`)
	case "/v1/unload":
		code := f.unloadCode
		if code == 0 {
			code, f.loaded = 200, false
		}
		w.WriteHeader(code)
		fmt.Fprint(w, `{"status":"unloaded"}`)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeBasalt) set(fn func(f *fakeBasalt)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

func (f *fakeBasalt) log() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, "\n")
}

// basaltRig is a basalt engine over a fake server, with the process table and
// command lines the probe sees.
type basaltRig struct {
	mu    sync.Mutex
	dir   string
	lines map[int]string
	snap  *telemetry.Snapshot
	reqs  []harbor.Request
	b     *basalt
}

func newBasaltRig(t *testing.T, f *fakeBasalt) *basaltRig {
	r := &basaltRig{dir: t.TempDir(), lines: map[int]string{}}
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
	r.b = newBasalt(config.Engine{Name: "basalt", Kind: "basalt", URL: f.srv.URL, GPUs: []int{0, 1},
		Dir: r.dir, ReadyTimeout: config.D(10 * time.Second)}, env)
	r.snap = &telemetry.Snapshot{Tree: win.NewTree(nil), Listeners: map[int]int{}, ByPID: map[int]map[int]telemetry.Use{}}
	return r
}

func (r *basaltRig) probe() Status { return r.b.Probe(context.Background(), r.b.env.Sample()) }

// setProcs puts the server's process on the port, holding mib on GPU 0.
func (r *basaltRig) setProcs(f *fakeBasalt, mib int) {
	proc := win.Proc{PID: pidBasalt, PPID: 1, Name: "basalt.exe",
		Path: filepath.Join(r.dir, "bin", "basalt.exe"), Start: 1000, WorkingSet: 8 << 30}
	procs := []win.Proc{proc}
	byPID := map[int]map[int]telemetry.Use{}
	if mib > 0 {
		byPID[pidBasalt] = map[int]telemetry.Use{0: {Dedicated: uint64(mib) << 20, Util: 5}}
	}
	r.mu.Lock()
	r.snap = &telemetry.Snapshot{Procs: procs, Tree: win.NewTree(procs), Listeners: map[int]int{f.port: pidBasalt}, ByPID: byPID}
	r.mu.Unlock()
}

// setNoListener puts the process in the table without the port open (a start
// still under way): the folder it runs in is what attributes it.
func (r *basaltRig) setNoListener() {
	proc := win.Proc{PID: pidBasalt, PPID: 1, Name: "basalt.exe",
		Path: filepath.Join(r.dir, "bin", "basalt.exe"), Start: 1000}
	r.mu.Lock()
	r.snap = &telemetry.Snapshot{Procs: []win.Proc{proc}, Tree: win.NewTree([]win.Proc{proc}), Listeners: map[int]int{}, ByPID: map[int]map[int]telemetry.Use{}}
	r.mu.Unlock()
}

func TestKeyFromArgs(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "key.txt")
	if err := os.WriteFile(keyFile, []byte("file-key\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		`D:\Basalt\basalt\bin\basalt.exe serve --config basalt_config.json --api-key local`: "local",
		`basalt.exe serve --api-key=equal-key`:                                              "equal-key",
		`"D:\Basalt\basalt\bin\basalt.exe" "serve" "--api-key" "quoted key"`:                "quoted key",
		`basalt.exe serve --api-key-file ` + keyFile:                                        "file-key",
		`basalt.exe serve --api-key-file=` + keyFile:                                        "file-key",
		`basalt.exe serve --config basalt_config.json`:                                      "",
		`cmd.exe /c Launch-basalt.bat`:                                                      "",
	}
	for line, want := range cases {
		if got := keyFromArgs(line); got != want {
			t.Errorf("%s: key = %q, want %q", line, got, want)
		}
	}
}

func TestBasaltProbeLoaded(t *testing.T) {
	f := newFakeBasalt(t)
	f.set(func(f *fakeBasalt) { f.loaded = true; f.state = "idle" })
	r := newBasaltRig(t, f)
	r.lines[pidBasalt] = `D:\Basalt\basalt\bin\basalt.exe serve --config basalt_config.json --api-key local`
	r.setProcs(f, 12000)
	st := r.probe()
	if !st.Up || !st.Loaded || st.Loading {
		t.Fatalf("up=%v loaded=%v loading=%v", st.Up, st.Loaded, st.Loading)
	}
	if st.Model != "qwen4" {
		t.Fatalf("model = %q, want qwen4", st.Model)
	}
	if st.VRAMMiB[0] != 12000 || st.RAMMiB != 8192 {
		t.Fatalf("vram = %v, ram = %d", st.VRAMMiB, st.RAMMiB)
	}
	if !st.Metered || !st.BusyExact || st.Busy {
		t.Fatalf("metered=%v exact=%v busy=%v %q", st.Metered, st.BusyExact, st.Busy, st.BusyWhy)
	}
	kv, _ := st.Extra["kv"].(map[string]any)
	if kv == nil || kv["window"] != 1048576 || kv["pool"] != 466944 {
		t.Fatalf("kv = %v", st.Extra["kv"])
	}
	// The key the process was started with goes out with the requests.
	if _, hdr := r.b.Upstream(); hdr.Get("Authorization") != "Bearer local" {
		t.Fatalf("upstream key = %q", hdr.Get("Authorization"))
	}
}

func TestBasaltProbeBusy(t *testing.T) {
	f := newFakeBasalt(t)
	r := newBasaltRig(t, f)
	r.setProcs(f, 12000)
	f.set(func(f *fakeBasalt) { f.loaded = true; f.state = "generating" })
	st := r.probe()
	if !st.Busy || !strings.Contains(st.BusyWhy, "generating") {
		t.Fatalf("busy=%v %q", st.Busy, st.BusyWhy)
	}
	f.set(func(f *fakeBasalt) { f.state = "idle" })
	st = r.probe()
	if st.Busy {
		t.Fatalf("busy=%v %q once idle", st.Busy, st.BusyWhy)
	}
}

func TestBasaltProbeLoading(t *testing.T) {
	f := newFakeBasalt(t)
	pct := 42.0
	f.set(func(f *fakeBasalt) { f.loaded, f.loading, f.percent = false, true, &pct })
	r := newBasaltRig(t, f)
	r.setProcs(f, 3000)
	st := r.probe()
	if !st.Up || st.Loaded || !st.Loading {
		t.Fatalf("up=%v loaded=%v loading=%v", st.Up, st.Loaded, st.Loading)
	}
	if st.Detail != "loading (42%)" {
		t.Fatalf("detail = %q", st.Detail)
	}
}

func TestBasaltProbeDown(t *testing.T) {
	f := newFakeBasalt(t)
	r := newBasaltRig(t, f)
	f.srv.Close() // nothing listens, nothing runs
	st := r.probe()
	if st.Up || st.Loading {
		t.Fatalf("up=%v loading=%v for a stopped server", st.Up, st.Loading)
	}

	// A start under way: the process is there, the port is not open yet.
	r.setNoListener()
	st = r.probe()
	if !st.Loading || st.Detail != "loading model" {
		t.Fatalf("loading=%v detail=%q", st.Loading, st.Detail)
	}

	// The server baton started exited: its last words go on the status.
	r.b.exited, r.b.exitMsg = true, "exit code 1"
	logPath := LogPath(r.b.env.StateDir, "basalt")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("basalt doctor: no cuBLAS\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st = r.probe()
	if !strings.Contains(st.Err, "server exited (exit code 1)") || !strings.Contains(st.Err, "no cuBLAS") {
		t.Fatalf("err = %q", st.Err)
	}
}

func TestBasaltProbeBusyPort(t *testing.T) {
	f := newFakeBasalt(t)
	r := newBasaltRig(t, f)
	f.set(func(f *fakeBasalt) { f.slow = true }) // up on its address, too busy to answer
	r.setProcs(f, 12000)
	st := r.probe()
	if !st.Up || !st.Loaded || !st.Busy || st.BusyWhy != "API not answering (busy)" {
		t.Fatalf("up=%v loaded=%v busy=%v %q", st.Up, st.Loaded, st.Busy, st.BusyWhy)
	}
}

func TestBasaltRelease(t *testing.T) {
	f := newFakeBasalt(t)
	f.set(func(f *fakeBasalt) { f.loaded = true })
	r := newBasaltRig(t, f)
	r.lines[pidBasalt] = `basalt.exe serve --api-key local`
	r.setProcs(f, 12000)
	st := r.probe()

	if err := r.b.Release(context.Background(), "unload", st); err != nil {
		t.Fatal(err)
	}
	if got := f.log(); !strings.Contains(got, "POST /v1/unload Bearer local") {
		t.Fatalf("calls:\n%s", got)
	}
	if st := r.b.Probe(context.Background(), r.b.env.Sample()); st.Loaded {
		t.Fatal("the model should be unloaded")
	}

	// A server with no model loaded: nothing to do, not an error.
	f.set(func(f *fakeBasalt) { f.unloadCode = 404; f.loaded = false })
	if err := r.b.Release(context.Background(), "unload", Status{Up: true}); err != nil {
		t.Fatal(err)
	}

	// Stop with nothing running is a no-op.
	if err := r.b.Release(context.Background(), "stop", Status{}); err != nil {
		t.Fatal(err)
	}
}

func TestBasaltAcquireUpNoModel(t *testing.T) {
	f := newFakeBasalt(t)
	f.set(func(f *fakeBasalt) { f.loaded = false })
	r := newBasaltRig(t, f)
	r.setProcs(f, 0)
	var notes []string
	if err := r.b.Acquire(context.Background(), "qwen4", func(s string) { notes = append(notes, s) }); err != nil {
		t.Fatal(err)
	}
	if got := f.log(); !strings.Contains(got, "POST /v1/load") {
		t.Fatalf("calls:\n%s", got)
	}
	f.mu.Lock()
	body := f.loadBody
	f.mu.Unlock()
	if body["model"] != "qwen4" {
		t.Fatalf("load asked for %v", body)
	}
	if len(notes) == 0 || !strings.Contains(notes[0], "loading qwen4") {
		t.Fatalf("progress = %v", notes)
	}
}

func TestBasaltAcquireNoStart(t *testing.T) {
	f := newFakeBasalt(t)
	r := newBasaltRig(t, f)
	f.srv.Close()
	err := r.b.Acquire(context.Background(), "", func(string) {})
	if err == nil || !strings.Contains(err.Error(), "has no start command") {
		t.Fatalf("acquire = %v", err)
	}
}

func TestBasaltRecordRequests(t *testing.T) {
	f := newFakeBasalt(t)
	f.set(func(f *fakeBasalt) {
		f.loaded = true
		f.reqs = []map[string]any{{
			"id": "r_0205", "path": "/v1/chat/completions", "time": 1797480538.0, "duration_s": 14.0,
			"finish": "stop", "prompt_tokens": 1000, "reused": 500, "output_tokens": 2423,
			"prompt_ms": 500.0, "decode_tok_s": 186.7, "hit_rate": 0.75,
			"drafts_offered": 10, "drafts_accepted": 5, "ttft_s": 1.06,
		}}
	})
	r := newBasaltRig(t, f)
	r.setProcs(f, 12000)
	st := r.probe()
	r.mu.Lock()
	reqs := append([]harbor.Request(nil), r.reqs...)
	r.mu.Unlock()
	if len(reqs) != 1 {
		t.Fatalf("recorded %d requests, want 1", len(reqs))
	}
	q := reqs[0]
	if q.Engine != "basalt" || q.Model != "qwen4" || q.Source != "metrics" || q.Status != 200 {
		t.Fatalf("record = %+v", q)
	}
	if q.Prompt != 1000 || q.Cached != 500 || q.Output != 2423 || q.PromptTPS != 1000 || q.DecodeTPS != 186.7 ||
		q.FirstTok != 1.06 || q.Total != 14 || q.DraftOK != 5 || q.DraftAll != 10 || q.Window != 1048576 ||
		q.Route != "/v1/chat/completions" {
		t.Fatalf("record = %+v", q)
	}
	last, _ := st.Extra["last"].(*TabbyMetrics)
	if last == nil || last.CachedPct != 50 || last.DraftPct != 50 || last.Tokens != 2423 {
		t.Fatalf("last = %+v", st.Extra["last"])
	}
	if st.Extra["expert_hit_pct"] != 75 {
		t.Fatalf("expert_hit_pct = %v", st.Extra["expert_hit_pct"])
	}
	// A second probe does not record the same request again.
	r.probe()
	r.mu.Lock()
	again := len(r.reqs)
	r.mu.Unlock()
	if again != 1 {
		t.Fatalf("recorded %d requests after a second probe", again)
	}
}

func TestBasaltProbePortOnAnotherAddress(t *testing.T) {
	f := newFakeBasalt(t)
	r := newBasaltRig(t, f)
	f.srv.Close() // nothing listens where the url points
	r.setProcs(f, 12000)
	st := r.probe()
	if st.Up || st.Busy {
		t.Fatalf("up=%v busy=%v %q: a refusal is not work in flight", st.Up, st.Busy, st.BusyWhy)
	}
	if !strings.Contains(st.Err, "another address") {
		t.Fatalf("err = %q", st.Err)
	}
}

func TestBasaltProbeTimeoutIsBusy(t *testing.T) {
	f := newFakeBasalt(t)
	r := newBasaltRig(t, f)
	f.set(func(f *fakeBasalt) { f.slow = true })
	r.setProcs(f, 12000) // one of ours owns the port: up, too busy to answer
	st := r.probe()
	if !st.Up || !st.Busy || st.BusyWhy != "API not answering (busy)" {
		t.Fatalf("up=%v busy=%v %q", st.Up, st.Busy, st.BusyWhy)
	}
}

func TestBasaltProbeTimeoutWithNothingOnThePort(t *testing.T) {
	f := newFakeBasalt(t)
	r := newBasaltRig(t, f)
	f.set(func(f *fakeBasalt) { f.slow = true })
	// No processes, no listener: a Tailscale address whose listener is gone
	// times out like a busy server, and must not read as one.
	st := r.probe()
	if st.Up || st.Busy || st.Loading {
		t.Fatalf("up=%v busy=%v loading=%v %q", st.Up, st.Busy, st.Loading, st.BusyWhy)
	}
}

func TestBasaltAliasesFromConfig(t *testing.T) {
	f := newFakeBasalt(t)
	dir := t.TempDir()
	cfg := `{"version":2,"models":[{"model":"models/Qwen4-35B-A3B-NVFP4.basalt","alias":"qwen4"}],"server":{"port":8083}}`
	if err := os.WriteFile(filepath.Join(dir, "basalt_config.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	old := cmdLine
	cmdLine = func(int, int64) (string, error) { return "", fmt.Errorf("no such process") }
	t.Cleanup(func() { cmdLine = old })
	b := newBasalt(config.Engine{Name: "basalt", Kind: "basalt", URL: f.srv.URL, GPUs: []int{0}, Dir: dir},
		&Env{StateDir: t.TempDir(), Events: events.Open("")})
	for _, name := range []string{"qwen4", "QWEN4", "Qwen4-35B-A3B-NVFP4.basalt", "Qwen4-35B-A3B-NVFP4"} {
		if ok, _ := b.Serves(name); !ok {
			t.Errorf("Serves(%q) = false", name)
		}
	}
	if ok, _ := b.Serves("llama"); ok {
		t.Error("Serves(llama) = true")
	}
	// A config swapped in place is served at once.
	cfg2 := `{"version":2,"models":[{"model":"models/GLM-5.3-Flash.basalt","alias":"glm"}],"server":{"port":8083}}`
	if err := os.WriteFile(filepath.Join(dir, "basalt_config.json"), []byte(cfg2), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, _ := b.Serves("glm"); !ok {
		t.Error("the new alias is not served after the config changed")
	}
}
