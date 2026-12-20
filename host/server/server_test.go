package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"daw/audiodev"
	"daw/engine"
	"daw/internal/fakeengine"
	"daw/meters"
	"daw/peaks"
	"daw/project"
	"daw/session"
)

type harness struct {
	t    *testing.T
	fake *fakeengine.Engine
	sess *session.Session
	srv  *Server
	ts   *httptest.Server
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	fake := fakeengine.New()
	sess, err := session.New(fake)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sess.Snapshot().Info.Path) })
	poller := meters.NewPoller(fake, 10*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go poller.Run(ctx)
	srv := New(fake, sess, poller, peaks.NewService(fake))
	srv.SetDevice("Fake: Device")
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &harness{t, fake, sess, srv, ts}
}

// wsClient is a headless client doing what web/src/session.ts does: keep a model
// from snapshot + patches, ask for sync on a version gap.
type wsClient struct {
	t    *testing.T
	conn *websocket.Conn

	mu      sync.Mutex
	status  map[string]any
	version uint64
	info    session.Info
	p       *project.Project
	results map[string]map[string]any
	frames  int
	lastTrk []float64 // track ids in the last meter frame
	resyncs int
}

func (h *harness) dial() *wsClient {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(h.ts.URL, "http")+"/ws", nil)
	if err != nil {
		h.t.Fatal(err)
	}
	conn.SetReadLimit(1 << 24)
	c := &wsClient{t: h.t, conn: conn, results: map[string]map[string]any{}}
	go c.readLoop()
	h.t.Cleanup(func() { conn.CloseNow() })
	return c
}

func (c *wsClient) readLoop() {
	for {
		typ, b, err := c.conn.Read(context.Background())
		if err != nil {
			return
		}
		c.mu.Lock()
		if typ == websocket.MessageBinary {
			c.frames++
			c.lastTrk = decodeTrackIDs(b)
			c.mu.Unlock()
			continue
		}
		var head struct {
			Type  string `json:"type"`
			ReqID string `json:"reqId"`
		}
		_ = json.Unmarshal(b, &head)
		switch head.Type {
		case "status":
			_ = json.Unmarshal(b, &c.status)
		case "project":
			var s session.Snapshot
			_ = json.Unmarshal(b, &s)
			c.version, c.info, c.p = s.Version, s.Info, s.Project
		case "patch":
			var p session.Patch
			_ = json.Unmarshal(b, &p)
			if c.p == nil || p.Prev != c.version {
				c.resyncs++
				go c.send(map[string]any{"type": "sync"})
			} else {
				applyPatch(c.p, &p)
				if p.Info != nil {
					c.info = *p.Info
				}
				c.version = p.Version
			}
		case "result":
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			c.results[head.ReqID] = m
		}
		c.mu.Unlock()
	}
}

func decodeTrackIDs(b []byte) []float64 {
	n := int(b[2])
	at := 32 + 4*n
	nt := int(binary.LittleEndian.Uint16(b[at:]))
	ids := make([]float64, nt)
	for i := range ids {
		ids[i] = math.Float64frombits(binary.LittleEndian.Uint64(b[at+4+20*i:]))
	}
	return ids
}

// applyPatch: the same algorithm as web/src/protocol.ts applyPatch.
func applyPatch(p *project.Project, m *session.Patch) {
	if m.Set != nil {
		p.Name, p.TempoBPM, p.TimeSig, p.Master, p.NextID, p.Audio = m.Set.Name, m.Set.TempoBPM, m.Set.TimeSig, m.Set.Master, m.Set.NextID, m.Set.Audio
	}
	for _, id := range m.Removed {
		p.Tracks = slices.DeleteFunc(p.Tracks, func(t project.Track) bool { return t.ID == id })
	}
	for _, t := range m.Tracks {
		if _, i := p.Track(t.ID); i >= 0 {
			p.Tracks[i] = t
		} else {
			p.Tracks = append(p.Tracks, t)
		}
	}
	if m.Order != nil {
		byID := map[int64]project.Track{}
		for _, t := range p.Tracks {
			byID[t.ID] = t
		}
		p.Tracks = p.Tracks[:0]
		for _, id := range m.Order {
			p.Tracks = append(p.Tracks, byID[id])
		}
	}
}

func (c *wsClient) send(v any) {
	b, _ := json.Marshal(v)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.conn.Write(ctx, websocket.MessageText, b); err != nil {
		c.t.Errorf("send: %v", err)
	}
}

var reqN int

// do sends a command with a reqId and waits for its result.
func (c *wsClient) do(cmd map[string]any) map[string]any {
	c.t.Helper()
	reqN++
	id := fmt.Sprint("r", reqN)
	cmd["reqId"] = id
	c.send(cmd)
	var res map[string]any
	c.waitFor(func() bool { res = c.results[id]; return res != nil }, "result of "+fmt.Sprint(cmd))
	return res
}

func (c *wsClient) waitFor(cond func() bool, what string) {
	c.t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		c.mu.Lock()
		ok := cond()
		c.mu.Unlock()
		if ok {
			return
		}
	}
	c.t.Fatalf("timed out waiting for %s", what)
}

func (h *harness) get(path string) *http.Response {
	h.t.Helper()
	res, err := http.Get(h.ts.URL + path)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { res.Body.Close() })
	return res
}

// Acceptance (iss-h41bhj2): a headless client runs an edit sequence over /ws and
// checks the resulting snapshot; a second client stays in sync throughout.
func TestEditSequenceOverWebSocket(t *testing.T) {
	h := newHarness(t)
	a, b := h.dial(), h.dial()
	for _, c := range []*wsClient{a, b} {
		c.waitFor(func() bool { return c.p != nil && c.status != nil }, "snapshot and status")
	}
	if a.status["device"] != "Fake: Device" {
		t.Fatalf("status = %v", a.status)
	}

	audio := filepath.Join(t.TempDir(), "drums.wav")
	if err := fakeengine.WriteAudio(audio, 2500); err != nil {
		t.Fatal(err)
	}
	r := a.do(map[string]any{"type": "importAudio", "path": audio})
	if r["ok"] != true || r["trackId"] == nil || r["clipId"] == nil {
		t.Fatalf("import: %v", r)
	}
	drums, clip := r["trackId"].(float64), r["clipId"].(float64)

	keys := a.do(map[string]any{"type": "addTrack", "name": "Keys", "index": 0})["trackId"].(float64)
	for _, cmd := range []map[string]any{
		{"type": "setTrack", "trackId": drums, "gainDb": -4.5, "pan": 0.25, "solo": true},
		{"type": "setClip", "clipId": clip, "start": 1.0, "trackId": keys},
		{"type": "addClip", "trackId": drums, "source": "audio/drums.wav", "start": 4, "length": 1},
		{"type": "moveTrack", "trackId": keys, "index": 1},
		{"type": "setTempo", "bpm": 101, "num": 7, "den": 8},
		{"type": "gain", "db": -3}, // legacy spike command → setMaster
		{"type": "loop", "on": false},
	} {
		if res := a.do(cmd); res["ok"] != true {
			t.Fatalf("%v: %v", cmd, res)
		}
	}

	// Errors come back as results and change nothing.
	if res := a.do(map[string]any{"type": "setTrack", "trackId": 999}); res["ok"] != false || res["error"] == "" {
		t.Fatalf("bad command result: %v", res)
	}
	if res := a.do(map[string]any{"type": "nonsense"}); res["ok"] != false {
		t.Fatalf("unknown command result: %v", res)
	}

	// Both clients converge on the server's snapshot.
	var snap session.Snapshot
	if err := json.NewDecoder(h.get("/api/project").Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*wsClient{"a": a, "b": b} {
		c.waitFor(func() bool { return c.version == snap.Version }, name+" at version "+fmt.Sprint(snap.Version))
		c.mu.Lock()
		if !reflect.DeepEqual(c.p, snap.Project) || !reflect.DeepEqual(c.info, snap.Info) {
			t.Fatalf("client %s differs from the snapshot:\n got  %+v %+v\n want %+v %+v", name, c.p, c.info, snap.Project, snap.Info)
		}
		c.mu.Unlock()
	}
	var fx []engine.EffectType
	if err := json.NewDecoder(h.get("/api/effects").Body).Decode(&fx); err != nil || len(fx) == 0 || len(fx[0].Params) == 0 {
		t.Fatalf("effect types %+v: %v", fx, err)
	}
	p := snap.Project
	if p.TempoBPM != 101 || p.TimeSig != (project.TimeSig{Num: 7, Den: 8}) || p.Master.GainDB != -3 ||
		len(p.Tracks) != 2 || p.Tracks[0].Name != "drums" || p.Tracks[1].ID != int64(keys) ||
		p.Tracks[0].GainDB != -4.5 || !p.Tracks[0].Solo || len(p.Tracks[0].Clips) != 1 ||
		len(p.Tracks[1].Clips) != 1 || p.Tracks[1].Clips[0].Start != 1 || snap.Info.Looping {
		t.Fatalf("unexpected final project: %+v info %+v", p, snap.Info)
	}
	if a.resyncs+b.resyncs != 0 {
		t.Fatalf("resyncs: %d", a.resyncs+b.resyncs)
	}

	// The engine holds the same tracks, in order.
	if order, _, _ := h.fake.State(); !slices.Equal(order, []int64{p.Tracks[0].ID, p.Tracks[1].ID}) {
		t.Fatalf("engine order %v", order)
	}

	// Meter frames v2 carry one record per track.
	a.waitFor(func() bool { return len(a.lastTrk) == 2 }, "meter frame with 2 tracks")

	// Peaks by source; bad sources refused.
	if res := h.get("/api/peaks?source=audio/drums.wav&spp=512"); res.StatusCode != 200 {
		t.Fatalf("peaks: %d", res.StatusCode)
	}
	if res := h.get("/api/peaks?source=audio/drums.wav&start=48000&spp=4&bins=1000"); res.StatusCode != 200 {
		t.Fatalf("peaks range: %d", res.StatusCode)
	}
	for _, q := range []string{"start=-1&spp=4&bins=10", "start=0&spp=0&bins=10", "start=0&spp=512&bins=10", "start=0&spp=4&bins=0", "start=x&spp=4&bins=10"} {
		if res := h.get("/api/peaks?source=audio/drums.wav&" + q); res.StatusCode == 200 {
			t.Fatalf("peaks range %q: 200", q)
		}
	}
	for _, bad := range []string{"../../etc/passwd", "audio/../../x", "audio/missing.wav"} {
		if res := h.get("/api/peaks?source=" + bad); res.StatusCode == 200 {
			t.Fatalf("peaks for %q: 200", bad)
		}
	}
}

func TestUploadImport(t *testing.T) {
	h := newHarness(t)
	c := h.dial()
	c.waitFor(func() bool { return c.p != nil }, "snapshot")

	body := binary.LittleEndian.AppendUint32(nil, 1500)
	res, err := http.Post(h.ts.URL+"/api/import?name=take.wav&start=2", "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var r session.Result
	if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&r) != nil || r.ClipID == 0 {
		t.Fatalf("upload: %d %+v", res.StatusCode, r)
	}
	c.waitFor(func() bool { return c.p != nil && len(c.p.Tracks) == 1 }, "imported track")
	cl := c.p.Tracks[0].Clips[0]
	if cl.Source != "audio/take.wav" || cl.Start != 2 || cl.Length != 1.5 {
		t.Fatalf("imported clip %+v", cl)
	}

	res2, err := http.Post(h.ts.URL+"/api/import", "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	res2.Body.Close()
	if res2.StatusCode != http.StatusBadRequest {
		t.Fatalf("upload without a name: %d", res2.StatusCode)
	}
}

// A client that missed a patch notices the version gap and resyncs.
func TestResyncOnGap(t *testing.T) {
	h := newHarness(t)
	c := h.dial()
	c.waitFor(func() bool { return c.p != nil }, "snapshot")
	c.mu.Lock()
	c.version -= 1 // pretend we missed one
	c.mu.Unlock()
	if res := c.do(map[string]any{"type": "addTrack"}); res["ok"] != true {
		t.Fatal(res)
	}
	want := h.sess.Snapshot()
	c.waitFor(func() bool { return c.version == want.Version && reflect.DeepEqual(c.p, want.Project) }, "resynced model")
	if c.resyncs == 0 {
		t.Fatal("expected a resync")
	}
}

func TestTransport(t *testing.T) {
	h := newHarness(t)
	c := h.dial()
	c.waitFor(func() bool { return c.p != nil }, "snapshot")
	c.do(map[string]any{"type": "play"})
	c.do(map[string]any{"type": "seek", "sec": 3.5})
	if _, playing, pos := h.fake.State(); !playing || pos != 3.5 {
		t.Fatalf("transport: playing=%v pos=%v", playing, pos)
	}
	c.do(map[string]any{"type": "stop"})
	if _, playing, _ := h.fake.State(); playing {
		t.Fatal("still playing")
	}
}

func TestAudioDevices(t *testing.T) {
	h := newHarness(t)
	h.fake.SetDevices([]engine.DeviceType{{
		Type: "CoreAudio", Inputs: []string{"Mic", "Yeti"}, Outputs: []string{"Speakers", "Yeti"},
		DefaultInput: "Mic", DefaultOutput: "Speakers",
	}})
	settings := filepath.Join(t.TempDir(), "settings.json")
	mgr, err := audiodev.New(h.fake, settings, project.Audio{BufferSize: 128})
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetListener(h.srv.SetAudioState)
	h.srv.SetAudio(mgr)
	h.sess.SetAudioHook(func(a *project.Audio) { _ = mgr.SetProject(a) })

	c := h.dial()
	c.waitFor(func() bool { return c.p != nil && c.status["audio"] != nil }, "snapshot and device state")
	device := func() string { return c.status["device"].(string) } // call inside waitFor (holds c.mu)
	c.waitFor(func() bool { return device() == "CoreAudio: Speakers" }, "system default device")

	if res := c.do(map[string]any{"type": "setUserAudio", "audio": map[string]any{"input": "Yeti", "output": "Yeti"}}); res["ok"] != true {
		t.Fatal(res)
	}
	c.waitFor(func() bool { return device() == "CoreAudio: Yeti" }, "user default applied")
	if s, _ := audiodev.LoadSettings(settings); s.Audio.Output != "Yeti" {
		t.Fatalf("not saved: %+v", s)
	}

	// The project override wins, is part of the model, and undo takes it back.
	if res := c.do(map[string]any{"type": "setProjectAudio", "audio": map[string]any{"output": "Speakers"}}); res["ok"] != true {
		t.Fatal(res)
	}
	c.waitFor(func() bool { return device() == "CoreAudio: Speakers" }, "project override applied")
	c.waitFor(func() bool { return c.p.Audio != nil && c.p.Audio.Output == "Speakers" }, "override in the model")
	c.do(map[string]any{"type": "undo"})
	c.waitFor(func() bool { return device() == "CoreAudio: Yeti" }, "undo back to the user default")

	if res := c.do(map[string]any{"type": "setUserAudio", "audio": map[string]any{"bufferSize": 1}}); res["ok"] == true {
		t.Fatal("buffer size 1 accepted")
	}
	if res := c.do(map[string]any{"type": "scanDevices"}); res["ok"] != true {
		t.Fatal(res)
	}
}

type fakeInputs struct {
	mu     sync.Mutex
	ins    engine.Inputs
	status []engine.InputStatus
}

func (f *fakeInputs) Inputs() (engine.Inputs, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ins, nil
}

func (f *fakeInputs) InputStatus() ([]engine.InputStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.status), nil
}

func TestInputStatusPublished(t *testing.T) {
	h := newHarness(t)
	c := h.dial()
	src := &fakeInputs{}
	src.ins.Audio = []engine.AudioInput{{Device: "Yeti", Channels: []string{"L", "R"}, Open: true}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.srv.WatchInputs(ctx, src, 5*time.Millisecond)

	status := func() map[string]any { return c.status } // waitFor holds c.mu
	c.waitFor(func() bool {
		in, _ := status()["inputs"].(map[string]any)
		a, _ := in["audio"].([]any)
		return len(a) == 1 && a[0].(map[string]any)["device"] == "Yeti"
	}, "inputs in status")

	src.mu.Lock()
	src.status = []engine.InputStatus{{TrackID: 7, State: "ready", Armed: true}}
	src.mu.Unlock()
	c.waitFor(func() bool {
		st, _ := status()["inputStatus"].([]any)
		return len(st) == 1 && st[0].(map[string]any)["state"] == "ready"
	}, "track input status")
}
