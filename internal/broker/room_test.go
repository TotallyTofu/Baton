package broker

import (
	"context"
	"errors"
	"testing"
)

// An engine that loads by itself (Strata reloading for a request sent
// straight to it) asks first: the holder makes room, and nothing is started.
func TestMakeRoomFreesCardsWithoutStarting(t *testing.T) {
	r := newRig(t)
	r.tabby.set(func(f *fake) { f.up, f.load, f.vram = true, true, 12000 })
	r.b.tick(r.ctx, false)
	if err := r.b.MakeRoom(r.ctx, "unsloth", 0); err != nil {
		t.Fatal(err)
	}
	if got, want := r.log.String(), "release tabby stop"; got != want {
		t.Fatalf("actions = %q, want %q", got, want)
	}
	if h := r.b.View(0).Holder; h != "unsloth" {
		t.Fatalf("holder = %q, want unsloth", h)
	}
}

// Baton's own load runs the engine's hook too: the room is made already, and
// waiting for the switch under way would wait for itself.
func TestMakeRoomWhileBatonStartsIt(t *testing.T) {
	r := newRig(t)
	r.tabby.set(func(f *fake) { f.up, f.load, f.vram = true, true, 12000 })
	r.b.tick(r.ctx, false)
	r.b.mu.Lock()
	r.b.acquiring = "unsloth"
	r.b.mu.Unlock()
	if err := r.b.MakeRoom(r.ctx, "unsloth", 0); err != nil {
		t.Fatal(err)
	}
	if got := r.log.String(); got != "" {
		t.Fatalf("actions = %q, want none", got)
	}
}

// During a game or hold the engine may not load: the hook says so (and
// Strata answers its request 503).
func TestMakeRoomRefusedDuringHold(t *testing.T) {
	r := newRig(t)
	r.setHold(true)
	r.settle(t)
	var h *HeldError
	if err := r.b.MakeRoom(r.ctx, "unsloth", 0); !errors.As(err, &h) {
		t.Fatalf("err = %v, want a HeldError", err)
	}
}

// multi is an engine with two servers of its own on the cards.
type multi struct {
	*fake
	crowded bool
	kept    []int
}

func (m *multi) Crowded() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.crowded
}

func (m *multi) KeepOne(_ context.Context, pid int) error {
	m.mu.Lock()
	m.crowded, m.kept = false, append(m.kept, pid)
	m.mu.Unlock()
	m.log.add("keep one " + m.cfg.Name)
	return nil
}

// Two of one engine's servers on the cards: the newest keeps them, and is
// marked to be loaded again once the other has let go.
func TestCrowdedEngineKeepsNewestServer(t *testing.T) {
	r := newRig(t)
	m := &multi{fake: r.unsloth}
	r.b.engines[1], r.b.byName["unsloth"] = m, m
	m.set(func(f *fake) { f.up, f.load, f.vram = true, true, 9000 })
	m.mu.Lock()
	m.crowded = true
	m.mu.Unlock()
	r.settle(t)
	r.settle(t)
	if got, want := r.log.String(), "keep one unsloth"; got != want {
		t.Fatalf("actions = %q, want %q", got, want)
	}
	if len(m.kept) != 1 || m.kept[0] != 0 {
		t.Fatalf("kept %v, want the newest (0)", m.kept)
	}
	if r.b.View(0).Holder != "unsloth" {
		t.Fatal("unsloth should hold the GPUs")
	}
}
