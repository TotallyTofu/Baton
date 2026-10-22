package engine

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"baton/internal/telemetry"
	"baton/internal/win"
)

func TestSlotsOf(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/slots" {
			http.NotFound(w, r)
			return
		}
		// Studio starts llama-server with a key; without it /slots refuses.
		if r.Header.Get("Authorization") != "Bearer s3cret" {
			http.Error(w, `{"error":{"message":"Invalid API Key"}}`, http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `[{"id":0,"is_processing":true,"n_ctx":32768,"n_prompt_tokens":4217,"n_prompt_tokens_cache":4000},
			{"id":1,"state":"idle","n_ctx":32768}]`)
	}))
	defer srv.Close()
	_, p, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(p)
	keyFile := filepath.Join(t.TempDir(), "llama_api_key_0123")
	if err := os.WriteFile(keyFile, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	snap := &telemetry.Snapshot{Listeners: map[int]int{8888: 10, port: 11}}
	servers := []modelServer{{proc: win.Proc{PID: 11, Name: "llama-server.exe"}, model: "m", keyFile: keyFile}}
	got := slotsOf(context.Background(), snap, servers)
	if len(got) != 2 {
		t.Fatalf("slots = %+v", got)
	}
	if s := got[0]; s.Window != 32768 || s.Used != 4217 || s.Cached != 4000 || !s.Busy {
		t.Fatalf("slot 0: %+v", s)
	}
	if got[1].Busy || got[1].Used != 0 {
		t.Fatalf("slot 1: %+v", got[1])
	}
	// The key given on the command line works the same.
	servers[0].keyFile, servers[0].key = "", "s3cret"
	if got := slotsOf(context.Background(), snap, servers); len(got) != 2 {
		t.Fatalf("key on the command line: %+v", got)
	}
	// A wrong key is no slot data, not an error.
	servers[0].key = "stale"
	if got := slotsOf(context.Background(), snap, servers); got != nil {
		t.Fatalf("wrong key: %+v", got)
	}
	// No model server: no slot data.
	if got := slotsOf(context.Background(), snap, nil); got != nil {
		t.Fatalf("without llama-server: %+v", got)
	}
}
