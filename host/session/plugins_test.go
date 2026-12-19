package session

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"daw/engine"
	"daw/internal/fakeengine"
	"daw/project"
)

// TestPluginEffects (iss-hm0wkg6): scanned plugins join the catalogue; a new one
// starts with all its defaults in the model; saving captures its state; a
// project whose plugin is missing still opens, keeps the effect, and plays it
// once the plugin is scanned.
func TestPluginEffects(t *testing.T) {
	s, f, c := newSession(t)
	lp := fakeengine.Plugin("AudioUnit-Lowpass", "AULowpass", "Cutoff", "Resonance")
	typ := engine.PluginPrefix + lp.Identifier
	v := s.info.EffectsVersion
	must(t, s.SetPlugins([]engine.ScannedPlugin{lp}))
	if s.info.EffectsVersion == v || s.effectType(typ) == nil || s.effectType(typ).Kind != "plugin" {
		t.Fatalf("catalogue: %+v", s.EffectTypes())
	}

	tr := apply(t, s, Command{Type: "addTrack"}).TrackID
	apply(t, s, Command{Type: "setTrackEffects", TrackID: tr, Effects: []project.Effect{
		{Type: typ, Params: map[string]float64{"0": 0.1}}, {Type: "reverb"}}})
	got, _ := s.model.Track(tr)
	if p := got.Effects[0].Params; p["0"] != 0.1 || p["1"] != 0.5 || len(p) != 2 {
		t.Fatalf("new plugin params %v: want the set one plus every default", p)
	}
	if _, err := s.Apply(Command{Type: "setTrackEffects", TrackID: tr, Effects: []project.Effect{
		{Type: typ, Params: map[string]float64{"7": 1}}}}); err == nil {
		t.Fatal("an unknown plugin parameter was accepted")
	}
	checkAll(t, s, f, c)

	dest := filepath.Join(t.TempDir(), "Fx"+project.BundleExt)
	apply(t, s, Command{Type: "saveProjectAs", Path: dest})
	saved, err := project.Open(dest)
	must(t, err)
	fxID := got.Effects[0].ID
	if st := saved.Tracks[0].Effects[0].State; st != "state-"+itoa(fxID) {
		t.Fatalf("saved plugin state %q", st)
	}

	// Another machine, or the plugin uninstalled: no plugins scanned.
	s2, f2, _ := newSession(t)
	apply(t, s2, Command{Type: "openProject", Path: dest})
	if len(f2.Tracks[tr].Effects) != 1 || f2.Tracks[tr].Effects[0].Type != "reverb" {
		t.Fatalf("engine chain without the plugin: %+v", f2.Tracks[tr].Effects)
	}
	kept, _ := s2.model.Track(tr)
	var chain []project.Effect
	for _, e := range kept.Effects {
		chain = append(chain, e.Clone())
	}
	chain = append(chain, project.Effect{Type: "delay"})
	apply(t, s2, Command{Type: "setTrackEffects", TrackID: tr, Effects: chain})
	if kept, _ = s2.model.Track(tr); len(kept.Effects) != 3 || kept.Effects[0].State == "" {
		t.Fatalf("the missing plugin's effect must be kept as it was: %+v", kept.Effects)
	}
	must(t, s2.SetPlugins([]engine.ScannedPlugin{lp}))
	if fx := f2.Tracks[tr].Effects; len(fx) != 3 || fx[0].Type != typ || fx[0].State != "state-"+itoa(fxID) {
		t.Fatalf("after the scan the plugin plays, from its state: %+v", fx)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// TestEffectWindow (iss-62bmy23): knobs turned in a plugin's own window reach
// the model as one undo step per burst; undo puts them back without the poll
// undoing the undo; a removed effect's window closes.
func TestEffectWindow(t *testing.T) {
	s, f, c := newSession(t)
	lp := fakeengine.Plugin("AudioUnit-Lowpass", "AULowpass", "Cutoff", "Resonance")
	must(t, s.SetPlugins([]engine.ScannedPlugin{lp}))
	tr := apply(t, s, Command{Type: "addTrack"}).TrackID
	apply(t, s, Command{Type: "setTrackEffects", TrackID: tr, Effects: []project.Effect{{Type: engine.PluginPrefix + lp.Identifier}}})
	got, _ := s.model.Track(tr)
	id := got.Effects[0].ID
	if _, err := s.Apply(Command{Type: "openEffectWindow", EffectID: 999}); err == nil {
		t.Fatal("opened a window for no effect")
	}
	apply(t, s, Command{Type: "openEffectWindow", EffectID: id})

	now := time.Now()
	must(t, s.pollEffectWindows(now)) // nothing turned yet
	if s.info.UndoLabel != "Set Track Effects" {
		t.Fatalf("an untouched window made an edit: %q", s.info.UndoLabel)
	}
	for i, v := range []float64{0.4, 0.3, 0.2} { // one turn of the cutoff knob
		f.SetWindowValue(id, "0", v)
		must(t, s.pollEffectWindows(now.Add(time.Duration(i)*250*time.Millisecond)))
	}
	f.SetWindowValue(id, "1", 0.9) // later, the resonance
	must(t, s.pollEffectWindows(now.Add(3*time.Second)))
	got, _ = s.model.Track(tr)
	if p := got.Effects[0].Params; p["0"] != 0.2 || p["1"] != 0.9 || s.info.UndoLabel != "Edit AULowpass" {
		t.Fatalf("params %v, undo %q", p, s.info.UndoLabel)
	}
	checkAll(t, s, f, c)

	apply(t, s, Command{Type: "undo"}) // the resonance
	must(t, s.pollEffectWindows(now.Add(4*time.Second)))
	got, _ = s.model.Track(tr)
	if p := got.Effects[0].Params; p["0"] != 0.2 || p["1"] != 0.5 {
		t.Fatalf("after one undo: %v", p)
	}
	apply(t, s, Command{Type: "undo"}) // the whole cutoff turn
	got, _ = s.model.Track(tr)
	if p := got.Effects[0].Params; p["0"] != 0.5 {
		t.Fatalf("after two undos: %v", p)
	}

	apply(t, s, Command{Type: "setTrackEffects", TrackID: tr, Effects: []project.Effect{}})
	if len(f.Windows) != 0 {
		t.Fatal("the removed effect's window stayed open")
	}
}

// TestInputGain (dec-n5ev2dd): the device gain is set through the session, any
// time (also mid-take), clamped, and is not an edit.
func TestInputGain(t *testing.T) {
	s, f, _ := newSession(t)
	tr := apply(t, s, Command{Type: "addTrack"}).TrackID
	if _, err := s.Apply(Command{Type: "setInputGain", TrackID: tr, InputGain: ptr(0.5)}); err == nil {
		t.Fatal("a track with no input took a gain")
	}
	mic := project.Input{Kind: project.InputAudio, Device: "Yeti", Channels: 1}
	apply(t, s, Command{Type: "setTrackInput", TrackID: tr, Input: &mic})
	undo := s.info.UndoLabel
	apply(t, s, Command{Type: "setInputGain", TrackID: tr, InputGain: ptr(1.7)})
	if f.InputGains[tr] != 1 || s.info.UndoLabel != undo {
		t.Fatalf("gain %v, undo %q: want clamped to 1 and no edit", f.InputGains[tr], s.info.UndoLabel)
	}
	apply(t, s, Command{Type: "record"})
	apply(t, s, Command{Type: "setInputGain", TrackID: tr, InputGain: ptr(0.3)})
	if f.InputGains[tr] != 0.3 {
		t.Fatal("gain not set during a take")
	}
}
