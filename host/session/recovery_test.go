package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"daw/internal/fakeengine"
	"daw/project"
)

// restart is a fresh daw process: a new engine and session that know only the
// state file.
func restart(t *testing.T, state string) (*Session, *fakeengine.Engine) {
	t.Helper()
	f := fakeengine.New()
	s, err := New(f)
	if err != nil {
		t.Fatal(err)
	}
	s.repairTake = func(string) (bool, error) { return false, nil } // fake takes are not WAVs
	s.SetStatePath(state)
	return s, f
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

// TestCrashMidTake: the daw dies during a pass; on restart the unsaved edits and
// the take come back, each as one undo step (iss-4htgmd9).
func TestCrashMidTake(t *testing.T) {
	state := filepath.Join(t.TempDir(), "session.json")
	s, f, _ := newSession(t)
	s.repairTake = func(string) (bool, error) { return false, nil }
	s.SetStatePath(state)
	if ok, err := s.RecoverLast(); ok || err != nil { // first run: nothing to recover
		t.Fatalf("first run: %v %v", ok, err)
	}
	dir := s.info.Path

	tr := apply(t, s, Command{Type: "addTrack", Name: ptr("Vox")}).TrackID
	apply(t, s, Command{Type: "setTrackEffects", TrackID: tr, Effects: []project.Effect{{Type: "reverb"}}})
	mic := project.Input{Kind: project.InputAudio, Device: "Yeti", Channels: 1}
	apply(t, s, Command{Type: "setTrackInput", TrackID: tr, Input: &mic})
	must(t, f.SetPosition(4))
	apply(t, s, Command{Type: "record"})
	if !exists(filepath.Join(dir, project.AutosaveName)) || !exists(filepath.Join(dir, project.JournalName)) {
		t.Fatal("a pass must start with the autosave and journal on disk")
	}
	f.Crash() // and the process is gone: no stop, no flush, no cleanup

	s2, f2 := restart(t, state)
	ok, err := s2.RecoverLast()
	if err != nil || !ok {
		t.Fatalf("RecoverLast: %v %v", ok, err)
	}
	if s2.info.Path != dir || !s2.info.Untitled || !s2.info.Dirty {
		t.Fatalf("reopened %+v", s2.info)
	}
	got, _ := s2.model.Track(tr)
	if got == nil || got.Name != "Vox" || len(got.Effects) != 1 || len(got.Clips) != 1 {
		t.Fatalf("recovered track %+v", got)
	}
	cl := got.Clips[0]
	if cl.Start != 4 || cl.Length != 0.5 || !strings.Contains(cl.Name, "recovered") || f2.Clips[cl.ID].Path == "" {
		t.Fatalf("recovered clip %+v (engine %+v)", cl, f2.Clips[cl.ID])
	}
	if !strings.Contains(s2.info.Notice, "1 take") || !strings.Contains(s2.info.Notice, "unsaved changes") {
		t.Fatalf("notice %q", s2.info.Notice)
	}
	if exists(filepath.Join(dir, project.JournalName)) {
		t.Fatal("journal left behind")
	}
	if s2.info.UndoLabel != "Recover Takes" {
		t.Fatalf("undo label %q", s2.info.UndoLabel)
	}
	apply(t, s2, Command{Type: "undo"})
	apply(t, s2, Command{Type: "undo"})
	if len(s2.model.Tracks) != 0 || s2.info.Dirty {
		t.Fatalf("undoing recovery should reach the saved project: %+v", s2.model.Tracks)
	}
	must(t, s2.FlushAutosave())
	if exists(filepath.Join(dir, project.AutosaveName)) {
		t.Fatal("autosave kept for an unchanged project")
	}

	// Nothing left to recover: a restart opens a fresh project and deletes the
	// untouched scratch bundle.
	s3, _ := restart(t, state)
	if ok, err := s3.RecoverLast(); ok || err != nil {
		t.Fatalf("second recovery: %v %v", ok, err)
	}
	if exists(dir) {
		t.Fatal("untouched untitled bundle kept")
	}
}

// TestAutosave: edits reach autosave.json shortly after, Save removes it, and
// project.json changes only on Save.
func TestAutosave(t *testing.T) {
	s, _, _ := newSession(t)
	dest := filepath.Join(t.TempDir(), "Song"+project.BundleExt)
	apply(t, s, Command{Type: "saveProjectAs", Path: dest})
	before, _ := os.ReadFile(filepath.Join(dest, project.FileName))
	auto := filepath.Join(dest, project.AutosaveName)

	apply(t, s, Command{Type: "addTrack", Name: ptr("Drums")})
	deadline := time.Now().Add(3 * autosaveDelay)
	for !exists(auto) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	a, err := project.OpenAutosave(dest)
	if err != nil || a == nil || len(a.Tracks) != 1 {
		t.Fatalf("autosave %+v %v", a, err)
	}
	if now, _ := os.ReadFile(filepath.Join(dest, project.FileName)); string(now) != string(before) {
		t.Fatal("project.json changed without Save")
	}
	apply(t, s, Command{Type: "saveProject"})
	if exists(auto) {
		t.Fatal("Save kept the autosave")
	}
	// Reopening a project with an autosave recovers it as one undo step.
	apply(t, s, Command{Type: "setTrack", TrackID: s.model.Tracks[0].ID, Mute: ptr(true)})
	must(t, s.FlushAutosave())
	apply(t, s, Command{Type: "newProject"})
	if !exists(auto) {
		t.Fatal("leaving a project dropped its unsaved changes")
	}
	apply(t, s, Command{Type: "openProject", Path: dest})
	if !s.model.Tracks[0].Mute || s.info.UndoLabel != "Recover Unsaved Changes" || s.info.Notice == "" {
		t.Fatalf("reopen: %+v %+v", s.model.Tracks[0], s.info)
	}
	apply(t, s, Command{Type: "undo"})
	if s.model.Tracks[0].Mute {
		t.Fatal("undo did not return to the saved project")
	}
}
