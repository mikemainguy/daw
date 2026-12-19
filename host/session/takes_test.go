package session

import "testing"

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
