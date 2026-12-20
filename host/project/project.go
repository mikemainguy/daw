// Package project is the canonical project model (decision on que-4tx1vpn): Go
// owns it, saves it as a JSON/directory bundle, and the engine's Edit is a
// projection of it. Pure Go, no engine dependency, so it is fully unit-testable.
//
// Times are in seconds on the timeline. IDs are positive, unique across tracks
// and clips, never reused within a project (NextID only grows), and are the same
// IDs the engine shim is driven with.
package project

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"path"
	"slices"
	"strings"
)

// SchemaVersion is the project.json format this build writes and reads.
const SchemaVersion = 1

// Value ranges, matching what the engine shim accepts.
const (
	MinTempo, MaxTempo         = 20.0, 400.0
	MinGainDB                  = -100.0
	MaxTrackGainDB, MaxClipGDB = 12.0, 24.0
)

type Project struct {
	SchemaVersion int        `json:"schemaVersion"`
	Name          string     `json:"name"`
	TempoBPM      float64    `json:"tempoBpm"`
	TimeSig       TimeSig    `json:"timeSig"`
	Master        Master     `json:"master"`
	Metronome     Metronome  `json:"metronome"`
	Monitoring    Monitoring `json:"monitoring,omitzero"`
	// Loop is the stretch the transport loops over (iss-npb5s0v); none (zero):
	// the whole project.
	Loop   Span    `json:"loop,omitzero"`
	Tracks []Track `json:"tracks"` // display order
	NextID int64   `json:"nextId"`
	// Audio overrides the user's default device settings for this project,
	// field by field; nil (or an empty field) means "use my default".
	Audio *Audio `json:"audio,omitempty"`
}

// Metronome is the project's click (iss-0d1wgr6): on the main output, never in
// takes. Level is 0.2..1 (0 means the default, DefaultClickLevel). CountInBars
// (0..2) plays before every recording, click on or not.
type Metronome struct {
	On          bool    `json:"on,omitempty"`
	Level       float64 `json:"level,omitempty"`
	RecordOnly  bool    `json:"recordOnly,omitempty"`
	CountInBars int     `json:"countInBars,omitempty"`
}

// Monitoring is how live inputs are heard (iss-frach61). Low-latency
// monitoring is on unless KeepSlowEffects: while a track plays its live input,
// effects that delay by more than LimitMs (0: DefaultLatencyLimitMs) are
// skipped, a pitch shifter's ~90 ms being added to every live input otherwise.
type Monitoring struct {
	KeepSlowEffects bool    `json:"keepSlowEffects,omitempty"`
	LimitMs         float64 `json:"limitMs,omitempty"`
}

// DefaultLatencyLimitMs is the low-latency limit of a project that has not set one.
const DefaultLatencyLimitMs = 10

// Limit is the limit to use: LimitMs, or the default when unset.
func (m Monitoring) Limit() float64 {
	if m.LimitMs == 0 {
		return DefaultLatencyLimitMs
	}
	return m.LimitMs
}

// DefaultClickLevel is the click level of a project that has not set one.
const DefaultClickLevel = 0.6

// ClickLevel is the level to play: Level, or the default when unset.
func (m Metronome) ClickLevel() float64 {
	if m.Level == 0 {
		return DefaultClickLevel
	}
	return m.Level
}

// Audio is a device preference. Every field is optional: an empty one defers to
// the next level (project → user → system default).
type Audio struct {
	Type       string  `json:"type,omitempty"`   // driver, e.g. "CoreAudio"
	Input      string  `json:"input,omitempty"`  // device name, or "none"
	Output     string  `json:"output,omitempty"` // device name
	SampleRate float64 `json:"sampleRate,omitempty"`
	BufferSize int     `json:"bufferSize,omitempty"`
}

// IsZero reports whether a has no preference at all.
func (a Audio) IsZero() bool { return a == Audio{} }

// Validate checks the numeric fields (names are checked against real devices
// when the preference is applied).
func (a Audio) Validate() error {
	if a.SampleRate != 0 && (math.IsNaN(a.SampleRate) || a.SampleRate < 8000 || a.SampleRate > 384000) {
		return fmt.Errorf("sample rate %v outside 8000..384000", a.SampleRate)
	}
	if a.BufferSize != 0 && (a.BufferSize < 16 || a.BufferSize > 8192) {
		return fmt.Errorf("buffer size %d outside 16..8192", a.BufferSize)
	}
	return nil
}

type TimeSig struct {
	Num int `json:"num"`
	Den int `json:"den"`
}

type Master struct {
	GainDB float64 `json:"gainDb"`
}

type Track struct {
	ID     int64   `json:"id"`
	Name   string  `json:"name"`
	Color  string  `json:"color,omitempty"` // CSS colour, UI-only
	GainDB float64 `json:"gainDb"`
	Pan    float64 `json:"pan"` // -1 (left) .. +1 (right)
	Mute   bool    `json:"mute"`
	Solo   bool    `json:"solo"`
	Input  *Input  `json:"input,omitempty"` // what the track records from; nil: nothing
	// Effects process the track (clips and monitored input) in order, before its
	// gain and pan. Recordings are taken before them (dry).
	Effects []Effect `json:"effects,omitempty"`
	Clips   []Clip   `json:"clips"` // any order; may overlap
	// Loops repeat stretches of the track (iss-npb5s0v); they never overlap.
	Loops []TrackLoop `json:"loops,omitempty"`
}

// Span is a stretch of the timeline, in seconds.
type Span struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// TrackLoop repeats whatever plays on its track in Start..End, back to back,
// from End until Until (a last repeat may be cut short). The repeats are
// linked: they are not clips of their own but follow the stretch as it is
// edited, and play over anything else there. The id shares the project's id
// space.
type TrackLoop struct {
	ID    int64   `json:"id"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Until float64 `json:"until"`
}

// Effect is one effect on a track. Type and parameter ids are the engine's
// (engine.EffectTypes); a missing parameter takes its default. The id shares the
// project's id space and keeps the effect's identity across edits.
type Effect struct {
	ID     int64              `json:"id"`
	Type   string             `json:"type"`
	Bypass bool               `json:"bypass,omitempty"`
	Params map[string]float64 `json:"params,omitempty"`
	// State is a hosted plugin's own saved state (base64), captured on save; its
	// Params (0..1) are applied on top.
	State string `json:"state,omitempty"`
}

// Clone deep-copies e.
func (e Effect) Clone() Effect {
	if e.Params != nil {
		e.Params = maps.Clone(e.Params)
	}
	return e
}

// Input kinds.
const (
	InputAudio = "audio"
	InputMIDI  = "midi"
)

// Monitor modes: when a track plays its live input.
const (
	MonitorAuto = "auto" // while armed (the default, also for "")
	MonitorOff  = "off"
	MonitorOn   = "on"
)

// Input is a track's recording source. Devices are named, not numbered, so a
// project still finds its devices after they move to another port; one that is
// not connected stays assigned and shows as unavailable.
type Input struct {
	Kind   string `json:"kind"`   // InputAudio or InputMIDI
	Device string `json:"device"` // audio input device or MIDI input, as listed
	// Audio only: channels [Channel, Channel+Channels) of the device, 0-based.
	Channel  int    `json:"channel,omitempty"`
	Channels int    `json:"channels,omitempty"` // 1 (mono) or 2 (stereo)
	Monitor  string `json:"monitor,omitempty"`  // MonitorAuto (default), MonitorOff, MonitorOn
}

// Validate checks an input's fields (not whether its device exists).
func (in Input) Validate() error {
	if strings.TrimSpace(in.Device) == "" {
		return errors.New("no device")
	}
	switch in.Kind {
	case InputAudio:
		if in.Channel < 0 || in.Channel > 255 {
			return fmt.Errorf("channel %d outside 0..255", in.Channel)
		}
		if in.Channels != 1 && in.Channels != 2 {
			return fmt.Errorf("%d channels: want 1 or 2", in.Channels)
		}
	case InputMIDI:
		if in.Channel != 0 || in.Channels != 0 {
			return errors.New("a MIDI input has no audio channels")
		}
	default:
		return fmt.Errorf("unknown input kind %q", in.Kind)
	}
	switch in.Monitor {
	case "", MonitorAuto, MonitorOff, MonitorOn:
	default:
		return fmt.Errorf("unknown monitor mode %q", in.Monitor)
	}
	return nil
}

// Clip plays [Offset, Offset+Length) of Source, starting at Start on the timeline.
type Clip struct {
	ID     int64   `json:"id"`
	Name   string  `json:"name"`
	Source string  `json:"source"` // bundle-relative, slash-separated, under audio/
	Start  float64 `json:"start"`
	Offset float64 `json:"offset"`
	Length float64 `json:"length"`
	GainDB float64 `json:"gainDb"`
	// Layer stacks overlapping clips on a track: where they overlap, only the
	// highest (Layer, ID) is heard. New clips get their own ID, so the newest is
	// on top; moving a clip raises it above the others.
	Layer int64 `json:"layer,omitempty"`
	// Take marks a comped section: this clip plays part of take clip Take (same
	// source, on the same track), chosen over the takes above it. Take lanes list
	// takes only and show their sections inside them; deleting a take deletes them.
	Take int64 `json:"take,omitempty"`
}

// New returns an empty project with defaults.
func New(name string) *Project {
	return &Project{
		SchemaVersion: SchemaVersion,
		Name:          name,
		TempoBPM:      120,
		TimeSig:       TimeSig{4, 4},
		Metronome:     Metronome{CountInBars: 1}, // que-3knd5de: a 1-bar count-in
		Tracks:        []Track{},
		NextID:        1,
	}
}

// NewID allocates the next ID.
func (p *Project) NewID() int64 {
	id := p.NextID
	p.NextID++
	return id
}

// Clone returns a deep copy.
func (p *Project) Clone() *Project {
	c := *p
	if p.Audio != nil {
		a := *p.Audio
		c.Audio = &a
	}
	c.Tracks = make([]Track, len(p.Tracks))
	for i, t := range p.Tracks {
		t.Clips = append([]Clip{}, t.Clips...)
		t.Loops = slices.Clone(t.Loops)
		if t.Input != nil {
			in := *t.Input
			t.Input = &in
		}
		if t.Effects != nil {
			fx := make([]Effect, len(t.Effects))
			for j, e := range t.Effects {
				fx[j] = e.Clone()
			}
			t.Effects = fx
		}
		c.Tracks[i] = t
	}
	return &c
}

// Track returns the track with id and its index, or nil, -1.
func (p *Project) Track(id int64) (*Track, int) {
	for i := range p.Tracks {
		if p.Tracks[i].ID == id {
			return &p.Tracks[i], i
		}
	}
	return nil, -1
}

// Clip returns the clip with id and the track holding it, or nil, nil.
func (p *Project) Clip(id int64) (*Clip, *Track) {
	for i := range p.Tracks {
		t := &p.Tracks[i]
		for j := range t.Clips {
			if t.Clips[j].ID == id {
				return &t.Clips[j], t
			}
		}
	}
	return nil, nil
}

// Sources lists every distinct clip source, in first-use order.
func (p *Project) Sources() []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range p.Tracks {
		for _, c := range t.Clips {
			if !seen[c.Source] {
				seen[c.Source] = true
				out = append(out, c.Source)
			}
		}
	}
	return out
}

// MinLoop is the shortest loop (seconds); MaxRepeats is how often a track loop
// may repeat.
const (
	MinLoop    = 0.05
	MaxRepeats = 1000
)

func cmpFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// Length is the end of the last clip (or track loop), in seconds.
func (p *Project) Length() float64 {
	var end float64
	for _, t := range p.Tracks {
		for _, c := range t.Clips {
			end = max(end, c.Start+c.Length)
		}
		for _, l := range t.Loops {
			end = max(end, l.Until)
		}
	}
	return end
}

// ValidationError lists everything wrong with a project, not just the first problem.
type ValidationError struct{ Problems []string }

func (e *ValidationError) Error() string {
	return "invalid project: " + strings.Join(e.Problems, "; ")
}

// Validate checks structure and ranges. It does not touch the file system.
func (p *Project) Validate() error {
	var probs []string
	bad := func(format string, a ...any) { probs = append(probs, fmt.Sprintf(format, a...)) }
	finite := func(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
	inRange := func(v, lo, hi float64) bool { return finite(v) && v >= lo && v <= hi }

	if p.SchemaVersion != SchemaVersion {
		bad("schemaVersion %d, want %d", p.SchemaVersion, SchemaVersion)
	}
	if !inRange(p.TempoBPM, MinTempo, MaxTempo) {
		bad("tempo %v outside %v..%v", p.TempoBPM, MinTempo, MaxTempo)
	}
	if p.TimeSig.Num < 1 || p.TimeSig.Num > 32 {
		bad("time signature numerator %d outside 1..32", p.TimeSig.Num)
	}
	switch p.TimeSig.Den {
	case 1, 2, 4, 8, 16, 32:
	default:
		bad("time signature denominator %d is not a power of two up to 32", p.TimeSig.Den)
	}
	if p.Audio != nil {
		if err := p.Audio.Validate(); err != nil {
			bad("audio: %v", err)
		}
	}
	if !inRange(p.Master.GainDB, MinGainDB, MaxTrackGainDB) {
		bad("master gain %v dB out of range", p.Master.GainDB)
	}
	if l := p.Loop; l != (Span{}) && !(finite(l.Start) && finite(l.End) && l.Start >= 0 && l.End-l.Start >= MinLoop) {
		bad("loop %v..%v is not a stretch of at least %v s", l.Start, l.End, MinLoop)
	}
	if m := p.Monitoring; m.LimitMs < 0 || m.LimitMs > 100 {
		bad("low-latency limit %v ms out of range", m.LimitMs)
	}
	if m := p.Metronome; m.Level != 0 && !inRange(m.Level, 0.2, 1) || m.CountInBars < 0 || m.CountInBars > 2 {
		bad("metronome level %v or count-in %d bars out of range", m.Level, m.CountInBars)
	}

	ids := map[int64]string{}
	useID := func(id int64, what string) {
		switch {
		case id <= 0:
			bad("%s has non-positive id %d", what, id)
		case id >= p.NextID:
			bad("%s id %d is not below nextId %d", what, id, p.NextID)
		case ids[id] != "":
			bad("id %d used by both %s and %s", id, ids[id], what)
		default:
			ids[id] = what
		}
	}

	for _, t := range p.Tracks {
		tw := fmt.Sprintf("track %d", t.ID)
		useID(t.ID, tw)
		if !inRange(t.GainDB, MinGainDB, MaxTrackGainDB) {
			bad("%s gain %v dB out of range", tw, t.GainDB)
		}
		if !inRange(t.Pan, -1, 1) {
			bad("%s pan %v outside -1..1", tw, t.Pan)
		}
		if t.Input != nil {
			if err := t.Input.Validate(); err != nil {
				bad("%s input: %v", tw, err)
			}
		}
		for _, e := range t.Effects {
			ew := fmt.Sprintf("effect %d", e.ID)
			useID(e.ID, ew)
			if strings.TrimSpace(e.Type) == "" {
				bad("%s has no type", ew)
			}
			for k, v := range e.Params {
				if !finite(v) {
					bad("%s param %q is %v", ew, k, v)
				}
			}
		}
		loops := slices.Clone(t.Loops)
		slices.SortFunc(loops, func(a, b TrackLoop) int { return cmpFloat(a.Start, b.Start) })
		for i, l := range loops {
			lw := fmt.Sprintf("loop %d", l.ID)
			useID(l.ID, lw)
			if !(finite(l.Start) && finite(l.End) && finite(l.Until) && l.Start >= 0 && l.End-l.Start >= MinLoop && l.Until >= l.End) {
				bad("%s %v..%v until %v is not a stretch of at least %v s", lw, l.Start, l.End, l.Until, MinLoop)
			}
			if (l.Until-l.End)/(l.End-l.Start) > MaxRepeats {
				bad("%s repeats more than %d times", lw, MaxRepeats)
			}
			if i > 0 && l.Start < loops[i-1].Until-1e-9 {
				bad("%s overlaps loop %d", lw, loops[i-1].ID)
			}
		}
		for _, c := range t.Clips {
			cw := fmt.Sprintf("clip %d", c.ID)
			useID(c.ID, cw)
			if !finite(c.Start) || c.Start < 0 {
				bad("%s start %v is negative", cw, c.Start)
			}
			if !finite(c.Offset) || c.Offset < 0 {
				bad("%s offset %v is negative", cw, c.Offset)
			}
			if !finite(c.Length) || c.Length <= 0 {
				bad("%s length %v is not positive", cw, c.Length)
			}
			if !inRange(c.GainDB, MinGainDB, MaxClipGDB) {
				bad("%s gain %v dB out of range", cw, c.GainDB)
			}
			if c.Layer < 0 || c.Layer >= p.NextID {
				bad("%s layer %d is not in [0, nextId)", cw, c.Layer)
			}
			if err := CheckSource(c.Source); err != nil {
				bad("%s: %v", cw, err)
			}
		}
	}

	if len(probs) > 0 {
		return &ValidationError{probs}
	}
	return nil
}

// CheckSource requires a clean, relative, slash-separated path inside audio/.
func CheckSource(s string) error {
	if s == "" {
		return errors.New("empty source")
	}
	if strings.Contains(s, `\`) || path.IsAbs(s) || path.Clean(s) != s ||
		!strings.HasPrefix(s, AudioDir+"/") || len(s) == len(AudioDir)+1 {
		return fmt.Errorf("source %q must be a clean relative path under %s/", s, AudioDir)
	}
	return nil
}
