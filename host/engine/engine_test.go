package engine

// Integration tests against the real engine and the default audio device. They
// play quiet test tones (master at -30 dB), so they only run when asked:
//
//	DAW_AUDIO_TESTS=1 go test ./engine/      (or: make test-engine)
//
// The JUCE message loop must own the OS main thread, so TestMain runs the tests
// on another goroutine and pumps RunLoop itself, exactly as main.go does.

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func init() { runtime.LockOSThread() }

var eng *Engine

func TestMain(m *testing.M) {
	// The scan child (scanInChild): instantiate one plugin and print what it is.
	if spec := os.Getenv("DAW_SCAN_PLUGIN"); spec != "" {
		format, id, _ := strings.Cut(spec, "|")
		sp, err := ScanPlugin(format, id)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		json.NewEncoder(os.Stdout).Encode(sp)
		os.Exit(0)
	}
	if os.Getenv("DAW_AUDIO_TESTS") == "" {
		os.Exit(0) // nothing to do without the device; see the package comment
	}
	e, err := New()
	if err != nil {
		panic(err)
	}
	eng = e
	code := 1
	go func() {
		defer Quit()
		if err := eng.ConfigureDevice(128, 0); err != nil {
			panic(err)
		}
		code = m.Run()
	}()
	RunLoop()
	eng.Destroy()
	os.Exit(code)
}

const testMasterDB = -30 // keep the tones quiet

// writeTone writes a 48 kHz stereo 16-bit sine of the given length and amplitude.
func writeTone(t *testing.T, name string, sec, hz, amp float64) string {
	t.Helper()
	const sr = 48000
	n := int(sec * sr)
	b := make([]byte, 44+n*4)
	le := binary.LittleEndian
	copy(b[0:], "RIFF")
	le.PutUint32(b[4:], uint32(36+n*4))
	copy(b[8:], "WAVEfmt ")
	le.PutUint32(b[16:], 16)
	le.PutUint16(b[20:], 1) // PCM
	le.PutUint16(b[22:], 2)
	le.PutUint32(b[24:], sr)
	le.PutUint32(b[28:], sr*4)
	le.PutUint16(b[32:], 4)
	le.PutUint16(b[34:], 16)
	copy(b[36:], "data")
	le.PutUint32(b[40:], uint32(n*4))
	for i := 0; i < n; i++ {
		v := int16(amp * 32767 * math.Sin(2*math.Pi*hz*float64(i)/sr))
		le.PutUint16(b[44+i*4:], uint16(v))
		le.PutUint16(b[46+i*4:], uint16(v))
	}
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func readMeters(t *testing.T) Meters {
	t.Helper()
	var m Meters
	for i := 0; i < 50; i++ {
		err := eng.ReadMeters(&m)
		if err == nil {
			return m
		}
		if !errors.Is(err, ErrBusy) {
			t.Fatalf("ReadMeters: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("meters stayed busy")
	return m
}

func peakOf(m Meters) float32 {
	p := float32(-100)
	for i := 0; i < m.NumChannels; i++ {
		p = max(p, m.PeakDB[i])
	}
	return p
}

// level waits settle, discards what accumulated, then returns the loudest master
// peak over the window.
func level(t *testing.T, settle, window time.Duration) float32 {
	t.Helper()
	time.Sleep(settle)
	readMeters(t)
	time.Sleep(window)
	return peakOf(readMeters(t))
}

type sample struct {
	pos  float64
	peak float32
}

// record polls meters every 20 ms for d, pairing each peak with the position.
func record(t *testing.T, d time.Duration) []sample {
	t.Helper()
	var out []sample
	readMeters(t)
	for end := time.Now().Add(d); time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
		m := readMeters(t)
		out = append(out, sample{m.PositionSec, peakOf(m)})
	}
	return out
}

// loudest returns the max peak among samples whose position is in [from, to].
func loudest(s []sample, from, to float64) (float32, int) {
	p, n := float32(-100), 0
	for _, x := range s {
		if x.pos >= from && x.pos <= to {
			p, n = max(p, x.peak), n+1
		}
	}
	return p, n
}

func xruns(t *testing.T) int { return readMeters(t).XRuns }

func TestNoEditYet(t *testing.T) {
	if err := eng.Play(); !errors.Is(err, ErrNoEdit) {
		t.Fatalf("Play before any edit: got %v, want ErrNoEdit", err)
	}
	if err := eng.AddTrack(TrackDesc{ID: 1}, -1); !errors.Is(err, ErrNoEdit) {
		t.Fatalf("AddTrack before any edit: got %v, want ErrNoEdit", err)
	}
}

func TestAudioFileInfo(t *testing.T) {
	p := writeTone(t, "info.wav", 1.5, 440, 0.5)
	info, err := eng.AudioFileInfo(p)
	if err != nil {
		t.Fatal(err)
	}
	if info.SampleRate != 48000 || info.NumChannels != 2 || info.NumFrames != 72000 || math.Abs(info.LengthSec-1.5) > 1e-9 {
		t.Fatalf("info = %+v", info)
	}
	if _, err := eng.AudioFileInfo(filepath.Join(t.TempDir(), "missing.wav")); err == nil {
		t.Fatal("missing file: want error")
	}
	data, nch, err := eng.Peaks(p, 4800, 100)
	if err != nil || nch != 2 || len(data) != 15*2*2 {
		t.Fatalf("peaks: len=%d nch=%d err=%v", len(data), nch, err)
	}
	if data[1] < 0.45 || data[1] > 0.55 {
		t.Fatalf("peak max = %v, want about 0.5", data[1])
	}
}

// Acceptance (iss-3wa2kx7): an 8-track edit plays; muting silences it; solo
// isolates; all with no xruns while editing during playback.
func TestEightTracksMuteSolo(t *testing.T) {
	tone := writeTone(t, "tone.wav", 4, 220, 0.25)
	d := EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: testMasterDB}
	for i := int64(1); i <= 8; i++ {
		d.Tracks = append(d.Tracks, TrackDesc{ID: i})
		d.Clips = append(d.Clips, ClipDesc{ID: 100 + i, TrackID: i, Path: tone, LengthSec: 4})
	}
	if err := eng.BuildEdit(d); err != nil {
		t.Fatal(err)
	}
	must(t, eng.SetLoopRange(0, 4))
	must(t, eng.SetLooping(true))
	must(t, eng.Play())
	defer eng.Stop()

	all := level(t, 700*time.Millisecond, 300*time.Millisecond)
	x0 := xruns(t)
	if all < -40 {
		t.Fatalf("8 tracks playing: master %.1f dB, want > -40", all)
	}

	for i := int64(1); i <= 8; i++ {
		must(t, eng.SetTrack(TrackDesc{ID: i, Mute: true}))
	}
	if muted := level(t, 300*time.Millisecond, 300*time.Millisecond); muted > -90 {
		t.Fatalf("all muted: master %.1f dB, want silence", muted)
	}

	for i := int64(1); i <= 8; i++ {
		must(t, eng.SetTrack(TrackDesc{ID: i, Solo: i == 3}))
	}
	solo := level(t, 300*time.Millisecond, 300*time.Millisecond)
	if solo < -70 || solo > all-12 {
		t.Fatalf("one track soloed: master %.1f dB, want audible and well below all 8 (%.1f)", solo, all)
	}

	must(t, eng.SetTrack(TrackDesc{ID: 3, Solo: true, GainDB: -100}))
	if faded := level(t, 300*time.Millisecond, 300*time.Millisecond); faded > -90 {
		t.Fatalf("soloed track faded out: master %.1f dB, want silence", faded)
	}

	must(t, eng.SetMasterGainDB(-100))
	must(t, eng.SetTrack(TrackDesc{ID: 3}))
	if m := level(t, 200*time.Millisecond, 200*time.Millisecond); m > -90 {
		t.Fatalf("master at -100 dB: %.1f dB, want silence (master meter is post-fader)", m)
	}

	if x := xruns(t); x != x0 {
		t.Fatalf("xruns while editing during playback: %d → %d", x0, x)
	}
}

// Acceptance (iss-3wa2kx7): a moved clip plays at its new time.
func TestMovedClipPlaysAtNewTime(t *testing.T) {
	tone := writeTone(t, "blip.wav", 1, 330, 0.5)
	silence := writeTone(t, "silence.wav", 4, 330, 0) // sets the edit length
	err := eng.BuildEdit(EditDesc{
		TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: testMasterDB,
		Tracks: []TrackDesc{{ID: 1}, {ID: 2}},
		Clips: []ClipDesc{
			{ID: 10, TrackID: 1, Path: tone, StartSec: 2, LengthSec: 1},
			{ID: 11, TrackID: 2, Path: silence, LengthSec: 4},
		},
	})
	must(t, err)

	playFromZero := func() []sample {
		must(t, eng.SetPosition(0))
		must(t, eng.Play())
		s := record(t, 3200*time.Millisecond)
		must(t, eng.Stop())
		return s
	}

	s := playFromZero()
	check := func(what string, from, to float64, wantLoud bool) {
		t.Helper()
		p, n := loudest(s, from, to)
		if n < 3 {
			t.Fatalf("%s: only %d samples in [%.1f, %.1f]", what, n, from, to)
		}
		if wantLoud && p < -60 || !wantLoud && p > -90 {
			t.Fatalf("%s: peak %.1f dB in [%.1f, %.1f], want loud=%v", what, p, from, to, wantLoud)
		}
	}
	check("clip at 2 s, before it", 0.2, 1.8, false)
	check("clip at 2 s, during it", 2.2, 2.8, true)

	// Move it earlier, and onto the other track.
	must(t, eng.SetClip(ClipDesc{ID: 10, TrackID: 2, StartSec: 0.5, LengthSec: 1, Layer: 20})) // a move brings it to the top
	time.Sleep(200 * time.Millisecond)
	s = playFromZero()
	check("clip moved to 0.5 s, during it", 0.7, 1.3, true)
	check("clip moved to 0.5 s, after it", 1.7, 2.9, false)

	// Trim: keep only the last half of the source, starting at 2 s.
	must(t, eng.SetClip(ClipDesc{ID: 10, TrackID: 2, StartSec: 2, OffsetSec: 0.5, LengthSec: 0.5, Layer: 20}))
	time.Sleep(200 * time.Millisecond)
	s = playFromZero()
	check("trimmed clip, before it", 0.2, 1.8, false)
	check("trimmed clip, during it", 2.1, 2.4, true)
	check("trimmed clip, after it", 2.7, 2.9, false)
}

func TestIncrementalTracksAndClips(t *testing.T) {
	tone := writeTone(t, "inc.wav", 2, 440, 0.25)
	must(t, eng.BuildEdit(EditDesc{TempoBPM: 100, TimeSigNum: 3, TimeSigDen: 4, MasterGainDB: testMasterDB}))
	must(t, eng.SetLoopRange(0, 2))
	must(t, eng.SetLooping(true))
	must(t, eng.Play())
	defer eng.Stop()
	time.Sleep(300 * time.Millisecond)
	x0 := xruns(t)

	must(t, eng.AddTrack(TrackDesc{ID: 7}, -1))
	must(t, eng.AddTrack(TrackDesc{ID: 8}, 0))
	must(t, eng.AddTrack(TrackDesc{ID: 9}, 1))
	must(t, eng.MoveTrack(8, 2))
	must(t, eng.MoveTrack(7, 0))
	must(t, eng.SetTempo(140, 4, 4))

	must(t, eng.AddClip(ClipDesc{ID: 70, TrackID: 9, Path: tone, LengthSec: 2}))
	if p := level(t, 400*time.Millisecond, 300*time.Millisecond); p < -60 {
		t.Fatalf("clip added during playback: master %.1f dB, want audible", p)
	}
	must(t, eng.RemoveClip(70))
	if p := level(t, 300*time.Millisecond, 300*time.Millisecond); p > -90 {
		t.Fatalf("clip removed: master %.1f dB, want silence", p)
	}

	must(t, eng.AddClip(ClipDesc{ID: 71, TrackID: 8, Path: tone, LengthSec: 2}))
	must(t, eng.RemoveTrack(8)) // takes its clip with it
	if p := level(t, 300*time.Millisecond, 300*time.Millisecond); p > -90 {
		t.Fatalf("track removed: master %.1f dB, want silence", p)
	}

	// Bad IDs and arguments are rejected, not crashed on.
	for name, err := range map[string]error{
		"duplicate track":       eng.AddTrack(TrackDesc{ID: 7}, -1),
		"remove unknown track":  eng.RemoveTrack(999),
		"move unknown track":    eng.MoveTrack(999, 0),
		"set unknown track":     eng.SetTrack(TrackDesc{ID: 999}),
		"clip on unknown track": eng.AddClip(ClipDesc{ID: 72, TrackID: 999, Path: tone, LengthSec: 1}),
		"clip of removed track": eng.RemoveClip(71),
		"zero-length clip":      eng.AddClip(ClipDesc{ID: 73, TrackID: 7, Path: tone}),
		"set unknown clip":      eng.SetClip(ClipDesc{ID: 999, TrackID: 7, LengthSec: 1}),
		"empty loop range":      eng.SetLoopRange(1, 1),
	} {
		if !errors.Is(err, ErrBadArg) {
			t.Errorf("%s: got %v, want ErrBadArg", name, err)
		}
	}
	if err := eng.AddClip(ClipDesc{ID: 74, TrackID: 7, Path: "/nonexistent.wav", LengthSec: 1}); err == nil {
		t.Error("clip from a missing file: want error")
	}

	if x := xruns(t); x != x0 {
		t.Fatalf("xruns while editing during playback: %d → %d", x0, x)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// trackLevels collects the loudest peak per track over a window.
func trackLevels(t *testing.T, settle, window time.Duration) map[int64]float32 {
	t.Helper()
	time.Sleep(settle)
	readMeters(t)
	out := map[int64]float32{}
	for end := time.Now().Add(window); time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
		m := readMeters(t)
		for _, tm := range m.Tracks {
			p := float32(-100)
			for ch := 0; ch < tm.NumChannels; ch++ {
				p = max(p, tm.PeakDB[ch])
			}
			if old, ok := out[tm.ID]; !ok || p > old {
				out[tm.ID] = p
			}
		}
	}
	return out
}

// Acceptance (iss-54713s2): 16 tracks metered, each post-fader, lock-free.
func TestSixteenTrackMeters(t *testing.T) {
	d := EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: testMasterDB}
	// Track i plays a tone at amplitude 0.5 / 2^(i/2): about 3 dB quieter per track.
	want := map[int64]float64{}
	for i := int64(1); i <= 16; i++ {
		amp := 0.5 / math.Pow(2, float64(i-1)/2)
		want[i] = 20 * math.Log10(amp)
		d.Tracks = append(d.Tracks, TrackDesc{ID: i})
		d.Clips = append(d.Clips, ClipDesc{ID: 100 + i, TrackID: i,
			Path: writeTone(t, fmt.Sprintf("t%d.wav", i), 2, 110*float64(i), amp), LengthSec: 2})
	}
	must(t, eng.BuildEdit(d))
	must(t, eng.SetLoopRange(0, 2))
	must(t, eng.SetLooping(true))
	must(t, eng.Play())
	defer eng.Stop()

	got := trackLevels(t, 600*time.Millisecond, 400*time.Millisecond)
	x0 := xruns(t)
	if len(got) != 16 {
		t.Fatalf("metered %d tracks, want 16: %v", len(got), got)
	}
	// Centred, at 0 dB gain, each meter reads the tone's own peak (the default pan law is 0 dB at centre).
	for id, w := range want {
		if g := float64(got[id]); math.Abs(g-w) > 0.5 {
			t.Errorf("track %d meter %.1f dB, want %.1f dB", id, g, w)
		}
	}

	// Post-fader: -12 dB on track 1 shows on its meter only.
	must(t, eng.SetTrack(TrackDesc{ID: 1, GainDB: -12}))
	// Mute track 2.
	must(t, eng.SetTrack(TrackDesc{ID: 2, Mute: true}))
	after := trackLevels(t, 300*time.Millisecond, 300*time.Millisecond)
	if diff := got[1] - after[1]; math.Abs(float64(diff)-12) > 1.5 {
		t.Errorf("track 1 after -12 dB fader: %.1f → %.1f dB", got[1], after[1])
	}
	if after[2] > -90 {
		t.Errorf("muted track 2 meter %.1f dB, want silence", after[2])
	}
	if math.Abs(float64(after[3]-got[3])) > 1 {
		t.Errorf("untouched track 3 changed: %.1f → %.1f dB", got[3], after[3])
	}

	// Removed tracks leave the meter list; added ones join it.
	must(t, eng.RemoveTrack(16))
	must(t, eng.AddTrack(TrackDesc{ID: 40}, 0))
	after = trackLevels(t, 300*time.Millisecond, 200*time.Millisecond)
	if _, ok := after[16]; ok {
		t.Error("removed track 16 is still metered")
	}
	if p, ok := after[40]; !ok || p > -90 {
		t.Errorf("added empty track 40: metered=%v level=%.1f, want metered and silent", ok, p)
	}
	if len(after) != 16 {
		t.Errorf("metered %d tracks, want 16", len(after))
	}

	if x := xruns(t); x != x0 {
		t.Fatalf("xruns: %d → %d", x0, x)
	}
}

func TestDevices(t *testing.T) {
	types, err := eng.Devices()
	if err != nil {
		t.Fatal(err)
	}
	var ca *DeviceType
	for i := range types {
		t.Logf("%s: %d inputs, %d outputs; default %q / %q", types[i].Type, len(types[i].Inputs),
			len(types[i].Outputs), types[i].DefaultInput, types[i].DefaultOutput)
		if types[i].Type == "CoreAudio" {
			ca = &types[i]
		}
	}
	if ca == nil || len(ca.Outputs) == 0 || ca.DefaultOutput == "" {
		t.Fatalf("no CoreAudio outputs: %+v", types)
	}
	before, err := eng.CurrentDevice()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = eng.OpenDevice(DeviceSetup{Type: before.Type, Input: before.Input, Output: before.Output, BufferSize: 128})
	})

	if err := eng.OpenDevice(DeviceSetup{Type: "CoreAudio", BufferSize: 128}); err != nil {
		t.Fatal(err)
	}
	cur, err := eng.CurrentDevice()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("opened %+v", cur)
	if cur.Output != ca.DefaultOutput || cur.BufferSize != 128 || cur.SampleRate <= 0 || cur.OutputChannels == 0 ||
		len(cur.SampleRates) == 0 || len(cur.BufferSizes) == 0 {
		t.Fatalf("default device: %+v (default output %q)", cur, ca.DefaultOutput)
	}
	if err := eng.OpenDevice(DeviceSetup{Type: "CoreAudio", Input: NoInput, BufferSize: 128}); err != nil {
		t.Fatal(err)
	}
	if cur, _ := eng.CurrentDevice(); cur.Input != "" || cur.InputChannels != 0 {
		t.Fatalf("input not closed: %+v", cur)
	}

	// Bad requests fail and leave the open device alone.
	for _, d := range []DeviceSetup{{Output: "No Such Device 42"}, {Type: "NoSuchDriver"}} {
		if err := eng.OpenDevice(d); err == nil {
			t.Fatalf("%+v accepted", d)
		}
	}
	if after, _ := eng.CurrentDevice(); after.Output != cur.Output {
		t.Fatalf("a refused request changed the device: %+v", after)
	}
}

// waitInput polls InputStatus until the track's input reaches want.
func waitInput(t *testing.T, trackID int64, want string, timeout time.Duration) InputStatus {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last InputStatus
	for time.Now().Before(deadline) {
		st, err := eng.InputStatus()
		must(t, err)
		for _, s := range st {
			if s.TrackID == trackID {
				last = s
				if s.State == want {
					return s
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("track %d input: want %q, last %+v", trackID, want, last)
	return last
}

// openAudio is the first open audio input device ("" Device when none).
func openAudio(ins Inputs) AudioInput {
	for _, a := range ins.Audio {
		if a.Open {
			return a
		}
	}
	return AudioInput{}
}

func TestTrackInputs(t *testing.T) {
	cur, err := eng.CurrentDevice()
	must(t, err)
	if cur.Input == "" {
		// The default device setup opens the default input; make sure one is open.
		must(t, eng.OpenDevice(DeviceSetup{Type: "CoreAudio", BufferSize: 128}))
	}
	ins, err := eng.Inputs()
	must(t, err)
	a := openAudio(ins)
	t.Logf("inputs: %+v", ins)
	if a.Device == "" || len(a.Channels) == 0 {
		t.Skip("no audio input device")
	}
	must(t, eng.BuildEdit(EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: testMasterDB,
		Tracks: []TrackDesc{{ID: 1}, {ID: 2}, {ID: 3}}}))

	// Arming needs an input.
	if err := eng.SetTrackArmed(1, true); !errors.Is(err, ErrBadArg) {
		t.Fatalf("arm without input: %v", err)
	}
	// Overlapping groups: channel 1 mono on track 1, and (if there is one) 1+2 on track 2.
	must(t, eng.SetTrackInput(1, InputDesc{Kind: InputAudio, Device: a.Device, NumChannels: 1, Monitor: MonitorOff}))
	if len(a.Channels) >= 2 {
		must(t, eng.SetTrackInput(2, InputDesc{Kind: InputAudio, Device: a.Device, NumChannels: 2, Monitor: MonitorOff}))
		waitInput(t, 2, "ready", 3*time.Second)
	}
	waitInput(t, 1, "ready", 3*time.Second)
	must(t, eng.SetTrackArmed(1, true))
	if s := waitInput(t, 1, "ready", time.Second); !s.Armed {
		t.Fatalf("not armed: %+v", s)
	}

	// A device that is not connected stays wanted, as unavailable.
	must(t, eng.SetTrackInput(3, InputDesc{Kind: InputAudio, Device: "No Such Mic 42", NumChannels: 1}))
	waitInput(t, 3, "unavailable", time.Second)
	must(t, eng.SetTrackInput(3, InputDesc{Kind: InputMIDI, Device: "No Such Keyboard 42"}))
	waitInput(t, 3, "unavailable", time.Second)
	if len(ins.MIDI) > 0 {
		must(t, eng.SetTrackInput(3, InputDesc{Kind: InputMIDI, Device: ins.MIDI[0]}))
		waitInput(t, 3, "ready", 3*time.Second)
	}

	// Clearing removes the entry; a rebuilt Edit forgets them all.
	must(t, eng.SetTrackInput(3, InputDesc{Kind: InputNone}))
	st, err := eng.InputStatus()
	must(t, err)
	for _, s := range st {
		if s.TrackID == 3 {
			t.Fatalf("cleared input still listed: %+v", s)
		}
	}
	must(t, eng.BuildEdit(EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: testMasterDB,
		Tracks: []TrackDesc{{ID: 1}, {ID: 2}, {ID: 3}}}))
	if st, _ := eng.InputStatus(); len(st) != 0 {
		t.Fatalf("inputs survived BuildEdit: %+v", st)
	}
	if xr := xruns(t); xr > 0 {
		t.Logf("xruns so far: %d", xr)
	}
}

// wavBits reads the bits per sample from a WAV file's fmt chunk.
func wavBits(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	must(t, err)
	for i := 12; i+8 <= len(b); {
		id, n := string(b[i:i+4]), int(binary.LittleEndian.Uint32(b[i+4:]))
		if id == "fmt " && i+8+16 <= len(b) {
			return int(binary.LittleEndian.Uint16(b[i+8+14:]))
		}
		i += 8 + n + n%2
	}
	t.Fatalf("%s: no fmt chunk", path)
	return 0
}

// TestRecordEightTracks records a 2 s pass on 8 armed tracks from the open input
// (mono and stereo groups mixed) and checks each take, with no xruns (gol-gj1g6dz).
func TestRecordEightTracks(t *testing.T) {
	cur, err := eng.CurrentDevice()
	must(t, err)
	if cur.Input == "" {
		must(t, eng.OpenDevice(DeviceSetup{Type: "CoreAudio", BufferSize: 128}))
	}
	ins, err := eng.Inputs()
	must(t, err)
	a := openAudio(ins)
	if a.Device == "" || len(a.Channels) == 0 {
		t.Skip("no audio input device")
	}
	const n = 8
	d := EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: testMasterDB}
	for i := int64(1); i <= n; i++ {
		d.Tracks = append(d.Tracks, TrackDesc{ID: i})
	}
	must(t, eng.BuildEdit(d))
	must(t, eng.SetRecordFolder(""))
	if _, err := eng.Record(); !errors.Is(err, ErrBadArg) {
		t.Fatalf("record with no folder: %v", err)
	}
	dir := t.TempDir()
	must(t, eng.SetRecordFolder(dir))
	if _, err := eng.Record(); !errors.Is(err, ErrBadArg) {
		t.Fatalf("record with nothing armed: %v", err)
	}

	// Mono channel 1, mono channel 2, stereo 1+2, repeated (stereo devices only get mono 1 and 1+2).
	wantCh := map[int64]int{}
	for i := int64(1); i <= n; i++ {
		in := InputDesc{Kind: InputAudio, Device: a.Device, NumChannels: 1, Monitor: MonitorOff}
		switch {
		case len(a.Channels) < 2:
		case i%3 == 2:
			in.FirstChannel = 1
		case i%3 == 0:
			in.NumChannels = 2
		}
		wantCh[i] = in.NumChannels
		must(t, eng.SetTrackInput(i, in))
	}
	for i := int64(1); i <= n; i++ {
		waitInput(t, i, "ready", 3*time.Second)
		must(t, eng.SetTrackArmed(i, true))
	}

	const startAt, dur = 1.0, 2.0
	must(t, eng.SetPosition(startAt))
	time.Sleep(200 * time.Millisecond)
	xr0 := xruns(t)
	if start := startPass(t); math.Abs(start-startAt) > 0.01 {
		t.Errorf("record reports start %.3f, want %.1f", start, startAt)
	}
	time.Sleep(time.Duration(dur * float64(time.Second)))
	must(t, eng.Stop())
	xr := xruns(t) - xr0

	takes := collectTakes(t)

	if len(takes) != n {
		t.Fatalf("got %d takes, want %d: %+v", len(takes), n, takes)
	}
	seen := map[int64]bool{}
	for _, tk := range takes {
		t.Logf("take %+v", tk)
		if seen[tk.TrackID] {
			t.Errorf("two takes on track %d", tk.TrackID)
		}
		seen[tk.TrackID] = true
		if filepath.Dir(tk.Path) != dir {
			t.Errorf("take %s not in %s", tk.Path, dir)
		}
		if math.Abs(tk.Start-startAt) > 0.05 {
			t.Errorf("track %d: start %.3f, want %.1f", tk.TrackID, tk.Start, startAt)
		}
		if tk.Length < dur-0.3 || tk.Length > dur+0.5 {
			t.Errorf("track %d: length %.3f, want about %.1f", tk.TrackID, tk.Length, dur)
		}
		info, err := eng.AudioFileInfo(tk.Path)
		must(t, err)
		if info.NumChannels != wantCh[tk.TrackID] {
			t.Errorf("track %d: %d channels, want %d", tk.TrackID, info.NumChannels, wantCh[tk.TrackID])
		}
		if m := readMeters(t); info.SampleRate != m.DeviceSampleRate {
			t.Errorf("track %d: %v Hz, device runs at %v", tk.TrackID, info.SampleRate, m.DeviceSampleRate)
		}
		if b := wavBits(t, tk.Path); b != 24 {
			t.Errorf("track %d: %d-bit, want 24", tk.TrackID, b)
		}
	}
	m := readMeters(t)
	t.Logf("%d armed tracks at %d samples / %.0f Hz: %d xruns", n, m.DeviceBufferSize, m.DeviceSampleRate, xr)
	if xr > 0 {
		t.Errorf("%d xruns while recording", xr)
	}
}

// startPass starts a record pass and returns where its takes begin.
func startPass(t *testing.T) float64 {
	t.Helper()
	start, err := eng.Record()
	must(t, err)
	return start
}

// collectTakes polls until the stopped pass hands over its takes.
func collectTakes(t *testing.T) []Take {
	t.Helper()
	var takes []Take
	for deadline := time.Now().Add(5 * time.Second); ; {
		st, err := eng.PollRecording()
		must(t, err)
		if st.Interrupted {
			t.Error("the pass was interrupted")
		}
		takes = append(takes, st.Takes...)
		if !st.Recording {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("still recording 5 s after stop")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if st, err := eng.PollRecording(); err != nil || len(st.Takes) != 0 {
		t.Fatalf("takes reported twice: %+v %v", st, err)
	}
	return takes
}

// TestSeveralInputDevices: two input devices open at once through the private
// aggregate (iss-qtpdqnd); a track on each records a take.
func TestSeveralInputDevices(t *testing.T) {
	before, err := eng.CurrentDevice()
	must(t, err)
	if before.Type != "CoreAudio" {
		t.Skip("needs CoreAudio")
	}
	ins, err := eng.Inputs()
	must(t, err)
	if len(ins.Audio) < 2 {
		t.Skipf("needs two input devices, have %+v", ins.Audio)
	}
	d0, d1 := ins.Audio[0], ins.Audio[1]
	t.Logf("devices: %s (%d ch), %s (%d ch); output %s", d0.Device, len(d0.Channels), d1.Device, len(d1.Channels), before.Output)
	defer func() {
		must(t, eng.OpenDevice(DeviceSetup{Type: before.Type, Input: before.Input, Output: before.Output, BufferSize: 128}))
	}()

	must(t, eng.OpenDevice(DeviceSetup{Type: "CoreAudio", Input: d0.Device, ExtraInputs: []string{d1.Device}, BufferSize: 128}))
	cur, err := eng.CurrentDevice()
	must(t, err)
	if cur.Input != d0.Device || !slices.Equal(cur.ExtraInputs, []string{d1.Device}) {
		t.Fatalf("open: input %q extra %q", cur.Input, cur.ExtraInputs)
	}
	if cur.InputChannels != len(d0.Channels)+len(d1.Channels) {
		t.Errorf("%d input channels, want %d", cur.InputChannels, len(d0.Channels)+len(d1.Channels))
	}
	types, err := eng.Devices()
	must(t, err)
	for _, ty := range types {
		if slices.ContainsFunc(append(ty.Inputs, ty.Outputs...), func(n string) bool { return strings.Contains(n, "DAW Inputs") }) {
			t.Errorf("the aggregate is listed: %+v", ty)
		}
	}
	ins, err = eng.Inputs()
	must(t, err)
	for _, a := range ins.Audio {
		if (a.Device == d0.Device || a.Device == d1.Device) != a.Open {
			t.Errorf("%s: open %v", a.Device, a.Open)
		}
	}
	// Reopening the same set keeps the aggregate (no rebuild, no error).
	must(t, eng.OpenDevice(DeviceSetup{Type: "CoreAudio", Input: d0.Device, ExtraInputs: []string{d1.Device}, BufferSize: 128}))

	must(t, eng.BuildEdit(EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: testMasterDB,
		Tracks: []TrackDesc{{ID: 1}, {ID: 2}}}))
	// Track 2 takes the second device's last channel, so the offset matters.
	must(t, eng.SetTrackInput(1, InputDesc{Kind: InputAudio, Device: d0.Device, NumChannels: 1, Monitor: MonitorOff}))
	must(t, eng.SetTrackInput(2, InputDesc{Kind: InputAudio, Device: d1.Device, FirstChannel: len(d1.Channels) - 1, NumChannels: 1, Monitor: MonitorOff}))
	for i := int64(1); i <= 2; i++ {
		waitInput(t, i, "ready", 3*time.Second)
		must(t, eng.SetTrackArmed(i, true))
	}
	dir := t.TempDir()
	must(t, eng.SetRecordFolder(dir))
	must(t, eng.SetPosition(0))
	time.Sleep(200 * time.Millisecond)
	xr0 := xruns(t)
	startPass(t)
	time.Sleep(2 * time.Second)
	must(t, eng.Stop())
	xr := xruns(t) - xr0
	takes := collectTakes(t)
	if len(takes) != 2 {
		t.Fatalf("got %d takes, want 2: %+v", len(takes), takes)
	}
	for _, tk := range takes {
		t.Logf("take %+v", tk)
		if tk.Length < 1.7 || tk.Length > 2.5 {
			t.Errorf("track %d: length %.3f", tk.TrackID, tk.Length)
		}
	}
	if xr > 0 {
		t.Errorf("%d xruns while recording from two devices", xr)
	}

	// One device again: the aggregate goes.
	must(t, eng.OpenDevice(DeviceSetup{Type: "CoreAudio", Input: d0.Device, BufferSize: 128}))
	cur, err = eng.CurrentDevice()
	must(t, err)
	if cur.Input != d0.Device || len(cur.ExtraInputs) != 0 {
		t.Fatalf("single device: input %q extra %q", cur.Input, cur.ExtraInputs)
	}
	// Track 2's device is gone; its arm is kept for when the device returns.
	waitInput(t, 2, "unavailable", 3*time.Second)
	waitInput(t, 1, "ready", 3*time.Second)
}

// filePeak is a file's loudest sample, from its peaks.
func filePeak(t *testing.T, path string) float64 {
	t.Helper()
	data, _, err := eng.Peaks(path, 1024, 4096)
	must(t, err)
	p := 0.0
	for _, v := range data {
		p = math.Max(p, math.Abs(float64(v)))
	}
	return p
}

// TestAggregateChannelMap plays a tone into BlackHole (a loopback) while
// recording from an aggregate of another device plus BlackHole, so BlackHole's
// channels sit at an offset. The BlackHole track must hear the tone; a track on
// a BlackHole channel nothing plays into must not.
func TestAggregateChannelMap(t *testing.T) {
	before, err := eng.CurrentDevice()
	must(t, err)
	ins, err := eng.Inputs()
	must(t, err)
	var loop, other AudioInput
	for _, a := range ins.Audio {
		switch {
		case strings.HasPrefix(a.Device, "BlackHole") && len(a.Channels) >= 4 && loop.Device == "":
			loop = a
		case !strings.HasPrefix(a.Device, "BlackHole") && other.Device == "":
			other = a
		}
	}
	if loop.Device == "" || other.Device == "" || before.Type != "CoreAudio" {
		t.Skip("needs BlackHole (4+ channels) and another input device")
	}
	defer func() {
		must(t, eng.OpenDevice(DeviceSetup{Type: before.Type, Input: before.Input, Output: before.Output, BufferSize: 128}))
	}()
	must(t, eng.OpenDevice(DeviceSetup{Type: "CoreAudio", Input: other.Device, ExtraInputs: []string{loop.Device},
		Output: loop.Device, BufferSize: 128}))

	tone := writeTone(t, "tone.wav", 4, 440, 0.5)
	must(t, eng.BuildEdit(EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: 0,
		Tracks: []TrackDesc{{ID: 1}, {ID: 2}, {ID: 3}},
		Clips:  []ClipDesc{{ID: 10, TrackID: 3, Path: tone, LengthSec: 4}}}))
	// Master plays out of BlackHole 1+2, so input 1 carries the tone and input 4 is silent.
	must(t, eng.SetTrackInput(1, InputDesc{Kind: InputAudio, Device: loop.Device, FirstChannel: 0, NumChannels: 1, Monitor: MonitorOff}))
	must(t, eng.SetTrackInput(2, InputDesc{Kind: InputAudio, Device: loop.Device, FirstChannel: 3, NumChannels: 1, Monitor: MonitorOff}))
	for i := int64(1); i <= 2; i++ {
		waitInput(t, i, "ready", 3*time.Second)
		must(t, eng.SetTrackArmed(i, true))
	}
	must(t, eng.SetRecordFolder(t.TempDir()))
	must(t, eng.SetPosition(0))
	time.Sleep(200 * time.Millisecond)
	startPass(t)
	time.Sleep(2 * time.Second)
	must(t, eng.Stop())
	takes := collectTakes(t)
	if len(takes) != 2 {
		t.Fatalf("got %d takes, want 2", len(takes))
	}
	for _, tk := range takes {
		p := filePeak(t, tk.Path)
		t.Logf("track %d (%s ch %d): peak %.3f", tk.TrackID, loop.Device, map[int64]int{1: 1, 2: 4}[tk.TrackID], p)
		if tk.TrackID == 1 && p < 0.1 {
			t.Errorf("the tone did not reach track 1 (peak %.3f)", p)
		}
		if tk.TrackID == 2 && p > 0.01 {
			t.Errorf("track 2 hears something on a silent channel (peak %.3f)", p)
		}
	}
}

// TestNewestClipWins: where clips on a track overlap, only the newest (highest
// ID) is heard (que-smwjfjd), and the old one returns when the new one goes.
func TestNewestClipWins(t *testing.T) {
	loud := writeTone(t, "loud.wav", 3, 330, 0.5)
	quiet := writeTone(t, "quiet.wav", 1, 330, 0)
	must(t, eng.BuildEdit(EditDesc{
		TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: testMasterDB,
		Tracks: []TrackDesc{{ID: 1}},
		Clips: []ClipDesc{
			{ID: 10, TrackID: 1, Path: loud, LengthSec: 3},
			{ID: 11, TrackID: 1, Path: quiet, StartSec: 1, LengthSec: 1}, // newer, on top
		},
	}))
	var s []sample
	play := func() {
		time.Sleep(200 * time.Millisecond)
		must(t, eng.SetPosition(0))
		must(t, eng.Play())
		s = record(t, 2900*time.Millisecond)
		must(t, eng.Stop())
	}
	check := func(what string, from, to float64, wantLoud bool) {
		t.Helper()
		p, n := loudest(s, from, to)
		if n < 3 {
			t.Fatalf("%s: only %d samples in [%.1f, %.1f]", what, n, from, to)
		}
		if wantLoud && p < -60 || !wantLoud && p > -90 {
			t.Fatalf("%s: peak %.1f dB in [%.1f, %.1f], want loud=%v", what, p, from, to, wantLoud)
		}
	}
	play()
	check("old clip before the new one", 0.2, 0.8, true)
	check("new silent clip on top", 1.2, 1.8, false)
	check("old clip after the new one", 2.2, 2.8, true)

	// Gain on the old clip keeps the hole; moving the new one moves the hole.
	must(t, eng.SetClip(ClipDesc{ID: 10, TrackID: 1, LengthSec: 3, GainDB: -1}))
	must(t, eng.SetClip(ClipDesc{ID: 11, TrackID: 1, StartSec: 2, LengthSec: 1}))
	play()
	check("old clip where the new one was", 1.2, 1.8, true)
	check("new clip moved to 2 s", 2.2, 2.8, false)

	// A newer clip added under nothing; then removing the top one restores the old.
	must(t, eng.RemoveClip(11))
	play()
	check("old clip whole again", 0.2, 2.8, true)
	// Layer beats ID: the old clip raised above a newer one covers it.
	must(t, eng.AddClip(ClipDesc{ID: 13, TrackID: 1, Path: quiet, StartSec: 1, LengthSec: 1}))
	must(t, eng.SetClip(ClipDesc{ID: 10, TrackID: 1, LengthSec: 3, Layer: 50}))
	play()
	check("old clip raised over a newer silent one", 0.2, 2.8, true)
	must(t, eng.RemoveClip(13))
	must(t, eng.SetClip(ClipDesc{ID: 10, TrackID: 1, LengthSec: 3}))
	must(t, eng.AddClip(ClipDesc{ID: 12, TrackID: 1, Path: quiet, StartSec: 0.5, LengthSec: 1}))
	play()
	check("added clip on top", 0.7, 1.3, false)
	check("old clip after it", 1.7, 2.8, true)
}

// trackPeakDB is a track's loudest channel in m (-inf if absent).
func trackPeakDB(m Meters, id int64) float64 {
	best := math.Inf(-1)
	for _, tm := range m.Tracks {
		if tm.ID == id {
			for c := 0; c < tm.NumChannels; c++ {
				best = math.Max(best, float64(tm.PeakDB[c]))
			}
		}
	}
	return best
}

// envelope is a file's peak per 10 ms bin (mono or the louder channel).
func envelope(t *testing.T, path string) []float64 {
	t.Helper()
	info, err := eng.AudioFileInfo(path)
	must(t, err)
	spb := int(info.SampleRate / 100)
	data, nch, err := eng.Peaks(path, spb, 10000)
	must(t, err)
	var env []float64
	for b := 0; b*nch*2 < len(data); b++ {
		v := 0.0
		for c := 0; c < nch; c++ {
			i := (b*nch + c) * 2
			v = math.Max(v, math.Max(math.Abs(float64(data[i])), math.Abs(float64(data[i+1]))))
		}
		env = append(env, v)
	}
	return env
}

func TestEffectTypes(t *testing.T) {
	types, err := eng.EffectTypes()
	must(t, err)
	want := []string{"reverb", "delay", "compressor", "eq", "chorus"}
	var got []string
	for _, ty := range types {
		got = append(got, ty.Type)
		if len(ty.Params) == 0 || ty.Name == "" {
			t.Errorf("%s: %+v", ty.Type, ty)
		}
		for _, p := range ty.Params {
			if !(p.Min < p.Max && p.Min <= p.Default && p.Default <= p.Max) || p.Name == "" {
				t.Errorf("%s.%s: %+v", ty.Type, p.ID, p)
			}
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("types %v, want %v", got, want)
	}

	// Every type, with every parameter at both ends, applies (the catalogue's
	// Tracktion names are right); bad chains are refused.
	must(t, eng.BuildEdit(EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: testMasterDB,
		Tracks: []TrackDesc{{ID: 1}}}))
	var chain []EffectDesc
	for i, ty := range types {
		chain = append(chain, EffectDesc{ID: int64(100 + i), Type: ty.Type, Params: map[string]float64{}})
	}
	must(t, eng.SetTrack(TrackDesc{ID: 1, Effects: chain}))
	for _, end := range []func(EffectParam) float64{func(p EffectParam) float64 { return p.Min }, func(p EffectParam) float64 { return p.Max }} {
		for i, ty := range types {
			for _, p := range ty.Params {
				chain[i].Params[p.ID] = end(p)
			}
		}
		must(t, eng.SetTrack(TrackDesc{ID: 1, Effects: chain}))
	}
	slices.Reverse(chain)
	chain[0].Bypass = true
	must(t, eng.SetTrack(TrackDesc{ID: 1, Effects: chain}))
	must(t, eng.SetTrack(TrackDesc{ID: 1, Effects: chain[1:3]}))
	for _, bad := range [][]EffectDesc{
		{{ID: 1, Type: "fuzz"}},
		{{ID: 0, Type: "reverb"}},
		{{ID: 5, Type: "reverb"}, {ID: 5, Type: "delay"}},
	} {
		if err := eng.SetTrack(TrackDesc{ID: 1, Effects: bad}); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	must(t, eng.SetTrack(TrackDesc{ID: 1}))
}

// TestEffectsDryTakeWetMonitor: a burst plays into BlackHole (a loopback) and a
// track records it through a long reverb. The take on disk is dry (no tail,
// que-g5g9y5t); with monitoring on, the track's own output carries the tail.
func TestEffectsDryTakeWetMonitor(t *testing.T) {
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
		must(t, eng.OpenDevice(DeviceSetup{Type: before.Type, Input: before.Input, Output: before.Output, BufferSize: 128}))
	}()
	must(t, eng.OpenDevice(DeviceSetup{Type: "CoreAudio", Input: loop, Output: loop, BufferSize: 128}))

	tone := writeTone(t, "burst.wav", 1, 440, 0.5)
	const burstAt, burstLen = 0.5, 0.1
	reverb := []EffectDesc{{ID: 50, Type: "reverb", Params: map[string]float64{"room": 100, "damping": 0, "wet": 100, "dry": 0}}}
	// Master at -30 dB keeps the monitored loop (track 2 → BlackHole → track 2) far below unity gain.
	must(t, eng.BuildEdit(EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: testMasterDB,
		Tracks: []TrackDesc{{ID: 1}, {ID: 2, Effects: reverb}},
		Clips:  []ClipDesc{{ID: 10, TrackID: 1, Path: tone, StartSec: burstAt, LengthSec: burstLen}}}))

	pass := func(monitor MonitorMode) (take Take, tailDB float64) {
		must(t, eng.SetTrackInput(2, InputDesc{Kind: InputAudio, Device: loop, NumChannels: 1, Monitor: monitor}))
		waitInput(t, 2, "ready", 3*time.Second)
		must(t, eng.SetTrackArmed(2, true))
		must(t, eng.SetRecordFolder(t.TempDir()))
		must(t, eng.SetPosition(0))
		time.Sleep(300 * time.Millisecond)
		xr0 := xruns(t)
		startPass(t)
		// The track's meter over the tail: from 150 ms after the burst ends.
		time.Sleep(time.Duration((burstAt + burstLen + 0.15) * float64(time.Second)))
		readMeters(t)
		time.Sleep(600 * time.Millisecond)
		tailDB = trackPeakDB(readMeters(t), 2)
		time.Sleep(200 * time.Millisecond)
		must(t, eng.Stop())
		if xr := xruns(t) - xr0; xr > 0 {
			t.Errorf("monitor %v: %d xruns", monitor, xr)
		}
		takes := collectTakes(t)
		if len(takes) != 1 {
			t.Fatalf("monitor %v: %d takes", monitor, len(takes))
		}
		must(t, eng.SetTrackArmed(2, false))
		return takes[0], tailDB
	}

	for _, monitor := range []MonitorMode{MonitorOff, MonitorOn} {
		take, tailDB := pass(monitor)
		env := envelope(t, take.Path)
		// The burst in the take, then the loudest point 150 ms+ after it.
		peakAt, peak := 0, 0.0
		for i, v := range env {
			if v > peak {
				peakAt, peak = i, v
			}
		}
		burstEnd := peakAt
		for burstEnd < len(env) && env[burstEnd] > peak/10 {
			burstEnd++
		}
		tail := 0.0
		for i := burstEnd + 15; i < min(len(env), burstEnd+75); i++ {
			tail = math.Max(tail, env[i])
		}
		t.Logf("monitor %v: take burst peak %.3f at %d0 ms, take tail %.5f; track output over the tail %.1f dB",
			monitor, peak, peakAt, tail, tailDB)
		if peak < 0.005 {
			t.Fatalf("monitor %v: the burst did not reach the take (peak %.4f)", monitor, peak)
		}
		// Monitored, the wet track's output loops back through the master into
		// BlackHole: the take holds that copy of the tail, and nothing more.
		limit := peak * 1e-3
		if monitor == MonitorOn {
			limit += 1.5 * math.Pow(10, (tailDB+testMasterDB)/20)
		}
		if tail > limit {
			t.Errorf("monitor %v: the take has a tail (%.5f > %.5f): not dry", monitor, tail, limit)
		}
		switch monitor {
		case MonitorOff:
			if tailDB > -100 {
				t.Errorf("unmonitored track outputs %.1f dB", tailDB)
			}
		case MonitorOn:
			if burstDB := 20 * math.Log10(peak); tailDB < burstDB-40 {
				t.Errorf("monitored reverb tail %.1f dB, burst %.1f dB: the input does not reach the effects", tailDB, burstDB)
			}
		}
	}
}

// scanInChild scans a plugin the way the host does: in a process of its own.
func scanInChild(t *testing.T, format, id string) ScannedPlugin {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "DAW_SCAN_PLUGIN="+format+"|"+id)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("scan %s: %v: %s", id, err, stderr.String())
	}
	var sp ScannedPlugin
	must(t, json.Unmarshal(out, &sp))
	return sp
}

// Acceptance (iss-hm0wkg6): an AU effect is listed, scanned out of process,
// loaded into a track's chain, heard, bypassed, and its state read back.
func TestAUEffect(t *testing.T) {
	const lowpass = "AudioUnit:Effects/aufx,lpas,appl" // Apple's AULowpass, on every Mac
	ids, err := eng.ListPlugins()
	must(t, err)
	if !slices.Contains(ids, lowpass) || len(ids) < 10 {
		t.Fatalf("plugins %v: want AULowpass among them", ids)
	}
	sp := scanInChild(t, "AudioUnit", lowpass)
	var cutoff string
	for _, p := range sp.Params {
		if strings.Contains(strings.ToLower(p.Name), "cutoff") {
			cutoff = p.ID
		}
	}
	if sp.Name != "AULowpass" || sp.Desc == "" || cutoff == "" {
		t.Fatalf("scanned %+v", sp)
	}
	t.Logf("scanned %s by %s: %d params, cutoff id %q", sp.Name, sp.Manufacturer, len(sp.Params), cutoff)

	typ := PluginPrefix + sp.Identifier
	must(t, eng.SetPlugins([]string{sp.Desc}))

	tone := writeTone(t, "hiss.wav", 4, 5000, 0.25)
	must(t, eng.BuildEdit(EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: testMasterDB,
		Tracks: []TrackDesc{{ID: 1}}, Clips: []ClipDesc{{ID: 10, TrackID: 1, Path: tone, LengthSec: 4}}}))
	must(t, eng.SetLoopRange(0, 4))
	must(t, eng.SetLooping(true))
	must(t, eng.Play())
	defer eng.Stop()
	dry := level(t, 500*time.Millisecond, 300*time.Millisecond)

	fx := EffectDesc{ID: 7, Type: typ, Params: map[string]float64{cutoff: 0}}
	x0 := xruns(t)
	must(t, eng.SetTrack(TrackDesc{ID: 1, Effects: []EffectDesc{fx}}))
	filtered := level(t, 500*time.Millisecond, 300*time.Millisecond)
	fx.Bypass = true
	must(t, eng.SetTrack(TrackDesc{ID: 1, Effects: []EffectDesc{fx}}))
	bypassed := level(t, 300*time.Millisecond, 300*time.Millisecond)
	t.Logf("5 kHz tone: dry %.1f dB, through AULowpass at its lowest cutoff %.1f dB, bypassed %.1f dB", dry, filtered, bypassed)
	if filtered > dry-30 || math.Abs(float64(bypassed-dry)) > 1.5 {
		t.Fatal("the lowpass should cut the tone by 30 dB or more, and bypass restore it")
	}
	// Reshaping the chain re-prepares the plugin, and AULowpass resets its
	// parameters then: the engine must put the cutoff back.
	fx.Bypass = false
	must(t, eng.SetTrack(TrackDesc{ID: 1, Effects: []EffectDesc{fx, {ID: 20, Type: "eq"}}}))
	if reshaped := level(t, 600*time.Millisecond, 300*time.Millisecond); reshaped > dry-30 {
		t.Fatalf("after adding an EQ: %.1f dB, want the cutoff kept (dry %.1f)", reshaped, dry)
	}
	// A freshly built edit (a reopened project) plays with the cutoff too.
	must(t, eng.Stop())
	must(t, eng.BuildEdit(EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: testMasterDB,
		Tracks: []TrackDesc{{ID: 1, Effects: []EffectDesc{fx}}}, Clips: []ClipDesc{{ID: 10, TrackID: 1, Path: tone, LengthSec: 4}}}))
	must(t, eng.SetLoopRange(0, 4))
	must(t, eng.SetLooping(true))
	must(t, eng.Play())
	if rebuilt := level(t, 600*time.Millisecond, 300*time.Millisecond); rebuilt > dry-30 {
		t.Fatalf("a rebuilt edit: %.1f dB, want the cutoff kept (dry %.1f)", rebuilt, dry)
	}
	fx.Bypass = true

	states, err := eng.EffectStates()
	must(t, err)
	if states[7] == "" {
		t.Fatalf("no state for the plugin: %v", states)
	}
	// Reloading from that state (a reopened project) keeps the setting.
	must(t, eng.SetTrack(TrackDesc{ID: 1}))
	fx = EffectDesc{ID: 8, Type: typ, State: states[7]}
	must(t, eng.SetTrack(TrackDesc{ID: 1, Effects: []EffectDesc{fx}}))
	if again := level(t, 500*time.Millisecond, 300*time.Millisecond); again > dry-30 {
		t.Fatalf("restored from state: %.1f dB, want the cutoff kept (dry %.1f)", again, dry)
	}
	if x := xruns(t); x != x0 {
		t.Logf("xruns while loading plugins: %d (graph rebuilds)", x-x0)
	}
	// An unscanned plugin is refused, not silently dropped.
	if err := eng.SetTrack(TrackDesc{ID: 1, Effects: []EffectDesc{{ID: 9, Type: PluginPrefix + "AudioUnit-Nope"}}}); err == nil {
		t.Fatal("an unknown plugin was accepted")
	}
}

// Acceptance (iss-62bmy23): a plugin's own window opens, reports its values,
// and closes itself when its effect or its track goes, or the edit is rebuilt,
// without crashing. The scan carries the plugin's own value texts.
func TestAUEffectWindow(t *testing.T) {
	const lowpass = "AudioUnit:Effects/aufx,lpas,appl"
	sp := scanInChild(t, "AudioUnit", lowpass)
	cut := sp.Params[0]
	if len(cut.Texts) != 101 || cut.Texts[0] == cut.Texts[100] {
		t.Fatalf("cutoff texts %q", cut.Texts)
	}
	t.Logf("%s from %q to %q", cut.Name, cut.Texts[0], cut.Texts[100])
	must(t, eng.SetPlugins([]string{sp.Desc}))
	typ := PluginPrefix + sp.Identifier
	build := func() {
		must(t, eng.BuildEdit(EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: testMasterDB,
			Tracks: []TrackDesc{{ID: 1, Effects: []EffectDesc{{ID: 7, Type: typ, Params: map[string]float64{cut.ID: 0.25}}, {ID: 8, Type: "reverb"}}}}}))
	}
	open := func(want bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			v, err := eng.EffectWindowValues()
			must(t, err)
			_, got := v[7]
			if got == want {
				if got && math.Abs(v[7][cut.ID]-0.25) > 0.01 {
					t.Fatalf("window values %v, want cutoff 0.25", v[7])
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("window open = %v, want %v", got, want)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	build()
	if err := eng.OpenEffectWindow(8); err == nil {
		t.Fatal("a built-in effect has no plugin window")
	}
	if err := eng.OpenEffectWindow(99); err == nil {
		t.Fatal("opened a window for no effect")
	}
	must(t, eng.OpenEffectWindow(7))
	open(true)
	must(t, eng.SetTrack(TrackDesc{ID: 1})) // effect removed
	open(false)

	must(t, eng.SetTrack(TrackDesc{ID: 1, Effects: []EffectDesc{{ID: 7, Type: typ, Params: map[string]float64{cut.ID: 0.25}}}}))
	must(t, eng.OpenEffectWindow(7))
	open(true)
	must(t, eng.RemoveTrack(1)) // its track removed
	open(false)

	build()
	must(t, eng.OpenEffectWindow(7))
	open(true)
	build() // the edit rebuilt (a project opened) with the window up
	open(false)
}

// inputPeaks reads the input meters for a while and keeps each track's loudest.
func inputPeaks(t *testing.T, window time.Duration) map[int64]float32 {
	t.Helper()
	var m Meters
	out := map[int64]float32{}
	for end := time.Now().Add(window); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if err := eng.ReadMeters(&m); err != nil && err != ErrNoEdit && err != ErrBusy {
			t.Fatal(err)
		}
		for _, im := range m.Inputs {
			p := float32(-100)
			for ch := 0; ch < im.NumChannels; ch++ {
				p = max(p, im.PeakDB[ch])
			}
			if old, ok := out[im.ID]; !ok || p > old {
				out[im.ID] = p
			}
		}
	}
	return out
}

func inputGain(t *testing.T, id int64) *float64 {
	t.Helper()
	st, err := eng.InputStatus()
	must(t, err)
	for _, s := range st {
		if s.TrackID == id {
			return s.Gain
		}
	}
	return nil
}

// Acceptance (iss-3n5n0cg, dec-n5ev2dd): each audio-input track meters its own
// device channels, unarmed and unmonitored, through the aggregate's channel
// offsets; the device's own gain is reported and settable.
func TestInputMetersAndGain(t *testing.T) {
	before, err := eng.CurrentDevice()
	must(t, err)
	ins, err := eng.Inputs()
	must(t, err)
	var loop, other AudioInput
	for _, a := range ins.Audio {
		switch {
		case strings.HasPrefix(a.Device, "BlackHole") && len(a.Channels) >= 4 && loop.Device == "":
			loop = a
		case !strings.HasPrefix(a.Device, "BlackHole") && other.Device == "":
			other = a
		}
	}
	if loop.Device == "" || other.Device == "" || before.Type != "CoreAudio" {
		t.Skip("needs BlackHole (4+ channels) and another input device")
	}
	defer func() {
		must(t, eng.OpenDevice(DeviceSetup{Type: before.Type, Input: before.Input, Output: before.Output, BufferSize: 128}))
	}()
	must(t, eng.OpenDevice(DeviceSetup{Type: "CoreAudio", Input: other.Device, ExtraInputs: []string{loop.Device},
		Output: loop.Device, BufferSize: 128}))

	tone := writeTone(t, "tone.wav", 4, 440, 0.5)
	must(t, eng.BuildEdit(EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: 0,
		Tracks: []TrackDesc{{ID: 1}, {ID: 2}, {ID: 3}},
		Clips:  []ClipDesc{{ID: 10, TrackID: 3, Path: tone, LengthSec: 4}}}))
	must(t, eng.SetTrackInput(1, InputDesc{Kind: InputAudio, Device: loop.Device, FirstChannel: 0, NumChannels: 1, Monitor: MonitorOff}))
	must(t, eng.SetTrackInput(2, InputDesc{Kind: InputAudio, Device: loop.Device, FirstChannel: 3, NumChannels: 1, Monitor: MonitorOff}))
	waitInput(t, 1, "ready", 3*time.Second)
	waitInput(t, 2, "ready", 3*time.Second)
	must(t, eng.SetLoopRange(0, 4))
	must(t, eng.SetLooping(true))
	must(t, eng.Play())
	defer eng.Stop()

	time.Sleep(300 * time.Millisecond)
	full := inputPeaks(t, 500*time.Millisecond)
	t.Logf("input meters: track 1 (%s in 1) %.1f dB, track 2 (in 4) %.1f dB", loop.Device, full[1], full[2])
	if full[1] < -12 || full[2] > -60 {
		t.Fatal("track 1 should see the tone (about -6 dB) and track 2 silence")
	}

	g := inputGain(t, 1)
	if g == nil {
		t.Skipf("%s reports no input gain", loop.Device)
	}
	orig := *g
	defer eng.SetTrackInputGain(1, orig) // leave the user's device as it was
	must(t, eng.SetTrackInputGain(1, 0.5))
	if g := inputGain(t, 1); g == nil || math.Abs(*g-0.5) > 0.01 {
		t.Fatalf("gain after setting 0.5: %v", g)
	}
	// BlackHole takes the setting but does not apply it to its (virtual) signal,
	// so whether the level follows needs a real device: checked by hand.
	t.Logf("device gain %.2f -> 0.50 set and read back", orig)
	if err := eng.SetTrackInputGain(3, 0.5); err == nil {
		t.Fatal("a track with no input took a gain")
	}
}

// readWavCh0 returns the first channel of a PCM (16/24/32-bit int or 32-bit float)
// WAV as floats, with its sample rate.
func readWavCh0(t *testing.T, path string) ([]float64, float64) {
	t.Helper()
	b, err := os.ReadFile(path)
	must(t, err)
	le := binary.LittleEndian
	var format, nch, bits int
	var sr float64
	for at := 12; at+8 <= len(b); {
		id, size := string(b[at:at+4]), int(le.Uint32(b[at+4:]))
		body := b[at+8 : min(len(b), at+8+size)]
		switch id {
		case "fmt ":
			format, nch, sr, bits = int(le.Uint16(body)), int(le.Uint16(body[2:])), float64(le.Uint32(body[4:])), int(le.Uint16(body[14:]))
			if format == 0xFFFE {
				format = int(le.Uint16(body[24:]))
			}
		case "data":
			bps := bits / 8
			var out []float64
			for i := 0; i+nch*bps <= len(body); i += nch * bps {
				s := body[i:]
				switch {
				case format == 3 && bits == 32:
					out = append(out, float64(math.Float32frombits(le.Uint32(s))))
				case bits == 16:
					out = append(out, float64(int16(le.Uint16(s)))/32768)
				case bits == 24:
					out = append(out, float64(int32(uint32(s[0])<<8|uint32(s[1])<<16|uint32(s[2])<<24))/(1<<31))
				case bits == 32:
					out = append(out, float64(int32(le.Uint32(s)))/(1<<31))
				default:
					t.Fatalf("%s: format %d, %d bits", path, format, bits)
				}
			}
			return out, sr
		}
		at += 8 + size + size%2
	}
	t.Fatalf("%s: no data", path)
	return nil, 0
}

// Acceptance (iss-brwckm1, comping): a comped section of one take inside another
// is heard where it was chosen, and both cuts crossfade instead of jumping. The
// master is looped through BlackHole and recorded. The cuts fall where a hard
// switch between the two tones would jump by about 0.76.
func TestCompCrossfade(t *testing.T) {
	before, err := eng.CurrentDevice()
	must(t, err)
	ins, err := eng.Inputs()
	must(t, err)
	var loop AudioInput
	for _, a := range ins.Audio {
		if strings.HasPrefix(a.Device, "BlackHole") && loop.Device == "" {
			loop = a
		}
	}
	if loop.Device == "" || before.Type != "CoreAudio" {
		t.Skip("needs BlackHole")
	}
	defer func() {
		must(t, eng.OpenDevice(DeviceSetup{Type: before.Type, Input: before.Input, Output: before.Output, BufferSize: 128}))
	}()
	must(t, eng.OpenDevice(DeviceSetup{Type: "CoreAudio", Input: loop.Device, Output: loop.Device, BufferSize: 128}))

	a := writeTone(t, "a.wav", 4, 440, 0.4)
	b := writeTone(t, "b.wav", 4, 660, 0.4)
	must(t, eng.BuildEdit(EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: 0,
		Tracks: []TrackDesc{{ID: 1}, {ID: 2}},
		Clips: []ClipDesc{
			{ID: 10, TrackID: 1, Path: a, LengthSec: 4},
			{ID: 11, TrackID: 1, Path: b, LengthSec: 4},                                              // take 2 on top
			{ID: 12, TrackID: 1, Path: a, StartSec: 1.53, OffsetSec: 1.53, LengthSec: 1, Layer: 100}, // take 1 comped in
		}}))
	must(t, eng.SetTrackInput(2, InputDesc{Kind: InputAudio, Device: loop.Device, FirstChannel: 0, NumChannels: 1, Monitor: MonitorOff}))
	waitInput(t, 2, "ready", 3*time.Second)
	must(t, eng.SetTrackArmed(2, true))
	must(t, eng.SetRecordFolder(t.TempDir()))
	must(t, eng.SetPosition(0))
	time.Sleep(300 * time.Millisecond)
	startPass(t)
	time.Sleep(3500 * time.Millisecond)
	must(t, eng.Stop())
	takes := collectTakes(t)
	if len(takes) != 1 {
		t.Fatalf("got %d takes", len(takes))
	}
	x, sr := readWavCh0(t, takes[0].Path)
	at := func(sec float64) int { return max(0, min(len(x), int((sec-takes[0].Start)*sr))) }

	// Which tone is heard: zero crossings per second over a window.
	hz := func(from, to float64) float64 {
		n := 0
		for i := at(from) + 1; i < at(to); i++ {
			if (x[i-1] < 0) != (x[i] < 0) {
				n++
			}
		}
		return float64(n) / 2 / (to - from)
	}
	for _, w := range []struct {
		from, to, want float64
	}{{0.6, 1.4, 660}, {1.7, 2.4, 440}, {2.7, 3.3, 660}} {
		got := hz(w.from, w.to)
		t.Logf("%.1f-%.1f s: %.0f Hz", w.from, w.to, got)
		if math.Abs(got-w.want) > 20 {
			t.Fatalf("%.1f-%.1f s: heard %.0f Hz, want %.0f", w.from, w.to, got, w.want)
		}
	}
	// No jump bigger than a steady 660 Hz tone makes (0.4*2π*660/sr, about 0.04),
	// around either cut.
	limit := 0.4 * 2 * math.Pi * 660 / sr * 1.6
	for _, cut := range []float64{1.53, 2.53} {
		worst := 0.0
		for i := at(cut-0.1) + 1; i < at(cut+0.1); i++ {
			worst = max(worst, math.Abs(x[i]-x[i-1]))
		}
		t.Logf("cut at %.2f s: largest step %.4f (limit %.4f)", cut, worst, limit)
		if worst > limit {
			t.Errorf("the cut at %.2f s clicks: step %.3f", cut, worst)
		}
	}
}

// Acceptance (iss-0d1wgr6): with the click on, a recording starts after a
// 1-bar count-in (the playhead starts before 0) and the click is heard on every
// beat. It plays on the main output only, so here it comes back through
// BlackHole; a take of a real input would not contain it. With the click off,
// nothing is heard.
func TestMetronomeClick(t *testing.T) {
	before, err := eng.CurrentDevice()
	must(t, err)
	ins, err := eng.Inputs()
	must(t, err)
	var loop AudioInput
	for _, a := range ins.Audio {
		if strings.HasPrefix(a.Device, "BlackHole") && loop.Device == "" {
			loop = a
		}
	}
	if loop.Device == "" || before.Type != "CoreAudio" {
		t.Skip("needs BlackHole")
	}
	defer func() {
		must(t, eng.SetMetronome(false, 0.6, false, 0))
		must(t, eng.OpenDevice(DeviceSetup{Type: before.Type, Input: before.Input, Output: before.Output, BufferSize: 128}))
	}()
	must(t, eng.OpenDevice(DeviceSetup{Type: "CoreAudio", Input: loop.Device, Output: loop.Device, BufferSize: 128}))
	must(t, eng.BuildEdit(EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, Tracks: []TrackDesc{{ID: 1}}}))
	must(t, eng.SetTrackInput(1, InputDesc{Kind: InputAudio, Device: loop.Device, FirstChannel: 0, NumChannels: 1, Monitor: MonitorOff}))
	waitInput(t, 1, "ready", 3*time.Second)
	must(t, eng.SetTrackArmed(1, true))
	must(t, eng.SetRecordFolder(t.TempDir()))

	pass := func(on bool, countIn int, secs float64) (Take, float64) {
		t.Helper()
		must(t, eng.SetMetronome(on, 1, false, countIn))
		must(t, eng.SetPosition(0))
		time.Sleep(300 * time.Millisecond)
		startPass(t)
		time.Sleep(50 * time.Millisecond)
		var m Meters
		if err := eng.ReadMeters(&m); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Duration((secs + float64(countIn)*2) * float64(time.Second)))
		must(t, eng.Stop())
		takes := collectTakes(t)
		if len(takes) != 1 {
			t.Fatalf("got %d takes", len(takes))
		}
		return takes[0], m.PositionSec
	}

	tk, pos := pass(true, 1, 2.3)
	t.Logf("50 ms after record: playhead %.2f s", pos)
	if pos > -1.5 {
		t.Fatalf("no count-in: the playhead was at %.2f s just after record", pos)
	}
	x, sr := readWavCh0(t, tk.Path)
	// Click onsets: where the level jumps after 100 ms of quiet.
	var onsets []float64
	last := -1.0
	for i, v := range x {
		at := tk.Start + float64(i)/sr
		if math.Abs(v) > 0.05 && at-last > 0.2 {
			onsets = append(onsets, at)
		}
		if math.Abs(v) > 0.05 {
			last = at
		}
	}
	t.Logf("click onsets (s): %.3f", onsets)
	if len(onsets) < 4 {
		t.Fatalf("heard %d clicks in %.1f s, want one per beat", len(onsets), tk.Length)
	}
	for i := 1; i < len(onsets); i++ {
		if d := onsets[i] - onsets[i-1]; math.Abs(d-0.5) > 0.02 {
			t.Fatalf("clicks %.3f s apart, want 0.5 (120 BPM)", d)
		}
	}

	tk, pos = pass(false, 0, 1.5)
	if pos < -0.1 {
		t.Fatalf("count-in 0 still counted in (playhead %.2f)", pos)
	}
	if p := filePeak(t, tk.Path); p > 0.01 {
		t.Fatalf("click off but the output peaked at %.3f", p)
	}
}

// TestWindowKnobNotSnappedBack: while a knob is being turned in a plugin's own
// window, the edit the session records from an earlier reading (or any other
// change to the track) must not snap it back to that reading: the window and
// the host used to take turns setting it ("arguing"). A change the host makes
// itself (a knob in the browser) still reaches the plugin.
func TestWindowKnobNotSnappedBack(t *testing.T) {
	const lowpass = "AudioUnit:Effects/aufx,lpas,appl"
	sp := scanInChild(t, "AudioUnit", lowpass)
	cut := sp.Params[0]
	must(t, eng.SetPlugins([]string{sp.Desc}))
	typ := PluginPrefix + sp.Identifier
	track := func(v float64, mute bool) TrackDesc {
		return TrackDesc{ID: 1, Mute: mute, Effects: []EffectDesc{{ID: 7, Type: typ, Params: map[string]float64{cut.ID: v}}}}
	}
	must(t, eng.BuildEdit(EditDesc{TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: testMasterDB,
		Tracks: []TrackDesc{track(0.25, false)}}))
	time.Sleep(1200 * time.Millisecond) // past the re-send after a build
	must(t, eng.OpenEffectWindow(7))
	value := func() float64 {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			v, err := eng.EffectWindowValues()
			must(t, err)
			if x, ok := v[7][cut.ID]; ok {
				return x
			}
			if time.Now().After(deadline) {
				t.Fatal("no window")
			}
		}
	}
	defer func() { must(t, eng.SetTrack(TrackDesc{ID: 1})) }() // closes the window

	must(t, eng.TestWindowTurn(7, cut.ID, 0.6))
	if v := value(); math.Abs(v-0.6) > 0.01 { // the session's poll reads 0.6...
		t.Fatalf("window reads %.3f after turning to 0.6", v)
	}
	must(t, eng.TestWindowTurn(7, cut.ID, 0.65)) // ...the user keeps turning...
	must(t, eng.SetTrack(track(0.6, false)))     // ...and the edit for 0.6 arrives
	if v := value(); math.Abs(v-0.65) > 0.01 {
		t.Fatalf("the knob snapped back to %.3f; want 0.65", v)
	}
	must(t, eng.TestWindowTurn(7, cut.ID, 0.7))
	must(t, eng.SetTrack(track(0.65, true))) // another change on the track (mute)
	if v := value(); math.Abs(v-0.7) > 0.01 {
		t.Fatalf("muting snapped the knob back to %.3f; want 0.7", v)
	}
	// Play re-sends every value for a second (some AUs reset on prepare); a knob
	// turned in the window meanwhile is kept, not reverted.
	must(t, eng.Play())
	must(t, eng.TestWindowTurn(7, cut.ID, 0.8))
	time.Sleep(400 * time.Millisecond)
	if v := value(); math.Abs(v-0.8) > 0.01 {
		t.Fatalf("after Play the knob went back to %.3f; want 0.8", v)
	}
	must(t, eng.Stop())
	must(t, eng.SetTrack(track(0.3, true))) // the browser's knob
	if v := value(); math.Abs(v-0.3) > 0.01 {
		t.Fatalf("a host change did not reach the plugin: %.3f, want 0.3", v)
	}
}

// TestPeaksFrom (iss-qy8c43m): a stretch read from a frame on matches the same
// bins of a read from the start, and stops at the end of the file.
func TestPeaksFrom(t *testing.T) {
	path := writeTone(t, "peaks.wav", 1, 220, 0.5) // 48000 frames
	all, nch, err := eng.Peaks(path, 16, 4000)
	must(t, err)
	part, nch2, err := eng.PeaksFrom(path, 16*1000, 16, 500)
	must(t, err)
	if nch2 != nch || len(part) != 500*nch*2 {
		t.Fatalf("%d channels, %d values", nch2, len(part))
	}
	for i := range part {
		if part[i] != all[1000*nch*2+i] {
			t.Fatalf("value %d: %v from the stretch, %v from the start", i, part[i], all[1000*nch*2+i])
		}
	}
	tail, _, err := eng.PeaksFrom(path, 48000-16*10, 16, 500)
	must(t, err)
	if len(tail) != 10*nch*2 {
		t.Fatalf("the last 10 bins came back as %d values", len(tail))
	}
	if _, _, err := eng.PeaksFrom(path, -1, 16, 10); err == nil {
		t.Fatal("took a negative start")
	}
}
