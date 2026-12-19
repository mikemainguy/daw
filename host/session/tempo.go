package session

import (
	"fmt"
	"math"

	"daw/project"
)

// detectTempo {clipId, bpm?} finds the tempo of a clip's audio and where a bar
// starts (iss-4xcbrp1, dec-rptsd8g). bpm is a hint: look only near it (the user
// chose double time, or another reading). Not an edit: the client shows the
// answer and applies it with setTempoFromAudio.
func (s *Session) detectTempo(c Command) (Result, error) {
	s.mu.Lock()
	cl, _ := s.model.Clip(c.ClipID)
	if cl == nil {
		s.mu.Unlock()
		return Result{}, fmt.Errorf("no clip %d", c.ClipID)
	}
	clip, path, beats := *cl, project.SourcePath(s.info.Path, cl.Source), s.model.TimeSig.Num
	s.mu.Unlock()

	hint := 0.0
	if c.BPM != nil {
		hint = *c.BPM
	}
	t, err := s.eng.DetectTempo(path, clip.Offset, clip.Length, beats, hint)
	if err != nil {
		return Result{}, fmt.Errorf("detect tempo: %w", err)
	}
	return Result{Tempo: &TempoResult{
		ClipID: clip.ID, BPM: math.Round(t.BPM*100) / 100, Alternatives: roundAll(t.Alternatives),
		Downbeat: clip.Start + (t.Downbeat - clip.Offset), Confidence: t.Confidence,
	}}, nil
}

func roundAll(v []float64) []float64 {
	var out []float64
	for _, x := range v {
		out = append(out, math.Round(x*100)/100)
	}
	return out
}

// alignToBars sets the tempo and, if downbeat is given, moves every clip on
// every track by the least amount (less than a bar; earlier only if nothing
// would start before 0) that puts the downbeat on a bar line, so the click and
// bars line up with the music.
func alignToBars(p *project.Project, bpm float64, downbeat *float64) {
	p.TempoBPM = bpm
	if downbeat == nil {
		return
	}
	bar := float64(p.TimeSig.Num) * 60 / bpm
	later := math.Ceil(*downbeat/bar)*bar - *downbeat // >= 0
	earlier := later - bar                            // < 0
	first := math.Inf(1)
	for _, t := range p.Tracks {
		for _, c := range t.Clips {
			first = min(first, c.Start)
		}
	}
	d := later
	if -earlier < later && first+earlier >= 0 {
		d = earlier
	}
	if math.Abs(d) < 1e-4 || math.Abs(d-bar) < 1e-4 {
		return
	}
	for i := range p.Tracks {
		for j := range p.Tracks[i].Clips {
			p.Tracks[i].Clips[j].Start += d
		}
	}
}
