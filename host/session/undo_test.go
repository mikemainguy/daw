package session

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"daw/project"
)

// The acceptance test of iss-b3wx8ey: a scripted sequence undone all the way to
// the first snapshot, then redone to the last, with engine, model and client
// agreeing at every step.
func TestUndoRedoWholeSequence(t *testing.T) {
	s, f, c := newSession(t)
	src := writeAudio(t, "drums.wav", 4000)
	states := []*project.Project{s.model.Clone()}
	do := func(cmd Command) Result {
		t.Helper()
		r := apply(t, s, cmd)
		checkAll(t, s, f, c)
		states = append(states, s.model.Clone())
		return r
	}

	r := do(Command{Type: "importAudio", Path: src})
	drums, clip := r.TrackID, r.ClipID
	bass := do(Command{Type: "addTrack", Name: ptr("Bass")}).TrackID
	do(Command{Type: "addClip", TrackID: bass, Source: "audio/drums.wav", Start: ptr(4.0), Length: ptr(2.0)})
	do(Command{Type: "setTrack", TrackID: drums, GainDB: ptr(-6.0), Pan: ptr(-0.5), Solo: ptr(true)})
	do(Command{Type: "setClip", ClipID: clip, TrackID: bass, Start: ptr(8.0)}) // across tracks
	do(Command{Type: "moveTrack", TrackID: bass, Index: ptr(0)})
	do(Command{Type: "setTempo", BPM: ptr(96.0), Num: ptr(3)})
	do(Command{Type: "setMaster", GainDB: ptr(-3.0)})
	do(Command{Type: "renameProject", Name: ptr("Groove")})
	do(Command{Type: "removeTrack", TrackID: drums})
	do(Command{Type: "removeClip", ClipID: clip})

	for i := len(states) - 2; i >= 0; i-- {
		apply(t, s, Command{Type: "undo"})
		checkAll(t, s, f, c)
		if !reflect.DeepEqual(s.model, states[i]) {
			t.Fatalf("after undo to step %d:\n got  %+v\n want %+v", i, s.model, states[i])
		}
	}
	if s.info.CanUndo || !s.info.CanRedo || s.info.Dirty {
		t.Fatalf("at the start: %+v", s.info)
	}
	if _, err := s.Apply(Command{Type: "undo"}); err == nil {
		t.Fatal("undo past the start was accepted")
	}
	for i := 1; i < len(states); i++ {
		apply(t, s, Command{Type: "redo"})
		checkAll(t, s, f, c)
		if !reflect.DeepEqual(s.model, states[i]) {
			t.Fatalf("after redo to step %d:\n got  %+v\n want %+v", i, s.model, states[i])
		}
	}
	if _, err := s.Apply(Command{Type: "redo"}); err == nil {
		t.Fatal("redo past the end was accepted")
	}
	if c.resyncs != 0 {
		t.Fatalf("%d resyncs", c.resyncs)
	}
}

func TestUndoLabelsAndRedoCleared(t *testing.T) {
	s, f, c := newSession(t)
	tr := apply(t, s, Command{Type: "addTrack"}).TrackID
	apply(t, s, Command{Type: "setTrack", TrackID: tr, Mute: ptr(true)})
	if s.info.UndoLabel != "Set Track" || s.info.CanRedo {
		t.Fatalf("%+v", s.info)
	}
	apply(t, s, Command{Type: "undo"})
	if s.info.UndoLabel != "Add Track" || s.info.RedoLabel != "Set Track" {
		t.Fatalf("%+v", s.info)
	}
	apply(t, s, Command{Type: "setTempo", BPM: ptr(90.0)}) // a new edit forks history
	if s.info.CanRedo {
		t.Fatalf("redo survived a new edit: %+v", s.info)
	}
	// Rejected and no-op edits leave history alone.
	before := len(s.undo)
	if _, err := s.Apply(Command{Type: "setTrack", TrackID: 999, Mute: ptr(true)}); err == nil {
		t.Fatal("edit of a missing track accepted")
	}
	apply(t, s, Command{Type: "setTempo", BPM: ptr(90.0)})
	if len(s.undo) != before {
		t.Fatalf("undo stack %d, want %d", len(s.undo), before)
	}
	checkAll(t, s, f, c)
}

func TestGesturesCoalesce(t *testing.T) {
	s, f, c := newSession(t)
	tr := apply(t, s, Command{Type: "addTrack"}).TrackID
	for i := range 30 { // one fader drag
		apply(t, s, Command{Type: "setTrack", TrackID: tr, GainDB: ptr(-float64(i)), Gesture: "fader-1"})
	}
	for i := range 10 { // a second drag of the same fader
		apply(t, s, Command{Type: "setTrack", TrackID: tr, GainDB: ptr(float64(i) / 2), Gesture: "fader-2"})
	}
	if len(s.undo) != 3 {
		t.Fatalf("%d undo steps, want 3 (add, drag, drag)", len(s.undo))
	}
	gain := func() float64 { tk, _ := s.model.Track(tr); return tk.GainDB }
	apply(t, s, Command{Type: "undo"})
	if gain() != -29 {
		t.Fatalf("undo of the second drag: gain %v, want -29", gain())
	}
	// After an undo the same gesture id starts a new step instead of rewriting the old one.
	apply(t, s, Command{Type: "setTrack", TrackID: tr, GainDB: ptr(-1.0), Gesture: "fader-1"})
	apply(t, s, Command{Type: "undo"})
	if gain() != -29 {
		t.Fatalf("gain %v, want -29", gain())
	}
	apply(t, s, Command{Type: "undo"})
	if gain() != 0 {
		t.Fatalf("undo of the first drag: gain %v, want 0", gain())
	}
	checkAll(t, s, f, c)
}

func TestUndoTracksDirty(t *testing.T) {
	s, f, c := newSession(t)
	apply(t, s, Command{Type: "setTempo", BPM: ptr(100.0)})
	if !s.info.Dirty {
		t.Fatal("not dirty after an edit")
	}
	apply(t, s, Command{Type: "undo"})
	if s.info.Dirty {
		t.Fatal("dirty after undoing back to the opened state")
	}
	apply(t, s, Command{Type: "redo"})
	dest := filepath.Join(t.TempDir(), "A"+project.BundleExt)
	apply(t, s, Command{Type: "saveProjectAs", Path: dest})
	if s.info.Dirty || !s.info.CanUndo {
		t.Fatalf("after save-as (history kept): %+v", s.info)
	}
	apply(t, s, Command{Type: "undo"})
	if !s.info.Dirty {
		t.Fatal("undo past the save is not dirty")
	}
	apply(t, s, Command{Type: "redo"})
	if s.info.Dirty {
		t.Fatal("redo back to the saved state is dirty")
	}
	checkAll(t, s, f, c)

	apply(t, s, Command{Type: "openProject", Path: dest})
	if s.info.CanUndo || s.info.CanRedo {
		t.Fatalf("history survived open: %+v", s.info)
	}
	checkAll(t, s, f, c)
}

// Save-as copies audio that only undo/redo can still reach, so stepping through
// history after it still finds every file.
func TestSaveAsKeepsHistoryAudio(t *testing.T) {
	s, f, c := newSession(t)
	apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "a.wav", 1000)})
	apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "b.wav", 1000)})
	apply(t, s, Command{Type: "undo"}) // b only on the redo stack
	apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "c.wav", 1000)})
	apply(t, s, Command{Type: "undo"})
	apply(t, s, Command{Type: "undo"}) // c on redo; a on redo
	apply(t, s, Command{Type: "redo"}) // a back
	dest := filepath.Join(t.TempDir(), "H"+project.BundleExt)
	apply(t, s, Command{Type: "saveProjectAs", Path: dest})
	for _, name := range []string{"a.wav", "c.wav"} {
		if _, err := os.Stat(filepath.Join(dest, "audio", name)); err != nil {
			t.Fatalf("%s not copied: %v", name, err)
		}
	}
	apply(t, s, Command{Type: "redo"})
	checkAll(t, s, f, c)
	if len(s.model.Tracks) != 2 || s.model.Tracks[1].Clips[0].Source != "audio/c.wav" {
		t.Fatalf("redo after save-as: %+v", s.model.Tracks)
	}
}

// Random edits mixed with undo and redo, checked against a reference history.
func TestRandomEditsWithUndo(t *testing.T) {
	s, f, c := newSession(t)
	apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "loop.wav", 3000)})
	past := []*project.Project{s.saved, s.model} // reference: index cur is the model
	cur := 1
	rng := rand.New(rand.NewPCG(3, 4))
	passes := 0
	pick := func(ids []int64) int64 {
		if len(ids) == 0 {
			return 0
		}
		return ids[rng.IntN(len(ids))]
	}
	for i := 0; i < 2000; i++ {
		tracks := trackIDs(s.model)
		var clips []int64
		for id := range clipsByID(s.model) {
			clips = append(clips, id)
		}
		slices.Sort(clips)
		var cmd Command
		switch rng.IntN(12) {
		case 0, 1:
			cmd = Command{Type: "undo"}
		case 2:
			cmd = Command{Type: "redo"}
		case 3:
			cmd = Command{Type: "addTrack", Index: ptr(rng.IntN(len(tracks) + 1))}
		case 4:
			cmd = Command{Type: "removeTrack", TrackID: pick(tracks)}
		case 5:
			cmd = Command{Type: "setTrack", TrackID: pick(tracks), GainDB: ptr(float64(rng.IntN(20) - 15)), Mute: ptr(rng.IntN(2) == 0)}
		case 6:
			cmd = Command{Type: "addClip", TrackID: pick(tracks), Source: "audio/loop.wav", Start: ptr(rng.Float64() * 10)}
		case 7:
			cmd = Command{Type: "setClip", ClipID: pick(clips), TrackID: pick(tracks), Start: ptr(rng.Float64() * 10)}
		case 8:
			var in *project.Input
			switch rng.IntN(3) {
			case 0:
				in = &project.Input{Kind: project.InputAudio, Device: "Mic", Channel: rng.IntN(2), Channels: 1 + rng.IntN(2)}
			case 1:
				in = &project.Input{Kind: project.InputMIDI, Device: "Keys", Monitor: project.MonitorOff}
			}
			cmd = Command{Type: "setTrackInput", TrackID: pick(tracks), Input: in}
		case 9:
			cmd = Command{Type: "armTrack", TrackID: pick(tracks), On: rng.IntN(3) > 0}
		case 10:
			cmd = Command{Type: "record"} // a whole pass: record, stop, takes become clips
		case 11:
			// Keep, drop or reorder the track's effects, add one, and change a value.
			id := pick(tracks)
			var fx []project.Effect
			if tr, _ := s.model.Track(id); tr != nil {
				fx = cloneFx(tr.Effects)
			}
			rng.Shuffle(len(fx), func(i, j int) { fx[i], fx[j] = fx[j], fx[i] })
			if len(fx) > 0 && rng.IntN(3) == 0 {
				fx = fx[1:]
			}
			if rng.IntN(2) == 0 {
				fx = append(fx, project.Effect{Type: []string{"reverb", "delay"}[rng.IntN(2)], Params: map[string]float64{}})
			}
			if len(fx) > 0 {
				e := &fx[rng.IntN(len(fx))]
				e.Bypass = rng.IntN(2) == 0
				e.Params[map[string]string{"reverb": "room", "delay": "mix"}[e.Type]] = float64(rng.IntN(100))
			}
			cmd = Command{Type: "setTrackEffects", TrackID: id, Effects: fx}
		}
		before := s.model
		_, err := s.Apply(cmd)
		switch {
		case cmd.Type == "undo":
			if (err == nil) != (cur > 0) {
				t.Fatalf("step %d: undo err %v at %d", i, err, cur)
			}
			if err == nil {
				cur--
			}
		case cmd.Type == "record":
			if err == nil {
				must(t, f.Stop())
				must(t, s.pollRecording())
				if s.info.Recording {
					t.Fatalf("step %d: still recording after the pass", i)
				}
				if s.model != before {
					past = append(past[:cur+1], s.model.Clone())
					cur++
					passes++
				}
			}
		case cmd.Type == "armTrack":
			if tr, _ := s.model.Track(cmd.TrackID); err == nil && cmd.On && (tr == nil || tr.Input == nil) {
				t.Fatalf("step %d: armed track %d without an input", i, cmd.TrackID)
			}
		case cmd.Type == "redo":
			if (err == nil) != (cur < len(past)-1) {
				t.Fatalf("step %d: redo err %v at %d of %d", i, err, cur, len(past))
			}
			if err == nil {
				cur++
			}
		case err == nil && s.model != before:
			past = append(past[:cur+1], s.model.Clone())
			cur++
		}
		if !reflect.DeepEqual(s.model, past[cur]) {
			t.Fatalf("step %d (%s): model differs from reference history", i, cmd.Type)
		}
		checkAll(t, s, f, c)
	}
	if c.resyncs != 0 {
		t.Fatalf("%d resyncs", c.resyncs)
	}
	if passes == 0 {
		t.Fatal("no record pass produced takes")
	}
	t.Logf("%d record passes with takes", passes)
}

func TestProjectAudioOverride(t *testing.T) {
	s, f, c := newSession(t)
	var applied []*project.Audio
	s.SetAudioHook(func(a *project.Audio) { applied = append(applied, a) })
	if len(applied) != 1 || applied[0] != nil {
		t.Fatalf("hook not primed with the current override: %v", applied)
	}
	yeti := project.Audio{Output: "Yeti", BufferSize: 256}
	apply(t, s, Command{Type: "setProjectAudio", Audio: &yeti})
	apply(t, s, Command{Type: "setTempo", BPM: ptr(99.0)}) // unrelated: no device change
	if len(applied) != 2 || *applied[1] != yeti || !s.info.Dirty {
		t.Fatalf("applied %v, info %+v", applied, s.info)
	}
	if _, err := s.Apply(Command{Type: "setProjectAudio", Audio: &project.Audio{BufferSize: 7}}); err == nil {
		t.Fatal("buffer size 7 accepted")
	}
	checkAll(t, s, f, c)

	apply(t, s, Command{Type: "undo"})
	apply(t, s, Command{Type: "undo"})
	if len(applied) != 3 || applied[2] != nil || s.model.Audio != nil {
		t.Fatalf("undo did not clear the override: %v", applied)
	}
	apply(t, s, Command{Type: "redo"})
	if len(applied) != 4 || *applied[3] != yeti {
		t.Fatalf("redo did not restore it: %v", applied)
	}
	checkAll(t, s, f, c)

	// Saved with the project and applied again on open.
	dest := filepath.Join(t.TempDir(), "Dev"+project.BundleExt)
	apply(t, s, Command{Type: "saveProjectAs", Path: dest})
	apply(t, s, Command{Type: "newProject"})
	if applied[len(applied)-1] != nil {
		t.Fatal("new project kept the override")
	}
	apply(t, s, Command{Type: "openProject", Path: dest})
	if a := applied[len(applied)-1]; a == nil || *a != yeti {
		t.Fatalf("open did not apply the saved override: %v", a)
	}
	// An empty override clears it.
	apply(t, s, Command{Type: "setProjectAudio", Audio: &project.Audio{}})
	if s.model.Audio != nil || applied[len(applied)-1] != nil {
		t.Fatal("empty override not cleared")
	}
	checkAll(t, s, f, c)
}
