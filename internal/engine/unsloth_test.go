package engine

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"baton/internal/config"
	"baton/internal/telemetry"
	"baton/internal/win"
)

// Your case: Hermes asks Unsloth Studio for a model it hasn't loaded, and
// Studio's model auto-switch loads it without registering the load, so its
// status reads idle the whole time. The llama-server it starts gives it away.
func TestUnslothSeesAutoSwitchLoad(t *testing.T) {
	var mu sync.Mutex
	status := `{"loaded":[],"loading":[]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/health":
			fmt.Fprint(w, `{"status":"healthy"}`)
		case "/api/inference/status":
			mu.Lock()
			fmt.Fprint(w, status)
			mu.Unlock()
		default:
			http.Error(w, `{"detail":"threadId required"}`, http.StatusUnprocessableEntity)
		}
	}))
	defer srv.Close()
	setStatus := func(s string) { mu.Lock(); status = s; mu.Unlock() }
	_, p, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(p)

	lines := map[int]string{
		20: `llama-server.exe -m C:\models\embeddinggemma.gguf --host 127.0.0.1 --port 51001 --embedding --pooling mean --fit off`,
		21: `C:\Users\Minh\.unsloth\llama.cpp\build\bin\Release\llama-server.exe -m C:\hf\Muse-Glimmer-30B-UD-Q4_K_XL.gguf --port 51045 --parallel 1 --alias unsloth/Muse-Glimmer-30B-GGUF --fit on`,
		22: `llama-server.exe -m C:\hf\gemma-4-12B.gguf --port 51046 --alias "unsloth/gemma-4-12B-it-qat-GGUF"`,
		23: `llama-server.exe -m C:\hf\Muse-Glimmer-30B-UD-Q4_K_XL.gguf --port 51045 --alias unsloth/Muse-Glimmer-30B-GGUF --fit on`,
	}
	old := cmdLine
	cmdLine = func(pid int, _ int64) (string, error) { return lines[pid], nil }
	defer func() { cmdLine = old }()

	t.Setenv("BATON_TEST_UNSLOTH_KEY", "k")
	u := newUnsloth(config.Engine{Name: "unsloth", Kind: "unsloth", URL: srv.URL, GPUs: []int{0, 1}, APIKeyEnv: "BATON_TEST_UNSLOTH_KEY"}, &Env{StateDir: t.TempDir()})
	probe := func(children ...int) Status {
		procs := []win.Proc{{PID: 10, PPID: 1, Name: "python.exe", Start: 100}}
		for _, pid := range children {
			procs = append(procs, win.Proc{PID: pid, PPID: 10, Name: "llama-server.exe", Start: int64(100 + pid)})
		}
		snap := &telemetry.Snapshot{Procs: procs, Tree: win.NewTree(procs), Listeners: map[int]int{port: 10}}
		return u.Probe(context.Background(), snap)
	}

	// Studio's RAG embedding server is not a model load.
	if st := probe(20); st.Loading || st.Loaded {
		t.Fatalf("embedding server: loading=%v loaded=%v", st.Loading, st.Loaded)
	}
	// The auto-switch starts Muse's server while the status still reads idle.
	st := probe(20, 21)
	if !st.Loading || st.Loaded {
		t.Fatalf("auto-switch load: loading=%v loaded=%v", st.Loading, st.Loaded)
	}
	if !strings.Contains(st.Detail, "unsloth/Muse-Glimmer-30B-GGUF") {
		t.Fatalf("detail = %q", st.Detail)
	}
	// Studio fitted the load to the memory free when it started that server.
	first := fileTime(121)
	if !st.Placed.Equal(first) {
		t.Fatalf("placed = %v, want %v (the first server's start)", st.Placed, first)
	}
	// The first attempt ran out of memory and Studio retried with the same
	// plan: the load is still the one fitted back then.
	if st := probe(20, 23); !st.Loading || !st.Placed.Equal(first) {
		t.Fatalf("retry: loading=%v placed=%v, want %v", st.Loading, st.Placed, first)
	}
	// It finished loading: now Studio reports it.
	setStatus(`{"loaded":["unsloth/Muse-Glimmer-30B-GGUF"],"loading":[],"active_model":"unsloth/Muse-Glimmer-30B-GGUF"}`)
	if st := probe(23); !st.Loaded || !st.Placed.Equal(first) {
		t.Fatalf("loaded: %+v", st)
	}
	// Unloaded, and its server is still on its way out: not a new load.
	setStatus(`{"loaded":[],"loading":[]}`)
	if st := probe(23); st.Loading || st.Loaded || !st.Placed.IsZero() {
		t.Fatalf("server shutting down read as a load: %+v", st)
	}
	// Then another request makes the auto-switch load a different model.
	if st := probe(22); !st.Loading || !strings.Contains(st.Detail, "unsloth/gemma-4-12B-it-qat-GGUF") || !st.Placed.Equal(fileTime(122)) {
		t.Fatalf("second auto-switch load: loading=%v detail=%q placed=%v", st.Loading, st.Detail, st.Placed)
	}
	// A load started from Studio's UI is in its status already.
	setStatus(`{"loaded":[],"loading":["unsloth/gemma-4-12B-it-qat-GGUF"]}`)
	if st := probe(22); !st.Loading || strings.Contains(st.Detail, "auto-switch") {
		t.Fatalf("registered load: loading=%v detail=%q", st.Loading, st.Detail)
	}
}

// Loading a model again (the reload after a squeezed load, or a restore after
// a release) asks Studio for the settings it was loaded with, from its status.
func TestUnslothLoadRequestKeepsSettings(t *testing.T) {
	u := newUnsloth(config.Engine{Name: "unsloth", Kind: "unsloth"}, &Env{StateDir: t.TempDir()})
	u.current = map[string]any{
		"model_identifier":                   "unsloth/gemma-4-12B-it-qat-GGUF",
		"active_model":                       "unsloth/gemma-4-12B-it-qat-GGUF",
		"gguf_variant":                       "UD-Q4_K_XL",
		"requested_context_length":           262144.0,
		"cache_type_kv":                      "q8_0",
		"requested_gpu_ids":                  nil,
		"requested_parallel_slots":           3.0,
		"speculative_type":                   "mtp",
		"gpu_memory_mode":                    "auto",
		"gpu_layers":                         -1.0,
		"requested_load_mode":                "none",
		"requested_n_ubatch":                 nil,
		"requested_reasoning_budget":         -1.0,
		"requested_reasoning_budget_message": "",
		"requested_llama_extra_args":         []any{"--flash-attn", "on", "--fit", "on"},
	}
	req, id := u.loadRequest("unsloth/gemma-4-12B-it-qat-GGUF")
	want := map[string]any{
		"model_path":       "unsloth/gemma-4-12B-it-qat-GGUF",
		"gguf_variant":     "UD-Q4_K_XL",
		"max_seq_length":   262144.0,
		"cache_type_kv":    "q8_0",
		"n_parallel":       3.0,
		"speculative_type": "mtp",
		"gpu_memory_mode":  "auto",
		"load_mode":        "none",
		"reasoning_budget": -1.0,
		"llama_extra_args": []any{"--flash-attn", "on", "--fit", "on"},
	}
	if id != "unsloth/gemma-4-12B-it-qat-GGUF" || !reflect.DeepEqual(req, want) {
		t.Fatalf("load request for %q:\n got %v\nwant %v", id, req, want)
	}
}
