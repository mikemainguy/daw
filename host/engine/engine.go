// Package engine is the CGo bridge: the only Go code that touches C (pri-qja99gd).
//
// Real-time rule (pri-0f6tvp1): nothing here registers a callback with C. Go calls
// in; C never calls out. The audio thread therefore never enters the Go runtime.
package engine

/*
#cgo CFLAGS: -I${SRCDIR}/../../engine/include -mmacosx-version-min=13.0
#cgo LDFLAGS: -L${SRCDIR}/../../engine/build -lengine -lc++ -mmacosx-version-min=13.0
#cgo LDFLAGS: -framework Accelerate -framework AudioToolbox -framework Cocoa -framework CoreAudio
#cgo LDFLAGS: -framework CoreAudioKit -framework CoreMIDI -framework DiscRecording -framework Foundation
#cgo LDFLAGS: -framework IOKit -framework QuartzCore -framework Security -framework WebKit
#include <stdlib.h>
#include "engine_c_api.h"
*/
import "C"

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"unsafe"
)

const (
	MaxMeterChannels      = C.ENGINE_MAX_METER_CHANNELS
	MaxTrackMeters        = C.ENGINE_MAX_TRACK_METERS
	MaxTrackMeterChannels = C.ENGINE_MAX_TRACK_METER_CHANNELS
)

var (
	ErrNoEdit = errors.New("engine: nothing loaded")
	ErrBadArg = errors.New("engine: bad argument")
	ErrBusy   = errors.New("engine: busy")
)

type Engine struct{ h *C.engine_t }

// AudioInfo describes a source audio file.
type AudioInfo struct {
	LengthSec   float64 `json:"lengthSec"`
	SampleRate  float64 `json:"sampleRate"`
	NumChannels int     `json:"numChannels"`
	NumFrames   int64   `json:"numFrames"`
}

// TrackDesc is the mixer state of one audio track. IDs are chosen by Go.
type TrackDesc struct {
	ID     int64
	GainDB float32
	Pan    float32 // -1..+1
	Mute   bool
	Solo   bool
	// Effects is the track's chain, in order, before its volume/pan. Values and
	// bypass change without interrupting audio; adding, removing or reordering
	// rebuilds the track's graph.
	Effects []EffectDesc
}

// EffectDesc is one effect on a track. ID is the effect's identity (it keeps its
// state across changes); Type and Params keys come from EffectTypes. Missing
// params take their default.
// A Type of "plugin:<identifier>" is a scanned plugin (SetPlugins): its Params
// are keyed by the plugin's parameter ids, normalised 0..1, and State is its
// saved state (EffectStates), restored before the params.
type EffectDesc struct {
	ID     int64              `json:"id"`
	Type   string             `json:"type"`
	Bypass bool               `json:"bypass,omitempty"`
	Params map[string]float64 `json:"params,omitempty"`
	State  string             `json:"state,omitempty"`
}

// PluginPrefix starts the effect type of a hosted plugin.
const PluginPrefix = "plugin:"

// ScannedPlugin is what scanning a plugin found (ScanPlugin).
type ScannedPlugin struct {
	Identifier   string        `json:"identifier"` // JUCE's identifier string; the effect type is PluginPrefix+Identifier
	File         string        `json:"file"`       // what ListPlugins lists it as
	Name         string        `json:"name"`
	Manufacturer string        `json:"manufacturer"`
	Format       string        `json:"format"`
	Version      string        `json:"version"`
	Category     string        `json:"category"`
	Inputs       int           `json:"inputs"`
	Outputs      int           `json:"outputs"`
	Desc         string        `json:"desc"` // JUCE's description XML, for SetPlugins
	Params       []PluginParam `json:"params"`
}

// PluginParam is one of a plugin's automatable parameters; values are 0..1.
type PluginParam struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Default float64 `json:"default"`
	Steps   int     `json:"steps,omitempty"` // >0: a discrete parameter with this many values
	Label   string  `json:"label,omitempty"`
	// Texts is how the plugin writes the value across its range (every step of
	// a discrete parameter, else 101 evenly spaced values): the UI shows the nearest.
	Texts []string `json:"texts,omitempty"`
}

// EffectType is an effect a track can use, with its parameters.
type EffectType struct {
	Type         string        `json:"type"`
	Name         string        `json:"name"`
	Kind         string        `json:"kind,omitempty"` // "plugin" for a hosted plugin; "" built in
	Manufacturer string        `json:"manufacturer,omitempty"`
	Params       []EffectParam `json:"params"`
}

// EffectParam is one parameter, in friendly units.
type EffectParam struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Min     float64  `json:"min"`
	Max     float64  `json:"max"`
	Default float64  `json:"default"`
	Unit    string   `json:"unit"`
	Steps   int      `json:"steps,omitempty"` // >0: a discrete parameter with this many values
	Texts   []string `json:"texts,omitempty"` // a plugin's own display of its values; see PluginParam
}

// PluginEffectType is a scanned plugin as an effect type: params 0..1.
func PluginEffectType(p ScannedPlugin) EffectType {
	t := EffectType{Type: PluginPrefix + p.Identifier, Name: p.Name, Kind: "plugin", Manufacturer: p.Manufacturer,
		Params: []EffectParam{}}
	for _, pp := range p.Params {
		t.Params = append(t.Params, EffectParam{ID: pp.ID, Name: pp.Name, Min: 0, Max: 1, Default: pp.Default,
			Unit: pp.Label, Steps: pp.Steps, Texts: pp.Texts})
	}
	return t
}

// ClipDesc places [OffsetSec, OffsetSec+LengthSec) of Path at StartSec on a track.
type ClipDesc struct {
	ID        int64
	TrackID   int64
	Path      string // absolute; ignored by SetClip
	StartSec  float64
	OffsetSec float64
	LengthSec float64
	GainDB    float32
	// Layer orders overlapping clips on a track: the highest (Layer, ID) is heard.
	Layer int64
}

// EditDesc is a whole project, for BuildEdit. Tracks are in display order.
type EditDesc struct {
	TempoBPM     float64
	TimeSigNum   int
	TimeSigDen   int
	MasterGainDB float32
	Tracks       []TrackDesc
	Clips        []ClipDesc
}

type Meters struct {
	PositionSec      float64
	Playing          bool
	NumChannels      int
	PeakDB           [MaxMeterChannels]float32
	XRuns            int
	CPU              float32
	DeviceSampleRate float64
	DeviceBufferSize int
	OutputLatency    int // samples
	InputLatency     int // samples
	// Tracks holds one post-fader meter per metered track, in no particular order.
	Tracks []TrackMeter
	// Inputs holds each audio-input track's input level, straight from the
	// device (before effects, fader, arming or monitoring), in no particular order.
	Inputs []TrackMeter

	cbuf []C.engine_track_meter_t // reused across reads; no allocation per poll
	ibuf []C.engine_track_meter_t
}

type TrackMeter struct {
	ID          int64
	NumChannels int
	PeakDB      [MaxTrackMeterChannels]float32
}

// New initialises JUCE and the engine. Must be called on the OS main thread,
// which must later call RunLoop.
func New() (*Engine, error) {
	h := C.engine_create()
	if h == nil {
		return nil, errors.New("engine: create failed")
	}
	return &Engine{h: h}, nil
}

// RunLoop pumps the JUCE/Cocoa message loop on the main thread until Quit.
func RunLoop() { C.engine_run_loop() }

// Quit stops RunLoop; safe from any goroutine.
func Quit() { C.engine_quit_loop() }

func (e *Engine) Destroy() { C.engine_destroy(e.h); e.h = nil }

func (e *Engine) err(rc C.int) error {
	switch rc {
	case C.ENGINE_OK:
		return nil
	case C.ENGINE_ERR_NO_EDIT:
		return ErrNoEdit
	case C.ENGINE_ERR_BAD_ARG:
		return ErrBadArg
	case C.ENGINE_ERR_BUSY:
		return ErrBusy
	default:
		return fmt.Errorf("engine: %s", C.GoString(C.engine_last_error(e.h)))
	}
}

func cbool(b bool) C.int32_t {
	if b {
		return 1
	}
	return 0
}

// ctrack converts t; free the effects string with freeTrack when done.
func ctrack(t TrackDesc) C.engine_track_desc_t {
	ct := C.engine_track_desc_t{
		id: C.int64_t(t.ID), gain_db: C.float(t.GainDB), pan: C.float(t.Pan),
		mute: cbool(t.Mute), solo: cbool(t.Solo),
	}
	if len(t.Effects) > 0 {
		b, err := json.Marshal(t.Effects)
		if err != nil {
			panic(err) // plain data: cannot fail
		}
		ct.effects_json = C.CString(string(b))
	}
	return ct
}

func freeTrack(ct *C.engine_track_desc_t) {
	if ct.effects_json != nil {
		C.free(unsafe.Pointer(ct.effects_json))
		ct.effects_json = nil
	}
}

// cclip converts c; path must stay alive (and be freed by the caller) while the C struct is used.
func cclip(c ClipDesc, path *C.char) C.engine_clip_desc_t {
	return C.engine_clip_desc_t{
		id: C.int64_t(c.ID), track_id: C.int64_t(c.TrackID), path: path,
		start_sec: C.double(c.StartSec), offset_sec: C.double(c.OffsetSec),
		length_sec: C.double(c.LengthSec), gain_db: C.float(c.GainDB), layer: C.int64_t(c.Layer),
	}
}

// BuildEdit replaces the engine's Edit with one built from d, in one call.
// Transport stops; looping is reset to off.
func (e *Engine) BuildEdit(d EditDesc) error {
	// C memory throughout: cgo forbids passing Go memory that contains Go pointers.
	var tracks *C.engine_track_desc_t
	if n := len(d.Tracks); n > 0 {
		tracks = (*C.engine_track_desc_t)(C.calloc(C.size_t(n), C.sizeof_engine_track_desc_t))
		defer C.free(unsafe.Pointer(tracks))
		ts := unsafe.Slice(tracks, n)
		for i, t := range d.Tracks {
			ts[i] = ctrack(t)
		}
		defer func() {
			for i := range ts {
				freeTrack(&ts[i])
			}
		}()
	}
	var clips *C.engine_clip_desc_t
	if n := len(d.Clips); n > 0 {
		clips = (*C.engine_clip_desc_t)(C.calloc(C.size_t(n), C.sizeof_engine_clip_desc_t))
		defer C.free(unsafe.Pointer(clips))
		cs := unsafe.Slice(clips, n)
		for i, c := range d.Clips {
			p := C.CString(c.Path)
			defer C.free(unsafe.Pointer(p))
			cs[i] = cclip(c, p)
		}
	}
	desc := (*C.engine_edit_desc_t)(C.calloc(1, C.sizeof_engine_edit_desc_t))
	defer C.free(unsafe.Pointer(desc))
	*desc = C.engine_edit_desc_t{
		tempo_bpm: C.double(d.TempoBPM), time_sig_num: C.int32_t(d.TimeSigNum),
		time_sig_den: C.int32_t(d.TimeSigDen), master_gain_db: C.float(d.MasterGainDB),
		tracks: tracks, num_tracks: C.int32_t(len(d.Tracks)),
		clips: clips, num_clips: C.int32_t(len(d.Clips)),
	}
	return e.err(C.engine_build_edit(e.h, desc))
}

func (e *Engine) SetTempo(bpm float64, num, den int) error {
	return e.err(C.engine_set_tempo(e.h, C.double(bpm), C.int32_t(num), C.int32_t(den)))
}

// SetMetronome sets the click (on/off, level 0.2..1, record only) and the count-in
// bars (0..2) before recording; kept across BuildEdit.
func (e *Engine) SetMetronome(on bool, level float64, recordOnly bool, countInBars int) error {
	b := func(v bool) C.int32_t {
		if v {
			return 1
		}
		return 0
	}
	return e.err(C.engine_set_metronome(e.h, b(on), C.float(level), b(recordOnly), C.int32_t(countInBars)))
}

// Tempo is what DetectTempo found; times are seconds in the file.
type Tempo struct {
	BPM        float64 `json:"bpm"`
	FirstBeat  float64 `json:"firstBeatSec"`
	Downbeat   float64 `json:"downbeatSec"`
	Confidence float64 `json:"confidence"` // beat strength over the average; under ~1.5 is a guess
	// Alternatives are other plausible tempos, not double or half (often 4:3
	// off, from triplet or swing feels).
	Alternatives []float64 `json:"alternatives,omitempty"`
}

// DetectTempo finds one steady tempo in [offset, offset+length) of a file
// (iss-4xcbrp1). It reads and analyzes the audio on the calling goroutine, so
// it can take a second or two; it never touches the engine's message thread.
// hintBPM > 0 looks only near it (a reading the user chose); 0 searches freely.
func (e *Engine) DetectTempo(path string, offset, length float64, beatsPerBar int, hintBPM float64) (Tempo, error) {
	cp := C.CString(path)
	defer C.free(unsafe.Pointer(cp))
	var out C.engine_tempo_t
	if err := e.err(C.engine_detect_tempo(e.h, cp, C.double(offset), C.double(length), C.int32_t(beatsPerBar), C.double(hintBPM), &out)); err != nil {
		return Tempo{}, err
	}
	t := Tempo{BPM: float64(out.bpm), FirstBeat: float64(out.first_beat_sec), Downbeat: float64(out.downbeat_sec), Confidence: float64(out.confidence)}
	for _, a := range out.alternatives {
		if a > 0 {
			t.Alternatives = append(t.Alternatives, float64(a))
		}
	}
	return t, nil
}

// TestWindowTurn is for tests only: what turning a knob in an effect's own
// window does.
func (e *Engine) TestWindowTurn(effectID int64, param string, value float64) error {
	cp := C.CString(param)
	defer C.free(unsafe.Pointer(cp))
	return e.err(C.engine_test_window_turn(e.h, C.int64_t(effectID), cp, C.float(value)))
}

// AddTrack inserts a track at index among audio tracks (<0 or past the end appends).
func (e *Engine) AddTrack(t TrackDesc, index int) error {
	ct := ctrack(t)
	defer freeTrack(&ct)
	return e.err(C.engine_track_add(e.h, &ct, C.int32_t(index)))
}

func (e *Engine) RemoveTrack(id int64) error { return e.err(C.engine_track_remove(e.h, C.int64_t(id))) }

func (e *Engine) MoveTrack(id int64, index int) error {
	return e.err(C.engine_track_move(e.h, C.int64_t(id), C.int32_t(index)))
}

// SetTrack applies gain/pan/mute/solo.
func (e *Engine) SetTrack(t TrackDesc) error {
	ct := ctrack(t)
	defer freeTrack(&ct)
	return e.err(C.engine_track_set(e.h, &ct))
}

// EffectTypes lists the effects a track can use.
func (e *Engine) EffectTypes() ([]EffectType, error) {
	var out []EffectType
	err := e.jsonCall(func(buf *C.char, n C.int32_t) C.int { return C.engine_effect_types(e.h, buf, n) }, &out)
	return out, err
}

// ListPlugins lists the installed AU effects' identifiers. No plugin code runs.
func (e *Engine) ListPlugins() ([]string, error) {
	var out []string
	err := e.jsonCall(func(buf *C.char, n C.int32_t) C.int { return C.engine_list_plugins(e.h, buf, n) }, &out)
	return out, err
}

// ScanPlugin instantiates one plugin and describes it. It runs the plugin's
// code: call it only in a child process made for it (daw -scan-plugin), on the
// main thread, with no Engine.
func ScanPlugin(format, identifier string) (ScannedPlugin, error) {
	f, id := C.CString(format), C.CString(identifier)
	defer C.free(unsafe.Pointer(f))
	defer C.free(unsafe.Pointer(id))
	buf := make([]byte, 4<<20)
	rc := C.engine_scan_plugin(f, id, (*C.char)(unsafe.Pointer(&buf[0])), C.int32_t(len(buf)))
	text := buf[:max(0, bytes.IndexByte(buf, 0))]
	var out ScannedPlugin
	if rc != C.ENGINE_OK {
		return out, fmt.Errorf("scan %s: %s", identifier, text)
	}
	return out, json.Unmarshal(text, &out)
}

// SetPlugins makes scanned plugins loadable, by their Desc.
func (e *Engine) SetPlugins(descs []string) error {
	if descs == nil {
		descs = []string{}
	}
	b, _ := json.Marshal(descs)
	cs := C.CString(string(b))
	defer C.free(unsafe.Pointer(cs))
	return e.err(C.engine_set_plugins(e.h, cs))
}

// OpenEffectWindow opens a plugin effect's own window on this Mac's screen.
func (e *Engine) OpenEffectWindow(effectID int64) error {
	return e.err(C.engine_effect_open_window(e.h, C.int64_t(effectID)))
}

// EffectWindowValues returns the parameter values of every effect whose window
// is open, by effect id.
func (e *Engine) EffectWindowValues() (map[int64]map[string]float64, error) {
	var raw map[string]map[string]float64
	if err := e.jsonCallSize(1<<20, func(buf *C.char, n C.int32_t) C.int { return C.engine_effect_window_values(e.h, buf, n) }, &raw); err != nil {
		return nil, err
	}
	out := make(map[int64]map[string]float64, len(raw))
	for k, v := range raw {
		var id int64
		if _, err := fmt.Sscan(k, &id); err == nil {
			out[id] = v
		}
	}
	return out, nil
}

// SetLowLatency sets low-latency monitoring: while any track plays its live
// input, effects adding more than limitMs are switched off so nothing delays
// that input.
func (e *Engine) SetLowLatency(on bool, limitMs float64) error {
	v := C.int32_t(0)
	if on {
		v = 1
	}
	return e.err(C.engine_set_low_latency(e.h, v, C.float(limitMs)))
}

// EffectLatency is how much each effect delays its track, and what low-latency
// monitoring has switched off.
type EffectLatency struct {
	Seconds map[int64]float64 // by effect id
	Skipped []int64
	Active  bool // a track is playing its live input and low-latency is on
}

// EffectLatency reports each effect's delay and the low-latency state.
func (e *Engine) EffectLatency() (EffectLatency, error) {
	var raw struct {
		Latency map[string]float64 `json:"latency"`
		Skipped []int64            `json:"skipped"`
		Active  bool               `json:"active"`
	}
	if err := e.jsonCallSize(1<<20, func(buf *C.char, n C.int32_t) C.int { return C.engine_effect_latency(e.h, buf, n) }, &raw); err != nil {
		return EffectLatency{}, err
	}
	out := EffectLatency{Seconds: make(map[int64]float64, len(raw.Latency)), Skipped: raw.Skipped, Active: raw.Active}
	for k, v := range raw.Latency {
		var id int64
		if _, err := fmt.Sscan(k, &id); err == nil {
			out.Seconds[id] = v
		}
	}
	return out, nil
}

// EffectStates returns each loaded plugin effect's current state, by effect id.
func (e *Engine) EffectStates() (map[int64]string, error) {
	var raw map[string]string
	if err := e.jsonCallSize(16<<20, func(buf *C.char, n C.int32_t) C.int { return C.engine_effect_states(e.h, buf, n) }, &raw); err != nil {
		return nil, err
	}
	out := make(map[int64]string, len(raw))
	for k, v := range raw {
		var id int64
		if _, err := fmt.Sscan(k, &id); err == nil {
			out[id] = v
		}
	}
	return out, nil
}

func (e *Engine) AddClip(c ClipDesc) error {
	p := C.CString(c.Path)
	defer C.free(unsafe.Pointer(p))
	cc := cclip(c, p)
	return e.err(C.engine_clip_add(e.h, &cc))
}

// SetClip moves (possibly to another track), trims and re-gains a clip. Path is ignored.
func (e *Engine) SetClip(c ClipDesc) error {
	cc := cclip(c, nil)
	return e.err(C.engine_clip_set(e.h, &cc))
}

func (e *Engine) RemoveClip(id int64) error { return e.err(C.engine_clip_remove(e.h, C.int64_t(id))) }

func (e *Engine) SetLoopRange(startSec, endSec float64) error {
	return e.err(C.engine_set_loop_range(e.h, C.double(startSec), C.double(endSec)))
}

// AudioFileInfo reads a file's header. Safe from any goroutine; does not touch the message thread.
func (e *Engine) AudioFileInfo(path string) (AudioInfo, error) {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	var info C.engine_audio_info_t
	if err := e.err(C.engine_audio_file_info(e.h, cpath, &info)); err != nil {
		return AudioInfo{}, err
	}
	return AudioInfo{
		LengthSec:   float64(info.length_sec),
		SampleRate:  float64(info.sample_rate),
		NumChannels: int(info.num_channels),
		NumFrames:   int64(info.num_frames),
	}, nil
}

func (e *Engine) Play() error { return e.err(C.engine_play(e.h)) }
func (e *Engine) Stop() error { return e.err(C.engine_stop(e.h)) }
func (e *Engine) SetPosition(sec float64) error {
	return e.err(C.engine_set_position(e.h, C.double(sec)))
}
func (e *Engine) SetMasterGainDB(db float32) error {
	return e.err(C.engine_set_master_gain_db(e.h, C.float(db)))
}
func (e *Engine) SetLooping(on bool) error {
	v := C.int32_t(0)
	if on {
		v = 1
	}
	return e.err(C.engine_set_looping(e.h, v))
}

// ConfigureDevice requests a buffer size / sample rate (0 = keep current).
func (e *Engine) ConfigureDevice(bufferSize int, sampleRate float64) error {
	return e.err(C.engine_configure_device(e.h, C.int32_t(bufferSize), C.double(sampleRate)))
}

func (e *Engine) DeviceName() (string, error) {
	var buf [256]C.char
	if err := e.err(C.engine_device_name(e.h, &buf[0], C.int32_t(len(buf)))); err != nil {
		return "", err
	}
	return C.GoString(&buf[0]), nil
}

// DeviceType is one audio driver (e.g. CoreAudio) and the devices it offers.
type DeviceType struct {
	Type          string   `json:"type"`
	Inputs        []string `json:"inputs"`
	Outputs       []string `json:"outputs"`
	DefaultInput  string   `json:"defaultInput"`
	DefaultOutput string   `json:"defaultOutput"`
}

// DeviceInfo is the open device. Input and Output are "" when nothing is open.
type DeviceInfo struct {
	Type  string `json:"type"`
	Input string `json:"input"`
	// ExtraInputs are the other input devices open alongside Input.
	ExtraInputs    []string  `json:"extraInputs"`
	Output         string    `json:"output"`
	SampleRate     float64   `json:"sampleRate"`
	BufferSize     int       `json:"bufferSize"`
	InputChannels  int       `json:"inputChannels"`
	OutputChannels int       `json:"outputChannels"`
	SampleRates    []float64 `json:"sampleRates"`
	BufferSizes    []int     `json:"bufferSizes"`
}

// DeviceSetup asks for a device. Empty Type keeps the current driver; an empty
// Input/Output name means the driver's system default; Input "none" opens no
// input; zero SampleRate/BufferSize let the device choose.
//
// ExtraInputs (CoreAudio) are more input devices to record from alongside
// Input; the engine combines them into a private aggregate device.
type DeviceSetup struct {
	Type, Input, Output string
	ExtraInputs         []string
	SampleRate          float64
	BufferSize          int
}

// NoInput as DeviceSetup.Input opens the output only.
const NoInput = "none"

func (e *Engine) jsonCall(call func(out *C.char, n C.int32_t) C.int, v any) error {
	return e.jsonCallSize(64<<10, call, v)
}

func (e *Engine) jsonCallSize(size int, call func(out *C.char, n C.int32_t) C.int, v any) error {
	buf := make([]byte, size)
	if err := e.err(call((*C.char)(unsafe.Pointer(&buf[0])), C.int32_t(len(buf)))); err != nil {
		return err
	}
	n := bytes.IndexByte(buf, 0)
	if n < 0 {
		return errors.New("engine: unterminated JSON")
	}
	return json.Unmarshal(buf[:n], v)
}

// Devices rescans and lists every driver's devices.
func (e *Engine) Devices() ([]DeviceType, error) {
	var out []DeviceType
	err := e.jsonCall(func(p *C.char, n C.int32_t) C.int { return C.engine_list_devices(e.h, p, n) }, &out)
	return out, err
}

// CurrentDevice describes the open device.
func (e *Engine) CurrentDevice() (DeviceInfo, error) {
	var out DeviceInfo
	err := e.jsonCall(func(p *C.char, n C.int32_t) C.int { return C.engine_current_device(e.h, p, n) }, &out)
	return out, err
}

// OpenDevice switches the audio device; playback continues on the new one.
func (e *Engine) OpenDevice(d DeviceSetup) error {
	cs := func(s string) *C.char {
		if s == "" {
			return nil
		}
		return C.CString(s)
	}
	setup := C.engine_device_setup_t{
		_type: cs(d.Type), input: cs(d.Input), output: cs(d.Output),
		sample_rate: C.double(d.SampleRate), buffer_size: C.int32_t(d.BufferSize),
	}
	// The name array lives in C memory: cgo forbids Go memory holding pointers here.
	var extras []*C.char
	if n := len(d.ExtraInputs); n > 0 {
		arr := (**C.char)(C.malloc(C.size_t(n) * C.size_t(unsafe.Sizeof((*C.char)(nil)))))
		extras = unsafe.Slice(arr, n)
		for i, name := range d.ExtraInputs {
			extras[i] = C.CString(name)
		}
		setup.extra_inputs, setup.num_extra_inputs = arr, C.int32_t(n)
	}
	defer func() {
		for _, p := range append([]*C.char{setup._type, setup.input, setup.output}, extras...) {
			if p != nil {
				C.free(unsafe.Pointer(p))
			}
		}
		if setup.extra_inputs != nil {
			C.free(unsafe.Pointer(setup.extra_inputs))
		}
	}()
	return e.err(C.engine_open_device(e.h, &setup))
}

// InputKind is what a track records from.
type InputKind int

const (
	InputNone  InputKind = C.ENGINE_INPUT_NONE
	InputAudio InputKind = C.ENGINE_INPUT_AUDIO
	InputMIDI  InputKind = C.ENGINE_INPUT_MIDI
)

// MonitorMode says when a track plays its live input.
type MonitorMode int

const (
	MonitorAuto MonitorMode = C.ENGINE_MONITOR_AUTO // while armed
	MonitorOff  MonitorMode = C.ENGINE_MONITOR_OFF
	MonitorOn   MonitorMode = C.ENGINE_MONITOR_ON
)

// InputDesc is a track's input: channels [FirstChannel, FirstChannel+NumChannels)
// of the audio input device named Device, or the MIDI input named Device.
type InputDesc struct {
	Kind         InputKind
	Device       string
	FirstChannel int // audio, 0-based
	NumChannels  int // audio: 1 or 2
	Monitor      MonitorMode
}

// Inputs is what can be recorded from now.
type Inputs struct {
	Audio []AudioInput `json:"audio"`
	MIDI  []string     `json:"midi"`
}

// AudioInput is one connected input device. Open: it is open now, so tracks
// that use it can be ready; the session asks for the devices tracks name.
type AudioInput struct {
	Device   string   `json:"device"`
	Channels []string `json:"channels"`
	Open     bool     `json:"open"`
}

// InputStatus says whether a track's input has taken effect.
type InputStatus struct {
	TrackID    int64  `json:"trackId"`
	State      string `json:"state"` // ready | pending | unavailable
	Armed      bool   `json:"armed"`
	Monitoring bool   `json:"monitoring"`
	// Gain is the device's own input gain for this track's channels, 0..1; nil
	// when the device has none the daw can set (dec-n5ev2dd).
	Gain *float64 `json:"gain,omitempty"`
}

// SetTrackInputGain sets the device's own input gain for a track's audio input
// channels (shared with every track on them).
func (e *Engine) SetTrackInputGain(trackID int64, gain float64) error {
	return e.err(C.engine_set_track_input_gain(e.h, C.int64_t(trackID), C.float(gain)))
}

// SetTrackInput sets (or with InputNone clears) a track's input. The engine
// applies it in the background; see InputStatus.
func (e *Engine) SetTrackInput(trackID int64, d InputDesc) error {
	var dev *C.char
	if d.Device != "" {
		dev = C.CString(d.Device)
		defer C.free(unsafe.Pointer(dev))
	}
	cd := C.engine_input_desc_t{
		kind: C.int32_t(d.Kind), device: dev,
		first_channel: C.int32_t(d.FirstChannel), num_channels: C.int32_t(d.NumChannels),
		monitor: C.int32_t(d.Monitor),
	}
	return e.err(C.engine_track_set_input(e.h, C.int64_t(trackID), &cd))
}

// SetTrackArmed arms a track that has an input.
func (e *Engine) SetTrackArmed(trackID int64, armed bool) error {
	return e.err(C.engine_track_set_armed(e.h, C.int64_t(trackID), cbool(armed)))
}

// Take is one finished recording on one track. Path is absolute; the clip it
// becomes plays [Offset, Offset+Length) of the file at Start.
type Take struct {
	TrackID int64   `json:"trackId"`
	Path    string  `json:"path"`
	Start   float64 `json:"startSec"`
	Offset  float64 `json:"offsetSec"`
	Length  float64 `json:"lengthSec"`
}

// RecordState is what PollRecording reports: whether a pass is still running
// (or has takes not yet reported), and the takes finished since the last poll.
type RecordState struct {
	Recording bool `json:"recording"`
	// Interrupted: the last pass ended without Stop (a device went away); its
	// takes may be lost. Reported once.
	Interrupted bool   `json:"interrupted"`
	Takes       []Take `json:"takes"`
}

// SetRecordFolder names the existing directory new takes go to; "" clears it.
func (e *Engine) SetRecordFolder(dir string) error {
	cs := C.CString(dir)
	defer C.free(unsafe.Pointer(cs))
	return e.err(C.engine_set_record_folder(e.h, cs))
}

// Record starts a record pass on every armed track whose input is ready.
// Stop ends it.
func (e *Engine) Record() (startSec float64, err error) {
	var s C.double
	err = e.err(C.engine_record(e.h, &s))
	return float64(s), err
}

// PollRecording reports each finished take exactly once.
func (e *Engine) PollRecording() (RecordState, error) {
	var out RecordState
	err := e.jsonCall(func(p *C.char, n C.int32_t) C.int { return C.engine_record_poll(e.h, p, n) }, &out)
	return out, err
}

// Inputs lists the open audio input's channels and the connected MIDI inputs.
func (e *Engine) Inputs() (Inputs, error) {
	var out Inputs
	err := e.jsonCall(func(p *C.char, n C.int32_t) C.int { return C.engine_list_inputs(e.h, p, n) }, &out)
	return out, err
}

// InputStatus reports every track that has an input.
func (e *Engine) InputStatus() ([]InputStatus, error) {
	var out []InputStatus
	err := e.jsonCall(func(p *C.char, n C.int32_t) C.int { return C.engine_input_status(e.h, p, n) }, &out)
	return out, err
}

// ReadMeters fills m. It never blocks on the message thread; ErrBusy means
// state was being swapped and the caller should try again next tick.
// Device fields are filled even when ErrNoEdit/ErrBusy is returned.
func (e *Engine) ReadMeters(m *Meters) error {
	if m.cbuf == nil {
		m.cbuf = make([]C.engine_track_meter_t, MaxTrackMeters)
		m.Tracks = make([]TrackMeter, 0, MaxTrackMeters)
		m.ibuf = make([]C.engine_track_meter_t, MaxTrackMeters)
		m.Inputs = make([]TrackMeter, 0, MaxTrackMeters)
	}
	// Inputs first: they need no edit.
	var ni C.int32_t
	m.Inputs = m.Inputs[:0]
	if C.engine_get_input_meters(e.h, &m.ibuf[0], C.int32_t(len(m.ibuf)), &ni) == C.ENGINE_OK {
		for _, ct := range m.ibuf[:ni] {
			tm := TrackMeter{ID: int64(ct.track_id), NumChannels: int(ct.num_channels)}
			for ch := 0; ch < tm.NumChannels; ch++ {
				tm.PeakDB[ch] = float32(ct.peak_db[ch])
			}
			m.Inputs = append(m.Inputs, tm)
		}
	}
	var c C.engine_meters_t
	var n C.int32_t
	rc := C.engine_get_meters(e.h, &c, &m.cbuf[0], C.int32_t(len(m.cbuf)), &n)
	m.Tracks = m.Tracks[:0]
	m.DeviceSampleRate = float64(c.device_sample_rate)
	m.DeviceBufferSize = int(c.device_buffer_size)
	m.OutputLatency = int(c.output_latency_samples)
	m.InputLatency = int(c.input_latency_samples)
	m.XRuns = int(c.xruns)
	m.CPU = float32(c.cpu)
	if err := e.err(rc); err != nil {
		return err
	}
	m.PositionSec = float64(c.position_sec)
	m.Playing = c.playing != 0
	m.NumChannels = int(c.num_channels)
	for i := 0; i < m.NumChannels; i++ {
		m.PeakDB[i] = float32(c.peak_db[i])
	}
	for _, ct := range m.cbuf[:n] {
		tm := TrackMeter{ID: int64(ct.track_id), NumChannels: int(ct.num_channels)}
		for ch := 0; ch < tm.NumChannels; ch++ {
			tm.PeakDB[ch] = float32(ct.peak_db[ch])
		}
		m.Tracks = append(m.Tracks, tm)
	}
	return nil
}

// Peaks returns interleaved min/max pairs: [(bin*ch + c)*2 + {0,1}].
func (e *Engine) Peaks(path string, samplesPerBin, maxBins int) (data []float32, numChannels int, err error) {
	return e.PeaksFrom(path, 0, samplesPerBin, maxBins)
}

// PeaksFrom is Peaks from startFrame on: a stretch of a file in detail.
func (e *Engine) PeaksFrom(path string, startFrame int64, samplesPerBin, maxBins int) (data []float32, numChannels int, err error) {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	buf := make([]float32, maxBins*2*2) // up to 2 channels
	var nch C.int32_t
	rc := C.engine_get_peaks_from(e.h, cpath, C.int64_t(startFrame), C.int32_t(samplesPerBin),
		(*C.float)(unsafe.Pointer(&buf[0])), C.int32_t(maxBins), &nch)
	if rc < 0 {
		return nil, 0, e.err(rc)
	}
	n := int(rc)
	return buf[:n*int(nch)*2], int(nch), nil
}
