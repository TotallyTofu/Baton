package config

import (
	"os"
	"strings"
	"testing"
)

// The example shipped in the repo must always load.
func TestExampleConfigLoads(t *testing.T) {
	c, err := Load("../../baton.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Engines) != 4 {
		t.Fatalf("engines = %d, want 4", len(c.Engines))
	}
	var comfy, strata Engine
	for _, e := range c.Engines {
		switch e.Kind {
		case "comfyui":
			comfy = e
		case "strata":
			strata = e
		}
	}
	if strata.Release != "unload" || strata.GameRelease != "unload" || strata.Dir == "" {
		t.Fatalf("strata: release %q game_release %q dir %q", strata.Release, strata.GameRelease, strata.Dir)
	}
	// The Strata app starts Strata's servers; baton asks it to load.
	bad := *c
	bad.Engines = []Engine{{Name: "s", Kind: "strata", URL: "http://x", GPUs: []int{0}, Start: []string{"x.bat"}}}
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "leave start out") {
		t.Fatalf("a strata start command: %v", err)
	}
	appdata := os.Getenv("APPDATA")
	if appdata == "" || strings.Contains(comfy.DesktopProcsDir, "%") || !strings.HasPrefix(comfy.DesktopProcsDir, appdata) {
		t.Fatalf("%%APPDATA%% not expanded: %q", comfy.DesktopProcsDir)
	}
	if c.Remote.Tailscale {
		t.Fatal("the example must not open baton to the tailnet by default")
	}
}
