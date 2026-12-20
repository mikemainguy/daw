package session

import (
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"daw/engine"
	"daw/internal/fakeengine"
	"daw/project"
)

// writeAudio makes a fake audio file of the given length.
func writeAudio(t *testing.T, name string, ms uint32) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := fakeengine.WriteAudio(p, ms); err != nil {
		t.Fatal(err)
	}
	return p
}

// checkEngine asserts the fake engine holds exactly the session's model.
func checkEngine(t *testing.T, s *Session, f *fakeengine.Engine) {
	t.Helper()
	want := s.editDesc(s.model, s.info.Path)
	var gotTracks []engine.TrackDesc
	for _, id := range f.Order {
		gotTracks = append(gotTracks, f.Tracks[id])
	}
	if !reflect.DeepEqual(gotTracks, want.Tracks) {
		t.Fatalf("engine tracks\n got  %+v\n want %+v", gotTracks, want.Tracks)
	}
	if len(f.Clips) != len(want.Clips) {
		t.Fatalf("engine has %d clips, model %d", len(f.Clips), len(want.Clips))
	}
	for _, c := range want.Clips {
		if f.Clips[c.ID] != c {
			t.Fatalf("engine clip %d = %+v, want %+v", c.ID, f.Clips[c.ID], c)
		}
	}
	if f.Tempo != [3]float64{want.TempoBPM, float64(want.TimeSigNum), float64(want.TimeSigDen)} || f.Master != want.MasterGainDB {
		t.Fatalf("engine tempo/master %v %v", f.Tempo, f.Master)
	}
	gotIn, gotArmed := f.InputsAndArmed()
	wantIn, wantArmed := map[int64]engine.InputDesc{}, map[int64]bool{}
	for _, tr := range s.model.Tracks {
		if tr.Input != nil {
			wantIn[tr.ID] = inputDesc(tr.Input, s.appliedBuiltIn)
		}
	}
	for id := range s.armed {
		wantArmed[id] = true
	}
	if !reflect.DeepEqual(gotIn, wantIn) || !reflect.DeepEqual(gotArmed, wantArmed) {
		t.Fatalf("engine inputs %+v armed %v, want %+v armed %v", gotIn, gotArmed, wantIn, wantArmed)
	}
}

// client mirrors what the web client does with snapshots and patches.
type client struct {
	version uint64
	info    Info
	p       *project.Project
	resyncs int
}

func (c *client) receive(s *Session, msg any) {
	switch m := msg.(type) {
	case *Snapshot:
		c.version, c.info, c.p = m.Version, m.Info, m.Project.Clone()
	case *Patch:
		if m.Prev != c.version {
			c.resyncs++
			c.receive(s, s.snapshotLocked())
			return
		}
		applyPatch(c.p, m)
		if m.Info != nil {
			c.info = *m.Info
		}
		c.version = m.Version
	}
}

// applyPatch is the client algorithm (web/src/protocol.ts applyPatch does the same).
func applyPatch(p *project.Project, m *Patch) {
	if m.Set != nil {
		p.Name, p.TempoBPM, p.TimeSig, p.Master, p.NextID = m.Set.Name, m.Set.TempoBPM, m.Set.TimeSig, m.Set.Master, m.Set.NextID
		p.Metronome, p.Monitoring, p.Loop = m.Set.Metronome, m.Set.Monitoring, m.Set.Loop
		p.Audio = nil
		if m.Set.Audio != nil {
			a := *m.Set.Audio
			p.Audio = &a
		}
	}
	for _, id := range m.Removed {
		p.Tracks = slices.DeleteFunc(p.Tracks, func(t project.Track) bool { return t.ID == id })
	}
	for _, t := range m.Tracks {
		t.Clips = slices.Clone(t.Clips)
		if _, i := p.Track(t.ID); i >= 0 {
			p.Tracks[i] = t
		} else {
			p.Tracks = append(p.Tracks, t)
		}
	}
	if m.Order != nil {
		byID := map[int64]project.Track{}
		for _, t := range p.Tracks {
			byID[t.ID] = t
		}
		p.Tracks = p.Tracks[:0]
		for _, id := range m.Order {
			p.Tracks = append(p.Tracks, byID[id])
		}
	}
}

func newSession(t *testing.T) (*Session, *fakeengine.Engine, *client) {
	t.Helper()
	f := fakeengine.New()
	s, err := New(f)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(s.info.Path) })
	c := &client{}
	s.SetListener(func(msg any) { c.receive(s, msg) })
	c.receive(s, s.Snapshot())
	return s, f, c
}

func apply(t *testing.T, s *Session, c Command) Result {
	t.Helper()
	r, err := s.Apply(c)
	if err != nil {
		t.Fatalf("%s: %v", c.Type, err)
	}
	return r
}

func ptr[T any](v T) *T { return &v }

// checkAll asserts engine == model == what the client built from patches.
func checkAll(t *testing.T, s *Session, f *fakeengine.Engine, c *client) {
	t.Helper()
	checkEngine(t, s, f)
	if !reflect.DeepEqual(c.p, s.model) {
		t.Fatalf("client model differs\n got  %+v\n want %+v", c.p, s.model)
	}
	if c.version != s.version || !reflect.DeepEqual(c.info, s.info) {
		t.Fatalf("client version/info %d %+v, want %d %+v", c.version, c.info, s.version, s.info)
	}
}

func TestEditSequence(t *testing.T) {
	s, f, c := newSession(t)
	if !s.info.Untitled || s.model.Name != "Untitled" {
		t.Fatalf("new session: %+v", s.info)
	}
	kick := writeAudio(t, "kick.wav", 2000)
	bass := writeAudio(t, "bass.wav", 4500)

	r := apply(t, s, Command{Type: "importAudio", Path: kick})
	if r.TrackID == 0 || r.ClipID == 0 {
		t.Fatalf("import result %+v", r)
	}
	checkAll(t, s, f, c)
	if tr := s.model.Tracks[0]; tr.Name != "kick" || tr.Clips[0].Source != "audio/kick.wav" || tr.Clips[0].Length != 2 {
		t.Fatalf("imported track %+v", tr)
	}
	if f.Loop != [2]float64{0, 2} {
		t.Fatalf("loop range %v, want whole project", f.Loop)
	}

	bassClip := apply(t, s, Command{Type: "importAudio", Path: bass, Start: ptr(1.5)}).ClipID
	drums := r.TrackID
	t3 := apply(t, s, Command{Type: "addTrack", Name: ptr("Keys"), Index: ptr(0)}).TrackID
	checkAll(t, s, f, c)
	if ids := trackIDs(s.model); ids[0] != t3 {
		t.Fatalf("addTrack index 0: order %v", ids)
	}

	steps := []Command{
		{Type: "setTrack", TrackID: drums, GainDB: ptr(-6.0), Pan: ptr(-0.5), Mute: ptr(true)},
		{Type: "setTrack", TrackID: drums, Name: ptr("Drums"), Color: ptr("#f80")}, // UI-only: no engine call
		{Type: "moveTrack", TrackID: t3, Index: ptr(2)},
		{Type: "setClip", ClipID: bassClip, Start: ptr(3.0), Offset: ptr(0.5), Length: ptr(2.0)},
		{Type: "setClip", ClipID: bassClip, TrackID: t3},                          // to another track
		{Type: "addClip", TrackID: t3, Source: "audio/kick.wav", Start: ptr(8.0)}, // reuse a source
		{Type: "setTempo", BPM: ptr(90.0), Num: ptr(3)},
		{Type: "setMaster", GainDB: ptr(-2.0)},
		{Type: "renameProject", Name: ptr("Song")},
		{Type: "removeClip", ClipID: bassClip},
		{Type: "removeTrack", TrackID: drums},
	}
	for _, cmd := range steps {
		f.Calls = nil
		if _, err := s.Apply(cmd); err != nil {
			t.Fatalf("%s: %v", cmd.Type, err)
		}
		checkAll(t, s, f, c)
		if cmd.Type == "setTrack" && cmd.Name != nil && len(f.Calls) != 0 {
			t.Fatalf("name/colour change called the engine: %v", f.Calls)
		}
	}
	if c.resyncs != 0 {
		t.Fatalf("client needed %d resyncs", c.resyncs)
	}
	if !s.info.Dirty {
		t.Fatal("edits should mark the session dirty")
	}
}

func TestRejectedEditsChangeNothing(t *testing.T) {
	s, f, c := newSession(t)
	tr := apply(t, s, Command{Type: "addTrack"}).TrackID
	before, v := s.model.Clone(), s.version
	for name, cmd := range map[string]Command{
		"unknown track":    {Type: "setTrack", TrackID: 999, GainDB: ptr(1.0)},
		"invalid pan":      {Type: "setTrack", TrackID: tr, Pan: ptr(3.0)},
		"bad tempo":        {Type: "setTempo", BPM: ptr(1000.0)},
		"source escapes":   {Type: "addClip", TrackID: tr, Source: "audio/../../etc/passwd"},
		"source missing":   {Type: "addClip", TrackID: tr, Source: "audio/nope.wav"},
		"unknown clip":     {Type: "removeClip", ClipID: 5},
		"import missing":   {Type: "importAudio", Path: "/nonexistent.wav"},
		"move without idx": {Type: "moveTrack", TrackID: tr},
		"unknown command":  {Type: "frobnicate"},
		"save untitled":    {Type: "saveProject"},
	} {
		if _, err := s.Apply(cmd); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if !reflect.DeepEqual(s.model, before) || s.version != v {
		t.Fatal("a rejected edit changed the model or version")
	}
	checkAll(t, s, f, c)

	// The engine refusing a step: model unchanged, engine rebuilt to match it.
	f.FailOn = "SetTrack"
	if _, err := s.Apply(Command{Type: "setTrack", TrackID: tr, GainDB: ptr(-3.0)}); !errors.Is(err, fakeengine.ErrRefused) {
		t.Fatalf("engine failure: got %v", err)
	}
	f.FailOn = ""
	if !reflect.DeepEqual(s.model, before) {
		t.Fatal("model changed although the engine refused")
	}
	checkAll(t, s, f, c)
}

// Random edit sequences: engine, model and patched client always agree.
func TestRandomEdits(t *testing.T) {
	s, f, c := newSession(t)
	src := writeAudio(t, "loop.wav", 3000)
	apply(t, s, Command{Type: "importAudio", Path: src})
	rng := rand.New(rand.NewPCG(1, 2))
	pick := func(ids []int64) int64 {
		if len(ids) == 0 {
			return 0
		}
		return ids[rng.IntN(len(ids))]
	}
	clipIDs := func() (ids []int64) {
		for id := range clipsByID(s.model) {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		return
	}
	accepted := 0
	for i := 0; i < 2000; i++ {
		tracks := trackIDs(s.model)
		var cmd Command
		switch rng.IntN(9) {
		case 0:
			cmd = Command{Type: "addTrack", Index: ptr(rng.IntN(len(tracks) + 2))}
		case 1:
			cmd = Command{Type: "removeTrack", TrackID: pick(tracks)}
		case 2:
			cmd = Command{Type: "moveTrack", TrackID: pick(tracks), Index: ptr(rng.IntN(len(tracks) + 1))}
		case 3:
			cmd = Command{Type: "setTrack", TrackID: pick(tracks), GainDB: ptr(float64(rng.IntN(20) - 15)),
				Mute: ptr(rng.IntN(2) == 0), Solo: ptr(rng.IntN(3) == 0), Pan: ptr(rng.Float64()*2 - 1)}
		case 4:
			cmd = Command{Type: "addClip", TrackID: pick(tracks), Source: "audio/loop.wav", Start: ptr(rng.Float64() * 10)}
		case 5:
			cmd = Command{Type: "setClip", ClipID: pick(clipIDs()), TrackID: pick(tracks), Start: ptr(rng.Float64() * 10),
				Offset: ptr(rng.Float64()), Length: ptr(0.1 + rng.Float64())}
		case 6:
			cmd = Command{Type: "removeClip", ClipID: pick(clipIDs())}
		case 7:
			cmd = Command{Type: "setTempo", BPM: ptr(60 + float64(rng.IntN(100)))}
		case 8:
			cmd = Command{Type: "setMaster", GainDB: ptr(float64(-rng.IntN(20)))}
		}
		if _, err := s.Apply(cmd); err == nil {
			accepted++
		}
		checkAll(t, s, f, c)
	}
	if accepted < 1000 {
		t.Fatalf("only %d of 2000 random edits accepted; the generator is too weak", accepted)
	}
	if c.resyncs != 0 {
		t.Fatalf("%d resyncs", c.resyncs)
	}
}

func TestSaveOpenNew(t *testing.T) {
	s, f, c := newSession(t)
	untitled := s.info.Path
	apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "vox.wav", 1000)})
	apply(t, s, Command{Type: "setTempo", BPM: ptr(100.0)})

	dest := filepath.Join(t.TempDir(), "Song") // extension added
	apply(t, s, Command{Type: "saveProjectAs", Path: dest})
	if s.info.Path != dest+project.BundleExt || s.info.Untitled || s.info.Dirty {
		t.Fatalf("after save-as: %+v", s.info)
	}
	if _, err := os.Stat(filepath.Join(s.info.Path, "audio", "vox.wav")); err != nil {
		t.Fatal("save-as did not copy the audio")
	}
	checkAll(t, s, f, c)

	saved := s.model.Clone()
	apply(t, s, Command{Type: "setTempo", BPM: ptr(140.0)})
	apply(t, s, Command{Type: "saveProject"})
	saved.TempoBPM = 140

	apply(t, s, Command{Type: "newProject", Name: ptr("Other")})
	if s.model.Name != "Other" || len(s.model.Tracks) != 0 || !s.info.Untitled {
		t.Fatalf("new project: %+v %+v", s.model, s.info)
	}
	checkAll(t, s, f, c)

	apply(t, s, Command{Type: "openProject", Path: dest + project.BundleExt})
	if !reflect.DeepEqual(s.model, saved) || s.info.Dirty || s.info.Untitled {
		t.Fatalf("reopened project differs:\n got  %+v\n want %+v", s.model, saved)
	}
	checkAll(t, s, f, c)

	// The abandoned untitled bundle was cleaned up when save-as moved away from it.
	if _, err := os.Stat(untitled); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("untitled bundle still exists: %v", err)
	}

	// Save-as refuses to overwrite a non-empty directory.
	occupied := filepath.Join(t.TempDir(), "Taken"+project.BundleExt)
	if err := os.MkdirAll(occupied, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(occupied, "keep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(Command{Type: "saveProjectAs", Path: occupied}); err == nil {
		t.Fatal("save-as over an existing bundle was accepted")
	}
	// Opening garbage fails and keeps the current project.
	if _, err := s.Apply(Command{Type: "openProject", Path: t.TempDir()}); err == nil {
		t.Fatal("opened a directory without project.json")
	}
	if !reflect.DeepEqual(s.model, saved) {
		t.Fatal("failed open changed the project")
	}
}

func TestSourcePath(t *testing.T) {
	s, _, _ := newSession(t)
	if p, err := s.SourcePath("audio/x.wav"); err != nil || p != filepath.Join(s.info.Path, "audio", "x.wav") {
		t.Fatalf("SourcePath = %q, %v", p, err)
	}
	for _, bad := range []string{"../x.wav", "/etc/passwd", "audio/../../x", "x.wav"} {
		if _, err := s.SourcePath(bad); err == nil {
			t.Errorf("SourcePath(%q) accepted", bad)
		}
	}
}

func TestDiffIsMinimal(t *testing.T) {
	a := project.New("x")
	a.Tracks = []project.Track{{ID: 1, Clips: []project.Clip{}}, {ID: 2, Clips: []project.Clip{}}}
	a.NextID = 3
	b := a.Clone()
	b.Tracks[1].GainDB = -3
	p := Diff(a, b)
	if p.Set != nil || p.Order != nil || len(p.Removed) != 0 || len(p.Tracks) != 1 || p.Tracks[0].ID != 2 {
		t.Fatalf("one fader move should patch one track: %+v", p)
	}
	if !Diff(a, a.Clone()).Empty() {
		t.Fatal("no change should be an empty patch")
	}
}

func TestTrackInputsAndArming(t *testing.T) {
	s, f, c := newSession(t)
	tr := apply(t, s, Command{Type: "addTrack"}).TrackID
	if _, err := s.Apply(Command{Type: "armTrack", TrackID: tr, On: true}); err == nil {
		t.Fatal("armed a track without an input")
	}
	mic := project.Input{Kind: project.InputAudio, Device: "Yeti", Channel: 0, Channels: 2}
	apply(t, s, Command{Type: "setTrackInput", TrackID: tr, Input: &mic})
	apply(t, s, Command{Type: "armTrack", TrackID: tr, On: true})
	if !slices.Equal(s.info.Armed, []int64{tr}) || !slices.Equal(c.info.Armed, []int64{tr}) {
		t.Fatalf("armed %v, client %v", s.info.Armed, c.info.Armed)
	}
	checkAll(t, s, f, c)

	// Arming is not an edit: undo goes back past it to the input change, which disarms.
	if s.info.UndoLabel != "Set Track Input" {
		t.Fatalf("undo label %q", s.info.UndoLabel)
	}
	apply(t, s, Command{Type: "undo"})
	if len(s.info.Armed) != 0 {
		t.Fatalf("still armed after the input was undone: %v", s.info.Armed)
	}
	checkAll(t, s, f, c)
	apply(t, s, Command{Type: "redo"})
	apply(t, s, Command{Type: "armTrack", TrackID: tr, On: true})

	// Changing the input keeps the arm; monitoring auto turns off on built-in speakers only.
	if d := f.Inputs[tr]; d.Monitor != engine.MonitorAuto {
		t.Fatalf("monitor %v", d.Monitor)
	}
	s.SetBuiltInOutput(true)
	s.syncMonitoring() // normally on its own goroutine
	if d := f.Inputs[tr]; d.Monitor != engine.MonitorOff {
		t.Fatalf("auto monitoring on built-in speakers: %v", d.Monitor)
	}
	keys := project.Input{Kind: project.InputMIDI, Device: "Keystation"}
	apply(t, s, Command{Type: "setTrackInput", TrackID: tr, Input: &keys})
	if d := f.Inputs[tr]; d.Kind != engine.InputMIDI || d.Monitor != engine.MonitorOn || !f.Armed[tr] {
		t.Fatalf("midi input %+v armed %v", d, f.Armed[tr])
	}
	checkAll(t, s, f, c)

	// Bad inputs are refused; removing the track drops input and arm.
	if _, err := s.Apply(Command{Type: "setTrackInput", TrackID: tr, Input: &project.Input{Kind: "usb", Device: "x"}}); err == nil {
		t.Fatal("bad input accepted")
	}
	apply(t, s, Command{Type: "removeTrack", TrackID: tr})
	if len(s.info.Armed) != 0 || len(f.Inputs) != 0 {
		t.Fatalf("removed track left armed %v inputs %v", s.info.Armed, f.Inputs)
	}
	checkAll(t, s, f, c)

	// Save and reopen restores the input (but not the arm).
	tr = apply(t, s, Command{Type: "addTrack"}).TrackID
	apply(t, s, Command{Type: "setTrackInput", TrackID: tr, Input: &mic})
	apply(t, s, Command{Type: "armTrack", TrackID: tr, On: true})
	dir := filepath.Join(t.TempDir(), "song")
	apply(t, s, Command{Type: "saveProjectAs", Path: dir})
	apply(t, s, Command{Type: "openProject", Path: dir + project.BundleExt})
	if d, ok := f.Inputs[tr]; !ok || d.Device != "Yeti" || len(s.info.Armed) != 0 {
		t.Fatalf("reopened: input %+v armed %v", d, s.info.Armed)
	}
	checkAll(t, s, f, c)
}

func TestRecordPass(t *testing.T) {
	s, f, c := newSession(t)
	drums := apply(t, s, Command{Type: "addTrack", Name: ptr("Drums")}).TrackID
	bass := apply(t, s, Command{Type: "addTrack", Name: ptr("Bass")}).TrackID
	old := apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "old.wav", 3000), TrackID: drums}).ClipID
	if _, err := s.Apply(Command{Type: "record"}); err == nil {
		t.Fatal("recorded with no input")
	}
	mic := project.Input{Kind: project.InputAudio, Device: "Yeti", Channels: 1}
	apply(t, s, Command{Type: "setTrackInput", TrackID: drums, Input: &mic})
	// With one track that has an input, record arms it; with two, it asks.
	apply(t, s, Command{Type: "record"})
	if !slices.Equal(s.info.Armed, []int64{drums}) {
		t.Fatalf("record did not arm the only track with an input: %v", s.info.Armed)
	}
	must(t, f.Stop())
	must(t, s.pollRecording())
	apply(t, s, Command{Type: "undo"})
	apply(t, s, Command{Type: "armTrack", TrackID: drums, On: false})
	apply(t, s, Command{Type: "setTrackInput", TrackID: bass, Input: &mic})
	if _, err := s.Apply(Command{Type: "record"}); err == nil {
		t.Fatal("recorded with two inputs and nothing armed")
	}
	apply(t, s, Command{Type: "armTrack", TrackID: drums, On: true})
	apply(t, s, Command{Type: "armTrack", TrackID: bass, On: true})
	must(t, f.SetPosition(1))
	f.Looping = true
	undoBefore := len(s.undo)

	apply(t, s, Command{Type: "record"})
	if !s.info.Recording || !c.info.Recording || !s.Recording() || f.Looping {
		t.Fatalf("recording: session %v client %v engine looping %v", s.info.Recording, c.info.Recording, f.Looping)
	}
	// Only edits that leave the graph and timeline alone are allowed meanwhile.
	for _, cmd := range []Command{{Type: "addTrack"}, {Type: "undo"}, {Type: "loop", On: true},
		{Type: "setClip", ClipID: old, Start: ptr(2.0)}, {Type: "armTrack", TrackID: drums}, {Type: "newProject"}} {
		if _, err := s.Apply(cmd); !errors.Is(err, ErrRecording) {
			t.Fatalf("%s while recording: %v", cmd.Type, err)
		}
	}
	apply(t, s, Command{Type: "setTrack", TrackID: bass, GainDB: ptr(-3.0)})
	must(t, s.pollRecording())
	if !s.info.Recording {
		t.Fatal("pass ended before stop")
	}

	must(t, f.Stop())
	must(t, s.pollRecording())
	if s.info.Recording || c.info.Recording || s.Recording() || !f.Looping {
		t.Fatalf("after stop: recording %v client %v looping %v", s.info.Recording, c.info.Recording, f.Looping)
	}
	var takes []project.Clip
	for _, id := range []int64{drums, bass} {
		tr, _ := s.model.Track(id)
		cl := tr.Clips[len(tr.Clips)-1]
		if !strings.HasPrefix(cl.Source, "audio/take-") || cl.Start != 1 || cl.Length != 0.5 || cl.Layer != cl.ID {
			t.Fatalf("take on track %d: %+v", id, cl)
		}
		takes = append(takes, cl)
	}
	if takes[0].Name != "Drums take 1" {
		t.Fatalf("take name %q", takes[0].Name)
	}
	if oldClip, _ := s.model.Clip(old); oldClip == nil || takes[0].Layer <= oldClip.Layer {
		t.Fatal("old clip lost, or the take is not on top")
	}
	checkAll(t, s, f, c)

	// One undo step for the whole pass.
	if s.info.UndoLabel != "Record" || len(s.undo) != undoBefore+2 { // +1 setTrack, +1 Record
		t.Fatalf("undo %q, %d steps", s.info.UndoLabel, len(s.undo)-undoBefore)
	}
	apply(t, s, Command{Type: "undo"})
	for _, tk := range takes {
		if cl, _ := s.model.Clip(tk.ID); cl != nil {
			t.Fatalf("take %d survived undo", tk.ID)
		}
	}
	checkAll(t, s, f, c)
	apply(t, s, Command{Type: "redo"})
	checkAll(t, s, f, c)

	// A second pass gets new files and stacks on top of the first.
	apply(t, s, Command{Type: "record"})
	must(t, f.Stop())
	must(t, s.pollRecording())
	tr, _ := s.model.Track(drums)
	second := tr.Clips[len(tr.Clips)-1]
	if second.Source == takes[0].Source || second.Layer <= takes[0].Layer || second.Name != "Drums take 2" {
		t.Fatalf("second take %+v, first %+v", second, takes[0])
	}
	checkAll(t, s, f, c)

	// A pass a device change ends is reported, and the next pass clears the report.
	apply(t, s, Command{Type: "record"})
	f.InterruptRecording()
	must(t, s.pollRecording())
	if s.info.Recording || s.info.RecordError == "" || c.info.RecordError == "" {
		t.Fatalf("interrupted pass: recording %v error %q", s.info.Recording, s.info.RecordError)
	}
	apply(t, s, Command{Type: "record"})
	if s.info.RecordError != "" {
		t.Fatalf("error kept into the next pass: %q", s.info.RecordError)
	}
	must(t, f.Stop())
	must(t, s.pollRecording())
	checkAll(t, s, f, c)
}

func TestClipLayers(t *testing.T) {
	s, f, c := newSession(t)
	a := apply(t, s, Command{Type: "addTrack"}).TrackID
	b := apply(t, s, Command{Type: "addTrack"}).TrackID
	x := apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "x.wav", 2000), TrackID: a}).ClipID
	y := apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "y.wav", 2000), TrackID: a}).ClipID
	layer := func(id int64) int64 { cl, _ := s.model.Clip(id); return cl.Layer }
	if layer(y) <= layer(x) {
		t.Fatal("newer clip not on top")
	}
	// A left trim (start and offset together) keeps the stacking; a move raises.
	apply(t, s, Command{Type: "setClip", ClipID: x, Start: ptr(0.5), Offset: ptr(0.5), Length: ptr(1.5)})
	if layer(x) > layer(y) {
		t.Fatal("trim raised the clip")
	}
	apply(t, s, Command{Type: "setClip", ClipID: x, Start: ptr(1.0)})
	if layer(x) <= layer(y) {
		t.Fatal("move did not raise the clip")
	}
	// Already on top: moving again uses no new ID.
	next := s.model.NextID
	apply(t, s, Command{Type: "setClip", ClipID: x, Start: ptr(1.5)})
	if s.model.NextID != next {
		t.Fatal("re-raised a clip already on top")
	}
	// Moving to another track raises it above that track's clips.
	z := apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "z.wav", 2000), TrackID: b}).ClipID
	apply(t, s, Command{Type: "setClip", ClipID: y, TrackID: b})
	if layer(y) <= layer(z) {
		t.Fatal("clip moved to a track is not on top there")
	}
	checkAll(t, s, f, c)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// TestInputsHook: the device manager hears which audio devices the tracks record
// from, once per change, through edits and undo (iss-qtpdqnd).
func TestInputsHook(t *testing.T) {
	s, _, _ := newSession(t)
	var got [][]string
	s.SetInputsHook(func(d []string) { got = append(got, d) })
	a := apply(t, s, Command{Type: "addTrack"}).TrackID
	b := apply(t, s, Command{Type: "addTrack"}).TrackID
	yeti := project.Input{Kind: project.InputAudio, Device: "Yeti", Channels: 1}
	mic := project.Input{Kind: project.InputAudio, Device: "Built-in Mic", Channels: 1}
	keys := project.Input{Kind: project.InputMIDI, Device: "Keys"}
	apply(t, s, Command{Type: "setTrackInput", TrackID: a, Input: &yeti})
	apply(t, s, Command{Type: "setTrackInput", TrackID: b, Input: &mic})
	apply(t, s, Command{Type: "setTrackInput", TrackID: b, Input: &keys})
	apply(t, s, Command{Type: "undo"})
	apply(t, s, Command{Type: "removeTrack", TrackID: a})
	want := [][]string{{}, {"Yeti"}, {"Yeti", "Built-in Mic"}, {"Yeti"}, {"Yeti", "Built-in Mic"}, {"Built-in Mic"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("hook calls %q, want %q", got, want)
	}
}

// TestTrackEffects: the chain is checked against the catalogue, new effects get
// ids, knob drags are one undo step, and a record pass allows only value and
// bypass changes (iss-adsvbwr).
func TestTrackEffects(t *testing.T) {
	s, f, c := newSession(t)
	tr := apply(t, s, Command{Type: "addTrack"}).TrackID
	set := func(fx []project.Effect, gesture string) error {
		_, err := s.Apply(Command{Type: "setTrackEffects", TrackID: tr, Effects: fx, Gesture: gesture})
		return err
	}
	must(t, set([]project.Effect{{Type: "reverb", Params: map[string]float64{"room": 500}}, {Type: "delay"}}, ""))
	fx := s.model.Tracks[0].Effects
	if len(fx) != 2 || fx[0].ID == 0 || fx[1].ID == 0 || fx[0].ID == fx[1].ID || fx[0].Params["room"] != 100 {
		t.Fatalf("chain %+v", fx)
	}
	checkAll(t, s, f, c)
	if got := f.Tracks[tr].Effects; len(got) != 2 || got[0].Type != "reverb" || got[0].ID != fx[0].ID {
		t.Fatalf("engine chain %+v", got)
	}

	for _, bad := range [][]project.Effect{
		{{Type: "fuzz"}},
		{{Type: "reverb", Params: map[string]float64{"nope": 1}}},
		{{ID: fx[0].ID, Type: "reverb"}, {ID: fx[0].ID, Type: "delay"}},
		{{ID: 999999, Type: "reverb"}},
	} {
		if err := set(bad, ""); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}

	// A knob drag: many values, one undo step.
	undo := len(s.undo)
	for _, v := range []float64{10, 20, 30} {
		chain := cloneFx(s.model.Tracks[0].Effects)
		chain[0].Params["wet"] = v
		must(t, set(chain, "knob-1"))
	}
	if len(s.undo) != undo+1 || s.model.Tracks[0].Effects[0].Params["wet"] != 30 || f.Tracks[tr].Effects[0].Params["wet"] != 30 {
		t.Fatalf("drag: %d undo steps, chain %+v", len(s.undo)-undo, s.model.Tracks[0].Effects)
	}
	apply(t, s, Command{Type: "undo"})
	if _, ok := s.model.Tracks[0].Effects[0].Params["wet"]; ok {
		t.Fatal("undo kept the dragged value")
	}
	checkAll(t, s, f, c)

	// Recording: bypass and values change; the chain's shape does not.
	mic := project.Input{Kind: project.InputAudio, Device: "Yeti", Channels: 1}
	apply(t, s, Command{Type: "setTrackInput", TrackID: tr, Input: &mic})
	apply(t, s, Command{Type: "record"})
	chain := cloneFx(s.model.Tracks[0].Effects)
	chain[1].Bypass = true
	chain[0].Params["room"] = 40
	must(t, set(chain, ""))
	for _, shape := range [][]project.Effect{chain[:1], {chain[1], chain[0]}, append(cloneFx(chain), project.Effect{Type: "delay"})} {
		if err := set(shape, ""); !errors.Is(err, ErrRecording) {
			t.Errorf("reshaped while recording: %v", err)
		}
	}
	must(t, f.Stop())
	must(t, s.pollRecording())
	must(t, set(nil, ""))
	if len(s.model.Tracks[0].Effects) != 0 || len(f.Tracks[tr].Effects) != 0 {
		t.Fatal("chain not cleared")
	}
	checkAll(t, s, f, c)
}

func cloneFx(fx []project.Effect) []project.Effect {
	out := make([]project.Effect, len(fx))
	for i, e := range fx {
		out[i] = e.Clone()
		if out[i].Params == nil {
			out[i].Params = map[string]float64{}
		}
	}
	return out
}
