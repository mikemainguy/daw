package audiodev

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"daw/engine"
	"daw/internal/fakeengine"
	"daw/project"
)

func setup(t *testing.T) (*fakeengine.Engine, string) {
	t.Helper()
	f := fakeengine.New()
	f.SetDevices([]engine.DeviceType{{
		Type:         "CoreAudio",
		Inputs:       []string{"Built-in Mic", "Yeti Stereo Microphone"},
		Outputs:      []string{"Speakers", "Yeti Stereo Microphone", "Interface"},
		DefaultInput: "Built-in Mic", DefaultOutput: "Speakers",
	}})
	return f, filepath.Join(t.TempDir(), "daw", "settings.json")
}

func current(t *testing.T, m *Manager) engine.DeviceInfo {
	t.Helper()
	return m.State().Current
}

func TestLayers(t *testing.T) {
	f, path := setup(t)
	m, err := New(f, path, project.Audio{BufferSize: 128})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Apply(); err != nil {
		t.Fatal(err)
	}
	if c := current(t, m); c.Output != "Speakers" || c.Input != "Built-in Mic" || c.BufferSize != 128 {
		t.Fatalf("system default: %+v", c)
	}

	if err := m.SetUser(project.Audio{Input: "Yeti Stereo Microphone", Output: "Yeti Stereo Microphone", SampleRate: 44100}); err != nil {
		t.Fatal(err)
	}
	if c := current(t, m); c.Output != "Yeti Stereo Microphone" || c.Input != "Yeti Stereo Microphone" || c.SampleRate != 44100 || c.BufferSize != 128 {
		t.Fatalf("user default: %+v", c)
	}

	// The project overrides only the output; the rest still comes from the user.
	if err := m.SetProject(&project.Audio{Output: "Interface", BufferSize: 256}); err != nil {
		t.Fatal(err)
	}
	if c := current(t, m); c.Output != "Interface" || c.Input != "Yeti Stereo Microphone" || c.SampleRate != 44100 || c.BufferSize != 256 {
		t.Fatalf("project override: %+v", c)
	}
	if err := m.SetProject(nil); err != nil {
		t.Fatal(err)
	}
	if c := current(t, m); c.Output != "Yeti Stereo Microphone" || c.BufferSize != 128 {
		t.Fatalf("override cleared: %+v", c)
	}
	if w := m.State().Warnings; len(w) != 0 {
		t.Fatalf("warnings: %v", w)
	}

	// An unchanged preference does not reopen (no audio dropout).
	n := f.Opens()
	if err := m.Rescan(); err != nil {
		t.Fatal(err)
	}
	if f.Opens() != n {
		t.Fatal("rescan reopened an unchanged device")
	}
}

func TestUserDefaultPersists(t *testing.T) {
	f, path := setup(t)
	m, _ := New(f, path, project.Audio{})
	want := project.Audio{Type: "CoreAudio", Input: "none", Output: "Yeti Stereo Microphone", BufferSize: 64}
	if err := m.SetUser(want); err != nil {
		t.Fatal(err)
	}
	m2, err := New(f, path, project.Audio{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(m2.user, want) {
		t.Fatalf("reloaded %+v, want %+v", m2.user, want)
	}
	if err := m2.Apply(); err != nil {
		t.Fatal(err)
	}
	if c := current(t, m2); c.Input != "" || c.Output != "Yeti Stereo Microphone" || c.BufferSize != 64 {
		t.Fatalf("after restart: %+v", c)
	}
	// Bad values are refused and leave the file alone.
	if err := m2.SetUser(project.Audio{BufferSize: 3}); err == nil {
		t.Fatal("buffer size 3 accepted")
	}
	if s, _ := LoadSettings(path); !reflect.DeepEqual(s.Audio, want) {
		t.Fatalf("file changed: %+v", s.Audio)
	}
	// A corrupt file is an error, not silently replaced.
	os.WriteFile(path, []byte("{"), 0o644)
	if _, err := New(f, path, project.Audio{}); err == nil {
		t.Fatal("corrupt settings accepted")
	}
}

func TestMissingDeviceFallsBack(t *testing.T) {
	f, path := setup(t)
	m, _ := New(f, path, project.Audio{})
	if err := m.SetUser(project.Audio{Output: "Yeti Stereo Microphone"}); err != nil {
		t.Fatal(err)
	}
	// The project was made on another machine.
	if err := m.SetProject(&project.Audio{Output: "Studio Interface", Input: "Studio Interface", Type: "ASIO"}); err != nil {
		t.Fatal(err)
	}
	st := m.State()
	if st.Current.Output != "Yeti Stereo Microphone" || st.Current.Input != "Built-in Mic" {
		t.Fatalf("fallback: %+v", st.Current)
	}
	if len(st.Warnings) != 3 || !strings.Contains(strings.Join(st.Warnings, "\n"), `output "Studio Interface"`) {
		t.Fatalf("warnings: %q", st.Warnings)
	}
}

func TestOpenFailureFallsBack(t *testing.T) {
	f, path := setup(t)
	m, _ := New(f, path, project.Audio{})
	if err := m.SetUser(project.Audio{Output: "Yeti Stereo Microphone"}); err != nil {
		t.Fatal(err)
	}
	f.BreakOutput("Interface")
	if err := m.SetProject(&project.Audio{Output: "Interface"}); err != nil {
		t.Fatalf("a fallback opened, so no error expected: %v", err)
	}
	st := m.State()
	if st.Current.Output != "Yeti Stereo Microphone" || len(st.Warnings) != 2 {
		t.Fatalf("after failure: %+v %q", st.Current, st.Warnings)
	}
	// The user default broken too: the system default.
	// The user default broken too (a changed preference forces a reopen): the system default.
	f.BreakOutput("Yeti Stereo Microphone")
	if err := m.SetProject(&project.Audio{Output: "Interface", BufferSize: 256}); err != nil {
		t.Fatal(err)
	}
	if c := m.State().Current; c.Output != "Speakers" {
		t.Fatalf("system default fallback: %+v", c)
	}
}

func TestListenerSeesChanges(t *testing.T) {
	f, path := setup(t)
	m, _ := New(f, path, project.Audio{})
	var got []State
	m.SetListener(func(s State) { got = append(got, s) })
	_ = m.Apply()
	_ = m.SetUser(project.Audio{Output: "Interface"})
	if len(got) != 2 || got[1].Current.Output != "Interface" || got[1].User.Output != "Interface" || len(got[1].Available) != 1 {
		t.Fatalf("%+v", got)
	}
}

// TestTrackInputs: the devices tracks record from are opened as extra inputs
// (one aggregate), without reopening when nothing changes.
func TestTrackInputs(t *testing.T) {
	f, path := setup(t)
	f.SetDevices([]engine.DeviceType{{
		Type:         "CoreAudio",
		Inputs:       []string{"Built-in Mic", "Yeti Stereo Microphone", "Interface"},
		Outputs:      []string{"Speakers", "Interface"},
		DefaultInput: "Built-in Mic", DefaultOutput: "Speakers",
	}})
	m, _ := New(f, path, project.Audio{})
	if err := m.Apply(); err != nil {
		t.Fatal(err)
	}

	// The default input is already open: no extras.
	if err := m.SetTrackInputs([]string{"Built-in Mic"}); err != nil {
		t.Fatal(err)
	}
	if c := current(t, m); c.Input != "Built-in Mic" || len(c.ExtraInputs) != 0 {
		t.Fatalf("one device: %+v", c)
	}
	if err := m.SetTrackInputs([]string{"Yeti Stereo Microphone", "Built-in Mic", "Interface"}); err != nil {
		t.Fatal(err)
	}
	if c := current(t, m); c.Input != "Built-in Mic" || !reflect.DeepEqual(c.ExtraInputs, []string{"Yeti Stereo Microphone", "Interface"}) {
		t.Fatalf("three devices: %+v", c)
	}
	// Same devices, another order: no reopen.
	n := f.Opens()
	if err := m.SetTrackInputs([]string{"Interface", "Yeti Stereo Microphone"}); err != nil {
		t.Fatal(err)
	}
	if err := m.Rescan(); err != nil {
		t.Fatal(err)
	}
	if f.Opens() != n {
		t.Fatal("reopened for the same devices")
	}

	// Missing devices are warned about and skipped.
	if err := m.SetTrackInputs([]string{"Yeti Stereo Microphone", "Gone"}); err != nil {
		t.Fatal(err)
	}
	st := m.State()
	if !reflect.DeepEqual(st.Current.ExtraInputs, []string{"Yeti Stereo Microphone"}) || len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "Gone") {
		t.Fatalf("missing device: %+v %v", st.Current, st.Warnings)
	}

	// No input chosen: the first track device becomes the input.
	if err := m.SetUser(project.Audio{Input: engine.NoInput}); err != nil {
		t.Fatal(err)
	}
	if c := current(t, m); c.Input != "Yeti Stereo Microphone" || len(c.ExtraInputs) != 0 {
		t.Fatalf("no input chosen: %+v", c)
	}

	// The aggregate fails: the chosen devices alone, with a warning.
	if err := m.SetUser(project.Audio{}); err != nil {
		t.Fatal(err)
	}
	f.BreakOutput("Interface") // the fake fails an aggregate with a broken member
	if err := m.SetTrackInputs([]string{"Interface"}); err != nil {
		t.Fatalf("fallback should succeed: %v", err)
	}
	st = m.State()
	if st.Current.Input != "Built-in Mic" || len(st.Current.ExtraInputs) != 0 || len(st.Warnings) < 2 {
		t.Fatalf("aggregate failed: %+v %v", st.Current, st.Warnings)
	}

	// No tracks use inputs: back to one device.
	if err := m.SetTrackInputs(nil); err != nil {
		t.Fatal(err)
	}
	if c := current(t, m); len(c.ExtraInputs) != 0 {
		t.Fatalf("no track inputs: %+v", c)
	}
}
