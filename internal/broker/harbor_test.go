package broker

import (
	"errors"
	"maps"
	"testing"
	"time"

	"baton/internal/detect"
	"baton/internal/harbor"
	"baton/internal/telemetry"
)

func TestHistoryCountsHandoffsAndVoyages(t *testing.T) {
	r := newRig(t)
	rec := harbor.Open("")
	r.b.SetRecorder(rec)
	r.tabby.set(func(f *fake) { f.up, f.load, f.vram = true, true, 12000 })
	r.b.tick(r.ctx, false)

	if err := r.b.Activate(r.ctx, "unsloth", "", "test"); err != nil {
		t.Fatal(err)
	}
	c := rec.Counters()
	if c.Handoffs != 1 || c.HandedMiB != 24000 || c.Switches != 1 {
		t.Fatalf("after a switch: %+v", c)
	}
	v := rec.Voyages(5)
	if len(v) != 1 || v[0].Name != "switch to unsloth" || v[0].Result != "ok" || v[0].FreedMiB != 24000 || v[0].No == 0 {
		t.Fatalf("voyages: %+v", v)
	}

	// A release you asked for frees memory but avoids no collision.
	if err := r.b.ReleaseEngine(r.ctx, "unsloth"); err != nil {
		t.Fatal(err)
	}
	c = rec.Counters()
	if c.Handoffs != 1 || c.HandedMiB != 24000+18000 {
		t.Fatalf("after a manual release: %+v", c)
	}
	if v := rec.Voyages(1); v[0].No <= 1 || v[0].Name != "release unsloth" {
		t.Fatalf("ticket numbers should rise: %+v", v)
	}

	// A switch while the cards are reserved is refused and counted.
	r.b.SetHold("test", 0)
	r.settle(t)
	var h *HeldError
	if err := r.b.Activate(r.ctx, "tabby", "", "test"); !errors.As(err, &h) {
		t.Fatalf("activate during hold = %v", err)
	}
	if c := rec.Counters(); c.Refused != 1 || c.Yields != 1 {
		t.Fatalf("after a refused switch: %+v", c)
	}
}

func TestHistoryTimelineAndBoard(t *testing.T) {
	r := newRig(t)
	rec := harbor.Open("")
	r.b.SetRecorder(rec)
	r.tabby.set(func(f *fake) { f.up, f.load, f.vram = true, true, 12000 })
	r.b.tick(r.ctx, false)
	r.b.mu.Lock()
	r.b.holder = "tabby"
	r.b.mu.Unlock()

	hv := r.b.Harbor(time.Hour)
	if len(hv.Timeline) != 1 || hv.Timeline[0].Owner != "tabby" || hv.Timeline[0].Label != "tabby" || len(hv.Timeline[0].GPUs) != 2 {
		t.Fatalf("timeline: %+v", hv.Timeline)
	}
	var docked *Departure
	for i := range hv.Board {
		if hv.Board[i].Vessel == "tabby" {
			docked = &hv.Board[i]
		}
	}
	if docked == nil || docked.Status != "docked" || docked.HoldMiB != 24000 || docked.Since.IsZero() {
		t.Fatalf("board: %+v", hv.Board)
	}
	if len(hv.Tide) == 0 {
		t.Fatal("the tide should have a reading of the machine's memory")
	}

	// Engine requests: the pool rows and where their figures come from.
	rv := r.b.Requests(24 * time.Hour)
	if len(rv.Pools) != 2 || rv.Sources["tabby"] == "" {
		t.Fatalf("requests view: pools %+v sources %v", rv.Pools, rv.Sources)
	}
}

// A venv's python.exe and the interpreter it starts are one guest on the
// board, holding what the interpreter allocated.
func TestBoardGuestOneRow(t *testing.T) {
	r := newRig(t)
	r.b.mu.Lock()
	r.b.hits = []detect.Hit{
		{Kind: "guest", Rule: "qwen3-tts", PID: 10, Exe: "python.exe"},
		{Kind: "guest", Rule: "qwen3-tts", PID: 11, Exe: "python.exe"},
	}
	r.b.snap = &telemetry.Snapshot{ByPID: map[int]map[int]telemetry.Use{11: {0: {Dedicated: 6 << 30}}}}
	r.b.mu.Unlock()
	var rows []Departure
	for _, d := range r.b.Harbor(time.Hour).Board {
		if d.Kind == "guest" {
			rows = append(rows, d)
		}
	}
	if len(rows) != 1 || rows[0].Vessel != "qwen3-tts" || rows[0].HoldMiB != 6144 || len(rows[0].GPUs) != 1 || rows[0].GPUs[0] != 0 {
		t.Fatalf("guest rows: %+v", rows)
	}
}

func TestGameTitle(t *testing.T) {
	cases := []struct {
		h    detect.Hit
		want string
	}{
		{detect.Hit{Exe: "SB-Win64-Shipping.exe", Path: `D:\Games\Stellar Blade\SB\Binaries\SB-Win64-Shipping.exe`, Match: `D:\Games`}, "Stellar Blade"},
		{detect.Hit{Exe: "eldenring.exe", Path: `C:\Program Files (x86)\Steam\steamapps\common\ELDEN RING\Game\eldenring.exe`}, "ELDEN RING"},
		{detect.Hit{Exe: "ping.exe", Path: `C:\Windows\System32\PING.EXE`, Match: `C:\Windows\System32\PING.EXE`}, "ping"},
	}
	for _, c := range cases {
		if got := GameTitle(c.h); got != c.want {
			t.Errorf("GameTitle(%s) = %q, want %q", c.h.Path, got, c.want)
		}
	}
}

func TestParseRange(t *testing.T) {
	for in, want := range map[string]time.Duration{"": time.Hour, "6h": 6 * time.Hour, "7d": 7 * 24 * time.Hour, "90d": 7 * 24 * time.Hour, "junk": time.Hour} {
		if got := ParseRange(in, time.Hour, 7*24*time.Hour); got != want {
			t.Errorf("ParseRange(%q) = %v, want %v", in, got, want)
		}
	}
	if rangeName(7*24*time.Hour) != "7d" || rangeName(24*time.Hour) != "24h" || rangeName(time.Hour) != "1h" {
		t.Error("rangeName")
	}
}

// A card's stack stops at what the driver reports in use: Windows' counters
// read committed reservations, which can add up past it (Berth #103, #149).
func TestCardStackBoundedByDriver(t *testing.T) {
	card := func(usedMiB int, hs ...telemetry.Holder) telemetry.GPU {
		g := telemetry.GPU{Holders: hs}
		g.MemTotal, g.MemUsed = 16303<<20, uint64(usedMiB)<<20
		return g
	}
	h := func(pid int, name string, mib int) telemetry.Holder {
		return telemetry.Holder{PID: pid, Name: name, MiB: mib}
	}
	tag := map[int]string{1: "tabby", 2: "comfyui"}
	cases := []struct {
		name string
		g    telemetry.GPU
		want map[string]int
	}{
		{"under: the rest is the driver's",
			card(12000, h(1, "python.exe", 9000), h(10, "dwm.exe", 800), h(11, "chrome.exe", 200)),
			map[string]int{"tabby": 9000, "system": 800, "apps": 200, "driver": 2000}},
		{"this PC's 5070 Ti, 2026-10-27: Windows' share gives way",
			card(14438, h(1, "python.exe", 12726), h(10, "dwm.exe", 1215), h(12, "explorer.exe", 188), h(13, "csrss.exe", 93),
				h(11, "steamwebhelper.exe", 188), h(14, "msedgewebview2.exe", 84)),
			map[string]int{"tabby": 12726, "system": 1440, "apps": 272}},
		{"dwm.exe reading its reservation (Berth #149)",
			card(15500, h(1, "python.exe", 12000), h(10, "dwm.exe", 13000)),
			map[string]int{"tabby": 12000, "system": 3500}},
		{"over past Windows and the apps: the rest in proportion",
			card(15000, h(1, "python.exe", 12000), h(2, "python.exe", 6000), h(10, "dwm.exe", 100)),
			map[string]int{"tabby": 10000, "comfyui": 5000}},
		{"no driver reading: nothing to bound by",
			card(0, h(1, "python.exe", 9000), h(11, "chrome.exe", 200)),
			map[string]int{"tabby": 9000, "apps": 200}},
	}
	for _, c := range cases {
		got := cardStack(c.g, tag)
		if !maps.Equal(got, c.want) {
			t.Errorf("%s: stack = %v, want %v", c.name, got, c.want)
		}
		sum := 0
		for _, v := range got {
			sum += v
		}
		if used := int(c.g.MemUsed >> 20); used > 0 && sum != used {
			t.Errorf("%s: stack adds up to %d MiB, the driver reports %d", c.name, sum, used)
		}
	}
}
