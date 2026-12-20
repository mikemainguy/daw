package session

import (
	"cmp"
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
	// NewFrom and NewTo are where moveSection puts the section; At is where
	// splitSection cuts (iss-4h3ks5r).
	NewFrom *float64 `json:"newFrom,omitempty"`
	NewTo   *float64 `json:"newTo,omitempty"`
	At      *float64 `json:"at,omitempty"`
	// By is how far moveRegion moves (seconds); ToTrackID is where pasteRange
	// pastes (default: the same track). Track edits: iss-jtqjhdp.
	By *float64 `json:"by,omitempty"`
	// LoopID names a track loop; Until is how long it repeats (iss-npb5s0v).
	LoopID    int64    `json:"loopId,omitempty"`
	Until     *float64 `json:"until,omitempty"`
	ToTrackID int64    `json:"toTrackId,omitempty"`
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
		chooseTake(p, t, cl, from, to, true)
		return Result{}, nil
	},
	// Editing comp sections (iss-4h3ks5r): a section is a heard part of a
	// take, as the take rows show it. clipId is the take or one of its sections.
	//
	// deleteSection {clipId, from, to}: the take stops being heard there and what
	// is underneath plays again.
	"deleteSection": func(_ *Session, p *project.Project, c Command) (Result, error) {
		take, t, from, to, err := sectionArgs(p, c)
		if err != nil {
			return Result{}, err
		}
		return Result{}, unchooseTake(p, t, take, from, to)
	},
	// moveSection {clipId, from, to, newFrom, newTo}: the take is heard over
	// newFrom..newTo instead of from..to (a slide, or one edge moved); the audio
	// stays in time with the take.
	"moveSection": func(_ *Session, p *project.Project, c Command) (Result, error) {
		take, t, from, to, err := sectionArgs(p, c)
		if err != nil {
			return Result{}, err
		}
		if c.NewFrom == nil || c.NewTo == nil {
			return Result{}, fmt.Errorf("moveSection: newFrom and newTo required")
		}
		nf, nt := max(take.Start, *c.NewFrom), min(take.Start+take.Length, *c.NewTo)
		if math.IsNaN(nf) || math.IsNaN(nt) || nt-nf < minSection {
			return Result{}, fmt.Errorf("moveSection: the section must be at least %g s inside the take", minSection)
		}
		tk := *take
		if err := unchooseTake(p, t, take, from, to); err != nil {
			return Result{}, err
		}
		cl, _ := p.Clip(tk.ID)
		chooseTake(p, t, cl, nf, nt, false)
		return Result{}, nil
	},
	// splitSection {clipId, at}: cuts the section heard at `at` in two, so each
	// half can be moved or deleted on its own.
	"splitSection": func(_ *Session, p *project.Project, c Command) (Result, error) {
		cl, t := p.Clip(c.ClipID)
		if cl == nil {
			return Result{}, fmt.Errorf("no clip %d", c.ClipID)
		}
		if c.At == nil || math.IsNaN(*c.At) {
			return Result{}, fmt.Errorf("splitSection: at required")
		}
		return Result{}, splitSection(p, t, cl.ID, *c.At)
	},
	// Track edits (iss-jtqjhdp): each cuts through every take and comp section on
	// the track, so the comp stays as it was. A region is a stretch of the
	// track with no gap or cut in it, named by its from..to.
	//
	// splitTrack {trackId, at}: cuts everything at `at`; the parts then move and
	// trim on their own.
	"splitTrack": func(_ *Session, p *project.Project, c Command) (Result, error) {
		t, _ := p.Track(c.TrackID)
		if t == nil {
			return Result{}, errNoTrack(c.TrackID)
		}
		if c.At == nil || !finite(*c.At) {
			return Result{}, fmt.Errorf("splitTrack: at required")
		}
		if !cutTrack(p, t, *c.At) {
			return Result{}, fmt.Errorf("nothing on %s to split at %.2f s", t.Name, *c.At)
		}
		return Result{}, nil
	},
	// deleteRange {trackId, from, to}: removes that stretch of every clip,
	// leaving a gap (later audio stays where it is).
	"deleteRange": func(_ *Session, p *project.Project, c Command) (Result, error) {
		t, from, to, err := trackRange(p, c)
		if err != nil {
			return Result{}, err
		}
		cutTrack(p, t, from)
		cutTrack(p, t, to)
		n := len(t.Clips)
		t.Clips = slices.DeleteFunc(t.Clips, func(o project.Clip) bool {
			return o.Start >= from-1e-6 && o.Start+o.Length <= to+1e-6
		})
		if len(t.Clips) == n {
			return Result{}, fmt.Errorf("nothing on %s between %.2f and %.2f s", t.Name, from, to)
		}
		return Result{}, nil
	},
	// moveRegion {trackId, from, to, by}: moves every clip inside from..to by
	// `by` seconds, takes and sections together; where it lands on other audio
	// it plays on top (as a new recording would).
	"moveRegion": func(_ *Session, p *project.Project, c Command) (Result, error) {
		t, from, to, err := trackRange(p, c)
		if err != nil {
			return Result{}, err
		}
		if c.By == nil || !finite(*c.By) {
			return Result{}, fmt.Errorf("moveRegion: by required")
		}
		in := regionClips(t, from, to)
		if len(in) == 0 {
			return Result{}, fmt.Errorf("nothing on %s between %.2f and %.2f s", t.Name, from, to)
		}
		by := *c.By
		for _, i := range in {
			by = max(by, -t.Clips[i].Start) // not before 0
		}
		if math.Abs(by) < 1e-9 {
			return Result{}, nil
		}
		for _, i := range in {
			t.Clips[i].Start += by
		}
		raiseAll(p, t, in)
		return Result{}, nil
	},
	// trimRegion {trackId, from, to, newFrom, newTo}: moves the region's start
	// and/or end. In, it cuts every clip there; out, the clips that start (or
	// end) at that edge grow back as far as their recordings go.
	"trimRegion": func(s *Session, p *project.Project, c Command) (Result, error) {
		t, from, to, err := trackRange(p, c)
		if err != nil {
			return Result{}, err
		}
		if c.NewFrom == nil || c.NewTo == nil || !finite(*c.NewFrom) || !finite(*c.NewTo) {
			return Result{}, fmt.Errorf("trimRegion: newFrom and newTo required")
		}
		nf, nt := max(0, *c.NewFrom), *c.NewTo
		if nt-nf < minSection {
			return Result{}, fmt.Errorf("trimRegion: at least %g s must be left", minSection)
		}
		if len(regionClips(t, from, to)) == 0 {
			return Result{}, fmt.Errorf("nothing on %s between %.2f and %.2f s", t.Name, from, to)
		}
		// Grow first (onto the old edges), then cut.
		if nf < from {
			growEdge(s, p, t, from, to, from-nf, true)
		}
		if nt > to {
			growEdge(s, p, t, from, to, nt-to, false)
		}
		if nf > from {
			cutTrack(p, t, nf)
			t.Clips = slices.DeleteFunc(t.Clips, func(o project.Clip) bool {
				return o.Start >= from-1e-6 && o.Start+o.Length <= nf+1e-6
			})
		}
		if nt < to {
			cutTrack(p, t, nt)
			t.Clips = slices.DeleteFunc(t.Clips, func(o project.Clip) bool {
				return o.Start >= nt-1e-6 && o.Start+o.Length <= to+1e-6
			})
		}
		return Result{}, nil
	},
	// pasteRange {trackId, from, to, at, toTrackId?}: copies that stretch of the
	// track (every take and section, cut at from and to) to `at` on toTrackId
	// (default: the same track), on top of what is there. Duplicate is a paste
	// at `to`.
	"pasteRange": func(_ *Session, p *project.Project, c Command) (Result, error) {
		t, from, to, err := trackRange(p, c)
		if err != nil {
			return Result{}, err
		}
		if c.At == nil || !finite(*c.At) || *c.At < 0 {
			return Result{}, fmt.Errorf("pasteRange: at required")
		}
		dst := t
		if c.ToTrackID != 0 {
			if dst, _ = p.Track(c.ToTrackID); dst == nil {
				return Result{}, errNoTrack(c.ToTrackID)
			}
		}
		// Cut a copy of the track, keeping its ids out of the project's.
		scratch := project.Track{Clips: slices.Clone(t.Clips)}
		next := p.NextID
		cutTrack(p, &scratch, from)
		cutTrack(p, &scratch, to)
		p.NextID = next // the scratch pieces' ids are given out again below
		var in []project.Clip
		for _, o := range scratch.Clips {
			if o.Start >= from-1e-6 && o.Start+o.Length <= to+1e-6 {
				in = append(in, o)
			}
		}
		if len(in) == 0 {
			return Result{}, fmt.Errorf("nothing on %s between %.2f and %.2f s to copy", t.Name, from, to)
		}
		slices.SortFunc(in, func(a, b project.Clip) int { return cmp.Or(cmp.Compare(a.Layer, b.Layer), cmp.Compare(a.ID, b.ID)) })
		ids := map[int64]int64{}
		for i := range in {
			id := p.NewID()
			ids[in[i].ID] = id
			in[i].ID, in[i].Layer = id, id // bottom to top, above all there
			in[i].Start += *c.At - from
		}
		for i := range in {
			if in[i].Take != 0 {
				in[i].Take = ids[in[i].Take] // its take was cut with it, so copied too
			}
		}
		dst.Clips = append(dst.Clips, in...)
		return Result{}, nil
	},
	// eraseTake {clipId, from, to} (iss-qwftyyv): that stretch of the take (clipId
	// is the take or one of its sections) is gone, with its sections there;
	// where it was heard, what is underneath plays (or nothing). Undo brings it
	// back.
	"eraseTake": func(_ *Session, p *project.Project, c Command) (Result, error) {
		take, t, from, to, err := sectionArgs(p, c)
		if err != nil {
			return Result{}, err
		}
		id := take.ID
		end := take.Start + take.Length
		of := func(id int64) func(project.Clip) bool {
			return func(o project.Clip) bool { return o.ID == id || o.Take == id }
		}
		if to < end-minSection/2 { // keep what is after: cut there first
			cutClips(p, t, to, of(id))
		}
		if from > take.Start+minSection/2 { // the middle part is the right one
			_, right := cutClips(p, t, from, of(id))
			id = right[id]
		}
		t.Clips = slices.DeleteFunc(t.Clips, of(id))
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
// join: merge with this take's sections that touch from..to (a comp choice);
// section editing passes false so the user's splits stay.
func chooseTake(p *project.Project, t *project.Track, take *project.Clip, from, to float64, join bool) {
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
	for i := 0; join && i < len(t.Clips); i++ {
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

const eps = 1e-9

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// trackRange reads a track edit's track and from..to.
func trackRange(p *project.Project, c Command) (*project.Track, float64, float64, error) {
	t, _ := p.Track(c.TrackID)
	if t == nil {
		return nil, 0, 0, errNoTrack(c.TrackID)
	}
	if c.From == nil || c.To == nil || !finite(*c.From) || !finite(*c.To) {
		return nil, 0, 0, fmt.Errorf("%s: from and to required", c.Type)
	}
	from, to := max(0, *c.From), *c.To
	if to-from < minSection {
		return nil, 0, 0, fmt.Errorf("%s: the range must be at least %g s", c.Type, minSection)
	}
	return t, from, to, nil
}

// regionClips is the indexes of t's clips wholly inside from..to.
func regionClips(t *project.Track, from, to float64) []int {
	var in []int
	for i, o := range t.Clips {
		if o.Start >= from-1e-6 && o.Start+o.Length <= to+1e-6 {
			in = append(in, i)
		}
	}
	return in
}

// raiseAll puts the clips at idx above every other clip on t, keeping their
// order among themselves.
func raiseAll(p *project.Project, t *project.Track, idx []int) {
	slices.SortFunc(idx, func(a, b int) int {
		x, y := t.Clips[a], t.Clips[b]
		return cmp.Or(cmp.Compare(x.Layer, y.Layer), cmp.Compare(x.ID, y.ID))
	})
	for _, i := range idx {
		t.Clips[i].Layer = p.NewID()
	}
}

// cutTrack cuts every clip on t that spans `at` in two: the left part keeps
// its id, the right gets a new one at the same layer (the two never overlap,
// so nothing changes in what is heard). Sections after the cut follow their
// take's right part. It reports whether anything was cut.
func cutTrack(p *project.Project, t *project.Track, at float64) bool {
	cut, _ := cutClips(p, t, at, nil)
	return cut
}

// cutClips is cutTrack for the clips `which` accepts (all, if nil); it also
// returns each cut take's right part's id.
func cutClips(p *project.Project, t *project.Track, at float64, which func(project.Clip) bool) (bool, map[int64]int64) {
	right := map[int64]int64{} // a take's id -> its right part's
	cut := false
	n := len(t.Clips)
	for i := 0; i < n; i++ {
		o := t.Clips[i]
		if which != nil && !which(o) || o.Start >= at-minSection/2 || o.Start+o.Length <= at+minSection/2 {
			continue
		}
		cut = true
		t.Clips[i].Length = at - o.Start
		r := o
		r.ID = p.NewID()
		r.Offset += at - o.Start
		r.Start, r.Length = at, o.Start+o.Length-at
		t.Clips = append(t.Clips, r)
		if o.Take == 0 {
			right[o.ID] = r.ID
		}
	}
	for i := range t.Clips {
		if r, ok := right[t.Clips[i].Take]; ok && t.Clips[i].Start >= at-eps {
			t.Clips[i].Take = r
		}
	}
	return cut, right
}

// growEdge grows the region from..to by d at its start (or end): every clip
// whose edge is there grows as far as its recording (and its take, for a
// section) allows.
func growEdge(s *Session, p *project.Project, t *project.Track, from, to, d float64, start bool) {
	edge := to
	if start {
		edge = from
	}
	in := regionClips(t, from, to)
	room := map[int64]float64{} // how far each take grew
	grow := func(i int, limit float64) {
		o := &t.Clips[i]
		if start {
			g := min(d, o.Offset, o.Start, limit)
			o.Start, o.Offset, o.Length = o.Start-g, o.Offset-g, o.Length+g
			room[o.ID] = g
		} else {
			g := min(d, limit)
			if info, err := s.eng.AudioFileInfo(project.SourcePath(s.info.Path, o.Source)); err == nil {
				g = min(g, info.LengthSec-o.Offset-o.Length)
			}
			g = max(g, 0)
			o.Length += g
			room[o.ID] = g
		}
	}
	at := func(o project.Clip) bool {
		if start {
			return math.Abs(o.Start-edge) < 1e-6
		}
		return math.Abs(o.Start+o.Length-edge) < 1e-6
	}
	for _, i := range in { // takes first: a section may not outgrow its take
		if t.Clips[i].Take == 0 && at(t.Clips[i]) {
			grow(i, d)
		}
	}
	for _, i := range in {
		if o := t.Clips[i]; o.Take != 0 && at(o) {
			tk, _ := p.Clip(o.Take)
			if tk == nil {
				continue
			}
			lim := 0.0
			if start {
				lim = o.Start - tk.Start
			} else {
				lim = tk.Start + tk.Length - (o.Start + o.Length)
			}
			grow(i, lim)
		}
	}
}

// sectionArgs reads a section command's take (clipId may be a section of it)
// and its range, clamped to the take.
func sectionArgs(p *project.Project, c Command) (*project.Clip, *project.Track, float64, float64, error) {
	cl, t := p.Clip(c.ClipID)
	if cl == nil {
		return nil, nil, 0, 0, fmt.Errorf("no clip %d", c.ClipID)
	}
	if cl.Take != 0 {
		if cl, t = p.Clip(cl.Take); cl == nil {
			return nil, nil, 0, 0, fmt.Errorf("no take for clip %d", c.ClipID)
		}
	}
	if c.From == nil || c.To == nil {
		return nil, nil, 0, 0, fmt.Errorf("%s: from and to required", c.Type)
	}
	from, to := max(cl.Start, *c.From), min(cl.Start+cl.Length, *c.To)
	if math.IsNaN(from) || math.IsNaN(to) || to-from < minSection {
		return nil, nil, 0, 0, fmt.Errorf("%s: the section must be at least %g s inside the take", c.Type, minSection)
	}
	return cl, t, from, to, nil
}

// part is a stretch of the timeline and the clip heard there.
type part struct {
	clip     project.Clip
	from, to float64
}

// topParts walks from..to and returns which clip is on top where, among the
// clips keep accepts (all, if nil); stretches with none are left out.
func topParts(t *project.Track, from, to float64, keep func(project.Clip) bool) []part {
	above := func(a, b project.Clip) bool { return a.Layer > b.Layer || a.Layer == b.Layer && a.ID > b.ID }
	var out []part
	for cur := from; cur < to-1e-9; {
		var top *project.Clip
		next := to
		for i := range t.Clips {
			o := t.Clips[i]
			if keep != nil && !keep(o) {
				continue
			}
			for _, e := range []float64{o.Start, o.Start + o.Length} {
				if e > cur+1e-9 && e < next {
					next = e
				}
			}
			if o.Start <= cur+1e-9 && o.Start+o.Length > cur+1e-9 && (top == nil || above(o, *top)) {
				top = &t.Clips[i]
			}
		}
		if top != nil {
			if n := len(out); n > 0 && out[n-1].clip.ID == top.ID && math.Abs(out[n-1].to-cur) < 1e-9 {
				out[n-1].to = next
			} else {
				out = append(out, part{*top, cur, next})
			}
		}
		cur = next
	}
	return out
}

// unchooseTake makes take stop being heard over from..to: its sections there
// are cut away, and where the take itself is still on top, whatever is under it
// (another take, or a section of one) is chosen there instead.
func unchooseTake(p *project.Project, t *project.Track, take *project.Clip, from, to float64) error {
	takeID := take.ID
	var kept []project.Clip
	for _, o := range t.Clips {
		end := o.Start + o.Length
		if o.Take != takeID || end <= from || o.Start >= to {
			kept = append(kept, o)
			continue
		}
		if o.Start < from {
			l := o
			l.Length = from - o.Start
			kept = append(kept, l)
		}
		if end > to {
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
	mine := func(o project.Clip) bool { return o.ID == takeID || o.Take == takeID }
	var redo []part
	for _, h := range topParts(t, from, to, nil) {
		if !mine(h.clip) {
			continue
		}
		under := topParts(t, h.from, h.to, func(o project.Clip) bool { return !mine(o) })
		covered := 0.0
		for _, u := range under {
			covered += u.to - u.from
		}
		if covered < h.to-h.from-1e-6 {
			return fmt.Errorf("nothing else was recorded at %.2f–%.2f s to play instead", h.from, h.to)
		}
		redo = append(redo, under...)
	}
	for _, u := range redo {
		owner := u.clip.ID
		if u.clip.Take != 0 {
			owner = u.clip.Take
		}
		if cl, _ := p.Clip(owner); cl != nil && u.to-u.from >= 1e-6 {
			chooseTake(p, t, cl, u.from, u.to, false)
		}
	}
	return nil
}

// splitSection cuts what clip's take has heard at `at` in two: a section is
// split; a stretch where the take itself is on top becomes two sections.
func splitSection(p *project.Project, t *project.Track, clipID int64, at float64) error {
	cl, _ := p.Clip(clipID)
	takeID := cl.ID
	if cl.Take != 0 {
		takeID = cl.Take
	}
	take, _ := p.Clip(takeID)
	if take == nil {
		return fmt.Errorf("no take %d", takeID)
	}
	hs := topParts(t, at-1e-6, at+1e-6, nil)
	if len(hs) != 1 || hs[0].clip.ID != takeID && hs[0].clip.Take != takeID {
		return fmt.Errorf("splitSection: %s is not heard at %.2f s", take.Name, at)
	}
	h := hs[0].clip
	end := h.Start + h.Length
	if at-h.Start < minSection || end-at < minSection {
		return fmt.Errorf("splitSection: too close to the section's edge")
	}
	if h.Take != 0 { // a section: cut it, the right part just above the left
		for i := range t.Clips {
			if t.Clips[i].ID == h.ID {
				t.Clips[i].Length = at - h.Start
			}
		}
		r := h
		r.ID = p.NewID()
		r.Offset += at - h.Start
		r.Start, r.Length = at, end-at
		t.Clips = append(t.Clips, r)
		return nil
	}
	// The take itself: two sections of it over the stretch it is heard in, at
	// its own layer (nothing above it covers that stretch).
	var span part
	for _, q := range topParts(t, take.Start, take.Start+take.Length, nil) {
		if q.clip.ID == takeID && q.from <= at && at < q.to {
			span = q
		}
	}
	if at-span.from < minSection || span.to-at < minSection {
		return fmt.Errorf("splitSection: too close to the section's edge")
	}
	for _, r := range [][2]float64{{span.from, at}, {at, span.to}} {
		t.Clips = append(t.Clips, project.Clip{
			ID: p.NewID(), Name: take.Name, Source: take.Source, Start: r[0], Offset: take.Offset + (r[0] - take.Start),
			Length: r[1] - r[0], GainDB: take.GainDB, Take: takeID,
		})
		// A layer of its own (the take was on top there, so this changes nothing
		// heard): layers stay unique but for a cut clip's pieces, which never
		// overlap, so cutting a track (cutTrack) keeps the stacking.
		t.Clips[len(t.Clips)-1].Layer = t.Clips[len(t.Clips)-1].ID
	}
	return nil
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
