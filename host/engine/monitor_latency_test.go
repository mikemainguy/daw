package engine

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestLowLatencyMonitoring (iss-frach61): Tracktion lines every track up with
// the slowest plugin, live inputs included, so a pitch shifter on any track put
// ~90 ms between the mic and the headphones. Through BlackHole: track 1 plays a
// click, track 2 monitors and records BlackHole, so its take holds the click and
// then, as late as monitoring is, the monitored echo of it.
func TestLowLatencyMonitoring(t *testing.T) {
	before, err := eng.CurrentDevice()
	must(t, err)
	ins, err := eng.Inputs()
	must(t, err)
	var loop string
	for _, a := range ins.Audio {
		if strings.HasPrefix(a.Device, "BlackHole") && loop == "" {
			loop = a.Device
		}
	}
	if loop == "" || before.Type != "CoreAudio" {
		t.Skip("needs BlackHole")
	}
	defer func() {
		must(t, eng.SetLowLatency(true, 10))
		must(t, eng.OpenDevice(DeviceSetup{Type: before.Type, Input: before.Input, Output: before.Output, BufferSize: 128}))
	}()
	must(t, eng.OpenDevice(DeviceSetup{Type: "CoreAudio", Input: loop, Output: loop, BufferSize: 128}))

	pitch := scanInChild(t, "AudioUnit", "AudioUnit:Effects/aufx,nutp,appl")
	must(t, eng.SetPlugins([]string{pitch.Desc}))
	click := writeTone(t, "click.wav", 0.001, 1000, 0.5)
	const clickAt = 0.5
	slow := []EffectDesc{{ID: 20, Type: PluginPrefix + pitch.Identifier}}

	// echo records a pass and returns how late the monitored echo of the click is.
	echo := func(name string, other []EffectDesc, check func(EffectLatency)) float64 {
		t.Helper()
		must(t, eng.BuildEdit(EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: testMasterDB,
			Tracks: []TrackDesc{{ID: 1}, {ID: 2}, {ID: 3, Effects: other}},
			Clips:  []ClipDesc{{ID: 10, TrackID: 1, Path: click, StartSec: clickAt, LengthSec: 0.001}}}))
		time.Sleep(1500 * time.Millisecond) // the plugin's instance, and its latency
		must(t, eng.SetTrackInput(2, InputDesc{Kind: InputAudio, Device: loop, NumChannels: 1, Monitor: MonitorAuto}))
		waitInput(t, 2, "ready", 3*time.Second)
		must(t, eng.SetTrackArmed(2, true))
		must(t, eng.SetRecordFolder(t.TempDir()))
		must(t, eng.SetPosition(0))
		time.Sleep(500 * time.Millisecond)
		l, err := eng.EffectLatency()
		must(t, err)
		check(l)
		startPass(t)
		time.Sleep(1500 * time.Millisecond)
		must(t, eng.Stop())
		takes := collectTakes(t)
		must(t, eng.SetTrackArmed(2, false))
		if len(takes) != 1 {
			t.Fatalf("%s: %d takes", name, len(takes))
		}
		x, sr := readWavCh0(t, takes[0].Path)
		peak, first := 0.0, -1
		for _, v := range x {
			peak = math.Max(peak, math.Abs(v))
		}
		for i, v := range x {
			if math.Abs(v) > peak/4 {
				first = i
				break
			}
		}
		if first < 0 {
			t.Fatalf("%s: no click in the take", name)
		}
		after := first + int(0.003*sr) // past the click itself
		mx := 0.0
		for _, v := range x[after:] {
			mx = math.Max(mx, math.Abs(v))
		}
		for i := after; i < len(x) && mx > peak*1e-3; i++ {
			if math.Abs(x[i]) > mx/3 {
				ms := float64(i-first) / sr * 1000
				t.Logf("%s: monitored echo %.1f ms after the click (%.0f dB below it)", name, ms, 20*math.Log10(peak/mx))
				return ms
			}
		}
		t.Fatalf("%s: no monitored echo", name)
		return 0
	}

	none := func(EffectLatency) {}
	base := echo("no plugins", nil, none)
	if base > 30 {
		t.Fatalf("monitoring with no plugins is %.1f ms late", base)
	}
	must(t, eng.SetLowLatency(false, 10))
	full := echo("pitch shifter on another track, low latency off", slow, func(l EffectLatency) {
		if l.Seconds[20] < 0.02 || l.Active || len(l.Skipped) != 0 {
			t.Fatalf("latency report %+v", l)
		}
	})
	if full < base+40 {
		t.Fatalf("expected the pitch shifter to delay monitoring: %.1f ms against %.1f", full, base)
	}
	must(t, eng.SetLowLatency(true, 10))
	low := echo("pitch shifter on another track, low latency on", slow, func(l EffectLatency) {
		if !l.Active || !slices.Equal(l.Skipped, []int64{20}) || l.Seconds[20] < 0.02 {
			t.Fatalf("latency report %+v; want effect 20 skipped", l)
		}
	})
	if low > base+5 {
		t.Fatalf("low-latency monitoring is %.1f ms late; %.1f without plugins", low, base)
	}
	bypassed := []EffectDesc{{ID: 21, Type: PluginPrefix + pitch.Identifier, Bypass: true}}
	if ms := echo("bypassed pitch shifter, low latency on", bypassed, none); ms > base+5 {
		t.Fatalf("a bypassed plugin still delays monitoring: %.1f ms", ms)
	}
	// Disarmed: nothing plays live, so the pitch shifter is back.
	time.Sleep(300 * time.Millisecond)
	l, err := eng.EffectLatency()
	must(t, err)
	if l.Active || len(l.Skipped) != 0 {
		t.Fatalf("after disarming: %+v", l)
	}
}
