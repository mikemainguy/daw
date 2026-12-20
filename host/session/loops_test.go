package session

import (
	"math"

	"daw/engine"
	"strings"
	"testing"
)

// TestLoops (iss-npb5s0v): the project loop sets the transport's range; a track
// loop's linked repeats play what its stretch plays (comp included), cut short
// at its end, over anything else there; both undo.
func TestLoops(t *testing.T) {
	s, f, c := newSession(t)
	tr := apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "a.wav", 4000)}).TrackID
	apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "b.wav", 4000)})
	srcB := s.model.Tracks[1].Clips[0].Source
	tA := s.model.Tracks[0].Clips[0].ID
	apply(t, s, Command{Type: "addClip", TrackID: tr, Source: srcB, Start: ptr(0.0)}) // b on top
	apply(t, s, Command{Type: "chooseTake", ClipID: tA, From: ptr(0.5), To: ptr(1.0)})

	// The project loop.
	apply(t, s, Command{Type: "setLoop", From: ptr(1.0), To: ptr(3.0)})
	if f.Loop != [2]float64{1, 3} || s.model.Loop.End != 3 || c.p.Loop.End != 3 {
		t.Fatalf("loop %v, model %+v, client %+v", f.Loop, s.model.Loop, c.p.Loop)
	}
	checkAll(t, s, f, c)
	apply(t, s, Command{Type: "setLoop"})
	if f.Loop != [2]float64{0, 4} {
		t.Fatalf("cleared loop %v, want the whole project", f.Loop)
	}
	if _, err := s.Apply(Command{Type: "setLoop", From: ptr(2.0), To: ptr(2.01)}); err == nil {
		t.Fatal("a 10 ms loop")
	}

	// heard: per tenth of a second, what the engine plays on the track, as
	// recording letter, failing if it is not the stretch's time (x - shift).
	heard := func(shift func(x float64) float64) string {
		t.Helper()
		var b strings.Builder
		for i := 0; i < 80; i++ {
			x := float64(i)/10 + 0.05
			var top *engine.ClipDesc
			for _, cl := range f.Clips {
				if cl.TrackID != tr || cl.StartSec > x || cl.StartSec+cl.LengthSec <= x {
					continue
				}
				if top == nil || cl.Layer > top.Layer || cl.Layer == top.Layer && cl.ID > top.ID {
					cc := cl
					top = &cc
				}
			}
			if top == nil {
				b.WriteByte('.')
				continue
			}
			b.WriteByte(top.Path[strings.LastIndex(top.Path, "/")+1])
			if src := x - top.StartSec + top.OffsetSec; math.Abs(src-shift(x)) > 1e-6 {
				t.Fatalf("at %.2f s plays %.3f s, want %.3f", x, src, shift(x))
			}
		}
		return b.String()
	}
	same := func(x float64) float64 { return x }
	if got := heard(same); got != "bbbbbaaaaabbbbbbbbbbbbbbbbbbbbbbbbbbbbbb........................................" {
		t.Fatalf("start: %s", got)
	}

	r := apply(t, s, Command{Type: "addTrackLoop", TrackID: tr, From: ptr(0.0), To: ptr(1.0)})
	checkAll(t, s, f, c)
	if r.LoopID == 0 || s.info.UndoLabel != "Add Track Loop" {
		t.Fatalf("result %+v, undo %q", r, s.info.UndoLabel)
	}
	inLoop := func(x float64) float64 { // repeats of 0-1 s until 4 s
		if x < 4 {
			return math.Mod(x, 1)
		}
		return x
	}
	if got := heard(inLoop); got != "bbbbbaaaaabbbbbaaaaabbbbbaaaaabbbbbaaaaa........................................" {
		t.Fatalf("looped 0–1 s three more times: %s", got)
	}

	set := Command{Type: "setTrackLoop", TrackID: tr, LoopID: r.LoopID, Until: ptr(6.5)}
	apply(t, s, set)
	checkAll(t, s, f, c)
	inLoop = func(x float64) float64 {
		if x < 6.5 {
			return math.Mod(x, 1)
		}
		return x
	}
	if got := heard(inLoop); got != "bbbbbaaaaabbbbbaaaaabbbbbaaaaabbbbbaaaaabbbbbaaaaabbbbbaaaaabbbbb..............." {
		t.Fatalf("until 6.5 s, past the recordings: %s", got)
	}
	if f.Loop != [2]float64{0, 6.5} {
		t.Fatalf("transport loop %v, want the project with its repeats", f.Loop)
	}

	// The stretch's comp is edited: the repeats follow.
	apply(t, s, Command{Type: "chooseTake", ClipID: tA, From: ptr(0.0), To: ptr(0.5)})
	if got := heard(inLoop); got != strings.Repeat("a", 65)+strings.Repeat(".", 15) {
		t.Fatalf("a chosen for all of 0–1 s: the repeats should play it too: %s", got)
	}
	checkAll(t, s, f, c)

	if _, err := s.Apply(Command{Type: "addTrackLoop", TrackID: tr, From: ptr(5.0), To: ptr(6.0)}); err == nil {
		t.Fatal("a loop over another's repeats")
	}

	apply(t, s, Command{Type: "removeTrackLoop", TrackID: tr, LoopID: r.LoopID})
	checkAll(t, s, f, c)
	for range 4 {
		apply(t, s, Command{Type: "undo"})
	}
	checkAll(t, s, f, c)
	if len(s.model.Tracks[0].Loops) != 0 || f.Loop != [2]float64{0, 4} {
		t.Fatalf("undone: loops %+v, transport %v", s.model.Tracks[0].Loops, f.Loop)
	}
}
