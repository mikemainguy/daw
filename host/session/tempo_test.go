package session

import (
	"math"
	"testing"

	"daw/engine"
)

// TestDetectTempo (iss-4xcbrp1): detection reads the clip's own stretch of its
// file, passes the hint and bar length, and answers on the timeline; it is not
// an edit.
func TestDetectTempo(t *testing.T) {
	s, f, _ := newSession(t)
	tr := apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "song.wav", 20000)}).TrackID
	clip := s.model.Tracks[0].Clips[0].ID
	apply(t, s, Command{Type: "setClip", ClipID: clip, TrackID: tr, Start: ptr(3.0), Offset: ptr(1.0), Length: ptr(15.0)})
	undo := s.info.UndoLabel

	if _, err := s.Apply(Command{Type: "detectTempo", ClipID: clip}); err == nil {
		t.Fatal("an engine error was not reported")
	}
	f.TempoResult = &engine.Tempo{BPM: 97.0149, FirstBeat: 1.2, Downbeat: 1.8, Confidence: 9, Alternatives: []float64{129.3456}}
	r, err := s.Apply(Command{Type: "detectTempo", ClipID: clip, BPM: ptr(97.0)})
	must(t, err)
	got := r.Tempo
	if got == nil || got.BPM != 97.01 || got.Alternatives[0] != 129.35 || math.Abs(got.Downbeat-3.8) > 1e-9 || got.ClipID != clip {
		t.Fatalf("result %+v", got)
	}
	if c := f.TempoCall; c[1] != 1.0 || c[2] != 15.0 || c[3] != 4 || c[4] != 97.0 {
		t.Fatalf("engine called with %v", c)
	}
	if s.info.UndoLabel != undo {
		t.Fatal("detecting was an edit")
	}
	if _, err := s.Apply(Command{Type: "detectTempo", ClipID: 999}); err == nil {
		t.Fatal("no such clip")
	}
}

// TestSetTempoFromAudio: the tempo is set and every clip moves by the least
// amount that puts the downbeat on a bar line, earlier only if nothing would
// start before 0; one undo step.
func TestSetTempoFromAudio(t *testing.T) {
	s, f, c := newSession(t)
	apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "a.wav", 9000)})
	t2 := apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "b.wav", 4000)}).TrackID
	_ = t2
	starts := func() (out []float64) {
		for _, tk := range s.model.Tracks {
			for _, cl := range tk.Clips {
				out = append(out, math.Round(cl.Start*1000)/1000)
			}
		}
		return out
	}
	// 120 BPM, 4/4: a bar is 2 s. Clips at 0 and 0: a downbeat at 0.3 can only
	// move later (to 2.0), by 1.7.
	apply(t, s, Command{Type: "setTempoFromAudio", BPM: ptr(120.0), Downbeat: ptr(0.3)})
	if got := starts(); got[0] != 1.7 || got[1] != 1.7 || s.model.TempoBPM != 120 || s.info.UndoLabel != "Set Tempo From Audio" {
		t.Fatalf("starts %v tempo %v undo %q", got, s.model.TempoBPM, s.info.UndoLabel)
	}
	checkAll(t, s, f, c)
	// Now everything starts at 1.7: a downbeat at 2.1 (0.1 past bar 2) moves
	// earlier by 0.1.
	apply(t, s, Command{Type: "setTempoFromAudio", BPM: ptr(120.0), Downbeat: ptr(2.1)})
	if got := starts(); got[0] != 1.6 {
		t.Fatalf("starts %v, want moved 0.1 earlier", got)
	}
	// Already on a bar line: only the tempo changes. Without a downbeat too.
	apply(t, s, Command{Type: "setTempoFromAudio", BPM: ptr(90.0), Downbeat: ptr(2 * 4 * 60 / 90.0)}) // bar 3 at 90 BPM
	apply(t, s, Command{Type: "setTempoFromAudio", BPM: ptr(93.5)})
	if got := starts(); got[0] != 1.6 || s.model.TempoBPM != 93.5 {
		t.Fatalf("starts %v tempo %v", got, s.model.TempoBPM)
	}
	apply(t, s, Command{Type: "undo"})
	apply(t, s, Command{Type: "undo"})
	apply(t, s, Command{Type: "undo"})
	if got := starts(); got[0] != 1.7 {
		t.Fatalf("undo: starts %v", got)
	}
	if _, err := s.Apply(Command{Type: "setTempoFromAudio", BPM: ptr(500.0)}); err == nil {
		t.Fatal("took 500 BPM")
	}
}
