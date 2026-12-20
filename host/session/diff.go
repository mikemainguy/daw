package session

import (
	"reflect"
	"slices"

	"daw/engine"
	"daw/project"
)

// Patch moves a client from version Prev to Version. It replaces whole
// entities, so applying it needs no domain logic:
//
//	set      replaces every top-level project field (when any changed)
//	tracks   tracks to insert or replace, whole, clips included
//	removed  track ids to delete
//	order    the full track order (when it changed)
//	info     replaces the session info (when present)
//
// A client whose version is not Prev must ask for a snapshot instead.
type Patch struct {
	Type    string          `json:"type"` // "patch"
	Prev    uint64          `json:"prev"`
	Version uint64          `json:"version"`
	Info    *Info           `json:"info,omitempty"`
	Set     *Top            `json:"set,omitempty"`
	Tracks  []project.Track `json:"tracks,omitempty"`
	Removed []int64         `json:"removed,omitempty"`
	Order   []int64         `json:"order,omitempty"`
}

// Top is every project field except the tracks.
type Top struct {
	Name       string             `json:"name"`
	TempoBPM   float64            `json:"tempoBpm"`
	TimeSig    project.TimeSig    `json:"timeSig"`
	Master     project.Master     `json:"master"`
	Metronome  project.Metronome  `json:"metronome"`
	Monitoring project.Monitoring `json:"monitoring"`
	Loop       project.Span       `json:"loop"`
	NextID     int64              `json:"nextId"`
	Audio      *project.Audio     `json:"audio"` // null: no project override
}

func top(p *project.Project) Top {
	return Top{p.Name, p.TempoBPM, p.TimeSig, p.Master, p.Metronome, p.Monitoring, p.Loop, p.NextID, p.Audio}
}

// Empty reports whether the patch changes nothing in the project.
func (p *Patch) Empty() bool {
	return p.Set == nil && len(p.Tracks) == 0 && len(p.Removed) == 0 && p.Order == nil
}

func trackIDs(p *project.Project) []int64 {
	ids := make([]int64, len(p.Tracks))
	for i, t := range p.Tracks {
		ids[i] = t.ID
	}
	return ids
}

// Diff computes the patch from a to b.
func Diff(a, b *project.Project) *Patch {
	p := &Patch{}
	if ta, tb := top(a), top(b); ta != tb {
		p.Set = &tb
	}
	old := map[int64]*project.Track{}
	for i := range a.Tracks {
		old[a.Tracks[i].ID] = &a.Tracks[i]
	}
	seen := map[int64]bool{}
	for i := range b.Tracks {
		t := &b.Tracks[i]
		seen[t.ID] = true
		if o, ok := old[t.ID]; !ok || !reflect.DeepEqual(o, t) {
			p.Tracks = append(p.Tracks, *t)
		}
	}
	for _, t := range a.Tracks {
		if !seen[t.ID] {
			p.Removed = append(p.Removed, t.ID)
		}
	}
	if ia, ib := trackIDs(a), trackIDs(b); !slices.Equal(ia, ib) {
		p.Order = ib
	}
	return p
}

// reconcile brings the engine from model a to model b. If the engine refuses a
// step, it rebuilds the engine from a (so engine and model agree again) and
// returns the error; the caller then keeps a.
func (s *Session) reconcile(a, b *project.Project) error {
	if err := s.applyDiff(expand(a), expand(b)); err != nil {
		_ = s.buildEdit(a, s.info.Path)
		s.syncLoop(a)
		return err
	}
	if b.Length() != a.Length() || b.Loop != a.Loop {
		s.syncLoop(b)
	}
	return nil
}

type clipAt struct {
	clip    *project.Clip
	trackID int64
}

func clipsByID(p *project.Project) map[int64]clipAt {
	m := map[int64]clipAt{}
	for i := range p.Tracks {
		t := &p.Tracks[i]
		for j := range t.Clips {
			m[t.Clips[j].ID] = clipAt{&t.Clips[j], t.ID}
		}
	}
	return m
}

func sameMix(a, b *project.Track) bool {
	return a.GainDB == b.GainDB && a.Pan == b.Pan && a.Mute == b.Mute && a.Solo == b.Solo &&
		reflect.DeepEqual(a.Effects, b.Effects)
}

func (s *Session) applyDiff(a, b *project.Project) error {
	e, dir := s.eng, s.info.Path

	if a.TempoBPM != b.TempoBPM || a.TimeSig != b.TimeSig {
		if err := e.SetTempo(b.TempoBPM, b.TimeSig.Num, b.TimeSig.Den); err != nil {
			return err
		}
	}
	if a.Monitoring != b.Monitoring {
		if err := setMonitoring(e, b.Monitoring); err != nil {
			return err
		}
	}
	if a.Metronome != b.Metronome {
		if err := setMetronome(e, b.Metronome); err != nil {
			return err
		}
	}
	if a.Master != b.Master {
		if err := e.SetMasterGainDB(float32(b.Master.GainDB)); err != nil {
			return err
		}
	}

	inB := map[int64]*project.Track{}
	for i := range b.Tracks {
		inB[b.Tracks[i].ID] = &b.Tracks[i]
	}
	oldClips, newClips := clipsByID(a), clipsByID(b)

	// What the engine holds, simulated as we go.
	order := trackIDs(a)
	engineClips := map[int64]bool{}
	for id := range oldClips {
		engineClips[id] = true
	}

	// 1. Removed tracks (the engine drops their clips with them).
	for _, t := range a.Tracks {
		if inB[t.ID] == nil {
			if err := e.RemoveTrack(t.ID); err != nil {
				return err
			}
			order = slices.DeleteFunc(order, func(id int64) bool { return id == t.ID })
			for _, c := range t.Clips {
				delete(engineClips, c.ID)
			}
		}
	}
	// 2. Removed clips.
	for id := range oldClips {
		if _, ok := newClips[id]; !ok && engineClips[id] {
			if err := e.RemoveClip(id); err != nil {
				return err
			}
			delete(engineClips, id)
		}
	}
	// 3. Added tracks, at their final index.
	inA := map[int64]*project.Track{}
	for i := range a.Tracks {
		inA[a.Tracks[i].ID] = &a.Tracks[i]
	}
	for i := range b.Tracks {
		t := &b.Tracks[i]
		if inA[t.ID] == nil {
			idx := min(i, len(order))
			if err := e.AddTrack(s.trackDesc(t), idx); err != nil {
				return err
			}
			order = slices.Insert(order, idx, t.ID)
		}
	}
	// 4. Order.
	for i, id := range trackIDs(b) {
		if order[i] != id {
			if err := e.MoveTrack(id, i); err != nil {
				return err
			}
			order = slices.DeleteFunc(order, func(x int64) bool { return x == id })
			order = slices.Insert(order, i, id)
		}
	}
	// 5. Mixer changes on surviving tracks.
	for i := range b.Tracks {
		t := &b.Tracks[i]
		if o := inA[t.ID]; o != nil && !sameMix(o, t) {
			if err := e.SetTrack(s.trackDesc(t)); err != nil {
				return err
			}
		}
	}
	// 6. Added and changed clips.
	for id, n := range newClips {
		o, had := oldClips[id]
		desc := clipDesc(n.clip, n.trackID, dir)
		switch {
		case !engineClips[id]:
			if err := e.AddClip(desc); err != nil {
				return err
			}
		case had && o.clip.Source != n.clip.Source:
			if err := e.RemoveClip(id); err != nil {
				return err
			}
			if err := e.AddClip(desc); err != nil {
				return err
			}
		case had && (o.trackID != n.trackID || o.clip.Start != n.clip.Start || o.clip.Offset != n.clip.Offset ||
			o.clip.Length != n.clip.Length || o.clip.GainDB != n.clip.GainDB || o.clip.Layer != n.clip.Layer):
			if err := e.SetClip(desc); err != nil {
				return err
			}
		}
	}
	// 7. Inputs on added tracks and changed inputs (removed tracks took theirs along).
	for i := range b.Tracks {
		t := &b.Tracks[i]
		o := inA[t.ID]
		if (o == nil && t.Input == nil) || (o != nil && sameInput(o.Input, t.Input)) {
			continue
		}
		if err := e.SetTrackInput(t.ID, inputDesc(t.Input, s.appliedBuiltIn)); err != nil {
			return err
		}
	}
	return nil
}

func sameInput(a, b *project.Input) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

// Compile-time check that the real bridge satisfies Engine.
var _ Engine = (*engine.Engine)(nil)
