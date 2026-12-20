package session

import (
	"fmt"
	"math"

	"daw/project"
)

// Loops (iss-npb5s0v): the project loop is the transport's; a track loop's
// repeats are played by clips the engine has but the model does not, made here
// from what plays in the loop's stretch.

const (
	// repeatBase starts the ids of the engine's repeat clips: repeatBase +
	// clip id<<10 + repeat number (MaxRepeats < 1024). Project ids stay far below.
	repeatBase int64 = 1 << 52
	// repeatLayer lifts repeats above every clip of the model, keeping their
	// own order (the stretch's comp repeats as it is heard).
	repeatLayer int64 = 1 << 50
)

// expand returns p as the engine plays it: each track loop's repeats added as
// clips. p itself is not changed; without loops it is returned as is.
func expand(p *project.Project) *project.Project {
	has := false
	for _, t := range p.Tracks {
		has = has || len(t.Loops) > 0
	}
	if !has {
		return p
	}
	q := *p
	q.Tracks = make([]project.Track, len(p.Tracks))
	for i, t := range p.Tracks {
		q.Tracks[i] = t
		if len(t.Loops) == 0 {
			continue
		}
		clips := append([]project.Clip{}, t.Clips...)
		for _, l := range t.Loops {
			n := l.End - l.Start
			for k := 1; float64(k-1)*n < l.Until-l.End-1e-9 && k <= project.MaxRepeats; k++ {
				d := float64(k) * n
				for _, c := range t.Clips {
					from, to := max(c.Start, l.Start), min(c.Start+c.Length, l.End)
					to = min(to+d, l.Until) - d
					if to-from < 1e-6 {
						continue
					}
					clips = append(clips, project.Clip{
						ID: repeatBase + c.ID<<10 + int64(k), Name: c.Name, Source: c.Source,
						Start: from + d, Offset: c.Offset + (from - c.Start), Length: to - from,
						GainDB: c.GainDB, Layer: repeatLayer + c.Layer,
					})
				}
			}
		}
		q.Tracks[i].Clips = clips
	}
	return &q
}

// syncLoop sets the transport's loop: the project loop, or the whole project.
func (s *Session) syncLoop(p *project.Project) {
	if p.Loop != (project.Span{}) {
		_ = s.eng.SetLoopRange(p.Loop.Start, p.Loop.End)
	} else if length := p.Length(); length > 0 {
		_ = s.eng.SetLoopRange(0, length)
	}
	_ = s.eng.SetLooping(s.info.Looping)
}

func init() {
	// setLoop {from, to}: the project loop; with neither, the whole project.
	edits["setLoop"] = func(_ *Session, p *project.Project, c Command) (Result, error) {
		if c.From == nil && c.To == nil {
			p.Loop = project.Span{}
			return Result{}, nil
		}
		if c.From == nil || c.To == nil || !finite(*c.From) || !finite(*c.To) {
			return Result{}, fmt.Errorf("setLoop: from and to required")
		}
		from, to := max(0, *c.From), *c.To
		if to-from < project.MinLoop {
			return Result{}, fmt.Errorf("setLoop: the loop must be at least %g s", project.MinLoop)
		}
		p.Loop = project.Span{Start: from, End: to}
		return Result{}, nil
	}
	// addTrackLoop {trackId, from, to, until?}: repeats that stretch of the
	// track from `to` until `until` (default: three more times).
	edits["addTrackLoop"] = func(_ *Session, p *project.Project, c Command) (Result, error) {
		t, from, to, err := trackRange(p, c)
		if err != nil {
			return Result{}, err
		}
		if to-from < project.MinLoop {
			return Result{}, fmt.Errorf("addTrackLoop: the loop must be at least %g s", project.MinLoop)
		}
		until := to + 3*(to-from)
		if c.Until != nil {
			until = *c.Until
		}
		l := project.TrackLoop{ID: p.NewID(), Start: from, End: to}
		if err := setUntil(&l, until); err != nil {
			return Result{}, err
		}
		if err := loopFits(t, l); err != nil {
			return Result{}, err
		}
		t.Loops = append(t.Loops, l)
		return Result{LoopID: l.ID}, nil
	}
	// setTrackLoop {trackId, loopId, from?, to?, until?}: moves the loop's
	// stretch or how long it repeats.
	edits["setTrackLoop"] = func(_ *Session, p *project.Project, c Command) (Result, error) {
		t, l, err := trackLoop(p, c)
		if err != nil {
			return Result{}, err
		}
		n := *l
		set(&n.Start, c.From)
		set(&n.End, c.To)
		until := n.Until
		set(&until, c.Until)
		if !finite(n.Start) || !finite(n.End) || n.Start < 0 || n.End-n.Start < project.MinLoop {
			return Result{}, fmt.Errorf("setTrackLoop: the loop must be at least %g s", project.MinLoop)
		}
		if err := setUntil(&n, until); err != nil {
			return Result{}, err
		}
		if err := loopFits(t, n); err != nil {
			return Result{}, err
		}
		*l = n
		return Result{}, nil
	}
	// removeTrackLoop {trackId, loopId}: the repeats go; the stretch stays.
	edits["removeTrackLoop"] = func(_ *Session, p *project.Project, c Command) (Result, error) {
		t, l, err := trackLoop(p, c)
		if err != nil {
			return Result{}, err
		}
		id := l.ID
		for i := range t.Loops {
			if t.Loops[i].ID == id {
				t.Loops = append(t.Loops[:i], t.Loops[i+1:]...)
				break
			}
		}
		return Result{}, nil
	}
}

// setUntil sets how long l repeats: at least to its end, at most MaxRepeats.
func setUntil(l *project.TrackLoop, until float64) error {
	if !finite(until) {
		return fmt.Errorf("bad until %v", until)
	}
	n := l.End - l.Start
	l.Until = math.Min(math.Max(until, l.End), l.End+project.MaxRepeats*n)
	return nil
}

// loopFits refuses a loop that would overlap another on the track.
func loopFits(t *project.Track, l project.TrackLoop) error {
	for _, o := range t.Loops {
		if o.ID != l.ID && l.Start < o.Until-1e-9 && o.Start < l.Until-1e-9 {
			return fmt.Errorf("that overlaps the loop at %.2f–%.2f s on %s", o.Start, o.Until, t.Name)
		}
	}
	return nil
}

func trackLoop(p *project.Project, c Command) (*project.Track, *project.TrackLoop, error) {
	t, _ := p.Track(c.TrackID)
	if t == nil {
		return nil, nil, errNoTrack(c.TrackID)
	}
	for i := range t.Loops {
		if t.Loops[i].ID == c.LoopID {
			return t, &t.Loops[i], nil
		}
	}
	return nil, nil, fmt.Errorf("no loop %d on %s", c.LoopID, t.Name)
}
