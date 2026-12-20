package session

import (
	"cmp"
	"math"
	"slices"
	"strings"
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

// TestSectionEditing (iss-4h3ks5r): comp sections move (slide, or one edge),
// split and delete; deleting lets what is underneath play again.
func TestSectionEditing(t *testing.T) {
	s, f, c := newSession(t)
	tr := apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "take.wav", 4000)}).TrackID
	src := firstSource(s)
	t1 := s.model.Tracks[0].Clips[0].ID
	t2 := apply(t, s, Command{Type: "addClip", TrackID: tr, Source: src, Start: ptr(0.0)}).ClipID // on top
	// heard: which take plays in each tenth of a second, e.g. "2222111222..."
	heard := func() string {
		tk, _ := s.model.Track(tr)
		var b strings.Builder
		for i := 0; i < 40; i++ {
			x := float64(i)/10 + 0.05
			ps := topParts(tk, x, x+1e-4, nil)
			switch {
			case len(ps) != 1:
				b.WriteByte('.')
			case ps[0].clip.ID == t1 || ps[0].clip.Take == t1:
				b.WriteByte('1')
			default:
				b.WriteByte('2')
			}
			if ps := topParts(tk, x, x+1e-4, nil); len(ps) == 1 && ps[0].clip.Take != 0 && ps[0].clip.Offset != ps[0].clip.Start {
				t.Fatalf("section %+v plays the wrong part of its take", ps[0].clip)
			}
		}
		return b.String()
	}
	want := func(what, w string, label string) {
		t.Helper()
		if got := heard(); got != w {
			t.Fatalf("%s:\n got %s\nwant %s", what, got, w)
		}
		if label != "" && s.info.UndoLabel != label {
			t.Fatalf("%s: undo %q, want %q", what, s.info.UndoLabel, label)
		}
		checkAll(t, s, f, c)
	}
	section := func(take int64, at float64) int64 { // the section of take heard at `at`
		t.Helper()
		tk, _ := s.model.Track(tr)
		ps := topParts(tk, at, at+1e-4, nil)
		if len(ps) != 1 {
			t.Fatalf("nothing heard at %v", at)
		}
		return ps[0].clip.ID
	}
	cmd := func(typ string, id int64, from, to float64) Command {
		return Command{Type: typ, ClipID: id, From: ptr(from), To: ptr(to)}
	}

	apply(t, s, cmd("chooseTake", t1, 1, 2))
	want("take 1 chosen for 1-2 s", "2222222222111111111122222222222222222222", "")

	m := cmd("moveSection", section(t1, 1.5), 1, 2)
	m.NewFrom, m.NewTo = ptr(1.5), ptr(2.5)
	apply(t, s, m)
	want("slid half a second later", "2222222222222221111111111222222222222222", "Move Section")

	m = cmd("moveSection", section(t1, 2), 1.5, 2.5)
	m.NewFrom, m.NewTo = ptr(1.5), ptr(3.0)
	apply(t, s, m)
	want("right edge moved out", "2222222222222221111111111111112222222222", "Move Section")

	n := len(s.model.Tracks[0].Clips)
	apply(t, s, Command{Type: "splitSection", ClipID: section(t1, 2), At: ptr(2.2)})
	want("split: nothing changes audibly", "2222222222222221111111111111112222222222", "Split Section")
	if len(s.model.Tracks[0].Clips) != n+1 || section(t1, 2) == section(t1, 2.5) {
		t.Fatalf("not split: %+v", s.model.Tracks[0].Clips)
	}

	apply(t, s, cmd("deleteSection", section(t1, 2.5), 2.2, 3))
	want("the right half deleted: take 2 again", "2222222222222221111111222222222222222222", "Delete Section")

	// The take on top itself: take 1 is underneath.
	// Split take 1's section, then delete take 2 right before it: take 1 is
	// chosen there, and the split must stay (no joining).
	apply(t, s, Command{Type: "splitSection", ClipID: section(t1, 1.8), At: ptr(1.8)})
	apply(t, s, cmd("deleteSection", t2, 0, 1.5))
	want("take 2's start deleted: take 1 there", "1111111111111111111111222222222222222222", "Delete Section")
	if section(t1, 1.6) == section(t1, 2.0) {
		t.Fatal("deleting next to a split joined it back")
	}
	apply(t, s, Command{Type: "undo"})
	apply(t, s, Command{Type: "undo"})
	apply(t, s, cmd("deleteSection", t2, 0, 1))
	want("take 2's start deleted: take 1 there", "1111111111222221111111222222222222222222", "Delete Section")

	// Split where take 2 itself plays, then delete one half.
	apply(t, s, Command{Type: "splitSection", ClipID: t2, At: ptr(3.0)})
	want("take 2 split", "1111111111222221111111222222222222222222", "Split Section")
	apply(t, s, cmd("deleteSection", section(t2, 3.5), 3, 4))
	want("its second half deleted", "1111111111222221111111222222221111111111", "Delete Section")

	// A track with one take: nothing to play instead.
	apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "solo.wav", 2000)})
	solo := s.model.Tracks[1].Clips[0].ID
	if _, err := s.Apply(cmd("deleteSection", solo, 0, 1)); err == nil || !strings.Contains(err.Error(), "nothing else") {
		t.Fatalf("deleting the only recording there: %v", err)
	}
	apply(t, s, Command{Type: "undo"}) // the import
	if _, err := s.Apply(Command{Type: "splitSection", ClipID: t1, At: ptr(1.2)}); err == nil {
		t.Fatal("split take 1 where take 2 is heard")
	}

	for range 7 {
		apply(t, s, Command{Type: "undo"})
	}
	want("undone", "2222222222111111111122222222222222222222", "Choose Take")
}

// TestTrackEditing (iss-jtqjhdp): splitting, moving, deleting a range of, trimming
// and pasting a track cut through every take and section, keep the comp, and
// keep each recording in time with itself.
func TestTrackEditing(t *testing.T) {
	s, f, c := newSession(t)
	tr := apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "a.wav", 4000)}).TrackID
	apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "b.wav", 4000)})
	srcB := s.model.Tracks[1].Clips[0].Source
	tA := s.model.Tracks[0].Clips[0].ID
	apply(t, s, Command{Type: "addClip", TrackID: tr, Source: srcB, Start: ptr(0.0)}) // b on top
	apply(t, s, Command{Type: "chooseTake", ClipID: tA, From: ptr(1.0), To: ptr(2.0)})

	// heard: per tenth of a second, the recording on top (a, b, or . for none),
	// failing if it does not play its own time (x - shift).
	heard := func(shift map[int]float64) string {
		t.Helper()
		tk, _ := s.model.Track(tr)
		var b strings.Builder
		for i := 0; i < 80; i++ {
			x := float64(i)/10 + 0.05
			ps := topParts(tk, x, x+1e-4, nil)
			if len(ps) != 1 {
				b.WriteByte('.')
				continue
			}
			cl := ps[0].clip
			name := stem(cl.Source)
			b.WriteString(name)
			src := x - cl.Start + cl.Offset
			if math.Abs(src-(x-shift[i/10])) > 1e-6 {
				t.Fatalf("at %.2f s %s plays %.3f s of its recording, want %.3f", x, name, src, x-shift[i/10])
			}
			if cl.Take != 0 {
				if tk, _ := s.model.Clip(cl.Take); tk == nil || cl.Start < tk.Start-1e-6 || cl.Start+cl.Length > tk.Start+tk.Length+1e-6 || stem(tk.Source) != name {
					t.Fatalf("section %+v is not inside its take %+v", cl, tk)
				}
			}
		}
		return b.String()
	}
	want := func(what, w string, label string, shift map[int]float64) {
		t.Helper()
		if got := heard(shift); got != w {
			t.Fatalf("%s:\n got %s\nwant %s", what, got, w)
		}
		if s.info.UndoLabel != label {
			t.Fatalf("%s: undo %q, want %q", what, s.info.UndoLabel, label)
		}
		checkAll(t, s, f, c)
	}
	rng := func(typ string, from, to float64) Command {
		return Command{Type: typ, TrackID: tr, From: ptr(from), To: ptr(to)}
	}
	start := heard(nil)
	if start != "bbbbbbbbbbaaaaaaaaaabbbbbbbbbbbbbbbbbbbb........................................" {
		t.Fatalf("start: %s", start)
	}

	apply(t, s, Command{Type: "splitTrack", TrackID: tr, At: ptr(3.0)})
	want("split at 3 s", start, "Split Track", nil)
	if _, err := s.Apply(Command{Type: "splitTrack", TrackID: tr, At: ptr(6.0)}); err == nil {
		t.Fatal("split where nothing is")
	}

	m := rng("moveRegion", 3, 4)
	m.By = ptr(1.0)
	apply(t, s, m)
	moved := map[int]float64{4: 1}
	want("the part after 3 s moved 1 s later", "bbbbbbbbbbaaaaaaaaaabbbbbbbbbb..........bbbbbbbbbb..............................", "Move Region", moved)

	apply(t, s, rng("deleteRange", 1.5, 2.5))
	want("1.5–2.5 s deleted: a gap", "bbbbbbbbbbaaaaa..........bbbbb..........bbbbbbbbbb..............................", "Delete Range", moved)

	tr1 := rng("trimRegion", 0, 1.5)
	tr1.NewFrom, tr1.NewTo = ptr(0.0), ptr(1.2)
	apply(t, s, tr1)
	want("trimmed to 1.2 s", "bbbbbbbbbbaa.............bbbbb..........bbbbbbbbbb..............................", "Trim Region", moved)
	tr1 = rng("trimRegion", 0, 1.2)
	tr1.NewFrom, tr1.NewTo = ptr(0.0), ptr(2.0)
	apply(t, s, tr1)
	want("grown back to 2 s: the comp grows with it", "bbbbbbbbbbaaaaaaaaaa.....bbbbb..........bbbbbbbbbb..............................", "Trim Region", moved)

	p := rng("pasteRange", 0.5, 1.5)
	p.At = ptr(6.0)
	apply(t, s, p)
	pasted := map[int]float64{4: 1, 6: 5.5, 7: 5.5}
	want("0.5–1.5 s pasted at 6 s, comp and all", "bbbbbbbbbbaaaaaaaaaa.....bbbbb..........bbbbbbbbbb..........bbbbbaaaaa..........", "Paste Range", pasted)

	// Moved onto other audio, a region plays on top; not before 0.
	m = rng("moveRegion", 6, 7)
	m.By = ptr(-6.5)
	apply(t, s, m)
	want("the pasted part moved to 0 s (clamped)", "bbbbbaaaaaaaaaaaaaaa.....bbbbb..........bbbbbbbbbb..............................", "Move Region", map[int]float64{0: -0.5, 4: 1})

	for range 7 {
		apply(t, s, Command{Type: "undo"})
	}
	want("all undone", start, "Choose Take", nil)
}

// TestEraseTake (iss-qwftyyv): erasing a stretch of a take removes it (and its
// sections there) from that take only; what is underneath plays there.
func TestEraseTake(t *testing.T) {
	s, f, c := newSession(t)
	tr := apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "a.wav", 4000)}).TrackID
	apply(t, s, Command{Type: "importAudio", Path: writeAudio(t, "b.wav", 3000)})
	srcB := s.model.Tracks[1].Clips[0].Source
	tA := s.model.Tracks[0].Clips[0].ID
	tB := apply(t, s, Command{Type: "addClip", TrackID: tr, Source: srcB, Start: ptr(0.0)}).ClipID // b on top, 0-3 s
	apply(t, s, Command{Type: "chooseTake", ClipID: tA, From: ptr(1.0), To: ptr(2.0)})
	heard := func() string {
		tk, _ := s.model.Track(tr)
		var b strings.Builder
		for i := 0; i < 40; i++ {
			x := float64(i)/10 + 0.05
			ps := topParts(tk, x, x+1e-4, nil)
			if len(ps) != 1 {
				b.WriteByte('.')
				continue
			}
			cl := ps[0].clip
			if src := x - cl.Start + cl.Offset; math.Abs(src-x) > 1e-6 {
				t.Fatalf("at %.2f s plays %.3f s", x, src)
			}
			b.WriteString(stem(cl.Source))
		}
		return b.String()
	}
	want := func(what, w string) {
		t.Helper()
		if got := heard(); got != w {
			t.Fatalf("%s:\n got %s\nwant %s", what, got, w)
		}
		if s.info.UndoLabel != "Erase Take" {
			t.Fatalf("%s: undo %q", what, s.info.UndoLabel)
		}
		checkAll(t, s, f, c)
	}
	erase := func(id int64, from, to float64) {
		t.Helper()
		if _, err := s.Apply(Command{Type: "eraseTake", ClipID: id, From: ptr(from), To: ptr(to)}); err != nil {
			t.Fatalf("erase %d %v-%v: %v %+v", id, from, to, err, s.model.Tracks[0].Clips)
		}
	}
	if got := heard(); got != "bbbbbbbbbbaaaaaaaaaabbbbbbbbbbaaaaaaaaaa" {
		t.Fatalf("start: %s", got)
	}
	erase(tB, 0.5, 0.8)
	want("b erased at 0.5-0.8 s: a under it", "bbbbbaaabbaaaaaaaaaabbbbbbbbbbaaaaaaaaaa")
	erase(tA, 1.5, 1.7) // inside a's chosen section: b is under it
	want("a's section erased at 1.5-1.7 s: b there", "bbbbbaaabbaaaaabbaaabbbbbbbbbbaaaaaaaaaa")
	tk, _ := s.model.Track(tr)
	piece := topParts(tk, 3.6, 3.6001, nil)[0].clip.ID // a was cut: its piece there
	erase(piece, 3.5, 4)
	want("a's end erased: nothing there", "bbbbbaaabbaaaaabbaaabbbbbbbbbbaaaaa.....")
	tk, _ = s.model.Track(tr)
	for _, o := range tk.Clips {
		if o.Take != 0 {
			if tkc, _ := s.model.Clip(o.Take); tkc == nil || o.Start < tkc.Start-1e-6 || o.Start+o.Length > tkc.Start+tkc.Length+1e-6 {
				t.Fatalf("section %+v outside its take %+v", o, tkc)
			}
		}
	}
	for range 3 {
		apply(t, s, Command{Type: "undo"})
	}
	if got := heard(); got != "bbbbbbbbbbaaaaaaaaaabbbbbbbbbbaaaaaaaaaa" {
		t.Fatalf("undone: %s", got)
	}
}
