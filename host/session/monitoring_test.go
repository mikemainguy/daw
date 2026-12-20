package session

import (
	"slices"
	"testing"

	"daw/project"
)

// TestLowLatencyMonitoring (iss-frach61): low-latency monitoring is on in a new
// project at 10 ms; setMonitoring reaches the engine and is undoable; what the
// engine reports (each effect's delay, what it skipped) reaches clients.
func TestLowLatencyMonitoring(t *testing.T) {
	s, f, _ := newSession(t)
	if f.LowLatency != [2]float64{1, 10} {
		t.Fatalf("new project sent %v", f.LowLatency)
	}
	apply(t, s, Command{Type: "setMonitoring", Monitoring: &project.Monitoring{KeepSlowEffects: true}})
	if f.LowLatency != [2]float64{0, 10} || s.info.UndoLabel != "Set Monitoring" {
		t.Fatalf("engine %v, undo %q", f.LowLatency, s.info.UndoLabel)
	}
	apply(t, s, Command{Type: "undo"})
	if f.LowLatency[0] != 1 {
		t.Fatalf("undo sent %v", f.LowLatency)
	}
	if _, err := s.Apply(Command{Type: "setMonitoring", Monitoring: &project.Monitoring{LimitMs: -1}}); err == nil {
		t.Fatal("took a negative limit")
	}

	var infos []Info
	s.listener = func(msg any) {
		if p, ok := msg.(*Patch); ok && p.Info != nil {
			infos = append(infos, *p.Info)
		}
	}
	f.Latency = map[int64]float64{7: 0.0884, 8: 0}
	f.Skipped, f.LowLatencyActive = []int64{7}, true
	must(t, s.pollEffectLatency())
	must(t, s.pollEffectLatency()) // unchanged: nothing sent
	if len(infos) != 1 || infos[0].EffectLatencyMs[7] != 88.4 || len(infos[0].EffectLatencyMs) != 1 ||
		!slices.Equal(infos[0].SkippedEffects, []int64{7}) || !infos[0].LowLatency {
		t.Fatalf("infos %+v", infos)
	}
	f.Skipped, f.LowLatencyActive = nil, false
	must(t, s.pollEffectLatency())
	if len(infos) != 2 || infos[1].SkippedEffects != nil || infos[1].LowLatency {
		t.Fatalf("after monitoring stopped: %+v", infos[len(infos)-1])
	}
}
