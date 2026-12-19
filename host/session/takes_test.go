package session

import (
	"cmp"
	"slices"
	"testing"
)

// TestChooseTake (iss-33x376w): choosing a covered take puts it on top in the
// model and the engine as one undo step; choosing the top one changes nothing;
// undo puts the newer take back on top.
func TestChooseTake(t *testing.T) {
	s, f, c := newSession(t)
	tr := apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "take.wav", 3000)}).TrackID
	var ids []int64
	for i := 0; i < 3; i++ { // three takes over the same span, newest on top
		ids = append(ids, apply(t, s, Command{Type: "addClip", TrackID: tr, Source: firstSource(s), Start: ptr(0.0)}).ClipID)
	}
	top := func() int64 {
		tk, _ := s.model.Track(tr)
		best := tk.Clips[0]
		for _, cl := range tk.Clips {
			if cl.Layer > best.Layer || cl.Layer == best.Layer && cl.ID > best.ID {
				best = cl
			}
		}
		return best.ID
	}
	if top() != ids[2] {
		t.Fatalf("newest take should be on top")
	}
	apply(t, s, Command{Type: "chooseTake", ClipID: ids[0]})
	if top() != ids[0] || s.info.UndoLabel != "Choose Take" {
		t.Fatalf("top %d, undo %q", top(), s.info.UndoLabel)
	}
	checkAll(t, s, f, c)
	apply(t, s, Command{Type: "chooseTake", ClipID: ids[0]}) // already on top
	apply(t, s, Command{Type: "undo"})
	if top() != ids[2] {
		t.Fatalf("one undo should restore the newest take on top (top %d)", top())
	}
	checkAll(t, s, f, c)
	if _, err := s.Apply(Command{Type: "chooseTake", ClipID: 999}); err == nil {
		t.Fatal("chose a clip that does not exist")
	}
}

func firstSource(s *Session) string {
	for _, t := range s.model.Tracks {
		for _, cl := range t.Clips {
			return cl.Source
		}
	}
	return ""
}

// TestComp: choosing sections of different takes (comping). A section is a clip
// marked with its take, on top; choosing over it trims or splits it; adjacent
// sections of one take join; choosing a whole take clears sections under it;
// deleting a take deletes its sections; every step is one undo.
func TestComp(t *testing.T) {
	s, f, c := newSession(t)
	tr := apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "take.wav", 4000)}).TrackID
	src := firstSource(s)
	t1 := s.model.Tracks[0].Clips[0].ID
	t2 := apply(t, s, Command{Type: "addClip", TrackID: tr, Source: src, Start: ptr(0.0)}).ClipID // on top
	sections := func() (out [][3]float64) {
		tk, _ := s.model.Track(tr)
		for _, cl := range tk.Clips {
			if cl.Take != 0 {
				out = append(out, [3]float64{float64(cl.Take), cl.Start, cl.Start + cl.Length})
				if cl.Offset != cl.Start { // the takes start at 0 with no offset
					t.Fatalf("section %+v plays the wrong part of its take", cl)
				}
			}
		}
		slices.SortFunc(out, func(a, b [3]float64) int { return cmp.Compare(a[1], b[1]) })
		return out
	}
	want := func(what string, w ...[3]float64) {
		t.Helper()
		if got := sections(); !slices.Equal(got, w) {
			t.Fatalf("%s: sections %v, want %v", what, got, w)
		}
		checkAll(t, s, f, c)
	}
	choose := func(id int64, from, to float64) {
		t.Helper()
		apply(t, s, Command{Type: "chooseTake", ClipID: id, From: ptr(from), To: ptr(to)})
	}
	T1 := float64(t1)

	choose(t1, 1, 2)
	want("take 1 for 1-2 s", [3]float64{T1, 1, 2})
	if s.info.UndoLabel != "Choose Take" {
		t.Fatalf("undo %q", s.info.UndoLabel)
	}
	choose(t1, 2, 2.5)
	want("joined to its neighbour", [3]float64{T1, 1, 2.5})
	choose(t2, 1.5, 1.8)
	want("take 2 back in the middle: split", [3]float64{T1, 1, 1.5}, [3]float64{T1, 1.8, 2.5})
	label := s.info.UndoLabel
	n := len(s.model.Tracks[0].Clips)
	choose(t2, 1.6, 1.7) // already heard there
	if len(s.model.Tracks[0].Clips) != n || s.info.UndoLabel != label {
		t.Fatal("choosing what already plays changed something")
	}
	choose(t1, 0, 4) // the whole take: raised, its own sections gone
	want("whole take 1")
	apply(t, s, Command{Type: "undo"})
	want("undo", [3]float64{T1, 1, 1.5}, [3]float64{T1, 1.8, 2.5})
	apply(t, s, Command{Type: "removeClip", ClipID: t1})
	want("take 1 deleted with its sections")
	apply(t, s, Command{Type: "undo"})
	want("and back", [3]float64{T1, 1, 1.5}, [3]float64{T1, 1.8, 2.5})
	if _, err := s.Apply(Command{Type: "chooseTake", ClipID: t1, From: ptr(1.0), To: ptr(1.001)}); err == nil {
		t.Fatal("a 1 ms section was taken")
	}
}
