package engine

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestTempoAppleLoops measures tempo detection (iss-4xcbrp1) on 40 of the Apple
// Loops installed with GarageBand/Logic, against the tempo their own metadata
// gives (beat count over length; each starts on a downbeat). Skipped where they
// are not installed. The floors sit just under what the detector scored when
// it was tuned (2026-12-19: 31 within ×2/÷2, truth among the readings 38,
// hinted tempo 38, hinted downbeat 25).
func TestTempoAppleLoops(t *testing.T) {
	root := "/Library/Audio/Apple Loops/Apple"
	if _, err := os.Stat(root); err != nil {
		t.Skip("no Apple Loops installed")
	}
	var files []string
	filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err == nil && strings.HasSuffix(p, ".caf") {
			n := strings.ToLower(filepath.Base(p))
			if strings.Contains(n, "beat") || strings.Contains(n, "drum") || strings.Contains(n, "groove") || strings.Contains(n, "break") {
				files = append(files, p)
			}
		}
		return nil
	})
	ok, octave, wrong, downOK, n, inChoices, hintOK, hintDown := 0, 0, 0, 0, 0, 0, 0, 0
	for i, p := range files {
		if i%7 != 0 || n >= 40 {
			continue
		}
		info, err := eng.AudioFileInfo(p)
		if err != nil || info.LengthSec < 5 {
			continue
		}
		raw, _ := os.ReadFile(p)
		i := strings.Index(string(raw), "beat count\x00")
		if i < 0 {
			continue
		}
		rest := string(raw[i+len("beat count\x00"):])
		var beats float64
		fmt.Sscanf(rest[:strings.IndexByte(rest, 0)], "%g", &beats)
		if beats < 4 || !strings.Contains(string(raw), "time signature\x004/4") {
			continue
		}
		truth := math.Round(beats*60/info.LengthSec*10) / 10
		n++
		got, err := eng.DetectTempo(p, 0, info.LengthSec, 4, 0)
		if err != nil {
			t.Logf("%s: %v", filepath.Base(p), err)
			wrong++
			continue
		}
		verdict := "ok"
		want := truth
		switch {
		case math.Abs(got.BPM-truth) < 0.5:
			ok++
		case math.Abs(got.BPM-2*truth) < 1 || math.Abs(got.BPM-truth/2) < 0.5:
			octave++
			verdict = "octave"
			want = got.BPM
		default:
			wrong++
			verdict = "WRONG"
		}
		among := false
		for _, c := range append([]float64{got.BPM}, got.Alternatives...) {
			for _, f := range []float64{0.5, 1, 2} {
				among = among || math.Abs(c*f-truth) < 0.02*truth
			}
		}
		if among {
			inChoices++
		}
		if h, err := eng.DetectTempo(p, 0, info.LengthSec, 4, truth); err == nil {
			hb := 4 * 60 / truth
			ho := math.Mod(h.Downbeat+hb*100, hb)
			if ho > hb/2 {
				ho -= hb
			}
			if math.Abs(h.BPM-truth) < 0.3 {
				hintOK++
			}
			if math.Abs(ho) < 0.03 {
				hintDown++
			}
		}
		bar := 4 * 60 / want
		off := math.Mod(got.Downbeat+bar*100, bar)
		if off > bar/2 {
			off -= bar
		}
		if verdict != "WRONG" && math.Abs(off) < 0.03 {
			downOK++
		}
		t.Logf("%-40s alts %5.1f truth %3.0f got %7.2f %-6s downbeat %+5.0f ms conf %.1f", filepath.Base(p), got.Alternatives, truth, got.BPM, verdict, off*1000, got.Confidence)
	}
	t.Logf("%d loops: %d right, %d double/half, %d wrong; downbeat on a bar line in %d", n, ok, octave, wrong, downOK)
	t.Logf("truth among the choices (×2, ÷2 included): %d/%d; hinted with the truth: tempo %d, downbeat on a bar line %d", inChoices, n, hintOK, hintDown)
	if n < 40 {
		t.Skipf("only %d loops with metadata", n)
	}
	if ok+octave < 29 || inChoices < 36 || hintOK < 36 || hintDown < 22 {
		t.Errorf("tempo detection got worse on the Apple Loops")
	}
}
