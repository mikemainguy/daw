package project

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// crashWAV writes a 24-bit mono WAV the way a recorder leaves it when the process
// dies: JUNK and fmt chunks, a data chunk claiming 0 bytes, then the audio.
func crashWAV(t *testing.T, frames, extra int) string {
	t.Helper()
	le := binary.LittleEndian
	var b []byte
	u32 := func(v uint32) { b = le.AppendUint32(b, v) }
	u16 := func(v uint16) { b = le.AppendUint16(b, v) }
	b = append(b, "RIFF"...)
	u32(36) // stale
	b = append(b, "WAVEJUNK"...)
	u32(28)
	b = append(b, make([]byte, 28)...)
	b = append(b, "fmt "...)
	u32(16)
	u16(1)
	u16(1)
	u32(48000)
	u32(48000 * 3)
	u16(3)
	u16(24)
	b = append(b, "data"...)
	u32(0)
	b = append(b, make([]byte, frames*3+extra)...)
	p := filepath.Join(t.TempDir(), "take.wav")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRepairWAV(t *testing.T) {
	p := crashWAV(t, 1000, 2) // and a partial frame
	changed, err := RepairWAV(p)
	if err != nil || !changed {
		t.Fatalf("repair: %v %v", changed, err)
	}
	b, _ := os.ReadFile(p)
	le := binary.LittleEndian
	dataAt := 12 + 8 + 28 + 8 + 16
	if got := le.Uint32(b[dataAt+4:]); got != 3000 {
		t.Fatalf("data size %d, want 3000", got)
	}
	if got := le.Uint32(b[4:]); int(got) != len(b)-8 || len(b) != dataAt+8+3000 {
		t.Fatalf("riff size %d, file %d", got, len(b))
	}
	if changed, err := RepairWAV(p); err != nil || changed {
		t.Fatalf("second repair changed %v: %v", changed, err)
	}
	notWav := filepath.Join(t.TempDir(), "x.wav")
	os.WriteFile(notWav, []byte("hello world, not a wav"), 0o644)
	if _, err := RepairWAV(notWav); err == nil {
		t.Fatal("repaired a non-WAV")
	}
}

func TestAutosaveAndJournal(t *testing.T) {
	dir := t.TempDir()
	if p, err := OpenAutosave(dir); p != nil || err != nil {
		t.Fatalf("no autosave: %v %v", p, err)
	}
	p := New("Song")
	p.Tracks = append(p.Tracks, Track{ID: p.NewID(), Name: "Vox", Clips: []Clip{}})
	if err := SaveAutosave(dir, p); err != nil {
		t.Fatal(err)
	}
	got, err := OpenAutosave(dir)
	if err != nil || got == nil || got.Tracks[0].Name != "Vox" {
		t.Fatalf("autosave: %+v %v", got, err)
	}
	if err := RemoveAutosave(dir); err != nil {
		t.Fatal(err)
	}
	if err := RemoveAutosave(dir); err != nil {
		t.Fatal("second remove:", err)
	}

	j := Journal{Started: time.Now().Round(time.Millisecond), StartSec: 2.5, Tracks: []int64{3, 4}}
	if err := WriteJournal(dir, j); err != nil {
		t.Fatal(err)
	}
	r, err := ReadJournal(dir)
	if err != nil || r == nil || r.StartSec != 2.5 || len(r.Tracks) != 2 || !r.Started.Equal(j.Started) {
		t.Fatalf("journal %+v %v", r, err)
	}
	RemoveJournal(dir)
	if r, err := ReadJournal(dir); r != nil || err != nil {
		t.Fatalf("journal after remove %+v %v", r, err)
	}
}
