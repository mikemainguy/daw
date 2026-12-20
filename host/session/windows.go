package session

// A plugin's own window (iss-62bmy23) changes its parameters behind the
// model's back. While windows are open the session polls their values and
// records what changed as edits, so the browser's knobs follow, saves include
// it, and undo works: one undo step per burst of changes.

import (
	"context"
	"fmt"
	"log"
	"maps"
	"math"
	"slices"
	"time"

	"daw/engine"
	"daw/project"
)

// windowQuiet ends a burst: a change after this long is a new undo step.
const windowQuiet = time.Second

type windowGesture struct {
	seq  int
	last time.Time
}

// WatchEffectWindows polls open plugin windows until ctx ends.
func (s *Session) WatchEffectWindows(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.pollEffectWindows(time.Now()); err != nil {
				log.Printf("plugin windows: %v", err)
			}
			if err := s.pollEffectLatency(); err != nil {
				log.Printf("effect latency: %v", err)
			}
		}
	}
}

func (s *Session) pollEffectWindows(now time.Time) error {
	s.mu.Lock()
	version := s.version
	s.mu.Unlock()
	vals, err := s.eng.EffectWindowValues() // hops to the engine's thread: not under s.mu
	if err != nil || len(vals) == 0 {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.version != version {
		return nil // an edit (an undo, a knob) landed meanwhile: these may be stale
	}
	if s.windowGestures == nil {
		s.windowGestures = map[int64]*windowGesture{}
	}
	for id, v := range vals {
		e, typ := s.findEffect(id)
		if e == nil || typ == nil {
			continue
		}
		changed := map[string]float64{}
		for _, p := range typ.Params {
			if nv, ok := v[p.ID]; ok && !math.IsNaN(nv) {
				if ov, ok := e.Params[p.ID]; !ok || math.Abs(ov-nv) > 1e-5 {
					changed[p.ID] = max(0, min(1, nv))
				}
			}
		}
		if len(changed) == 0 {
			continue
		}
		g := s.windowGestures[id]
		if g == nil {
			g = &windowGesture{}
			s.windowGestures[id] = g
		}
		if now.Sub(g.last) > windowQuiet {
			g.seq++
		}
		g.last = now
		err := s.edit("Edit "+typ.Name, fmt.Sprintf("window-%d-%d", id, g.seq), func(p *project.Project) error {
			for i := range p.Tracks {
				for j := range p.Tracks[i].Effects {
					if fx := &p.Tracks[i].Effects[j]; fx.ID == id {
						if fx.Params == nil {
							fx.Params = map[string]float64{}
						}
						for k, nv := range changed {
							fx.Params[k] = nv
						}
					}
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// pollEffectLatency follows what each effect delays its track by (known once
// its plugin is prepared) and what low-latency monitoring has switched off.
func (s *Session) pollEffectLatency() error {
	l, err := s.eng.EffectLatency() // hops to the engine's thread: not under s.mu
	if err != nil {
		return err
	}
	ms := map[int64]float64{}
	for id, sec := range l.Seconds {
		if v := math.Round(sec*10000) / 10; v > 0 {
			ms[id] = v
		}
	}
	if len(ms) == 0 {
		ms = nil
	}
	skipped := slices.Sorted(slices.Values(l.Skipped))
	if len(skipped) == 0 {
		skipped = nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if maps.Equal(ms, s.info.EffectLatencyMs) && slices.Equal(skipped, s.info.SkippedEffects) && l.Active == s.info.LowLatency {
		return nil
	}
	s.info.EffectLatencyMs, s.info.SkippedEffects, s.info.LowLatency = ms, skipped, l.Active
	if s.model != nil {
		s.publishInfo()
	}
	return nil
}

// findEffect finds an effect in the model and its catalogue type. s.mu held.
func (s *Session) findEffect(id int64) (*project.Effect, *engine.EffectType) {
	for i := range s.model.Tracks {
		if j := slices.IndexFunc(s.model.Tracks[i].Effects, func(e project.Effect) bool { return e.ID == id }); j >= 0 {
			e := &s.model.Tracks[i].Effects[j]
			return e, s.effectType(e.Type)
		}
	}
	return nil, nil
}
