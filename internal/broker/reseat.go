package broker

import (
	"context"
	"strings"
	"time"

	"baton/internal/engine"
)

// Baton sees a load outside baton only once it has begun, so claimLocked
// makes room for it after the fact. Unsloth Studio fits a load to the memory
// free at the moment it starts it: a model picked in Studio (or loaded by its
// model auto-switch) while TabbyAPI holds the cards gets what TabbyAPI left,
// split across both cards with its vision projector on the CPU, and keeps that
// layout after TabbyAPI is gone. Strata sizes its expert cache to the VRAM
// free when its engine starts, the same way. Once such a load is done and
// idle, baton unloads it and loads it again, so it is fitted to the cards as
// they are now.

type reseatMark struct {
	freed time.Time // when the engines it displaced had let go of the cards
	from  string    // who they were
	calm  int       // ticks in a row it has been loaded and idle
}

// reseatLocked reloads a load claimLocked made room for, if it was fitted
// before the room was made. It runs with b.mu held and only when no op is
// running or queued.
func (b *Broker) reseatLocked() {
	if b.mode != Normal || !b.guestSince.IsZero() {
		return
	}
	for name, m := range b.reseat {
		e, s := b.byName[name], b.st[name]
		switch {
		case e == nil || b.holder != name || !occupies(s):
			delete(b.reseat, name) // it failed, or something else has the cards now
			continue
		case s.Loading || b.sharedLocked(e, s):
			m.calm = 0
			continue
		case s.Placed.IsZero() || !s.Placed.Before(m.freed):
			delete(b.reseat, name) // fitted once the cards were free
			continue
		}
		if busy, _ := b.busyLocked(e, s); busy {
			m.calm = 0
			continue
		}
		// Idle across two polls, not between two requests of one task.
		if m.calm++; m.calm < 2 {
			continue
		}
		delete(b.reseat, name)
		b.ev.Infof("reload", name, "%s fitted %s to the GPUs while %s still held them; loading it again to use the room they left", name, s.Model, m.from)
		eng, model, mark := e, s.Model, *m
		go b.submit("reload:"+name, "reload "+model+" on the freed GPUs", false, func(ctx context.Context) error {
			return b.reload(ctx, eng, model, mark)
		})
		return
	}
}

// sharedLocked reports whether another engine occupies e's cards: that is
// claimLocked's to settle first.
func (b *Broker) sharedLocked(e engine.Engine, s engine.Status) bool {
	cards := b.cardsOf(e, s)
	for _, o := range b.engines {
		if st := b.st[o.Config().Name]; o != e && occupies(st) && overlap(b.cardsOf(o, st), cards) {
			return true
		}
	}
	return false
}

// reload unloads model and loads it again with the settings it has, keeping
// the cards. If it got busy or changed meanwhile, it waits or does nothing.
func (b *Broker) reload(ctx context.Context, e engine.Engine, model string, mark reseatMark) error {
	name := e.Config().Name
	s := b.fresh(ctx, e)
	b.mu.Lock()
	holder := b.holder
	b.mu.Unlock()
	if holder != name || !s.Loaded || s.Loading || !strings.EqualFold(s.Model, model) {
		return nil
	}
	if busy, _ := b.busy(e, s); busy {
		mark.calm = 0
		b.mu.Lock()
		b.reseat[name] = &mark
		b.mu.Unlock()
		return nil
	}
	start := time.Now()
	b.stage("unloading %s", model)
	if err := e.Release(ctx, "unload", s); err != nil {
		b.ev.Errorf("reload", name, "unloading %s failed: %v", model, err)
		return err
	}
	if err := b.waitFreed(ctx, e, e.Config().GPUs, s.Procs()); err != nil {
		return err
	}
	b.stage("loading %s", model)
	if err := b.acquire(ctx, e, model); err != nil {
		b.ev.Errorf("reload", name, "loading %s again failed: %v", model, err)
		return err
	}
	b.ev.Infof("reload", name, "%s has %s loaded again on the freed GPUs (%.1fs)", name, model, time.Since(start).Seconds())
	return nil
}
