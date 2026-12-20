package session

import (
	"daw/engine"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"

	"daw/project"
)

// Command is one client intent, as JSON. Optional fields are pointers: absent
// means "leave as is". Field use per type is listed on the edits table.
type Command struct {
	Type  string `json:"type"`
	ReqID string `json:"reqId,omitempty"` // echoed in the result
	// Gesture groups a continuous interaction (a fader or clip drag): consecutive
	// edits with the same non-empty gesture are one undo step.
	Gesture string `json:"gesture,omitempty"`

	Path    string  `json:"path,omitempty"`
	Name    *string `json:"name,omitempty"`
	Color   *string `json:"color,omitempty"`
	Index   *int    `json:"index,omitempty"`
	TrackID int64   `json:"trackId,omitempty"`
	ClipID  int64   `json:"clipId,omitempty"`
	// Downbeat (timeline seconds) is where a bar should start (setTempoFromAudio).
	Downbeat *float64 `json:"downbeat,omitempty"`
	// From and To (seconds on the timeline) pick a section (chooseTake).
	From *float64 `json:"from,omitempty"`
	To   *float64 `json:"to,omitempty"`
	// EffectID names an effect (openEffectWindow).
	EffectID int64 `json:"effectId,omitempty"`
	// InputGain is the device's own input gain, 0..1 (setInputGain).
	InputGain *float64           `json:"inputGain,omitempty"`
	Source    string             `json:"source,omitempty"`
	Start     *float64           `json:"start,omitempty"`
	Offset    *float64           `json:"offset,omitempty"`
	Length    *float64           `json:"length,omitempty"`
	GainDB    *float64           `json:"gainDb,omitempty"`
	Pan       *float64           `json:"pan,omitempty"`
	Mute      *bool              `json:"mute,omitempty"`
	Solo      *bool              `json:"solo,omitempty"`
	BPM       *float64           `json:"bpm,omitempty"`
	Num       *int               `json:"num,omitempty"`
	Den       *int               `json:"den,omitempty"`
	On        bool               `json:"on,omitempty"`
	Audio     *project.Audio     `json:"audio,omitempty"`
	Input     *project.Input     `json:"input,omitempty"`
	Effects   []project.Effect   `json:"effects,omitempty"`
	Metronome *project.Metronome `json:"metronome,omitempty"`
	// Monitoring is setMonitoring's whole setting.
	Monitoring *project.Monitoring `json:"monitoring,omitempty"`
}

type editFunc func(s *Session, p *project.Project, c Command) (Result, error)

// edits are the model-changing commands. Each mutates p (a clone); the session
// validates, reconciles the engine and publishes.
var edits = map[string]editFunc{
	// addTrack {name?, index?}
	"addTrack": func(_ *Session, p *project.Project, c Command) (Result, error) {
		t := project.Track{ID: p.NewID(), Clips: []project.Clip{}}
		t.Name = fmt.Sprintf("Track %d", len(p.Tracks)+1)
		if c.Name != nil {
			t.Name = *c.Name
		}
		if c.Color != nil {
			t.Color = *c.Color
		}
		i := len(p.Tracks)
		if c.Index != nil && *c.Index >= 0 && *c.Index < i {
			i = *c.Index
		}
		p.Tracks = append(p.Tracks[:i], append([]project.Track{t}, p.Tracks[i:]...)...)
		return Result{TrackID: t.ID}, nil
	},
	// removeTrack {trackId}
	"removeTrack": func(_ *Session, p *project.Project, c Command) (Result, error) {
		_, i := p.Track(c.TrackID)
		if i < 0 {
			return Result{}, errNoTrack(c.TrackID)
		}
		p.Tracks = append(p.Tracks[:i], p.Tracks[i+1:]...)
		return Result{}, nil
	},
	// moveTrack {trackId, index}
	"moveTrack": func(_ *Session, p *project.Project, c Command) (Result, error) {
		t, i := p.Track(c.TrackID)
		if i < 0 {
			return Result{}, errNoTrack(c.TrackID)
		}
		if c.Index == nil {
			return Result{}, errors.New("moveTrack: no index")
		}
		moved := *t
		p.Tracks = append(p.Tracks[:i], p.Tracks[i+1:]...)
		j := max(0, min(*c.Index, len(p.Tracks)))
		p.Tracks = append(p.Tracks[:j], append([]project.Track{moved}, p.Tracks[j:]...)...)
		return Result{}, nil
	},
	// setTrack {trackId, name?, color?, gainDb?, pan?, mute?, solo?}
	"setTrack": func(_ *Session, p *project.Project, c Command) (Result, error) {
		t, _ := p.Track(c.TrackID)
		if t == nil {
			return Result{}, errNoTrack(c.TrackID)
		}
		set(&t.Name, c.Name)
		set(&t.Color, c.Color)
		set(&t.GainDB, c.GainDB)
		set(&t.Pan, c.Pan)
		set(&t.Mute, c.Mute)
		set(&t.Solo, c.Solo)
		return Result{}, nil
	},
	// setTrackInput {trackId, input?}: what the track records from; no input
	// clears it (and disarms the track).
	"setTrackInput": func(_ *Session, p *project.Project, c Command) (Result, error) {
		t, _ := p.Track(c.TrackID)
		if t == nil {
			return Result{}, errNoTrack(c.TrackID)
		}
		t.Input = nil
		if c.Input != nil {
			in := *c.Input
			t.Input = &in
		}
		return Result{}, nil
	},
	// setTrackEffects {trackId, effects}: the track's whole chain, in order. An
	// effect with id 0 is new and gets an id. During a record pass only values and
	// bypass may change (adding, removing or reordering rebuilds the graph).
	"setTrackEffects": func(s *Session, p *project.Project, c Command) (Result, error) {
		t, _ := p.Track(c.TrackID)
		if t == nil {
			return Result{}, errNoTrack(c.TrackID)
		}
		var chain []project.Effect
		for _, e := range c.Effects {
			e = e.Clone()
			if s.effectType(e.Type) == nil && slices.ContainsFunc(t.Effects, func(o project.Effect) bool {
				return o.ID == e.ID && o.Type == e.Type && e.ID != 0
			}) {
				chain = append(chain, e) // its plugin is missing: kept as it is, not played
				continue
			}
			if err := s.checkEffect(&e); err != nil {
				return Result{}, err
			}
			if e.ID == 0 {
				e.ID = p.NewID()
			}
			chain = append(chain, e)
		}
		if s.info.Recording && !sameShape(t.Effects, chain) {
			return Result{}, fmt.Errorf("adding, removing or reordering effects: %w", ErrRecording)
		}
		t.Effects = chain
		return Result{}, nil
	},
	// addClip {trackId, source, start?, offset?, length?, gainDb?, name?}
	// Length defaults to the rest of the source file after offset.
	"addClip": func(s *Session, p *project.Project, c Command) (Result, error) {
		t, _ := p.Track(c.TrackID)
		if t == nil {
			return Result{}, errNoTrack(c.TrackID)
		}
		if err := project.CheckSource(c.Source); err != nil {
			return Result{}, err
		}
		info, err := s.eng.AudioFileInfo(project.SourcePath(s.info.Path, c.Source))
		if err != nil {
			return Result{}, err
		}
		cl := project.Clip{ID: p.NewID(), Source: c.Source, Name: stem(c.Source)}
		cl.Layer = cl.ID // newest on top
		set(&cl.Name, c.Name)
		set(&cl.Start, c.Start)
		set(&cl.Offset, c.Offset)
		set(&cl.GainDB, c.GainDB)
		cl.Length = info.LengthSec - cl.Offset
		set(&cl.Length, c.Length)
		t.Clips = append(t.Clips, cl)
		return Result{ClipID: cl.ID}, nil
	},
	// setClip {clipId, trackId?, start?, offset?, length?, gainDb?, name?}
	// A trackId moves the clip to that track. A move (to another track, or in
	// time with the same offset, unlike a left trim) raises it above the clips there.
	"setClip": func(_ *Session, p *project.Project, c Command) (Result, error) {
		cl, from := p.Clip(c.ClipID)
		if cl == nil {
			return Result{}, fmt.Errorf("no clip %d", c.ClipID)
		}
		moved := c.TrackID != 0 && c.TrackID != from.ID ||
			c.Start != nil && *c.Start != cl.Start && (c.Offset == nil || *c.Offset == cl.Offset)
		set(&cl.Name, c.Name)
		set(&cl.Start, c.Start)
		set(&cl.Offset, c.Offset)
		set(&cl.Length, c.Length)
		set(&cl.GainDB, c.GainDB)
		if c.TrackID != 0 && c.TrackID != from.ID {
			to, _ := p.Track(c.TrackID)
			if to == nil {
				return Result{}, errNoTrack(c.TrackID)
			}
			mc := *cl
			removeClip(from, cl.ID)
			to.Clips = append(to.Clips, mc)
			cl, from = &to.Clips[len(to.Clips)-1], to
		}
		if moved {
			raise(p, from, cl)
		}
		return Result{}, nil
	},
	// chooseTake {clipId, from?, to?}: the take is heard from..to (default: all
	// of it) where it overlaps others on its track (take lanes iss-33x376w,
	// comping). Nothing is lost: the others stay underneath. Already heard there:
	// no change, no undo step.
	"chooseTake": func(_ *Session, p *project.Project, c Command) (Result, error) {
		cl, t := p.Clip(c.ClipID)
		if cl == nil {
			return Result{}, fmt.Errorf("no clip %d", c.ClipID)
		}
		if cl.Take != 0 { // a section: choose for its take
			if cl, t = p.Clip(cl.Take); cl == nil {
				return Result{}, fmt.Errorf("no take %d", c.ClipID)
			}
		}
		from, to := cl.Start, cl.Start+cl.Length
		if c.From != nil {
			from = max(from, *c.From)
		}
		if c.To != nil {
			to = min(to, *c.To)
		}
		if math.IsNaN(from) || math.IsNaN(to) || to-from < minSection {
			return Result{}, fmt.Errorf("chooseTake: the section must be at least %g s inside the take", minSection)
		}
		chooseTake(p, t, cl, from, to)
		return Result{}, nil
	},
	// removeClip {clipId}
	"removeClip": func(_ *Session, p *project.Project, c Command) (Result, error) {
		cl, t := p.Clip(c.ClipID)
		if cl == nil {
			return Result{}, fmt.Errorf("no clip %d", c.ClipID)
		}
		removeClip(t, c.ClipID)
		// A take's comped sections go with it.
		t.Clips = slices.DeleteFunc(t.Clips, func(o project.Clip) bool { return o.Take == c.ClipID })
		return Result{}, nil
	},
	// setTempo {bpm?, num?, den?}
	"setTempo": func(_ *Session, p *project.Project, c Command) (Result, error) {
		set(&p.TempoBPM, c.BPM)
		set(&p.TimeSig.Num, c.Num)
		set(&p.TimeSig.Den, c.Den)
		return Result{}, nil
	},
	// setTempoFromAudio {bpm, downbeat?}: a detected tempo (iss-4xcbrp1); with a
	// downbeat, every clip moves (by less than a bar) so it falls on a bar line.
	"setTempoFromAudio": func(_ *Session, p *project.Project, c Command) (Result, error) {
		if c.BPM == nil || !(*c.BPM >= project.MinTempo && *c.BPM <= project.MaxTempo) {
			return Result{}, fmt.Errorf("setTempoFromAudio: bpm %v..%v required", project.MinTempo, project.MaxTempo)
		}
		if c.Downbeat != nil && (math.IsNaN(*c.Downbeat) || math.IsInf(*c.Downbeat, 0)) {
			return Result{}, fmt.Errorf("setTempoFromAudio: bad downbeat")
		}
		alignToBars(p, *c.BPM, c.Downbeat)
		return Result{}, nil
	},
	// setMetronome {metronome}: the click and count-in (iss-0d1wgr6)
	"setMetronome": func(_ *Session, p *project.Project, c Command) (Result, error) {
		if c.Metronome == nil {
			return Result{}, fmt.Errorf("setMetronome: metronome required")
		}
		p.Metronome = *c.Metronome
		return Result{}, nil
	},
	// setMonitoring {monitoring}: low-latency monitoring (iss-frach61)
	"setMonitoring": func(_ *Session, p *project.Project, c Command) (Result, error) {
		if c.Monitoring == nil {
			return Result{}, fmt.Errorf("setMonitoring: monitoring required")
		}
		p.Monitoring = *c.Monitoring
		return Result{}, nil
	},
	// setMaster {gainDb}
	"setMaster": func(_ *Session, p *project.Project, c Command) (Result, error) {
		set(&p.Master.GainDB, c.GainDB)
		return Result{}, nil
	},
	// setProjectAudio {audio?}: the project's device override; none (or an empty
	// one) clears it, so the user's default applies.
	"setProjectAudio": func(_ *Session, p *project.Project, c Command) (Result, error) {
		if c.Audio == nil || c.Audio.IsZero() {
			p.Audio = nil
			return Result{}, nil
		}
		a := *c.Audio
		p.Audio = &a
		return Result{}, nil
	},
	// renameProject {name}
	"renameProject": func(_ *Session, p *project.Project, c Command) (Result, error) {
		set(&p.Name, c.Name)
		return Result{}, nil
	},
	// importAudio {path, trackId?, start?}: copies the file into the bundle and
	// adds a clip of all of it, on a new track named after it unless trackId is given.
	"importAudio": func(s *Session, p *project.Project, c Command) (Result, error) {
		if c.Path == "" {
			return Result{}, errors.New("importAudio: no path")
		}
		info, err := s.eng.AudioFileInfo(c.Path)
		if err != nil {
			return Result{}, err
		}
		source, err := project.Import(s.info.Path, c.Path)
		if err != nil {
			return Result{}, err
		}
		var r Result
		t, _ := p.Track(c.TrackID)
		if t == nil {
			if c.TrackID != 0 {
				return Result{}, errNoTrack(c.TrackID)
			}
			nt := project.Track{ID: p.NewID(), Name: stem(source), Clips: []project.Clip{}}
			p.Tracks = append(p.Tracks, nt)
			t = &p.Tracks[len(p.Tracks)-1]
			r.TrackID = nt.ID
		}
		cl := project.Clip{ID: p.NewID(), Name: stem(source), Source: source, Length: info.LengthSec}
		cl.Layer = cl.ID
		set(&cl.Start, c.Start)
		t.Clips = append(t.Clips, cl)
		r.ClipID = cl.ID
		return r, nil
	},
}

// raise puts cl (on track t) above every other clip on t, unless it already is.
func raise(p *project.Project, t *project.Track, cl *project.Clip) {
	for _, o := range t.Clips {
		if o.ID != cl.ID && (o.Layer > cl.Layer || o.Layer == cl.Layer && o.ID > cl.ID) {
			cl.Layer = p.NewID()
			return
		}
	}
}

func set[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}

// minSection is the shortest section chooseTake picks (shorter drags are clicks).
const minSection = 0.01

// chooseTake makes take heard from..to on t. Sections of any take in that range
// are trimmed away; then, unless take is already heard there, it is raised
// (the whole take) or a section of it is added on top, joined to its own
// neighbouring sections.
func chooseTake(p *project.Project, t *project.Track, take *project.Clip, from, to float64) {
	takeID, whole := take.ID, from <= take.Start+1e-9 && to >= take.Start+take.Length-1e-9
	tk := *take
	if heardThroughout(t, takeID, from, to) {
		return
	}
	var kept []project.Clip
	for _, o := range t.Clips {
		end := o.Start + o.Length
		if o.Take == 0 || end <= from || o.Start >= to {
			kept = append(kept, o)
			continue
		}
		if o.Start < from { // the part before
			l := o
			l.Length = from - o.Start
			kept = append(kept, l)
		}
		if end > to { // the part after (a new clip if the part before kept the ID)
			r := o
			if o.Start < from {
				r.ID = p.NewID()
			}
			r.Offset += to - o.Start
			r.Start, r.Length = to, end-to
			kept = append(kept, r)
		}
	}
	t.Clips = kept
	if heardThroughout(t, takeID, from, to) { // it was only under sections
		return
	}
	if whole {
		for i := range t.Clips {
			if t.Clips[i].ID == takeID {
				raise(p, t, &t.Clips[i])
			}
		}
		return
	}
	// Join with this take's sections that end at from or start at to.
	for i := 0; i < len(t.Clips); i++ {
		o := t.Clips[i]
		if o.Take != takeID {
			continue
		}
		if math.Abs(o.Start+o.Length-from) < 1e-9 || math.Abs(o.Start-to) < 1e-9 {
			from, to = min(from, o.Start), max(to, o.Start+o.Length)
			t.Clips = append(t.Clips[:i], t.Clips[i+1:]...)
			i--
		}
	}
	id := p.NewID()
	t.Clips = append(t.Clips, project.Clip{
		ID: id, Name: tk.Name, Source: tk.Source, Start: from, Offset: tk.Offset + (from - tk.Start),
		Length: to - from, GainDB: tk.GainDB, Layer: id, Take: takeID,
	})
}

// heardThroughout reports whether take (itself or its sections) is the top clip
// everywhere in from..to.
func heardThroughout(t *project.Track, take int64, from, to float64) bool {
	above := func(a, b project.Clip) bool { return a.Layer > b.Layer || a.Layer == b.Layer && a.ID > b.ID }
	// Walk the range: at each point the top clip covering it must be the take's.
	for cur := from; cur < to-1e-9; {
		var top *project.Clip
		for i := range t.Clips {
			o := t.Clips[i]
			if o.Start <= cur+1e-9 && o.Start+o.Length > cur+1e-9 && (top == nil || above(o, *top)) {
				top = &t.Clips[i]
			}
		}
		if top == nil || top.ID != take && top.Take != take {
			return false
		}
		// Next point where the top could change: the nearest clip edge after cur.
		next := to
		for _, o := range t.Clips {
			for _, e := range []float64{o.Start, o.Start + o.Length} {
				if e > cur+1e-9 && e < next {
					next = e
				}
			}
		}
		cur = next
	}
	return true
}

func removeClip(t *project.Track, id int64) {
	for i := range t.Clips {
		if t.Clips[i].ID == id {
			t.Clips = append(t.Clips[:i], t.Clips[i+1:]...)
			return
		}
	}
}

func stem(source string) string {
	b := filepath.Base(source)
	return strings.TrimSuffix(b, filepath.Ext(b))
}

func errNoTrack(id int64) error { return fmt.Errorf("no track %d", id) }

// checkEffect checks an effect against the engine's catalogue and clamps its
// values to range. An id other than 0 must already be on some track or be new
// to the project; the project's validation catches reuse.
func (s *Session) checkEffect(e *project.Effect) error {
	i := slices.IndexFunc(s.effectTypes, func(t engine.EffectType) bool { return t.Type == e.Type })
	if i < 0 {
		return fmt.Errorf("no effect type %q", e.Type)
	}
	if e.ID < 0 {
		return fmt.Errorf("effect id %d", e.ID)
	}
	ty := s.effectTypes[i]
	if e.ID == 0 && ty.Kind == "plugin" && e.State == "" {
		// A new plugin starts at its defaults, all of them in the model, so undo
		// and reload put back exactly what was heard.
		if e.Params == nil {
			e.Params = map[string]float64{}
		}
		for _, p := range ty.Params {
			if _, ok := e.Params[p.ID]; !ok {
				e.Params[p.ID] = p.Default
			}
		}
	}
	for k, v := range e.Params {
		j := slices.IndexFunc(ty.Params, func(p engine.EffectParam) bool { return p.ID == k })
		if j < 0 {
			return fmt.Errorf("%s has no parameter %q", ty.Name, k)
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("%s %s is %v", ty.Name, k, v)
		}
		e.Params[k] = max(ty.Params[j].Min, min(ty.Params[j].Max, v))
	}
	return nil
}

// sameShape: the same effects (ids and types) in the same order.
func sameShape(a, b []project.Effect) bool {
	return slices.EqualFunc(a, b, func(x, y project.Effect) bool { return x.ID == y.ID && x.Type == y.Type })
}
