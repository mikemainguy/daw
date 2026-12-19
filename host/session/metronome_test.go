package session

import (
	"testing"

	"daw/project"
)

// TestMetronome (iss-0d1wgr6): a new project has a 1-bar count-in and the
// click off; setMetronome reaches the engine with the default level filled
// in, is undoable, and is sent again when an edit is rebuilt.
func TestMetronome(t *testing.T) {
	s, f, _ := newSession(t)
	if f.Metronome != (project.Metronome{Level: project.DefaultClickLevel, CountInBars: 1}) {
		t.Fatalf("new project sent %+v", f.Metronome)
	}
	apply(t, s, Command{Type: "setMetronome", Metronome: &project.Metronome{On: true, RecordOnly: true, CountInBars: 2}})
	if f.Metronome != (project.Metronome{On: true, Level: project.DefaultClickLevel, RecordOnly: true, CountInBars: 2}) || s.info.UndoLabel != "Set Metronome" {
		t.Fatalf("engine %+v, undo %q", f.Metronome, s.info.UndoLabel)
	}
	apply(t, s, Command{Type: "setMetronome", Metronome: &project.Metronome{On: true, Level: 0.3, CountInBars: 1}})
	if f.Metronome.Level != 0.3 {
		t.Fatalf("level %v", f.Metronome.Level)
	}
	apply(t, s, Command{Type: "undo"})
	if !f.Metronome.RecordOnly || f.Metronome.CountInBars != 2 {
		t.Fatalf("undo sent %+v", f.Metronome)
	}
	for _, bad := range []project.Metronome{{Level: 1.5}, {Level: 0.1}, {CountInBars: 3}} {
		if _, err := s.Apply(Command{Type: "setMetronome", Metronome: &bad}); err == nil {
			t.Fatalf("took %+v", bad)
		}
	}
	// Rebuilt from the model (as on open): the engine gets the setting again.
	f.Metronome = project.Metronome{}
	must(t, s.buildEdit(s.model, s.info.Path))
	if !f.Metronome.On || f.Metronome.CountInBars != 2 {
		t.Fatalf("not resent on rebuild: %+v", f.Metronome)
	}
}
