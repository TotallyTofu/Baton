package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"baton/internal/config"
	"baton/internal/harbor"
	"baton/internal/telemetry"
	"baton/internal/win"
)

// strata drives Strata: its Python server (serve\server.py) and the engine
// process (strata.exe) the server runs the model in. The server stays up when
// the model is unloaded: POST /unload ends the engine, which frees its VRAM
// and the RAM its experts are mapped in, and POST /load starts it again, as
// does the next request sent to the server.
//
// Baton loads the model you pick among the run configs Strata's setup wrote
// (strata-<model>.json) through the Strata app, as its Load button does, and
// runs no server of its own: the app's window and its API (what clients such
// as the DeepSeek harness call) know only the loads the app made. The app
// gives each load its own port (18500 and up) and API key, which the server's
// command line and its run config name. Baton finds every other Strata server
// too (a run script's, Strata's MCP tool's): they are all this one engine,
// since they share the cards.
type strata struct {
	base

	smu     sync.Mutex
	insts   []*strataInst // what the last probe found
	app     string        // where the Strata app's host answers ("" while the app is closed)
	models  []StrataModel // the installed run configs
	scanned time.Time
	chosen  string                    // the run config of the model to load; saved in the state dir
	seen    map[string]bool           // requests already recorded
	cfgs    map[string]strataCfgEntry // run configs read, by path
	runDirs func() []string           // where run configs are; tests replace it
	appDirs func() []string           // where the Strata app writes the config of each load; tests replace it
}

// StrataModel is one installed Strata model, a run config setup wrote, as
// the dashboard's model menu lists it.
type StrataModel struct {
	ID      string   `json:"id"`   // iq3_xxs
	Name    string   `json:"name"` // the model's name on the API
	Aliases []string `json:"aliases,omitempty"`
	Config  string   `json:"config"`
	Context int      `json:"context,omitempty"`
	Missing string   `json:"missing,omitempty"` // a file it names that is not there (still downloading)
	Chosen  bool     `json:"chosen,omitempty"`  // what baton loads
	Loaded  bool     `json:"loaded,omitempty"`
}

// strataInst is one Strata server, and what its API said at the last probe.
type strataInst struct {
	root   win.Proc   // the server's python (the topmost one, for a venv's launcher)
	tree   []win.Proc // it and everything under it
	engine win.Proc   // the engine process while one runs (PID 0: none)
	port   int
	config string // the run config it was started with
	key    string
	owner  string // strataAppOwner, "mcp" (Strata's MCP tool), or "" for one started otherwise

	up, loaded, loading bool
	model               string
	aliases             []string
	window              int
	busy                bool
	busyWhy             string
	metered             bool // its /metrics answered: baton sees its requests
	live                strataLive
	reqs                []strataReq
	slots               []Slot
}

const (
	strataPortDefault = 8080
	strataUnloadWait  = 15 * time.Second // a request that came after the drain gets this long
	strataGone        = time.Minute      // how long a server's engine may take to exit
	strataRescan      = 15 * time.Second
	strataAppOwner    = "the Strata app"
)

func newStrata(c config.Engine, env *Env) *strata {
	s := &strata{base: base{cfg: c, env: env}, seen: map[string]bool{}, cfgs: map[string]strataCfgEntry{}}
	s.runDirs = func() []string { return strataRunDirs(c.Dir) }
	s.appDirs = strataAppDirs
	s.chosen = s.readChosen()
	return s
}

// strataAppDirs is where the Strata app writes the run config of each load,
// with the port and key it gives that load's server.
func strataAppDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return []string{filepath.Join(home, ".strata", "data", "native-instances")}
}

// appConfig is the run config the Strata app wrote for the load whose server
// listens on port (the newest, should an old one linger), or with port 0 the
// newest written before a server started at started.
func (s *strata) appConfig(port int, started time.Time) string {
	var best string
	var bestAt time.Time
	for _, d := range s.appDirs() {
		paths, _ := filepath.Glob(filepath.Join(d, "*.json"))
		for _, p := range paths {
			fi, err := os.Stat(p)
			if err != nil {
				continue
			}
			rc, ok := s.readCfg(p)
			switch {
			case !ok:
				continue
			case port != 0 && rc.port != port:
				continue
			case port == 0 && (started.IsZero() || fi.ModTime().After(started.Add(2*time.Second)) || started.Sub(fi.ModTime()) > 10*time.Minute):
				continue
			}
			if best == "" || fi.ModTime().After(bestAt) {
				best, bestAt = p, fi.ModTime()
			}
		}
	}
	return best
}

func (s *strata) IsLLM() bool { return true }

// --- the installed models ---

// strataControlDir is the folder that holds serve\server.py: dir itself, or
// its control folder (D:\Strata\control for D:\Strata).
func strataControlDir(dir string) string {
	if dir == "" {
		return ""
	}
	for _, d := range []string{dir, filepath.Join(dir, "control")} {
		if fileExists(filepath.Join(d, "serve", "server.py")) {
			return d
		}
	}
	return ""
}

// strataRunDirs lists where Strata keeps run configs, the places its own
// discovery looks: the installs the app remembers in app-settings.json, its
// install folder under %LOCALAPPDATA%, and the Terminal's own folder.
func strataRunDirs(dir string) []string {
	var out []string
	add := func(d string) {
		if d != "" && !slices.ContainsFunc(out, func(x string) bool { return strings.EqualFold(x, d) }) {
			out = append(out, d)
		}
	}
	if local, err := os.UserCacheDir(); err == nil {
		root := filepath.Join(local, "Strata")
		var set struct {
			Installs []string `json:"installs"`
		}
		if b, err := os.ReadFile(filepath.Join(root, "app-settings.json")); err == nil {
			_ = json.Unmarshal(b, &set)
		}
		for _, d := range set.Installs {
			add(d)
		}
		add(filepath.Join(root, "install"))
	}
	add(strataControlDir(dir))
	return out
}

// strataRunCfg is what baton reads from a run config.
type strataRunCfg struct {
	name    string
	aliases []string
	key     string
	port    int
	context int
	files   []string // the model files and packs it names
	profile string   // the resource profile the app last loaded it with
}

type strataCfgEntry struct {
	stamp fileStamp
	rc    strataRunCfg
	ok    bool
}

// readCfg reads a run config, again only once it changed.
func (s *strata) readCfg(path string) (strataRunCfg, bool) {
	if path == "" {
		return strataRunCfg{}, false
	}
	stamp := stampOf(path)
	s.smu.Lock()
	ent, hit := s.cfgs[path]
	s.smu.Unlock()
	if hit && ent.stamp == stamp {
		return ent.rc, ent.ok
	}
	rc, ok := parseStrataCfg(path)
	s.smu.Lock()
	s.cfgs[path] = strataCfgEntry{stamp, rc, ok}
	s.smu.Unlock()
	return rc, ok
}

func parseStrataCfg(path string) (strataRunCfg, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return strataRunCfg{}, false
	}
	var raw struct {
		ModelName string   `json:"model_name"`
		Aliases   any      `json:"aliases"`
		APIKey    any      `json:"api_key"`
		Port      int      `json:"port"`
		Args      []string `json:"args"`
		Profile   string   `json:"ui_resource_profile"`
	}
	if json.Unmarshal(b, &raw) != nil {
		return strataRunCfg{}, false
	}
	rc := strataRunCfg{name: raw.ModelName, port: raw.Port, profile: raw.Profile}
	// Both take a string ("a,b") or a list; a key "none" means no key.
	list := func(v any) []string {
		var out []string
		switch x := v.(type) {
		case string:
			for _, a := range strings.Split(x, ",") {
				if a = strings.TrimSpace(a); a != "" {
					out = append(out, a)
				}
			}
		case []any:
			for _, e := range x {
				if a, ok := e.(string); ok && strings.TrimSpace(a) != "" {
					out = append(out, strings.TrimSpace(a))
				}
			}
		}
		return out
	}
	rc.aliases = list(raw.Aliases)
	if keys := list(raw.APIKey); len(keys) > 0 && !strings.EqualFold(keys[0], "none") {
		rc.key = keys[0]
	}
	for i := 0; i+1 < len(raw.Args); i++ {
		switch raw.Args[i] {
		case "--max-context":
			rc.context, _ = strconv.Atoi(raw.Args[i+1])
		case "--pack", "--native", "--ple-gguf", "--mtp":
			rc.files = append(rc.files, raw.Args[i+1])
		}
	}
	return rc, true
}

// listModels returns the installed models, scanning the run config folders
// at most every strataRescan (a download in progress finishes meanwhile).
func (s *strata) listModels() []StrataModel {
	s.smu.Lock()
	if !s.scanned.IsZero() && time.Since(s.scanned) < strataRescan {
		out := slices.Clone(s.models)
		s.smu.Unlock()
		return out
	}
	s.smu.Unlock()
	var models []StrataModel
	for _, d := range s.runDirs() {
		paths, _ := filepath.Glob(filepath.Join(d, "strata-*.json"))
		for _, p := range paths {
			rc, ok := s.readCfg(p)
			if !ok || rc.name == "" {
				continue
			}
			id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), "strata-"), ".json")
			m := StrataModel{ID: id, Name: rc.name, Aliases: rc.aliases, Config: p, Context: rc.context}
			for _, f := range rc.files {
				if _, err := os.Stat(f); err != nil {
					m.Missing = f
					break
				}
			}
			models = append(models, m)
		}
	}
	sort.SliceStable(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	s.smu.Lock()
	s.models, s.scanned = models, time.Now()
	s.smu.Unlock()
	return slices.Clone(models)
}

// findModel matches a client's model name against an installed model's id,
// name or aliases.
func findModel(models []StrataModel, name string) *StrataModel {
	for i, m := range models {
		if strings.EqualFold(m.ID, name) || strings.EqualFold(m.Name, name) || slices.ContainsFunc(m.Aliases, func(a string) bool { return strings.EqualFold(a, name) }) {
			return &models[i]
		}
	}
	return nil
}

// chosenPath is where the model to load is kept across restarts.
func (s *strata) chosenPath() string { return filepath.Join(s.env.StateDir, s.cfg.Name+"-model.json") }

func (s *strata) readChosen() string {
	var v struct {
		Config string `json:"config"`
	}
	if b, err := os.ReadFile(s.chosenPath()); err == nil {
		_ = json.Unmarshal(b, &v)
	}
	return v.Config
}

// choose makes m the model baton loads (and brings back after a game).
func (s *strata) choose(m *StrataModel) {
	if m == nil || m.Config == "" || isAppInstance(m.Config) {
		return
	}
	s.smu.Lock()
	same := strings.EqualFold(s.chosen, m.Config)
	s.chosen = m.Config
	s.smu.Unlock()
	if same {
		return
	}
	_ = os.MkdirAll(s.env.StateDir, 0o755)
	b, _ := json.MarshalIndent(map[string]string{"config": m.Config, "model": m.Name}, "", "  ")
	_ = os.WriteFile(s.chosenPath(), b, 0o644)
}

// isAppInstance tells a run config the Strata app wrote for one load (with its
// own port and key) from one setup installed.
func isAppInstance(path string) bool {
	return strings.Contains(strings.ToLower(path), `\native-instances\`)
}

// --- the servers ---

// parseStrataServer reads a server's command line: serve\server.py, or
// "-m serve.server" as Strata's runtime host starts it, with the strata
// engine, its run config and its port. Anything else is nil.
func parseStrataServer(line string) *strataInst {
	args, err := windows.DecomposeCommandLine(line)
	if err != nil {
		return nil
	}
	at := slices.IndexFunc(args, func(a string) bool {
		return strings.EqualFold(filepath.Base(a), "server.py") && strings.EqualFold(filepath.Base(filepath.Dir(a)), "serve")
	})
	module := false
	if i := slices.Index(args, "-m"); at < 0 && i >= 0 && i+1 < len(args) && args[i+1] == "serve.server" {
		at, module = i+1, true
	}
	if at < 0 {
		return nil
	}
	in, eng, named := &strataInst{}, "strata", false
	for i := at + 1; i < len(args); i++ {
		k, v, eq := strings.Cut(args[i], "=")
		if !eq && i+1 < len(args) {
			v = args[i+1]
		}
		switch k {
		case "--engine":
			eng, named = v, true
		case "--config":
			in.config = v
		case "--port":
			in.port, _ = strconv.Atoi(v)
		default:
			continue
		}
		if !eq {
			i++
		}
	}
	if !strings.EqualFold(eng, "strata") {
		return nil // a scripted mock engine holds no card
	}
	if module && !named {
		// "-m serve.server" with no --engine: Basalt forks Strata and runs the
		// same module from its own tree with --engine-bin, so its server would
		// otherwise be read as a Strata one on the fallback port, and released
		// (or its engine killed) while basalt loads. Strata's own starts name
		// the engine; a script naming serve\server.py needs no --engine.
		return nil
	}
	return in
}

// servers finds the Strata servers in the snapshot: a python running
// serve\server.py. A venv's python.exe starts the real interpreter as a child
// with the same command line; the topmost of them is the server.
//
// The Strata app's servers can't be queried at all: its runtime host lets
// other programs wait on them and end them, nothing more, so their command
// line is out of reach. Such a server is a python listening on the port of a
// load the app wrote a run config for, or the parent of a Strata engine
// (before it opens its port).
func (s *strata) servers(snap *telemetry.Snapshot) []*strataInst {
	found := map[int]*strataInst{}
	ports := map[int]int{} // pid -> the port it listens on
	for port, pid := range snap.Listeners {
		if old, ok := ports[pid]; !ok || port < old {
			ports[pid] = port
		}
	}
	for _, p := range snap.Procs {
		if !strings.HasPrefix(strings.ToLower(p.Name), "python") {
			continue
		}
		line, err := cmdLine(p.PID, p.Start)
		if err == nil {
			if in := parseStrataServer(line); in != nil {
				in.root = p
				found[p.PID] = in
			}
			continue
		}
		var cfg string
		if port := ports[p.PID]; port != 0 {
			cfg = s.appConfig(port, time.Time{})
		}
		engine := slices.ContainsFunc(snap.Tree.Children[p.PID], func(c int) bool {
			return strings.HasPrefix(strings.ToLower(snap.Tree.ByPID[c].Name), "strata")
		})
		if cfg == "" && engine {
			cfg = s.appConfig(0, fileTime(p.Start))
		}
		if cfg != "" || engine {
			found[p.PID] = &strataInst{root: p, config: cfg, port: ports[p.PID]}
		}
	}
	var out []*strataInst
	for pid, in := range found {
		if slices.ContainsFunc(snap.Tree.Ancestors(pid), func(a win.Proc) bool { return found[a.PID] != nil }) {
			continue
		}
		for _, d := range snap.Tree.Descendants(pid) {
			p := snap.Tree.ByPID[d]
			in.tree = append(in.tree, p)
			if n := strings.ToLower(p.Name); strings.HasPrefix(n, "strata") && !strings.HasPrefix(n, "strata-vision") && p.Start >= in.engine.Start {
				in.engine = p
			}
		}
		// Its model by its run config until its API says (it opens its port
		// once loaded).
		rc, _ := s.readCfg(in.config)
		in.key, in.model, in.aliases = rc.key, rc.name, rc.aliases
		switch {
		case isAppInstance(in.config):
			in.owner = strataAppOwner
		case s.mcpStarted(pid):
			in.owner = "mcp"
		}
		if in.port == 0 {
			in.port = rc.port
		}
		if in.port == 0 {
			in.port = strataPortDefault
		}
		out = append(out, in)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].root.Start < out[j].root.Start })
	return out
}

// strataAppURL is where the Strata app's host answers: the node under
// strata-desktop.exe, on the lowest port it listens on (the app's own; its
// share and tunnel ports come after it). "" while the app is closed or its
// host has not opened its port yet.
func strataAppURL(snap *telemetry.Snapshot) string {
	ports := map[int]int{} // pid -> the lowest port it listens on
	for port, pid := range snap.Listeners {
		if old, ok := ports[pid]; !ok || port < old {
			ports[pid] = port
		}
	}
	for _, p := range snap.Procs {
		if !strings.EqualFold(p.Name, "strata-desktop.exe") {
			continue
		}
		for _, d := range snap.Tree.Descendants(p.PID) {
			if strings.HasPrefix(strings.ToLower(snap.Tree.ByPID[d].Name), "node") && ports[d] != 0 {
				return fmt.Sprintf("http://127.0.0.1:%d", ports[d])
			}
		}
	}
	return ""
}

func (in *strataInst) base() string { return fmt.Sprintf("http://127.0.0.1:%d", in.port) }

func (in *strataInst) hdr() http.Header {
	h := http.Header{}
	if in.key != "" {
		h.Set("Authorization", "Bearer "+in.key)
	}
	return h
}

func (in *strataInst) occupies() bool { return in.loaded || in.loading }

// isApp reports whether the Strata app started the server: its window and its
// API see only those.
func (in *strataInst) isApp() bool { return in.owner == strataAppOwner }

// where names the server for people: "the Strata app's server (:18500)".
func (in *strataInst) where() string {
	switch in.owner {
	case "":
		return fmt.Sprintf("a Strata server started outside the app (:%d)", in.port)
	case "mcp":
		return fmt.Sprintf("the server Strata's MCP tool started (:%d)", in.port)
	}
	return fmt.Sprintf("%s's server (:%d)", in.owner, in.port)
}

// mcpStarted reports whether Strata's MCP tool (tools\strata_mcp.py, which
// an AI assistant or the Strata app drives) started the server pid: it keeps
// the one it starts in .strata-mcp\server.json in the Strata folder it
// manages. Like baton, it ends only what it started.
func (s *strata) mcpStarted(pid int) bool {
	for _, d := range s.runDirs() {
		b, err := os.ReadFile(filepath.Join(d, ".strata-mcp", "server.json"))
		if err != nil {
			continue
		}
		var v struct {
			PID int `json:"pid"`
		}
		if json.Unmarshal(b, &v) == nil && v.PID == pid {
			return true
		}
	}
	return false
}

// answersTo reports whether the server knows name as its model's.
func (in *strataInst) answersTo(name string) bool {
	return name != "" && (strings.EqualFold(in.model, name) || slices.ContainsFunc(in.aliases, func(a string) bool { return strings.EqualFold(a, name) }))
}

// serves reports whether the server runs model m.
func (in *strataInst) serves(m *StrataModel) bool {
	if m == nil {
		return false
	}
	return strings.EqualFold(in.config, m.Config) || in.answersTo(m.Name) || in.answersTo(m.ID)
}

// strataMetrics is what baton reads of GET /metrics.
type strataMetrics struct {
	Live     strataLive  `json:"live"`
	Requests []strataReq `json:"requests"` // the last ones, newest first
}

// strataLive is the request a server is working on now.
type strataLive struct {
	State       string   `json:"state"` // reading, generating, idle, unloaded
	Queued      int      `json:"queued"`
	Running     *int     `json:"running"` // parallel requests only
	Phase       string   `json:"phase"`
	PromptRead  int      `json:"prompt_read"`
	PromptTotal int      `json:"prompt_total"`
	Prompt      int      `json:"prompt_tokens"`
	Generated   int      `json:"generated"`
	TokS        float64  `json:"tok_s"`              // decode over the last 2 s
	Prefill     *float64 `json:"prefill_tok_s_mean"` // the engine's own rate for this request's prompt
}

// working reports whether the server is reading or answering a request.
func (l strataLive) working() bool { return l.State == "reading" || l.State == "generating" }

// strataReq is one finished request as /metrics lists it.
type strataReq struct {
	ID         string   `json:"id"`
	Time       float64  `json:"time"` // when it started, Unix seconds
	Duration   float64  `json:"duration_s"`
	Finish     string   `json:"finish"`
	Prompt     int      `json:"prompt_tokens"`
	Reused     int      `json:"reused"` // from the conversation cache
	PromptRead int      `json:"prompt_read"`
	Output     int      `json:"output_tokens"`
	FirstToken float64  `json:"first_engine_token_s"`
	PromptMS   float64  `json:"prompt_ms"`
	DecodeTPS  float64  `json:"decode_tok_s"`
	HitRate    *float64 `json:"hit_rate"` // experts found in the VRAM cache
	DraftsAll  int      `json:"drafts_offered"`
	DraftsOK   int      `json:"drafts_accepted"`
}

func (r strataReq) end() time.Time {
	return time.UnixMilli(int64((r.Time + r.Duration) * 1000))
}

// prefill is the rate the prompt was read at: the tokens read (not those the
// conversation cache already held) over the time reading took.
func (r strataReq) prefill() float64 {
	read := r.PromptRead
	if read == 0 {
		read = r.Prompt - r.Reused
	}
	if read <= 0 || r.PromptMS <= 0 {
		return 0
	}
	return round1(float64(read) / (r.PromptMS / 1000))
}

// probe asks one server what it is doing. prev is what it said at the last
// probe, kept while it is too busy to answer.
func probeStrata(ctx context.Context, snap *telemetry.Snapshot, in, prev *strataInst) {
	hctx, cancel := probeCtx(ctx)
	var h struct {
		Loaded     bool   `json:"loaded"`
		Model      string `json:"model"`
		MaxContext int    `json:"max_context"`
	}
	err := doJSON(hctx, "GET", in.base()+"/health", nil, nil, &h)
	cancel()
	if err != nil {
		pid := snap.Listeners[in.port]
		listening := pid != 0 && slices.ContainsFunc(in.tree, func(p win.Proc) bool { return p.PID == pid })
		if listening && prev != nil && prev.up {
			// Loading its experts can make the PC slow to answer for a while.
			in.up, in.loaded, in.loading, in.model, in.window, in.metered = true, prev.loaded, prev.loading, prev.model, prev.window, prev.metered
			in.busy, in.busyWhy = true, "not answering (busy)"
			return
		}
		// The server opens its port once its engine is ready.
		in.loading = true
		return
	}
	in.up, in.loaded, in.model, in.window = true, h.Loaded, h.Model, h.MaxContext
	in.loading = !h.Loaded && in.engine.PID != 0 // the next request is starting it again
	mctx, cancel := probeCtx(ctx)
	var m strataMetrics
	err = doJSON(mctx, "GET", in.base()+"/metrics", in.hdr(), nil, &m)
	cancel()
	if err == nil {
		in.metered, in.reqs, in.live = true, m.Requests, m.Live
		in.busy, in.busyWhy = strataBusy(m)
	}
	if !in.loaded {
		return
	}
	sctx, cancel := probeCtx(ctx)
	defer cancel()
	var raw []struct {
		ID      int  `json:"id"`
		NCtx    int  `json:"n_ctx"`
		Busy    bool `json:"is_processing"`
		NPrompt int  `json:"n_prompt_tokens"`
	}
	if doJSON(sctx, "GET", in.base()+"/slots", in.hdr(), nil, &raw) == nil {
		for _, sl := range raw {
			in.slots = append(in.slots, Slot{ID: sl.ID, Window: sl.NCtx, Used: sl.NPrompt, Busy: sl.Busy})
		}
	}
}

// strataBusy says what a server is doing from its live state. A parallel
// server's running count wins over the state of its newest request.
func strataBusy(m strataMetrics) (bool, string) {
	l := m.Live
	var why string
	switch {
	case l.Running != nil && *l.Running > 1:
		why = fmt.Sprintf("%d requests running", *l.Running)
	case l.Running != nil && *l.Running == 0:
	case l.State == "reading" && l.PromptTotal > 0:
		why = fmt.Sprintf("reading the prompt (%s of %s tokens)", commas(l.PromptRead), commas(l.PromptTotal))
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

func commas(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0 && s[i-1] != '-'; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func (s *strata) Probe(ctx context.Context, snap *telemetry.Snapshot) Status {
	st := Status{URL: s.cfg.URL}
	insts := s.servers(snap)
	s.smu.Lock()
	prev := map[int]*strataInst{}
	for _, in := range s.insts {
		prev[in.root.PID] = in
	}
	s.smu.Unlock()

	// Everything under the servers.
	var procs []win.Proc
	seen := map[int]bool{}
	for _, in := range insts {
		for _, p := range in.tree {
			if !seen[p.PID] {
				seen[p.PID] = true
				procs = append(procs, p)
			}
		}
	}
	s.fill(&st, snap, procs)
	app := strataAppURL(snap)

	var wg sync.WaitGroup
	for _, in := range insts {
		p := prev[in.root.PID]
		if p != nil && p.root.Start != in.root.Start {
			p = nil // a reused PID
		}
		wg.Add(1)
		go func(in, p *strataInst) {
			defer wg.Done()
			probeStrata(ctx, snap, in, p)
		}(in, p)
	}
	wg.Wait()
	s.smu.Lock()
	s.insts, s.app = insts, app
	s.smu.Unlock()

	models := s.listModels()
	var cur *strataInst // the newest to occupy the cards
	busy, exact := []string{}, true
	for _, in := range insts {
		st.Up = st.Up || in.up
		st.Loaded = st.Loaded || in.loaded
		st.Loading = st.Loading || in.loading
		if in.occupies() && (cur == nil || in.engine.Start >= cur.engine.Start) {
			cur = in
		}
		if in.up && !in.metered {
			exact = false
		}
		if in.busy {
			busy = append(busy, in.busyWhy)
		}
		s.record(in)
	}
	st.BusyExact = st.Up && exact
	if len(busy) > 0 {
		st.Busy, st.BusyWhy = true, strings.Join(busy, "; ")
	}

	s.smu.Lock()
	chosen := s.chosen
	s.smu.Unlock()
	var loadedModel *StrataModel
	switch {
	case cur != nil:
		st.Model = cur.model
		if st.Model == "" {
			rc, _ := s.readCfg(cur.config)
			st.Model = rc.name
		}
		if cur.engine.PID != 0 {
			st.Placed = fileTime(cur.engine.Start)
		}
		for i := range models {
			if cur.loaded && cur.serves(&models[i]) {
				loadedModel = &models[i]
				break
			}
		}
		st.Detail = cur.where()
		if cur.loading && !cur.loaded {
			st.Detail = "loading the model on " + cur.where()
		}
		if n := countOf(insts, (*strataInst).occupies); n > 1 {
			st.Detail = fmt.Sprintf("%d Strata servers are on the cards", n)
		}
	case st.Up:
		st.Detail = "model unloaded; the next request to it loads it again"
	}
	if loadedModel != nil {
		s.choose(loadedModel) // what was in use comes back after a game
		chosen = loadedModel.Config
	}
	if st.Model == "" {
		for _, m := range models {
			if strings.EqualFold(m.Config, chosen) {
				st.Model = m.Name
			}
		}
	}

	st.Extra = map[string]any{}
	for i := range models {
		models[i].Chosen = strings.EqualFold(models[i].Config, chosen)
		models[i].Loaded = loadedModel != nil && models[i].Config == loadedModel.Config
	}
	if len(models) > 0 {
		st.Extra["models"] = models
	}
	if cur != nil && cur.loaded {
		if cur.window > 0 {
			st.Extra["kv"] = map[string]any{"window": cur.window}
		}
		if len(cur.slots) > 0 {
			st.Extra["slots"] = cur.slots
		}
	}
	var newest *strataReq
	for _, in := range insts {
		for i := range in.reqs {
			if newest == nil || in.reqs[i].end().After(newest.end()) {
				newest = &in.reqs[i]
			}
		}
	}
	if newest != nil {
		st.Extra["last"] = strataLast(*newest)
		if newest.HitRate != nil {
			st.Extra["expert_hit_pct"] = int(*newest.HitRate*100 + 0.5)
		}
	}
	// The request under way, as Strata's own Monitor shows it: its decode
	// now, and the rate the engine read its prompt at.
	if cur != nil && cur.live.working() {
		now := map[string]any{"state": cur.live.State}
		if cur.live.State == "generating" && cur.live.TokS > 0 {
			now["decode_tps"] = round1(cur.live.TokS)
		}
		if p := cur.live.Prefill; p != nil && *p > 0 {
			now["prefill_tps"] = round1(*p)
		}
		st.Extra["now"] = now
	}

	st.CanStart = app != "" && slices.ContainsFunc(models, StrataModel.complete)
	if !st.Up && !st.Loading && !st.CanStart && st.Detail == "" {
		st.Detail = firstOf(noModel(models), strataAppClosed)
	}
	return st
}

func countOf[T any](xs []T, f func(T) bool) int {
	n := 0
	for _, x := range xs {
		if f(x) {
			n++
		}
	}
	return n
}

// strataLast is a request as the engine card shows the last one.
func strataLast(r strataReq) *TabbyMetrics {
	m := &TabbyMetrics{
		At: r.end().Format("15:04:05"), Request: "request " + r.ID, Tokens: r.Output, Decode: r.DecodeTPS,
		Prompt: r.Prompt, PromptTPS: r.prefill(), FirstToken: r.FirstToken, Total: r.Duration,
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

// record hands the requests a server finished to the history, once each: a
// server lists its last ones, sent to it directly or through the gateway.
func (s *strata) record(in *strataInst) {
	if s.env.Record == nil || !in.metered {
		return
	}
	for i := len(in.reqs) - 1; i >= 0; i-- { // oldest first
		r := in.reqs[i]
		key := s.cfg.Name + "|" + r.ID
		s.smu.Lock()
		dup := r.ID == "" || s.seen[key]
		if !dup {
			if len(s.seen) > 2000 {
				clear(s.seen) // a record seen again replaces itself in the history
			}
			s.seen[key] = true
		}
		s.smu.Unlock()
		if dup {
			continue
		}
		q := harbor.Request{
			Key: key, At: r.end(), Engine: s.cfg.Name, Model: in.model, Source: "metrics", Status: 200,
			Prompt: r.Prompt, Cached: r.Reused, Output: r.Output, PromptTPS: r.prefill(), DecodeTPS: r.DecodeTPS,
			FirstTok: r.FirstToken, Total: r.Duration, DraftOK: r.DraftsOK, DraftAll: r.DraftsAll, Window: in.window,
		}
		if r.Finish == "error" {
			q.Status, q.Error = 500, "engine error"
		}
		s.env.Record(q)
	}
}

// complete reports whether all the files m names are there.
func (m StrataModel) complete() bool { return m.Missing == "" }

// noModel says why there is no model to load ("": one is complete).
func noModel(models []StrataModel) string {
	switch {
	case len(models) == 0:
		return "no Strata model installed (set one up in the Strata app first)"
	case !slices.ContainsFunc(models, StrataModel.complete):
		return "no Strata model is complete yet (" + filepath.Base(models[0].Missing) + " is missing)"
	}
	return ""
}

const strataAppClosed = "the Strata app is not open (baton loads Strata models through it)"

// current is what the last probe found.
func (s *strata) current() []*strataInst {
	s.smu.Lock()
	defer s.smu.Unlock()
	return slices.Clone(s.insts)
}

// appURL is where the Strata app answered at the last probe ("" closed).
func (s *strata) appURL() string {
	s.smu.Lock()
	defer s.smu.Unlock()
	return s.app
}

// Upstream is the server the gateway sends requests to: the newest that has
// its model loaded, else one that is up, the app's first.
func (s *strata) Upstream() (string, http.Header) {
	var pick *strataInst
	for _, in := range s.current() {
		switch {
		case in.loaded && (pick == nil || !pick.loaded || in.engine.Start > pick.engine.Start):
			pick = in
		case in.up && (pick == nil || !pick.loaded && !pick.isApp() && in.isApp()):
			pick = in
		}
	}
	if pick == nil {
		h := http.Header{}
		if k := s.key(); k != "" {
			h.Set("Authorization", "Bearer "+k)
		}
		return strings.TrimRight(s.cfg.URL, "/"), h
	}
	return pick.base(), pick.hdr()
}

func (s *strata) Serves(model string) (bool, string) {
	if m := findModel(s.listModels(), model); m != nil {
		return true, m.Name
	}
	for _, in := range s.current() {
		if in.up && in.answersTo(model) {
			return true, in.model
		}
	}
	return s.servesList(model, nil)
}

func (s *strata) ModelNames() []string {
	var out []string
	for _, m := range s.listModels() {
		for _, n := range append([]string{m.Name, m.ID}, m.Aliases...) {
			if !slices.ContainsFunc(out, func(x string) bool { return strings.EqualFold(x, n) }) {
				out = append(out, n)
			}
		}
	}
	return out
}

func (s *strata) HasLoaded(model string) bool {
	m := findModel(s.listModels(), model)
	for _, in := range s.current() {
		if in.loaded && (model == "" || in.answersTo(model) || in.serves(m) || (m == nil && !s.knows(model))) {
			return true
		}
	}
	return false
}

// knows reports whether some server answers to name.
func (s *strata) knows(name string) bool {
	return slices.ContainsFunc(s.current(), func(in *strataInst) bool { return in.answersTo(name) })
}

func (s *strata) Preflight(model string, st Status) error {
	_, err := s.target(model, s.current())
	return err
}

// target is the model to load: the one asked for, else the one loaded or
// picked last, else the first installed one that is complete. nil with no
// error: none is installed, but a server is up that can load its own.
func (s *strata) target(model string, insts []*strataInst) (*StrataModel, error) {
	models := s.listModels()
	if model != "" {
		if m := findModel(models, model); m != nil {
			if m.Missing != "" && !slices.ContainsFunc(insts, func(in *strataInst) bool { return in.up && in.serves(m) }) {
				return nil, fmt.Errorf("%s is not complete yet: %s is missing", m.Name, m.Missing)
			}
			return m, nil
		}
		for _, in := range insts {
			if in.up && in.answersTo(model) {
				return &StrataModel{Name: in.model, Config: in.config}, nil
			}
		}
		if !slices.ContainsFunc(s.cfg.Serves, func(a string) bool { return strings.EqualFold(a, model) }) {
			return nil, fmt.Errorf("unknown Strata model %q (installed: %s)", model, strings.Join(s.ModelNames(), ", "))
		}
	}
	for _, in := range insts {
		if in.loaded {
			for i := range models {
				if in.serves(&models[i]) {
					return &models[i], nil
				}
			}
			return &StrataModel{Name: in.model, Config: in.config}, nil
		}
	}
	s.smu.Lock()
	chosen := s.chosen
	s.smu.Unlock()
	for i, m := range models {
		if strings.EqualFold(m.Config, chosen) && m.Missing == "" {
			return &models[i], nil
		}
	}
	for i, m := range models {
		if m.Missing == "" {
			return &models[i], nil
		}
	}
	if slices.ContainsFunc(insts, func(in *strataInst) bool { return in.up }) {
		return nil, nil
	}
	return nil, errors.New(noModel(models))
}

// --- giving the cards back, and taking them ---

func (s *strata) Release(ctx context.Context, mode string, st Status) error {
	if mode == "stop" {
		return s.stop(st)
	}
	_, err := s.letGo(ctx, s.current(), nil)
	return err
}

// letGo makes every server but keep give the cards back, then waits until
// what held them has exited. It returns the servers it released.
func (s *strata) letGo(ctx context.Context, insts []*strataInst, keep *strataInst) (int, error) {
	var gone []win.Proc
	var errs []string
	n := 0
	for _, in := range insts {
		if in == keep || !in.occupies() {
			continue
		}
		n++
		procs, err := s.unloadOne(ctx, in)
		gone = append(gone, procs...)
		if err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return n, errors.New(strings.Join(errs, "; "))
	}
	return n, waitGone(ctx, gone, strataGone)
}

// unloadOne makes one server give the cards back and returns the processes
// that will exit. The server unloads its model and stays up. Its engine is
// ended instead when the server can't do that: it is still busy after the
// wait (a request that came after the drain, or a load under way), its engine
// is stuck, or it refuses baton's key. A server that has not opened its port
// yet serves no one: it is stopped.
func (s *strata) unloadOne(ctx context.Context, in *strataInst) ([]win.Proc, error) {
	name := s.cfg.Name
	if !in.up {
		s.env.Events.Infof("release", name, "stopping %s: it is still starting and cannot unload yet", in.where())
		return in.tree, win.Kill(in.tree, 15*time.Second)
	}
	s.env.Events.Infof("release", name, "unloading %s on %s", firstOf(in.model, "the model"), in.where())
	var resp struct {
		Status string `json:"status"`
	}
	uctx, cancel := context.WithTimeout(ctx, strataUnloadWait+30*time.Second)
	err := doJSON(uctx, "POST", fmt.Sprintf("%s/unload?wait=%d", in.base(), int(strataUnloadWait/time.Second)), in.hdr(), map[string]any{}, &resp)
	cancel()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	engine := s.engineProcs(in)
	var why string
	var he *httpError
	switch {
	case err == nil && resp.Status != "unsupported":
		return engine, nil
	case err == nil:
		why = "it cannot unload its model"
	case errors.As(err, &he) && he.Code == http.StatusConflict:
		why = fmt.Sprintf("still busy after %s", strataUnloadWait)
	case errors.As(err, &he) && (he.Code == http.StatusUnauthorized || he.Code == http.StatusForbidden):
		why = "it refused baton's key"
	default:
		why = err.Error()
	}
	if len(engine) == 0 {
		return nil, fmt.Errorf("%s did not unload (%s)", in.where(), why)
	}
	s.env.Events.Warnf("release", name, "%s did not unload (%s); ending its engine, the server stays up", in.where(), why)
	return engine, win.Kill(engine, 15*time.Second)
}

// engineProcs is a server's engine and picture reader with what runs under
// them: what holds its VRAM and mapped experts.
func (s *strata) engineProcs(in *strataInst) []win.Proc {
	var out []win.Proc
	for _, p := range in.tree {
		if p.PID != in.root.PID && strings.HasPrefix(strings.ToLower(p.Name), "strata") {
			out = append(out, p)
		}
	}
	return out
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// waitGone waits until none of procs runs any more.
func waitGone(ctx context.Context, procs []win.Proc, max time.Duration) error {
	if len(procs) == 0 {
		return nil
	}
	wctx, cancel := context.WithTimeout(ctx, max)
	defer cancel()
	err := waitUntil(wctx, 250*time.Millisecond, func() (bool, error) {
		return !slices.ContainsFunc(procs, func(p win.Proc) bool { return win.Alive(p.PID, p.Start) }), nil
	})
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return fmt.Errorf("Strata's engine was still running %s after it was released", max)
	}
	return err
}

func (s *strata) Crowded() bool {
	return countOf(s.current(), (*strataInst).occupies) > 1
}

func (s *strata) KeepOne(ctx context.Context, pid int) error {
	s.Probe(ctx, s.env.Sample())
	insts := s.current()
	var keep *strataInst
	for _, in := range insts {
		switch {
		case pid != 0 && slices.ContainsFunc(in.tree, func(p win.Proc) bool { return p.PID == pid }):
			keep = in
		case pid == 0 && in.occupies() && (keep == nil || in.engine.Start >= keep.engine.Start):
			keep = in
		}
	}
	if pid != 0 && keep == nil {
		return nil // not one of its servers: nothing of its own to settle
	}
	if n, err := s.letGo(ctx, insts, keep); err != nil || n == 0 {
		return err
	}
	s.env.Events.Infof("claim", s.cfg.Name, "%s keeps the cards; Strata's other servers let go", keep.where())
	return nil
}

func (s *strata) Acquire(ctx context.Context, model string, progress func(string)) error {
	s.Probe(ctx, s.env.Sample())
	insts := s.current()
	m, err := s.target(model, insts)
	if err != nil {
		return err
	}
	// The server that has the model (loaded first, then up, then one still
	// starting with it), or with none installed one that is up; the app's
	// before another as far as that goes, since only its loads reach the
	// app's API.
	var keep *strataInst
	rank := func(in *strataInst) int {
		r := 0
		switch {
		case in.loaded:
			r = 3
		case in.up:
			r = 2
		case in.loading:
			r = 1
		default:
			return 0
		}
		if r *= 2; in.isApp() {
			r++
		}
		return r
	}
	for _, in := range insts {
		if (in.serves(m) || (m == nil && in.up)) && rank(in) > 0 && (keep == nil || rank(in) > rank(keep)) {
			keep = in
		}
	}
	if _, err := s.letGo(ctx, insts, keep); err != nil {
		return err
	}
	label := "the model"
	if m != nil {
		label = m.Name
	}
	switch {
	case keep != nil && keep.loaded:
	case keep != nil && !keep.up:
		progress("waiting for " + keep.where() + " to load " + label)
		wctx, cancel := context.WithTimeout(ctx, s.cfg.ReadyTimeout.Duration)
		err := s.waitLoaded(wctx, keep.root, label, time.Now(), progress)
		cancel()
		if err != nil {
			return fmt.Errorf("%s did not finish loading %s: %w", keep.where(), label, err)
		}
	case keep != nil:
		if err := s.load(ctx, keep, label, progress); err != nil {
			return err
		}
	case m == nil || m.ID == "":
		return fmt.Errorf("%s is not running any more; load it in the Strata app again", label)
	default:
		if err := s.loadInApp(ctx, m, progress); err != nil {
			return err
		}
	}
	s.choose(m)
	return nil
}

// load asks a server that is up to load its model now, and waits.
func (s *strata) load(ctx context.Context, in *strataInst, label string, progress func(string)) error {
	s.env.Events.Infof("start", s.cfg.Name, "loading %s on %s", label, in.where())
	lctx, cancel := context.WithTimeout(ctx, s.cfg.ReadyTimeout.Duration)
	defer cancel()
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- doJSON(lctx, "POST", in.base()+"/load", in.hdr(), map[string]any{}, nil) }()
	for {
		select {
		case err := <-done:
			if err != nil {
				return fmt.Errorf("load %s: %w", label, err)
			}
			return s.waitLoaded(lctx, in.root, label, start, progress)
		case <-time.After(2 * time.Second):
			progress(fmt.Sprintf("loading %s, %ds", label, int(time.Since(start).Seconds())))
		case <-lctx.Done():
			if errors.Is(lctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
				return fmt.Errorf("%s did not load %s within %s", in.where(), label, s.cfg.ReadyTimeout.Duration)
			}
			return lctx.Err()
		}
	}
}

// strataJob is one of the Strata app's operations (a load) as its state
// lists it.
type strataJob struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	State   string `json:"state"` // running, done, error, cancelled
	Model   string `json:"model"`
	Summary string `json:"summary"`
	Error   string `json:"error"`
}

// loadInApp asks the Strata app to load m as its Load button does, so that
// the app shows it and serves it on its own API, and waits until the app's
// server has it. The app replaces what it had loaded.
func (s *strata) loadInApp(ctx context.Context, m *StrataModel, progress func(string)) error {
	app := s.appURL()
	if app == "" {
		return fmt.Errorf("cannot load %s: %s", m.Name, strataAppClosed)
	}
	lctx, cancel := context.WithTimeout(ctx, s.cfg.ReadyTimeout.Duration)
	defer cancel()
	// What the app's screen sends: the run config keeps the cards and the
	// picture reading chosen there, and the resource profile it loaded with.
	args := map[string]any{"model": m.ID, "values": map[string]any{}}
	if rc, _ := s.readCfg(m.Config); rc.profile != "" {
		args["resourceProfile"] = rc.profile
	}
	s.env.Events.Infof("start", s.cfg.Name, "asking the Strata app to load %s", m.Name)
	var job strataJob
	err := doJSON(lctx, "POST", app+"/api/native/operations", nil, map[string]any{"kind": "load", "args": args}, &job)
	var he *httpError
	if errors.As(err, &he) && he.Code == http.StatusConflict {
		// The app is busy with an operation: one loading this model (Load
		// pressed there) is as good as ours.
		jobs, _ := s.appJobs(lctx, app)
		if i := slices.IndexFunc(jobs, func(j strataJob) bool { return j.Kind == "load" && j.State == "running" && j.Model == m.ID }); i >= 0 {
			job, err = jobs[i], nil
		}
	}
	if err != nil {
		return fmt.Errorf("the Strata app did not load %s: %s", m.Name, appMessage(err))
	}
	start := time.Now()
	err = waitUntil(lctx, time.Second, func() (bool, error) {
		s.Probe(lctx, s.env.Sample())
		insts := s.current()
		if slices.ContainsFunc(insts, func(in *strataInst) bool { return in.loaded && in.serves(m) }) {
			return true, nil
		}
		jobs, err := s.appJobs(lctx, app)
		if err != nil {
			if s.appURL() == "" {
				return false, fmt.Errorf("the Strata app was closed while it loaded %s", m.Name)
			}
			return false, nil // too busy loading to answer
		}
		i := slices.IndexFunc(jobs, func(j strataJob) bool { return j.ID == job.ID })
		switch {
		case i < 0:
		case jobs[i].State == "error":
			return false, fmt.Errorf("the Strata app could not load %s: %s", m.Name, firstOf(jobs[i].Error, jobs[i].Summary))
		case jobs[i].State == "cancelled":
			return false, fmt.Errorf("loading %s was cancelled in the Strata app", m.Name)
		case jobs[i].State == "done" && slices.ContainsFunc(insts, func(in *strataInst) bool { return in.loaded && in.isApp() }):
			return true, nil // ready by the app, under a name baton does not know
		}
		progress(fmt.Sprintf("the Strata app is loading %s, %ds", m.Name, int(time.Since(start).Seconds())))
		return false, nil
	})
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return fmt.Errorf("the Strata app did not load %s within %s", m.Name, s.cfg.ReadyTimeout.Duration)
	}
	return err
}

// appJobs lists the Strata app's operations.
func (s *strata) appJobs(ctx context.Context, app string) ([]strataJob, error) {
	hctx, cancel := probeCtx(ctx)
	defer cancel()
	var st struct {
		Jobs []strataJob `json:"jobs"`
	}
	err := doJSON(hctx, "GET", app+"/api/native", nil, nil, &st)
	return st.Jobs, err
}

// appMessage is what the Strata app said went wrong: its API answers
// {"error": "..."}.
func appMessage(err error) string {
	var he *httpError
	if errors.As(err, &he) {
		var v struct {
			Error string `json:"error"`
		}
		if json.Unmarshal([]byte(he.Body), &v) == nil && v.Error != "" {
			return v.Error
		}
	}
	return err.Error()
}

// waitLoaded waits until the server root reports its model loaded.
func (s *strata) waitLoaded(ctx context.Context, root win.Proc, label string, start time.Time, progress func(string)) error {
	return waitUntil(ctx, time.Second, func() (bool, error) {
		s.Probe(ctx, s.env.Sample())
		for _, in := range s.current() {
			if in.root.PID == root.PID && (root.Start == 0 || in.root.Start == root.Start) && in.loaded {
				return true, nil
			}
		}
		if root.Start != 0 && !win.Alive(root.PID, root.Start) {
			return false, errors.New("its server exited")
		}
		progress(fmt.Sprintf("loading %s, %ds", label, int(time.Since(start).Seconds())))
		return false, nil
	})
}
