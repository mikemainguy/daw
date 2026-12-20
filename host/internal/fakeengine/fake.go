// Package fakeengine is an in-memory stand-in for the engine bridge, for tests of
// everything above the engine (session, server) without an audio device.
package fakeengine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"daw/engine"
	"daw/project"
)

// Engine mirrors the real shim's semantics (IDs chosen by the caller, index
// among audio tracks, removing a track removes its clips) so tests can check
// that the engine always ends up holding exactly the model.
type Engine struct {
	Plugins    []string                     // descriptions given to SetPlugins; a plugin effect's type is engine.PluginPrefix+desc
	Windows    map[int64]map[string]float64 // open plugin windows: effect id -> their values
	InputGains map[int64]float64            // SetTrackInputGain, by track
	Metronome  project.Metronome            // the last SetMetronome (Level is what was sent)
	LowLatency [2]float64                   // the last SetLowLatency: on (1/0), limit ms
	// What EffectLatency reports: delay by effect id, skipped effects, active.
	Latency          map[int64]float64
	Skipped          []int64
	LowLatencyActive bool
	TempoResult      *engine.Tempo // what DetectTempo answers
	TempoCall        []any         // DetectTempo's last arguments
	Order            []int64
	Tracks           map[int64]engine.TrackDesc
	Clips            map[int64]engine.ClipDesc
	Tempo            [3]float64
	Master           float32
	Loop             [2]float64
	Calls            []string
	FailOn           string // method name that returns an error
	// Inputs and Armed mirror the shim's per-track input wishes.
	Inputs map[int64]engine.InputDesc
	Armed  map[int64]bool

	mu        sync.Mutex // guards everything: the poller reads while edits write
	available []engine.DeviceType
	current   engine.DeviceInfo
	broken    map[string]bool
	opens     int
	Playing   bool
	Pos       float64
	Looping   bool

	// Recording: Record starts a pass, Stop writes a RecordMs-long take per armed
	// audio track into the folder, and the next PollRecording hands them over.
	RecordMs     uint32
	recordFolder string
	recording    bool
	recordStart  float64
	takes        []engine.Take
	takeSeq      int
	interrupted  bool
}

// New returns an empty fake engine.
func New() *Engine {
	return &Engine{Tracks: map[int64]engine.TrackDesc{}, Clips: map[int64]engine.ClipDesc{},
		Inputs: map[int64]engine.InputDesc{}, Armed: map[int64]bool{}, RecordMs: 500}
}

// ErrRefused is what a method named in FailOn returns.
var ErrRefused = errors.New("fake engine refused")

// call records a call; the caller holds f.mu.
func (f *Engine) call(name string) error {
	f.Calls = append(f.Calls, name)
	if f.FailOn == name {
		return ErrRefused
	}
	return nil
}

func (f *Engine) BuildEdit(d engine.EditDesc) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("BuildEdit"); err != nil {
		return err
	}
	f.Order, f.Tracks, f.Clips = nil, map[int64]engine.TrackDesc{}, map[int64]engine.ClipDesc{}
	f.Inputs, f.Armed = map[int64]engine.InputDesc{}, map[int64]bool{} // a new Edit forgets inputs
	f.Tempo = [3]float64{d.TempoBPM, float64(d.TimeSigNum), float64(d.TimeSigDen)}
	f.Master = d.MasterGainDB
	for _, t := range d.Tracks {
		if err := f.checkEffects(t.Effects); err != nil {
			return err
		}
		f.Order = append(f.Order, t.ID)
		f.Tracks[t.ID] = t
	}
	for _, c := range d.Clips {
		if _, ok := f.Tracks[c.TrackID]; !ok {
			return engine.ErrBadArg
		}
		f.Clips[c.ID] = c
	}
	return nil
}
func (f *Engine) SetTempo(bpm float64, num, den int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Tempo = [3]float64{bpm, float64(num), float64(den)}
	return f.call("SetTempo")
}
func (f *Engine) SetMetronome(on bool, level float64, recordOnly bool, countInBars int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Metronome = project.Metronome{On: on, Level: level, RecordOnly: recordOnly, CountInBars: countInBars}
	return f.call("SetMetronome")
}
func (f *Engine) SetLowLatency(on bool, limitMs float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.LowLatency = [2]float64{0, limitMs}
	if on {
		f.LowLatency[0] = 1
	}
	return f.call("SetLowLatency")
}
func (f *Engine) EffectLatency() (engine.EffectLatency, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("EffectLatency"); err != nil {
		return engine.EffectLatency{}, err
	}
	return engine.EffectLatency{Seconds: maps.Clone(f.Latency), Skipped: slices.Clone(f.Skipped), Active: f.LowLatencyActive}, nil
}
func (f *Engine) SetMasterGainDB(db float32) error {
	f.Master = db
	return f.call("SetMasterGainDB")
}
func (f *Engine) AddTrack(t engine.TrackDesc, index int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("AddTrack"); err != nil {
		return err
	}
	if _, ok := f.Tracks[t.ID]; ok {
		return engine.ErrBadArg
	}
	if err := f.checkEffects(t.Effects); err != nil {
		return err
	}
	if index < 0 || index > len(f.Order) {
		index = len(f.Order)
	}
	f.Order = slices.Insert(f.Order, index, t.ID)
	f.Tracks[t.ID] = t
	return nil
}
func (f *Engine) RemoveTrack(id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("RemoveTrack"); err != nil {
		return err
	}
	if _, ok := f.Tracks[id]; !ok {
		return engine.ErrBadArg
	}
	delete(f.Tracks, id)
	delete(f.Inputs, id)
	delete(f.Armed, id)
	f.Order = slices.DeleteFunc(f.Order, func(x int64) bool { return x == id })
	for cid, c := range f.Clips {
		if c.TrackID == id {
			delete(f.Clips, cid)
		}
	}
	return nil
}
func (f *Engine) MoveTrack(id int64, index int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("MoveTrack"); err != nil {
		return err
	}
	if _, ok := f.Tracks[id]; !ok {
		return engine.ErrBadArg
	}
	f.Order = slices.DeleteFunc(f.Order, func(x int64) bool { return x == id })
	if index < 0 || index > len(f.Order) {
		index = len(f.Order)
	}
	f.Order = slices.Insert(f.Order, index, id)
	return nil
}
func (f *Engine) SetTrack(t engine.TrackDesc) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("SetTrack"); err != nil {
		return err
	}
	if _, ok := f.Tracks[t.ID]; !ok {
		return engine.ErrBadArg
	}
	if err := f.checkEffects(t.Effects); err != nil {
		return err
	}
	f.Tracks[t.ID] = t
	// Like a real plugin: values set by the host show in its open window, and a
	// removed effect's window closes.
	for id, w := range f.Windows {
		i := slices.IndexFunc(t.Effects, func(e engine.EffectDesc) bool { return e.ID == id })
		if i >= 0 {
			maps.Copy(w, t.Effects[i].Params)
		} else if !f.effectLoaded(id) {
			delete(f.Windows, id)
		}
	}
	return nil
}

func (f *Engine) effectLoaded(id int64) bool {
	for _, t := range f.Tracks {
		if slices.ContainsFunc(t.Effects, func(e engine.EffectDesc) bool { return e.ID == id }) {
			return true
		}
	}
	return false
}

// EffectTypes is a small catalogue shaped like the engine's.
var EffectTypes = []engine.EffectType{
	{Type: "reverb", Name: "Reverb", Params: []engine.EffectParam{
		{ID: "room", Name: "Room size", Min: 0, Max: 100, Default: 30, Unit: "%"},
		{ID: "wet", Name: "Wet", Min: 0, Max: 100, Default: 33, Unit: "%"},
	}},
	{Type: "delay", Name: "Delay", Params: []engine.EffectParam{
		{ID: "time", Name: "Time", Min: 1, Max: 2000, Default: 300, Unit: "ms"},
		{ID: "mix", Name: "Mix", Min: 0, Max: 100, Default: 30, Unit: "%"},
	}},
}

func (f *Engine) EffectTypes() ([]engine.EffectType, error) {
	return slices.Clone(EffectTypes), nil
}

// Plugin is a scanned plugin as the fake's scan would report it: its Desc is
// its identifier, so SetPlugins of it makes engine.PluginPrefix+id loadable.
func Plugin(id, name string, params ...string) engine.ScannedPlugin {
	p := engine.ScannedPlugin{Identifier: id, File: id, Name: name, Manufacturer: "Fake", Format: "AudioUnit", Desc: id}
	for i, n := range params {
		p.Params = append(p.Params, engine.PluginParam{ID: fmt.Sprint(i), Name: n, Default: 0.5})
	}
	return p
}

func (f *Engine) SetPlugins(descs []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("SetPlugins"); err != nil {
		return err
	}
	f.Plugins = slices.Clone(descs)
	return nil
}

// OpenEffectWindow opens a window for a loaded plugin effect; its values start
// as the effect's params. Tests turn knobs "in the window" with SetWindowValue.
func (f *Engine) OpenEffectWindow(id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("OpenEffectWindow"); err != nil {
		return err
	}
	for _, t := range f.Tracks {
		for _, e := range t.Effects {
			if e.ID == id && strings.HasPrefix(e.Type, engine.PluginPrefix) {
				if f.Windows == nil {
					f.Windows = map[int64]map[string]float64{}
				}
				f.Windows[id] = maps.Clone(e.Params)
				if f.Windows[id] == nil {
					f.Windows[id] = map[string]float64{}
				}
				return nil
			}
		}
	}
	return engine.ErrBadArg
}

// DetectTempo returns TempoResult (times in the file), or an error if unset;
// it records the last call's arguments in TempoCall.
func (f *Engine) DetectTempo(path string, offset, length float64, beatsPerBar int, hint float64) (engine.Tempo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.TempoCall = []any{path, offset, length, beatsPerBar, hint}
	if f.TempoResult == nil {
		return engine.Tempo{}, engine.ErrBadArg
	}
	return *f.TempoResult, nil
}

// SetTrackInputGain records the device gain set for a track with an audio input.
func (f *Engine) SetTrackInputGain(id int64, gain float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("SetTrackInputGain"); err != nil {
		return err
	}
	if in, ok := f.Inputs[id]; !ok || in.Kind != engine.InputAudio {
		return engine.ErrBadArg
	}
	if f.InputGains == nil {
		f.InputGains = map[int64]float64{}
	}
	f.InputGains[id] = gain
	return nil
}

// SetWindowValue is the user turning a knob in an effect's window.
func (f *Engine) SetWindowValue(id int64, param string, v float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Windows[id][param] = v
}

func (f *Engine) EffectWindowValues() (map[int64]map[string]float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("EffectWindowValues"); err != nil {
		return nil, err
	}
	out := map[int64]map[string]float64{}
	for id, v := range f.Windows {
		out[id] = maps.Clone(v)
	}
	return out, nil
}

// EffectStates reports "state-<id>" for every loaded plugin effect.
func (f *Engine) EffectStates() (map[int64]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("EffectStates"); err != nil {
		return nil, err
	}
	out := map[int64]string{}
	for _, t := range f.Tracks {
		for _, e := range t.Effects {
			if strings.HasPrefix(e.Type, engine.PluginPrefix) {
				out[e.ID] = fmt.Sprintf("state-%d", e.ID)
			}
		}
	}
	return out, nil
}

func (f *Engine) checkEffects(fx []engine.EffectDesc) error {
	seen := map[int64]bool{}
	for _, e := range fx {
		known := slices.ContainsFunc(EffectTypes, func(t engine.EffectType) bool { return t.Type == e.Type }) ||
			slices.Contains(f.Plugins, strings.TrimPrefix(e.Type, engine.PluginPrefix))
		if e.ID <= 0 || seen[e.ID] || !known {
			return engine.ErrBadArg
		}
		seen[e.ID] = true
	}
	return nil
}
func (f *Engine) AddClip(c engine.ClipDesc) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("AddClip"); err != nil {
		return err
	}
	if _, ok := f.Tracks[c.TrackID]; !ok {
		return engine.ErrBadArg
	}
	if _, ok := f.Clips[c.ID]; ok {
		return engine.ErrBadArg
	}
	f.Clips[c.ID] = c
	return nil
}
func (f *Engine) SetClip(c engine.ClipDesc) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("SetClip"); err != nil {
		return err
	}
	old, ok := f.Clips[c.ID]
	if _, tok := f.Tracks[c.TrackID]; !ok || !tok {
		return engine.ErrBadArg
	}
	c.Path = old.Path // SetClip ignores the path
	f.Clips[c.ID] = c
	return nil
}
func (f *Engine) RemoveClip(id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("RemoveClip"); err != nil {
		return err
	}
	if _, ok := f.Clips[id]; !ok {
		return engine.ErrBadArg
	}
	delete(f.Clips, id)
	return nil
}
func (f *Engine) SetLoopRange(a, b float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Loop = [2]float64{a, b}
	return nil
}
func (f *Engine) SetLooping(on bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Looping = on
	return nil
}
func (f *Engine) AudioFileInfo(path string) (engine.AudioInfo, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return engine.AudioInfo{}, err
	}
	// Fake "audio" files hold their length in ms as 4 bytes; see WriteAudio.
	if len(b) < 4 {
		return engine.AudioInfo{}, errors.New("not audio")
	}
	ms := binary.LittleEndian.Uint32(b)
	return engine.AudioInfo{LengthSec: float64(ms) / 1000, SampleRate: 48000, NumChannels: 2}, nil
}

// Transport and polling, for the server.
func (f *Engine) Play() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Playing = true
	return f.call("Play")
}
func (f *Engine) Stop() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Playing = false
	if f.recording {
		f.recording = false
		for _, id := range f.Order {
			if in, ok := f.Inputs[id]; !ok || !f.Armed[id] || in.Kind != engine.InputAudio {
				continue
			}
			f.takeSeq++
			path := filepath.Join(f.recordFolder, fmt.Sprintf("take-%d-t%d.wav", f.takeSeq, id))
			if err := WriteAudio(path, f.RecordMs); err != nil {
				return err
			}
			f.takes = append(f.takes, engine.Take{TrackID: id, Path: path, Start: f.recordStart, Length: float64(f.RecordMs) / 1000})
		}
	}
	return f.call("Stop")
}

func (f *Engine) SetRecordFolder(dir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordFolder = dir
	return f.call("SetRecordFolder")
}

func (f *Engine) Record() (float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("Record"); err != nil {
		return 0, err
	}
	if f.recording {
		return f.recordStart, nil
	}
	armed := false
	for id, in := range f.Inputs {
		armed = armed || f.Armed[id] && in.Kind == engine.InputAudio
	}
	if f.recordFolder == "" || !armed {
		return 0, engine.ErrBadArg
	}
	f.recording, f.Playing, f.Looping, f.recordStart = true, true, false, f.Pos
	return f.recordStart, nil
}

// Crash simulates the process dying mid-pass: the armed tracks' take files are
// on disk (in the fake's format), nothing is reported, and the engine forgets
// the pass. Pair it with a new Session on the same bundle.
func (f *Engine) Crash() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.recording {
		return
	}
	f.recording, f.Playing = false, false
	for _, id := range f.Order {
		if in, ok := f.Inputs[id]; !ok || !f.Armed[id] || in.Kind != engine.InputAudio {
			continue
		}
		f.takeSeq++
		_ = WriteAudio(filepath.Join(f.recordFolder, fmt.Sprintf("take-%d-t%d.wav", f.takeSeq, id)), f.RecordMs)
	}
}

func (f *Engine) PollRecording() (engine.RecordState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := engine.RecordState{Recording: f.recording, Interrupted: f.interrupted, Takes: f.takes}
	f.takes, f.interrupted = nil, false
	return st, nil
}

// InterruptRecording ends a pass the way a vanished device does: no takes.
func (f *Engine) InterruptRecording() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recording {
		f.recording, f.Playing, f.interrupted = false, false, true
	}
}
func (f *Engine) SetPosition(sec float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Pos = sec
	return f.call("SetPosition")
}
func (f *Engine) ReadMeters(m *engine.Meters) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	m.PositionSec, m.Playing, m.DeviceSampleRate, m.DeviceBufferSize = f.Pos, f.Playing, 48000, 128
	m.Tracks = m.Tracks[:0]
	for _, id := range f.Order {
		m.Tracks = append(m.Tracks, engine.TrackMeter{ID: id, NumChannels: 2, PeakDB: [2]float32{-20, -20}})
	}
	return nil
}

// Peaks returns a flat 2-channel waveform of the file's length.
func (f *Engine) Peaks(path string, spp, maxBins int) ([]float32, int, error) {
	return f.PeaksFrom(path, 0, spp, maxBins)
}

// PeaksFrom is Peaks from startFrame on.
func (f *Engine) PeaksFrom(path string, startFrame int64, spp, maxBins int) ([]float32, int, error) {
	info, err := f.AudioFileInfo(path)
	if err != nil {
		return nil, 0, err
	}
	n := min(maxBins, max(0, int(info.LengthSec*info.SampleRate)-int(startFrame))/spp+1)
	out := make([]float32, n*4)
	for i := range out {
		out[i] = float32(1 - 2*(i%2))
	}
	return out, 2, nil
}

// WriteAudio makes a fake audio file of the given length, readable by AudioFileInfo.
func WriteAudio(path string, ms uint32) error {
	return os.WriteFile(path, binary.LittleEndian.AppendUint32(nil, ms), 0o644)
}

// State returns a consistent copy of what tests usually inspect.
func (f *Engine) State() (order []int64, playing bool, pos float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.Order), f.Playing, f.Pos
}

// Devices: Available is what Devices returns; OpenDevice fails for outputs in
// BrokenOutputs, and otherwise makes Current what was asked for (filling in
// defaults the way the real shim does). Opens counts successful opens.
func (f *Engine) SetDevices(avail []engine.DeviceType) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.available = avail
}

func (f *Engine) BreakOutput(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.broken == nil {
		f.broken = map[string]bool{}
	}
	f.broken[name] = true
}

func (f *Engine) Opens() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opens
}

func (f *Engine) Devices() ([]engine.DeviceType, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.available), f.call("Devices")
}

func (f *Engine) CurrentDevice() (engine.DeviceInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current, nil
}

func (f *Engine) OpenDevice(d engine.DeviceSetup) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("OpenDevice"); err != nil {
		return err
	}
	var t *engine.DeviceType
	for i := range f.available {
		if f.available[i].Type == d.Type || (d.Type == "" && (f.current.Type == f.available[i].Type || f.current.Type == "" && i == 0)) {
			t = &f.available[i]
		}
	}
	if t == nil {
		return errors.New("no such driver")
	}
	in, out := d.Input, d.Output
	if in == "" {
		in = t.DefaultInput
	} else if in == engine.NoInput {
		in = ""
	} else if !slices.Contains(t.Inputs, in) {
		return errors.New("no input " + in)
	}
	if out == "" {
		out = t.DefaultOutput
	} else if !slices.Contains(t.Outputs, out) {
		return errors.New("no output " + out)
	}
	if f.broken[out] {
		return errors.New(out + " failed to open")
	}
	var extra []string
	for _, x := range d.ExtraInputs {
		if !slices.Contains(t.Inputs, x) {
			return errors.New("no input " + x)
		}
		if f.broken[x] {
			return errors.New("could not create the input aggregate")
		}
		if x != in && !slices.Contains(extra, x) {
			extra = append(extra, x)
		}
	}
	sr, bs := d.SampleRate, d.BufferSize
	if sr == 0 {
		sr = 48000
	}
	if bs == 0 {
		bs = 512
	}
	f.current = engine.DeviceInfo{Type: t.Type, Input: in, ExtraInputs: extra, Output: out, SampleRate: sr, BufferSize: bs, OutputChannels: 2}
	f.opens++
	return nil
}

func (f *Engine) SetTrackInput(id int64, d engine.InputDesc) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("SetTrackInput"); err != nil {
		return err
	}
	if _, ok := f.Tracks[id]; !ok {
		return engine.ErrBadArg
	}
	if d.Kind == engine.InputNone {
		delete(f.Inputs, id)
		delete(f.Armed, id)
		return nil
	}
	f.Inputs[id] = d
	return nil
}

func (f *Engine) SetTrackArmed(id int64, armed bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("SetTrackArmed"); err != nil {
		return err
	}
	if _, ok := f.Inputs[id]; !ok {
		return engine.ErrBadArg
	}
	if armed {
		f.Armed[id] = true
	} else {
		delete(f.Armed, id)
	}
	return nil
}

// InputsAndArmed returns copies of the input wishes and armed tracks.
func (f *Engine) InputsAndArmed() (map[int64]engine.InputDesc, map[int64]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	in, ar := map[int64]engine.InputDesc{}, map[int64]bool{}
	for k, v := range f.Inputs {
		in[k] = v
	}
	for k, v := range f.Armed {
		ar[k] = v
	}
	return in, ar
}
