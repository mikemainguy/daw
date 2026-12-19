// Package session owns the open project: the canonical model (package project),
// its bundle on disk, and keeping the engine's Edit in step with it.
//
// Every edit goes the same way:
//
//	command → mutate a clone of the model → validate → reconcile the engine from
//	the old/new diff → commit → publish a patch (old/new diff again)
//
// So there is exactly one path from "the model changed" to "the engine and every
// client know", whatever the command was. Undo (dec-x9swjte) reuses it.
//
// Clients are thin (pri-8y5txcq): they get a snapshot, then patches that replace
// whole entities; they never compute model state.
package session

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"daw/engine"
	"daw/project"
)

// Engine is the part of the engine bridge a session drives (engine.Engine
// implements it). An interface so the session can be tested without audio.
type Engine interface {
	BuildEdit(engine.EditDesc) error
	SetTempo(bpm float64, num, den int) error
	SetMasterGainDB(db float32) error
	AddTrack(t engine.TrackDesc, index int) error
	RemoveTrack(id int64) error
	MoveTrack(id int64, index int) error
	SetTrack(engine.TrackDesc) error
	AddClip(engine.ClipDesc) error
	SetClip(engine.ClipDesc) error
	RemoveClip(id int64) error
	SetLoopRange(startSec, endSec float64) error
	SetLooping(on bool) error
	AudioFileInfo(path string) (engine.AudioInfo, error)
}

// Info is the session-level state clients show besides the project itself.
type Info struct {
	Path     string `json:"path"`     // bundle directory
	Untitled bool   `json:"untitled"` // never saved by the user; lives in a temp dir
	Dirty    bool   `json:"dirty"`    // edits since the last save/open
	Looping  bool   `json:"looping"`
}

// Snapshot is the whole state; sent on connect, open/new, and resync.
type Snapshot struct {
	Type    string           `json:"type"` // "project"
	Version uint64           `json:"version"`
	Info    Info             `json:"info"`
	Project *project.Project `json:"project"`
}

// Listener receives every published message (*Snapshot or *Patch), in order,
// while the session lock is held: keep it quick (e.g. queue and return).
type Listener func(msg any)

type Session struct {
	eng Engine

	mu       sync.Mutex
	model    *project.Project
	version  uint64
	info     Info
	listener Listener
}

// New starts an untitled empty project.
func New(eng Engine) (*Session, error) {
	s := &Session{eng: eng}
	s.info.Looping = true
	if err := s.newProject("Untitled"); err != nil {
		return nil, err
	}
	return s, nil
}

// SetListener installs the publisher. Call before serving clients.
func (s *Session) SetListener(l Listener) {
	s.mu.Lock()
	s.listener = l
	s.mu.Unlock()
}

// Snapshot returns the current state (a deep copy).
func (s *Session) Snapshot() *Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

func (s *Session) snapshotLocked() *Snapshot {
	return &Snapshot{Type: "project", Version: s.version, Info: s.info, Project: s.model.Clone()}
}

// SourcePath resolves a clip source of the open project to a file path, rejecting
// anything that is not a valid bundle-relative source.
func (s *Session) SourcePath(source string) (string, error) {
	if err := project.CheckSource(source); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return project.SourcePath(s.info.Path, source), nil
}

// Result is what a command returns to its sender.
type Result struct {
	TrackID int64 `json:"trackId,omitempty"` // a track the command created
	ClipID  int64 `json:"clipId,omitempty"`  // a clip the command created
}

// ErrUnknownCommand is returned for a command type the session does not handle.
var ErrUnknownCommand = errors.New("unknown command")

// Apply runs one command. Edits that fail change nothing.
func (s *Session) Apply(c Command) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch c.Type {
	case "newProject":
		name := "Untitled"
		if c.Name != nil && strings.TrimSpace(*c.Name) != "" {
			name = strings.TrimSpace(*c.Name)
		}
		return Result{}, s.newProject(name)
	case "openProject":
		return Result{}, s.openProject(c.Path)
	case "saveProject":
		return Result{}, s.save()
	case "saveProjectAs":
		return Result{}, s.saveAs(c.Path)
	case "loop":
		if err := s.eng.SetLooping(c.On); err != nil {
			return Result{}, err
		}
		s.info.Looping = c.On
		s.publishInfo()
		return Result{}, nil
	}
	if f, ok := edits[c.Type]; ok {
		var r Result
		err := s.edit(func(p *project.Project) error { var err error; r, err = f(s, p, c); return err })
		return r, err
	}
	return Result{}, fmt.Errorf("%w %q", ErrUnknownCommand, c.Type)
}

// edit applies mutate to a clone and, if the result is valid and the engine
// accepts it, commits and publishes it.
func (s *Session) edit(mutate func(p *project.Project) error) error {
	old := s.model
	next := old.Clone()
	if err := mutate(next); err != nil {
		return err
	}
	if err := next.Validate(); err != nil {
		return err
	}
	patch := Diff(old, next)
	if patch.Empty() {
		return nil
	}
	if err := s.reconcile(old, next); err != nil {
		return err
	}
	s.model = next
	s.info.Dirty = true
	s.version++
	patch.Type, patch.Prev, patch.Version, patch.Info = "patch", s.version-1, s.version, &s.info
	s.publish(patch)
	return nil
}

func (s *Session) publish(msg any) {
	if s.listener != nil {
		s.listener(msg)
	}
}

// publishInfo sends an info-only change as an empty patch.
func (s *Session) publishInfo() {
	s.version++
	info := s.info
	s.publish(&Patch{Type: "patch", Prev: s.version - 1, Version: s.version, Info: &info})
}

// install replaces the whole session: model, bundle and engine Edit.
func (s *Session) install(p *project.Project, dir string, untitled bool) error {
	if err := s.eng.BuildEdit(editDesc(p, dir)); err != nil {
		return err
	}
	if s.model != nil && s.info.Untitled && s.info.Path != dir {
		removeUntitled(s.info.Path) // its unsaved edits are abandoned
	}
	s.model = p
	s.info.Path, s.info.Untitled, s.info.Dirty = dir, untitled, false
	s.syncLoop(p.Length())
	s.version++
	s.publish(s.snapshotLocked())
	return nil
}

func (s *Session) newProject(name string) error {
	dir, err := os.MkdirTemp("", "untitled-*"+project.BundleExt)
	if err != nil {
		return err
	}
	p := project.New(name)
	if err := project.Save(dir, p); err != nil {
		return err
	}
	return s.install(p, dir, true)
}

func (s *Session) openProject(dir string) error {
	if dir == "" {
		return errors.New("openProject: no path")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	p, err := project.Open(dir)
	if err != nil {
		return err // includes *project.MissingAudioError; relinking is future work
	}
	return s.install(p, dir, false)
}

func (s *Session) save() error {
	if s.info.Untitled {
		return errors.New("project has never been saved: use saveProjectAs")
	}
	if err := project.Save(s.info.Path, s.model); err != nil {
		return err
	}
	s.info.Dirty = false
	s.publishInfo()
	return nil
}

// saveAs writes the project and its audio to a new bundle and switches to it.
func (s *Session) saveAs(dest string) error {
	if dest == "" {
		return errors.New("saveProjectAs: no path")
	}
	if !strings.HasSuffix(dest, project.BundleExt) {
		dest += project.BundleExt
	}
	dest, err := filepath.Abs(dest)
	if err != nil {
		return err
	}
	if dest != s.info.Path {
		if entries, err := os.ReadDir(dest); err == nil && len(entries) > 0 {
			return fmt.Errorf("%s already exists and is not empty", dest)
		}
		for _, src := range s.model.Sources() {
			if err := project.CopySource(s.info.Path, dest, src); err != nil {
				return err
			}
		}
	}
	if err := project.Save(dest, s.model); err != nil {
		return err
	}
	old, wasUntitled := s.info.Path, s.info.Untitled
	s.info.Path, s.info.Untitled, s.info.Dirty = dest, false, false
	if dest != old {
		s.repointClips()
		if wasUntitled {
			removeUntitled(old)
		}
	}
	s.publishInfo()
	return nil
}

// repointClips makes the engine play every clip from the current bundle (after
// save-as moved it), clip by clip so playback continues; on failure it rebuilds.
func (s *Session) repointClips() {
	for _, t := range s.model.Tracks {
		for _, c := range t.Clips {
			d := clipDesc(&c, t.ID, s.info.Path)
			if s.eng.RemoveClip(c.ID) != nil || s.eng.AddClip(d) != nil {
				_ = s.eng.BuildEdit(editDesc(s.model, s.info.Path))
				s.syncLoop(s.model.Length())
				return
			}
		}
	}
}

// removeUntitled deletes an abandoned untitled bundle; only ever one we created
// in the temp directory.
func removeUntitled(dir string) {
	tmp, err := filepath.Abs(os.TempDir())
	if err == nil && strings.HasPrefix(dir, tmp+string(filepath.Separator)) &&
		strings.HasPrefix(filepath.Base(dir), "untitled-") && strings.HasSuffix(dir, project.BundleExt) {
		_ = os.RemoveAll(dir)
	}
}

// syncLoop keeps the loop range on the whole project.
func (s *Session) syncLoop(length float64) {
	if length > 0 {
		_ = s.eng.SetLoopRange(0, length)
	}
	_ = s.eng.SetLooping(s.info.Looping)
}

// editDesc describes a whole project for BuildEdit.
func editDesc(p *project.Project, dir string) engine.EditDesc {
	d := engine.EditDesc{
		TempoBPM: p.TempoBPM, TimeSigNum: p.TimeSig.Num, TimeSigDen: p.TimeSig.Den,
		MasterGainDB: float32(p.Master.GainDB),
	}
	for _, t := range p.Tracks {
		d.Tracks = append(d.Tracks, trackDesc(&t))
		for _, c := range t.Clips {
			d.Clips = append(d.Clips, clipDesc(&c, t.ID, dir))
		}
	}
	return d
}

func trackDesc(t *project.Track) engine.TrackDesc {
	return engine.TrackDesc{ID: t.ID, GainDB: float32(t.GainDB), Pan: float32(t.Pan), Mute: t.Mute, Solo: t.Solo}
}

func clipDesc(c *project.Clip, trackID int64, dir string) engine.ClipDesc {
	return engine.ClipDesc{
		ID: c.ID, TrackID: trackID, Path: project.SourcePath(dir, c.Source),
		StartSec: c.Start, OffsetSec: c.Offset, LengthSec: c.Length, GainDB: float32(c.GainDB),
	}
}
