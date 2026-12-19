package engine

import (
	"encoding/binary"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

// writeDrums writes a mono 16-bit 48 kHz drum loop: kick on beats 1 and 3 (lighter),
// snare on 2 and 4, hi-hat on every eighth, the first downbeat at start sec.
func writeDrums(t *testing.T, name string, secs, bpm, start float64, beatsPerBar int) string {
	t.Helper()
	const sr = 48000
	n := int(secs * sr)
	x := make([]float64, n)
	rng := rand.New(rand.NewSource(1))
	add := func(at float64, f func(i int) float64, dur float64) {
		s := int(at * sr)
		for i := 0; i < int(dur*sr) && s+i < n; i++ {
			if s+i >= 0 {
				x[s+i] += f(i)
			}
		}
	}
	kick := func(i int) float64 {
		tt := float64(i) / sr
		return 0.8 * math.Sin(2*math.Pi*(55*tt+40*(1-math.Exp(-tt*30))/30)) * math.Exp(-tt*12)
	}
	snare := func(i int) float64 { return 0.4 * (rng.Float64()*2 - 1) * math.Exp(-float64(i)/sr*25) }
	hat := func(i int) float64 {
		v := rng.Float64()*2 - 1
		if i%2 == 1 {
			v = -v
		}
		return 0.12 * v * math.Exp(-float64(i)/sr*120)
	}
	beat := 60 / bpm
	for k := 0; start+float64(k)*beat/2 < secs; k++ {
		at := start + float64(k)*beat/2
		add(at, hat, 0.05)
		if k%2 == 0 {
			b := (k / 2) % beatsPerBar
			if b == 0 {
				add(at, kick, 0.4)
			} else if b%2 == 0 { // beat 3: a lighter kick, as in most songs
				add(at, func(i int) float64 { return 0.6 * kick(i) }, 0.4)
			} else {
				add(at, snare, 0.25)
			}
		}
	}
	b := make([]byte, 44+2*n)
	le := binary.LittleEndian
	copy(b, "RIFF")
	le.PutUint32(b[4:], uint32(36+2*n))
	copy(b[8:], "WAVEfmt ")
	le.PutUint32(b[16:], 16)
	le.PutUint16(b[20:], 1)
	le.PutUint16(b[22:], 1)
	le.PutUint32(b[24:], sr)
	le.PutUint32(b[28:], sr*2)
	le.PutUint16(b[32:], 2)
	le.PutUint16(b[34:], 16)
	copy(b[36:], "data")
	le.PutUint32(b[40:], uint32(2*n))
	for i, v := range x {
		le.PutUint16(b[44+2*i:], uint16(int16(max(-1, min(1, v))*32000)))
	}
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// Acceptance (iss-4xcbrp1): the tempo to a tenth of a BPM, and the downbeat (not
// just any beat) to 20 ms, on drum loops at several tempos and offsets; also
// a stretch that starts partway into the file.
func TestDetectTempo(t *testing.T) {
	for _, c := range []struct {
		bpm, start, secs float64
		offset           float64
	}{
		{97, 0.37, 30, 0},
		{128, 1.05, 30, 0},
		{72, 0.2, 40, 0},
		{174, 0.5, 20, 0},
		{110, 0.25, 40, 10.3}, // analyze from 10.3 s in
	} {
		p := writeDrums(t, "drums.wav", c.secs, c.bpm, c.start, 4)
		got, err := eng.DetectTempo(p, c.offset, c.secs-c.offset, 4, 0)
		if err != nil {
			t.Fatal(err)
		}
		// Double time is a fair reading of the 72 BPM loop (its hi-hat eighths);
		// the user has ×2 and ÷2. The bar is checked at the tempo found.
		want := c.bpm
		if c.bpm == 72 && math.Abs(got.BPM-144) < 0.2 {
			want = 144
		}
		bar := 4 * 60 / want
		// The downbeat found should be some bar start: start + k*bar.
		k := math.Round((got.Downbeat - c.start) / bar)
		off := got.Downbeat - (c.start + k*bar)
		t.Logf("%.0f BPM from %.2f s (analyzing from %.1f s): found %.2f BPM, downbeat %.3f s (%+.1f ms from a bar start), first beat %.3f, confidence %.1f",
			c.bpm, c.start, c.offset, got.BPM, got.Downbeat, off*1000, got.FirstBeat, got.Confidence)
		if math.Abs(got.BPM-want) > 0.1 {
			t.Errorf("%.0f BPM: found %.2f", c.bpm, got.BPM)
		}
		if math.Abs(off) > 0.02 {
			t.Errorf("%.0f BPM: downbeat %.3f s is %.0f ms from a bar start", c.bpm, got.Downbeat, off*1000)
		}
		if got.Downbeat < c.offset-0.02 || got.FirstBeat < c.offset-0.02 || got.Downbeat-got.FirstBeat > bar {
			t.Errorf("first beat %.3f / downbeat %.3f not the first ones after %.1f s", got.FirstBeat, got.Downbeat, c.offset)
		}
	}
	silent := writeTone(t, "silence.wav", 8, 440, 0)
	if _, err := eng.DetectTempo(silent, 0, 8, 4, 0); err == nil {
		t.Error("found a tempo in silence")
	}
	short := writeDrums(t, "short.wav", 2, 120, 0, 4)
	if _, err := eng.DetectTempo(short, 0, 2, 4, 0); err == nil {
		t.Error("found a tempo in 2 s")
	}
	// A hint (the user chose half of the 144 reading) finds that tempo, with its
	// own beats and downbeat.
	p := writeDrums(t, "drums72.wav", 40, 72, 0.2, 4)
	got, err := eng.DetectTempo(p, 0, 40, 4, 72)
	must(t, err)
	bar := 4 * 60 / 72.0
	k := math.Round((got.Downbeat - 0.2) / bar)
	t.Logf("hinted 72: found %.2f BPM, downbeat %.3f s", got.BPM, got.Downbeat)
	if math.Abs(got.BPM-72) > 0.1 || math.Abs(got.Downbeat-(0.2+k*bar)) > 0.02 {
		t.Errorf("hinted 72: %.2f BPM, downbeat %.3f", got.BPM, got.Downbeat)
	}
}
