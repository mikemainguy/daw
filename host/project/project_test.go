package project

import (
	"bytes"
	"errors"
	"flag"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/project.golden.json")

// sample builds a small but complete project: two tracks, three clips, every field set.
func sample() *Project {
	p := New("Demo Song")
	p.TempoBPM = 96.5
	p.TimeSig = TimeSig{6, 8}
	p.Master.GainDB = -3
	drums, bass := p.NewID(), p.NewID()
	p.Tracks = []Track{
		{ID: drums, Name: "Drums", Color: "#e0a030", GainDB: -2.5, Pan: -0.25,
			Input: &Input{Kind: InputAudio, Device: "Yeti Stereo Microphone", Channel: 0, Channels: 2, Monitor: MonitorOff}, Clips: []Clip{
				{ID: p.NewID(), Name: "Beat", Source: "audio/beat.wav", Start: 0, Offset: 0, Length: 8},
				{ID: p.NewID(), Name: "Beat", Source: "audio/beat.wav", Start: 8, Offset: 1.5, Length: 4, GainDB: -6},
			}},
		{ID: bass, Name: "Bass", GainDB: 0, Pan: 0.5, Mute: true, Solo: true,
			Input: &Input{Kind: InputMIDI, Device: "Keystation 49"}, Clips: []Clip{
				{ID: p.NewID(), Name: "Riff", Source: "audio/riff.wav", Start: 2.25, Offset: 0.125, Length: 3.75, GainDB: 3},
			}},
	}
	return p
}

// writeAudio creates the sources a project references (content is irrelevant here).
func writeAudio(t *testing.T, dir string, p *Project) {
	t.Helper()
	for _, s := range p.Sources() {
		path := SourcePath(dir, s)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("RIFF "+s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Demo"+BundleExt)
	p := sample()
	writeAudio(t, dir, p)
	if err := Save(dir, p); err != nil {
		t.Fatal(err)
	}
	got, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, p) {
		t.Fatalf("round trip changed the project:\n got  %+v\n want %+v", got, p)
	}

	// Saving what was opened is byte-identical (stable output, clean diffs).
	before, _ := os.ReadFile(filepath.Join(dir, FileName))
	if err := Save(dir, got); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, FileName))
	if !bytes.Equal(before, after) {
		t.Fatal("re-saving an unchanged project changed project.json")
	}
}

func TestEmptyProjectRoundTrip(t *testing.T) {
	dir := t.TempDir()
	p := New("Empty")
	if err := Save(dir, p); err != nil {
		t.Fatal(err)
	}
	got, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, p) {
		t.Fatalf("got %+v, want %+v", got, p)
	}
	if fi, err := os.Stat(filepath.Join(dir, AudioDir)); err != nil || !fi.IsDir() {
		t.Fatal("Save should create audio/")
	}
}

func TestEmptyListsAreNotNull(t *testing.T) {
	dir := t.TempDir()
	p := New("x")
	p.Tracks = append(p.Tracks, Track{ID: p.NewID(), Name: "Empty"}) // Clips nil
	if err := Save(dir, p); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, FileName))
	if bytes.Contains(b, []byte("null")) {
		t.Fatalf("project.json contains null:\n%s", b)
	}
	got, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Tracks[0].Clips == nil {
		t.Fatal("opened track has nil Clips")
	}
	if p.Tracks[0].Clips != nil {
		t.Fatal("Save modified the caller's project")
	}
}

func TestGolden(t *testing.T) {
	dir := t.TempDir()
	if err := Save(dir, sample()); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "project.golden.json")
	if *update {
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run: go test ./project -update)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("project.json differs from %s; if the format change is intended, bump SchemaVersion as needed and run with -update.\ngot:\n%s", golden, got)
	}
}

func TestMissingAudio(t *testing.T) {
	dir := t.TempDir()
	p := sample()
	writeAudio(t, dir, p)
	if err := Save(dir, p); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(SourcePath(dir, "audio/riff.wav")); err != nil {
		t.Fatal(err)
	}
	got, err := Open(dir)
	var missing *MissingAudioError
	if !errors.As(err, &missing) {
		t.Fatalf("got %v, want *MissingAudioError", err)
	}
	if !reflect.DeepEqual(missing.Missing, []string{"audio/riff.wav"}) {
		t.Fatalf("missing = %v", missing.Missing)
	}
	if got == nil || len(got.Tracks) != 2 {
		t.Fatal("Open should still return the project when audio is missing, for relinking")
	}

	// A directory in place of a file is missing too.
	if err := os.Mkdir(SourcePath(dir, "audio/riff.wav"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); !errors.As(err, &missing) {
		t.Fatalf("directory as source: got %v, want *MissingAudioError", err)
	}
}

func TestOpenRejects(t *testing.T) {
	for name, content := range map[string]string{
		"newer schema": `{"schemaVersion": 99, "tracks": []}`,
		"not json":     `{"schemaVersion": 1,`,
		"invalid":      `{"schemaVersion": 1, "tempoBpm": 0, "timeSig": {"num": 4, "den": 4}, "nextId": 1}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, FileName), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			if p, err := Open(dir); err == nil || p != nil {
				t.Fatalf("Open = %v, %v; want nil and an error", p, err)
			}
		})
	}
	if _, err := Open(t.TempDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no project.json: got %v", err)
	}
}

func TestValidate(t *testing.T) {
	if err := sample().Validate(); err != nil {
		t.Fatalf("sample should be valid: %v", err)
	}
	cases := map[string]func(p *Project){
		"schema version":      func(p *Project) { p.SchemaVersion = 0 },
		"tempo too low":       func(p *Project) { p.TempoBPM = 10 },
		"tempo NaN":           func(p *Project) { p.TempoBPM = math.NaN() },
		"time sig numerator":  func(p *Project) { p.TimeSig.Num = 0 },
		"time sig denom":      func(p *Project) { p.TimeSig.Den = 3 },
		"master gain":         func(p *Project) { p.Master.GainDB = 40 },
		"track pan":           func(p *Project) { p.Tracks[0].Pan = 1.5 },
		"track gain":          func(p *Project) { p.Tracks[0].GainDB = math.Inf(1) },
		"duplicate id":        func(p *Project) { p.Tracks[1].ID = p.Tracks[0].Clips[0].ID },
		"zero id":             func(p *Project) { p.Tracks[0].ID = 0 },
		"id not below nextId": func(p *Project) { p.NextID = 3 },
		"negative start":      func(p *Project) { p.Tracks[0].Clips[0].Start = -1 },
		"negative offset":     func(p *Project) { p.Tracks[0].Clips[0].Offset = -0.5 },
		"zero length":         func(p *Project) { p.Tracks[0].Clips[0].Length = 0 },
		"clip gain":           func(p *Project) { p.Tracks[0].Clips[0].GainDB = 30 },
		"empty source":        func(p *Project) { p.Tracks[0].Clips[0].Source = "" },
		"absolute source":     func(p *Project) { p.Tracks[0].Clips[0].Source = "/etc/passwd" },
		"escaping source":     func(p *Project) { p.Tracks[0].Clips[0].Source = "audio/../../x.wav" },
		"source outside":      func(p *Project) { p.Tracks[0].Clips[0].Source = "beat.wav" },
		"backslash source":    func(p *Project) { p.Tracks[0].Clips[0].Source = `audio\beat.wav` },
		"bare audio dir":      func(p *Project) { p.Tracks[0].Clips[0].Source = "audio/" },
		"input kind":          func(p *Project) { p.Tracks[0].Input.Kind = "usb" },
		"input no device":     func(p *Project) { p.Tracks[0].Input.Device = " " },
		"input 3 channels":    func(p *Project) { p.Tracks[0].Input.Channels = 3 },
		"input neg channel":   func(p *Project) { p.Tracks[0].Input.Channel = -1 },
		"midi with channels":  func(p *Project) { p.Tracks[1].Input.Channels = 2 },
		"input monitor":       func(p *Project) { p.Tracks[0].Input.Monitor = "sometimes" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := sample()
			mutate(p)
			var ve *ValidationError
			if err := p.Validate(); !errors.As(err, &ve) {
				t.Fatalf("got %v, want *ValidationError", err)
			}
			if err := Save(t.TempDir(), p); err == nil {
				t.Fatal("Save accepted an invalid project")
			}
		})
	}

	// All problems are reported, not just the first.
	p := sample()
	p.TempoBPM, p.Tracks[0].Pan = 0, 9
	var ve *ValidationError
	if errors.As(p.Validate(), &ve); ve == nil || len(ve.Problems) != 2 {
		t.Fatalf("want 2 problems, got %v", ve)
	}
}

func TestImport(t *testing.T) {
	dir := t.TempDir()
	src := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(src, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a := write("take.wav", "first take")
	got, err := Import(dir, a)
	if err != nil || got != "audio/take.wav" {
		t.Fatalf("Import = %q, %v", got, err)
	}
	if b, _ := os.ReadFile(SourcePath(dir, got)); string(b) != "first take" {
		t.Fatalf("copied content = %q", b)
	}

	// Same content again: reuse, no copy.
	if got, err := Import(dir, a); err != nil || got != "audio/take.wav" {
		t.Fatalf("re-import = %q, %v", got, err)
	}

	// Different content, same name: numbered.
	other := filepath.Join(t.TempDir(), "take.wav")
	if err := os.WriteFile(other, []byte("second take"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := Import(dir, other); err != nil || got != "audio/take-2.wav" {
		t.Fatalf("clashing import = %q, %v", got, err)
	}
	if got, err := Import(dir, other); err != nil || got != "audio/take-2.wav" {
		t.Fatalf("re-import of the clash = %q, %v", got, err)
	}

	if _, err := Import(dir, filepath.Join(src, "nope.wav")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing source: %v", err)
	}

	// The imported source validates as a clip source.
	if err := CheckSource(got); err != nil {
		t.Fatal(err)
	}
}

func TestSaveLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 3; i++ {
		if err := Save(dir, New("x")); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

func TestCloneIsDeep(t *testing.T) {
	p := sample()
	c := p.Clone()
	c.Tracks[0].Name = "changed"
	c.Tracks[0].Clips[0].Start = 99
	if p.Tracks[0].Name == "changed" || p.Tracks[0].Clips[0].Start == 99 {
		t.Fatal("Clone shares state with the original")
	}
	if !reflect.DeepEqual(sample(), p) {
		t.Fatal("original modified")
	}
}

func TestLookups(t *testing.T) {
	p := sample()
	if tr, i := p.Track(2); tr == nil || i != 1 || tr.Name != "Bass" {
		t.Fatalf("Track(2) = %v, %d", tr, i)
	}
	if tr, i := p.Track(99); tr != nil || i != -1 {
		t.Fatal("Track(99) should be missing")
	}
	if c, tr := p.Clip(5); c == nil || tr.ID != 2 || c.Name != "Riff" {
		t.Fatalf("Clip(5) = %v, %v", c, tr)
	}
	if got := p.Length(); got != 12 {
		t.Fatalf("Length = %v, want 12", got)
	}
	if got := p.Sources(); !reflect.DeepEqual(got, []string{"audio/beat.wav", "audio/riff.wav"}) {
		t.Fatalf("Sources = %v", got)
	}
}
