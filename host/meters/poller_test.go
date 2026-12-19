package meters

import (
	"encoding/binary"
	"math"
	"testing"
	"time"

	"daw/engine"
)

func TestEncodeV3(t *testing.T) {
	m := engine.Meters{PositionSec: 1.5, Playing: true, NumChannels: 2, XRuns: 3, CPU: 0.25}
	m.PeakDB[0], m.PeakDB[1] = -6, -7
	m.Tracks = []engine.TrackMeter{
		{ID: 42, NumChannels: 2, PeakDB: [2]float32{-12, -13}},
		{ID: 1 << 40, NumChannels: 1, PeakDB: [2]float32{-20, 0}},
	}
	m.Inputs = []engine.TrackMeter{{ID: 42, NumChannels: 1, PeakDB: [2]float32{-3, 0}}}
	now := time.UnixMilli(1_700_000_000_123)
	b := encode(&m, 9, true, now)
	le := binary.LittleEndian
	f32 := func(off int) float32 { return math.Float32frombits(le.Uint32(b[off:])) }

	if b[0] != 3 || b[1] != 3 || b[2] != 2 || le.Uint32(b[4:]) != 9 {
		t.Fatalf("header = % x", b[:8])
	}
	if math.Float64frombits(le.Uint64(b[8:])) != 1.5 || math.Float64frombits(le.Uint64(b[16:])) != 1_700_000_000_123 {
		t.Fatal("position/time")
	}
	if f32(32) != -6 || f32(36) != -7 {
		t.Fatal("master peaks")
	}
	at := 40
	if le.Uint16(b[at:]) != 2 || len(b) != at+4+2*20+4+20 {
		t.Fatalf("numTracks=%d len=%d", le.Uint16(b[at:]), len(b))
	}
	r := at + 4
	if math.Float64frombits(le.Uint64(b[r:])) != 42 || b[r+8] != 2 || f32(r+12) != -12 || f32(r+16) != -13 {
		t.Fatal("track 0 record")
	}
	r += 20
	if math.Float64frombits(le.Uint64(b[r:])) != 1<<40 || b[r+8] != 1 || f32(r+12) != -20 || f32(r+16) != -100 {
		t.Fatal("track 1 record: unused channel should be -100")
	}
	r += 20
	if le.Uint16(b[r:]) != 1 || math.Float64frombits(le.Uint64(b[r+4:])) != 42 || b[r+12] != 1 || f32(r+16) != -3 {
		t.Fatal("input meters")
	}

	// No edit: no peaks, no tracks, but input meters (arm and check levels
	// before anything is loaded); still a well-formed frame.
	b = encode(&m, 10, false, now)
	if b[1] != 0 || b[2] != 0 || len(b) != 32+4+4+20 || le.Uint16(b[32:]) != 0 || le.Uint16(b[36:]) != 1 {
		t.Fatalf("no-edit frame = % x", b)
	}
}
