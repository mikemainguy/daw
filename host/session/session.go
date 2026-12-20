// Package session owns the open project: the canonical model (package project),
// its bundle on disk, and keeping the engine's Edit in step with it.
//
// Every edit goes the same way:
//
//	command → mutate a clone of the model → validate → reconcile the engine from
//	the old/new diff → commit → publish a patch (old/new diff again)
//
// So there is exactly one path from "the model changed" to "the engine and every
// client know", whatever the command was. Undo and redo (dec-x9swjte) reuse it:
// committed models are never mutated, so history is a stack of model pointers
// and undo is "transition to the previous one".
//
// Clients are thin (pri-8y5txcq): they get a snapshot, then patches that replace
// whole entities; they never compute model state.
package session

import (
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"daw/engine"
	"daw/project"
)

// Engine is the part of the engine bridge a session drives (engine.Engine
// implements it). An interface so the session can be tested without audio.
type Engine interface {
	BuildEdit(engine.EditDesc) error
	SetTempo(bpm float64, num, den int) error
	SetMetronome(on bool, level float64, recordOnly bool, countInBars int) error
	SetLowLatency(on bool, limitMs float64) error
	EffectLatency() (engine.EffectLatency, error)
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
	DetectTempo(path string, offset, length float64, beatsPerBar int, hintBPM float64) (engine.Tempo, error)
	SetTrackInput(trackID int64, d engine.InputDesc) error
	SetTrackArmed(trackID int64, armed bool) error
	SetRecordFolder(dir string) error
	Record() (startSec float64, err error)
	PollRecording() (engine.RecordState, error)
	EffectTypes() ([]engine.EffectType, error)
	SetPlugins(descs []string) error
	EffectStates() (map[int64]string, error)
	OpenEffectWindow(effectID int64) error
	SetTrackInputGain(trackID int64, gain float64) error
	EffectWindowValues() (map[int64]map[string]float64, error)
}

// Info is the session-level state clients show besides the project itself.
type Info struct {
	Path     string `json:"path"`     // bundle directory
	Untitled bool   `json:"untitled"` // never saved by the user; lives in a temp dir
	Dirty    bool   `json:"dirty"`    // edits since the last save/open
	Looping  bool   `json:"looping"`

	CanUndo   bool   `json:"canUndo"`
	CanRedo   bool   `json:"canRedo"`
	UndoLabel string `json:"undoLabel,omitempty"` // e.g. "Set Clip"
	RedoLabel string `json:"redoLabel,omitempty"`

	// Armed lists the tracks armed to record, in track order. Arming is session
	// state: not an edit, not saved, and cleared when a track loses its input.
	Armed []int64 `json:"armed"`
	// Recording is true from the record command until the pass's takes are clips.
	Recording bool `json:"recording"`
	// RecordError says why the last pass went wrong; cleared by the next one.
	RecordError string `json:"recordError,omitempty"`
	// EffectsVersion changes when the effect catalogue does (plugins scanned):
	// clients refetch /api/effects.
	EffectsVersion int `json:"effectsVersion"`
	// PluginScan reports a plugin scan in progress, e.g. "Scanning plugins 3/24".
	PluginScan string `json:"pluginScan,omitempty"`
	// Notice reports what was recovered after the daw stopped unexpectedly
	// (iss-4htgmd9); cleared when another project opens.
	Notice string `json:"notice,omitempty"`

	// EffectLatencyMs is how much each effect delays its track, by effect id
	// (only those that do). LowLatency is true while low-latency monitoring is
	// at work (a track plays its live input); SkippedEffects are the effects it
	// has switched off meanwhile (iss-frach61).
	EffectLatencyMs map[int64]float64 `json:"effectLatencyMs,omitempty"`
	LowLatency      bool              `json:"lowLatency,omitempty"`
	SkippedEffects  []int64           `json:"skippedEffects,omitempty"`
}

// maxHistory bounds the undo stack; models share nothing, so each step costs a
// full copy of the project (a few KB to a few hundred KB).
const maxHistory = 500

// step is one undo/redo entry: the model to go back (or forward) to.
type step struct {
	model *project.Project
	label string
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

	audioHook func(*project.Audio)
	// inputsHook gets the audio input devices the tracks name; inputDevs is the last list sent.
	inputsHook func([]string)
	// effectTypes is the effect catalogue: the engine's built-ins (builtinTypes)
	// and the scanned plugins (SetPlugins).
	effectTypes  []engine.EffectType
	builtinTypes []engine.EffectType
	// Crash safety (recovery.go).
	autoTimer  *time.Timer                     // a pending autosave
	statePath  string                          // remembers the open bundle across restarts
	repairTake func(path string) (bool, error) // project.RepairWAV; tests swap it
	// Plugin windows (windows.go): the undo gesture of each effect's window.
	windowGestures map[int64]*windowGesture
	inputDevs      []string

	armed map[int64]bool
	// The output is the computer's own speakers, where auto monitoring of audio
	// is off: builtInOutput is the latest news (set without the lock),
	// appliedBuiltIn what the engine's inputs were last sent with.
	builtInOutput  atomic.Bool
	appliedBuiltIn bool

	// recording mirrors info.Recording for the watcher, which polls without the
	// lock; takes collects a pass's takes until it is over.
	recording atomic.Bool
	takes     []engine.Take
	recordDir string

	undo, redo []step
	gesture    string           // gesture of the last edit; equal ones coalesce
	saved      *project.Project // the model as last saved/opened; Dirty is model != saved
}

// New starts an untitled empty project.
func New(eng Engine) (*Session, error) {
	s := &Session{eng: eng, armed: map[int64]bool{}, repairTake: project.RepairWAV}
	fx, err := eng.EffectTypes()
	if err != nil {
		return nil, fmt.Errorf("effect types: %w", err)
	}
	s.effectTypes, s.builtinTypes = fx, fx
	s.info.Looping = true
	s.info.Armed = []int64{}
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

// SetAudioHook is called (with the session lock held) with the project's device
// override whenever it changes: an edit, undo/redo, new or open. The hook copes
// with devices that are missing; it cannot fail the edit.
func (s *Session) SetAudioHook(h func(*project.Audio)) {
	s.mu.Lock()
	s.audioHook = h
	if h != nil {
		h(s.model.Audio)
	}
	s.mu.Unlock()
}

// SetInputsHook is called (with the session lock held) with the audio input
// devices the project's tracks name, in track order, whenever that list changes.
// The device manager opens them all (iss-qtpdqnd); it cannot fail the edit.
func (s *Session) SetInputsHook(h func([]string)) {
	s.mu.Lock()
	s.inputsHook = h
	s.inputDevs = nil
	s.inputsChanged()
	s.mu.Unlock()
}

// InputDevices lists the audio input devices the tracks name, once each, in track order.
func InputDevices(p *project.Project) []string {
	var out []string
	if p == nil {
		return out
	}
	for _, t := range p.Tracks {
		if t.Input != nil && t.Input.Kind == project.InputAudio && !slices.Contains(out, t.Input.Device) {
			out = append(out, t.Input.Device)
		}
	}
	return out
}

func (s *Session) inputsChanged() {
	if s.inputsHook == nil {
		return
	}
	devs := InputDevices(s.model)
	if s.inputDevs != nil && slices.Equal(devs, s.inputDevs) {
		return
	}
	if devs == nil {
		devs = []string{}
	}
	s.inputDevs = devs
	s.inputsHook(slices.Clone(devs))
}

func (s *Session) audioChanged(a, b *project.Audio) {
	if s.audioHook == nil || (a == nil && b == nil) || (a != nil && b != nil && *a == *b) {
		return
	}
	s.audioHook(b)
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
	TrackID int64        `json:"trackId,omitempty"` // a track the command created
	ClipID  int64        `json:"clipId,omitempty"`  // a clip the command created
	Tempo   *TempoResult `json:"tempo,omitempty"`   // detectTempo
}

// TempoResult is detectTempo's answer, on the project timeline.
type TempoResult struct {
	ClipID       int64     `json:"clipId"`
	BPM          float64   `json:"bpm"`
	Alternatives []float64 `json:"alternatives,omitempty"` // other readings, not ×2 or ÷2
	Downbeat     float64   `json:"downbeat"`               // a bar starts here (timeline seconds)
	Confidence   float64   `json:"confidence"`
}

// ErrUnknownCommand is returned for a command type the session does not handle.
var ErrUnknownCommand = errors.New("unknown command")

// ErrRecording refuses a command that would disturb a record pass.
var ErrRecording = errors.New("not while recording")

// whileRecording lists what may change during a record pass: nothing that
// rebuilds the engine's graph, moves the timeline or changes inputs.
var whileRecording = map[string]bool{
	"record": true, "saveProject": true, "setTrack": true, "setMaster": true, "renameProject": true,
	"setTrackEffects":  true, // values and bypass only; see setTrackEffects
	"openEffectWindow": true,
	"setInputGain":     true, // riding the level mid-take is the point
}

// Apply runs one command. Edits that fail change nothing.
func (s *Session) Apply(c Command) (Result, error) {
	if c.Type == "detectTempo" { // reads and analyzes audio: not under the lock
		return s.detectTempo(c)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.info.Recording && !whileRecording[c.Type] {
		return Result{}, fmt.Errorf("%s: %w", c.Type, ErrRecording)
	}
	switch c.Type {
	case "record":
		return Result{}, s.record()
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
	case "armTrack":
		return Result{}, s.arm(c.TrackID, c.On)
	case "openEffectWindow":
		return Result{}, s.eng.OpenEffectWindow(c.EffectID)
	case "setInputGain":
		// The device's own gain (dec-n5ev2dd): device state, not an edit, so
		// not undoable and not saved; clients see it in the input status.
		if c.InputGain == nil || math.IsNaN(*c.InputGain) {
			return Result{}, fmt.Errorf("setInputGain: inputGain 0..1 required")
		}
		return Result{}, s.eng.SetTrackInputGain(c.TrackID, max(0, min(1, *c.InputGain)))
	case "undo":
		return Result{}, s.travel(&s.undo, &s.redo, "undo")
	case "redo":
		return Result{}, s.travel(&s.redo, &s.undo, "redo")
	}
	if f, ok := edits[c.Type]; ok {
		var r Result
		err := s.edit(label(c.Type), c.Gesture, func(p *project.Project) error { var err error; r, err = f(s, p, c); return err })
		return r, err
	}
	return Result{}, fmt.Errorf("%w %q", ErrUnknownCommand, c.Type)
}

// edit applies mutate to a clone and, if the result is valid and the engine
// accepts it, commits and publishes it as one undo step. Consecutive edits with
// the same non-empty gesture (one fader or clip drag) share one step.
func (s *Session) edit(label, gesture string, mutate func(p *project.Project) error) error {
	old := s.model
	next := old.Clone()
	if err := mutate(next); err != nil {
		return err
	}
	if err := next.Validate(); err != nil {
		return err
	}
	patch, err := s.transition(next)
	if err != nil || patch == nil {
		return err
	}
	if gesture == "" || gesture != s.gesture || len(s.undo) == 0 {
		s.undo = append(s.undo, step{old, label})
		if len(s.undo) > maxHistory {
			s.undo = slices.Delete(s.undo, 0, len(s.undo)-maxHistory)
		}
	}
	s.gesture = gesture
	s.redo = nil
	s.publishEdit(patch)
	return nil
}

// travel moves one step through history: pops from, pushes the current model on
// to, and transitions the engine and clients like any edit.
func (s *Session) travel(from, to *[]step, what string) error {
	if len(*from) == 0 {
		return fmt.Errorf("nothing to %s", what)
	}
	st := (*from)[len(*from)-1]
	cur := s.model
	patch, err := s.transition(st.model)
	if err != nil {
		return err
	}
	*from = (*from)[:len(*from)-1]
	*to = append(*to, step{cur, st.label})
	s.gesture = "" // a later drag starts a fresh step
	if patch == nil {
		patch = &Patch{} // identical models: still publish the history change
	}
	s.publishEdit(patch)
	return nil
}

// transition makes next the model, reconciling the engine; a nil patch means no
// change. On error nothing changed.
func (s *Session) transition(next *project.Project) (*Patch, error) {
	patch := Diff(s.model, next)
	if patch.Empty() {
		return nil, nil
	}
	if err := s.reconcile(s.model, next); err != nil {
		return nil, err
	}
	prev := s.model
	s.model = next
	s.audioChanged(prev.Audio, next.Audio)
	s.inputsChanged()
	s.pruneArmed()
	return patch, nil
}

// publishEdit stamps and sends a model patch with fresh info.
func (s *Session) publishEdit(patch *Patch) {
	s.info.Dirty = s.model != s.saved
	s.autosaveLater()
	s.version++
	s.refreshHistoryInfo()
	info := s.info
	patch.Type, patch.Prev, patch.Version, patch.Info = "patch", s.version-1, s.version, &info
	s.publish(patch)
}

func (s *Session) refreshHistoryInfo() {
	s.info.CanUndo, s.info.CanRedo = len(s.undo) > 0, len(s.redo) > 0
	s.info.UndoLabel, s.info.RedoLabel = "", ""
	if s.info.CanUndo {
		s.info.UndoLabel = s.undo[len(s.undo)-1].label
	}
	if s.info.CanRedo {
		s.info.RedoLabel = s.redo[len(s.redo)-1].label
	}
}

// label turns a command type into a menu label: "setTrack" → "Set Track".
func label(typ string) string {
	var b strings.Builder
	for i, r := range typ {
		switch {
		case i == 0:
			b.WriteRune(unicode.ToUpper(r))
		case unicode.IsUpper(r):
			b.WriteByte(' ')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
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
	s.armed = map[int64]bool{}
	if err := s.buildEdit(p, dir); err != nil {
		return err
	}
	if s.model != nil && s.info.Path != dir {
		if s.info.Untitled {
			removeUntitled(s.info.Path) // its unsaved edits are abandoned
		} else if err := s.flushAutosaveLocked(); err != nil {
			log.Printf("autosave: %v", err) // unsaved edits stay recoverable
		}
	}
	s.info.Notice = ""
	var prevAudio *project.Audio
	if s.model != nil {
		prevAudio = s.model.Audio
	}
	s.model, s.saved = p, p
	s.audioChanged(prevAudio, p.Audio)
	s.inputsChanged()
	s.pruneArmed()
	s.undo, s.redo, s.gesture = nil, nil, ""
	s.refreshHistoryInfo()
	s.info.Path, s.info.Untitled, s.info.Dirty = dir, untitled, false
	s.writeStateLocked()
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
	return s.openBundle(dir, false)
}

func (s *Session) save() error {
	if s.info.Untitled {
		return errors.New("project has never been saved: use saveProjectAs")
	}
	if err := project.Save(s.info.Path, s.withPluginStates(s.model)); err != nil {
		return err
	}
	s.saved = s.model
	s.info.Dirty = false
	if err := s.flushAutosaveLocked(); err != nil {
		log.Printf("autosave: %v", err)
	}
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
		// Every source history can reach, so undo still has its audio afterwards.
		for _, src := range s.historySources() {
			if err := project.CopySource(s.info.Path, dest, src); err != nil {
				return err
			}
		}
	}
	if err := project.Save(dest, s.withPluginStates(s.model)); err != nil {
		return err
	}
	s.saved = s.model
	old, wasUntitled := s.info.Path, s.info.Untitled
	s.info.Path, s.info.Untitled, s.info.Dirty = dest, false, false
	if dest != old {
		s.repointClips()
		if wasUntitled {
			removeUntitled(old)
		} else if err := project.RemoveAutosave(old); err != nil {
			log.Printf("autosave: %v", err) // those changes are saved in dest now
		}
	}
	if err := s.flushAutosaveLocked(); err != nil {
		log.Printf("autosave: %v", err)
	}
	s.writeStateLocked()
	s.publishInfo()
	return nil
}

func (s *Session) historySources() []string {
	seen := map[string]bool{}
	var out []string
	add := func(p *project.Project) {
		for _, src := range p.Sources() {
			if !seen[src] {
				seen[src] = true
				out = append(out, src)
			}
		}
	}
	add(s.model)
	for _, st := range s.undo {
		add(st.model)
	}
	for _, st := range s.redo {
		add(st.model)
	}
	return out
}

// repointClips makes the engine play every clip from the current bundle (after
// save-as moved it), clip by clip so playback continues; on failure it rebuilds.
func (s *Session) repointClips() {
	for _, t := range s.model.Tracks {
		for _, c := range t.Clips {
			d := clipDesc(&c, t.ID, s.info.Path)
			if s.eng.RemoveClip(c.ID) != nil || s.eng.AddClip(d) != nil {
				_ = s.buildEdit(s.model, s.info.Path)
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
func (s *Session) editDesc(p *project.Project, dir string) engine.EditDesc {
	d := engine.EditDesc{
		TempoBPM: p.TempoBPM, TimeSigNum: p.TimeSig.Num, TimeSigDen: p.TimeSig.Den,
		MasterGainDB: float32(p.Master.GainDB),
	}
	for _, t := range p.Tracks {
		d.Tracks = append(d.Tracks, s.trackDesc(&t))
		for _, c := range t.Clips {
			d.Clips = append(d.Clips, clipDesc(&c, t.ID, dir))
		}
	}
	return d
}

// buildEdit replaces the engine's Edit with p, then gives its tracks their
// inputs and arm state (a new Edit starts with none).
func (s *Session) buildEdit(p *project.Project, dir string) error {
	if err := s.eng.BuildEdit(s.editDesc(p, dir)); err != nil {
		return err
	}
	if err := setMetronome(s.eng, p.Metronome); err != nil {
		return err
	}
	if err := setMonitoring(s.eng, p.Monitoring); err != nil {
		return err
	}
	return s.applyInputs(p)
}

func setMonitoring(e Engine, m project.Monitoring) error {
	return e.SetLowLatency(!m.KeepSlowEffects, m.Limit())
}

func setMetronome(e Engine, m project.Metronome) error {
	return e.SetMetronome(m.On, m.ClickLevel(), m.RecordOnly, m.CountInBars)
}

// applyInputs sends every track's input and arm state.
func (s *Session) applyInputs(p *project.Project) error {
	for i := range p.Tracks {
		t := &p.Tracks[i]
		if t.Input == nil {
			continue
		}
		if err := s.eng.SetTrackInput(t.ID, inputDesc(t.Input, s.appliedBuiltIn)); err != nil {
			return err
		}
		if s.armed[t.ID] {
			if err := s.eng.SetTrackArmed(t.ID, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// arm arms or disarms a track; only a track with an input can be armed.
func (s *Session) arm(id int64, on bool) error {
	t, _ := s.model.Track(id)
	if t == nil {
		return errNoTrack(id)
	}
	if on && t.Input == nil {
		return fmt.Errorf("track %d has no input to record from", id)
	}
	if s.armed[id] == on {
		return nil
	}
	if err := s.eng.SetTrackArmed(id, on); err != nil {
		return err
	}
	if on {
		s.armed[id] = true
	} else {
		delete(s.armed, id)
	}
	s.refreshArmedInfo()
	s.publishInfo()
	return nil
}

// pruneArmed disarms tracks that are gone or lost their input (the engine has
// already dropped them) and refreshes Info.Armed.
func (s *Session) pruneArmed() {
	for id := range s.armed {
		if t, _ := s.model.Track(id); t == nil || t.Input == nil {
			delete(s.armed, id)
		}
	}
	s.refreshArmedInfo()
}

func (s *Session) refreshArmedInfo() {
	s.info.Armed = []int64{}
	for _, t := range s.model.Tracks {
		if s.armed[t.ID] {
			s.info.Armed = append(s.info.Armed, t.ID)
		}
	}
}

// SetBuiltInOutput tells the session whether the output device is the
// computer's own speakers, where automatic monitoring of a microphone would feed
// back. It may be called with the session lock held (the device listener runs
// inside the audio hook), so the inputs are re-sent from another goroutine.
func (s *Session) SetBuiltInOutput(on bool) {
	s.builtInOutput.Store(on)
	go s.syncMonitoring()
}

// syncMonitoring re-sends the inputs whose monitoring depends on the output.
func (s *Session) syncMonitoring() {
	s.mu.Lock()
	defer s.mu.Unlock()
	on := s.builtInOutput.Load()
	if s.appliedBuiltIn == on {
		return
	}
	s.appliedBuiltIn = on
	for i := range s.model.Tracks {
		t := &s.model.Tracks[i]
		if t.Input != nil && t.Input.Kind == project.InputAudio && (t.Input.Monitor == "" || t.Input.Monitor == project.MonitorAuto) {
			_ = s.eng.SetTrackInput(t.ID, inputDesc(t.Input, on))
		}
	}
}

// inputDesc maps a model input to the engine's. Automatic monitoring means
// "while armed" for audio, except on the computer's own speakers (feedback);
// MIDI makes no feedback and is useless unheard, so it always monitors.
func inputDesc(in *project.Input, builtInOutput bool) engine.InputDesc {
	if in == nil {
		return engine.InputDesc{Kind: engine.InputNone}
	}
	d := engine.InputDesc{Device: in.Device, FirstChannel: in.Channel, NumChannels: in.Channels}
	auto := in.Monitor == "" || in.Monitor == project.MonitorAuto
	switch in.Kind {
	case project.InputMIDI:
		d.Kind, d.FirstChannel, d.NumChannels = engine.InputMIDI, 0, 0
		d.Monitor = engine.MonitorOn
		if in.Monitor == project.MonitorOff {
			d.Monitor = engine.MonitorOff
		}
		return d
	default:
		d.Kind = engine.InputAudio
	}
	switch {
	case in.Monitor == project.MonitorOn:
		d.Monitor = engine.MonitorOn
	case in.Monitor == project.MonitorOff || (auto && builtInOutput):
		d.Monitor = engine.MonitorOff
	default:
		d.Monitor = engine.MonitorAuto
	}
	return d
}

// trackDesc describes a track's mixer and effects for the engine. An effect
// whose plugin is not (or no longer) scanned is left out: the project keeps it
// and the track plays without it.
func (s *Session) trackDesc(t *project.Track) engine.TrackDesc {
	d := engine.TrackDesc{ID: t.ID, GainDB: float32(t.GainDB), Pan: float32(t.Pan), Mute: t.Mute, Solo: t.Solo}
	for _, e := range t.Effects {
		if s.effectType(e.Type) == nil {
			continue
		}
		d.Effects = append(d.Effects, engine.EffectDesc{ID: e.ID, Type: e.Type, Bypass: e.Bypass, Params: e.Params, State: e.State})
	}
	return d
}

func (s *Session) effectType(typ string) *engine.EffectType {
	if i := slices.IndexFunc(s.effectTypes, func(t engine.EffectType) bool { return t.Type == typ }); i >= 0 {
		return &s.effectTypes[i]
	}
	return nil
}

// SetPlugins adds scanned plugins to the effect catalogue (and the engine), and
// loads effects that were waiting for them.
func (s *Session) SetPlugins(list []engine.ScannedPlugin) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	descs := make([]string, 0, len(list))
	types := slices.Clone(s.builtinTypes)
	for _, p := range list {
		descs = append(descs, p.Desc)
		types = append(types, engine.PluginEffectType(p))
	}
	if err := s.eng.SetPlugins(descs); err != nil {
		return err
	}
	before := s.effectTypes
	s.effectTypes = types
	s.info.EffectsVersion++
	// Tracks whose plugin effects just became loadable get them now.
	var errs []error
	for i := range s.model.Tracks {
		t := &s.model.Tracks[i]
		for _, e := range t.Effects {
			if !slices.ContainsFunc(before, func(ty engine.EffectType) bool { return ty.Type == e.Type }) && s.effectType(e.Type) != nil {
				errs = append(errs, s.eng.SetTrack(s.trackDesc(t)))
				break
			}
		}
	}
	s.publishInfo()
	return errors.Join(errs...)
}

// SetPluginScan shows a plugin scan's progress ("" when none is running).
func (s *Session) SetPluginScan(status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.info.PluginScan != status {
		s.info.PluginScan = status
		s.publishInfo()
	}
}

// withPluginStates is p with its plugin effects' current state, for saving; p
// itself if there are none. The model in memory keeps the state it loaded with.
func (s *Session) withPluginStates(p *project.Project) *project.Project {
	has := false
	for _, t := range p.Tracks {
		for _, e := range t.Effects {
			has = has || strings.HasPrefix(e.Type, engine.PluginPrefix)
		}
	}
	if !has {
		return p
	}
	states, err := s.eng.EffectStates()
	if err != nil {
		log.Printf("plugin state: %v (saving the state they loaded with)", err)
		return p
	}
	q := p.Clone()
	for i := range q.Tracks {
		for j := range q.Tracks[i].Effects {
			if st, ok := states[q.Tracks[i].Effects[j].ID]; ok {
				q.Tracks[i].Effects[j].State = st
			}
		}
	}
	return q
}

// EffectTypes is the effect catalogue tracks can use.
func (s *Session) EffectTypes() []engine.EffectType {
	return slices.Clone(s.effectTypes)
}

func clipDesc(c *project.Clip, trackID int64, dir string) engine.ClipDesc {
	return engine.ClipDesc{
		ID: c.ID, TrackID: trackID, Path: project.SourcePath(dir, c.Source),
		StartSec: c.Start, OffsetSec: c.Offset, LengthSec: c.Length, GainDB: float32(c.GainDB),
		Layer: c.Layer,
	}
}
