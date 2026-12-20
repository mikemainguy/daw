// Package server serves the embedded SPA, the /ws socket and the HTTP API.
//
// The SPA is a thin client (pri-8y5txcq). On /ws it receives, in order:
//
//	{"type":"status", ...}   device and server-level state
//	{"type":"project", ...}  a full snapshot (session.Snapshot), on connect and on new/open
//	{"type":"patch", ...}    entity-level changes (session.Patch), one per applied edit
//	{"type":"result", ...}   the outcome of a command that carried a reqId, or failed
//	binary frames            meters (meters package, frame v2)
//
// and sends commands: session commands (see session.Command), transport
// (play, stop, seek), "sync" to ask for a fresh snapshot, and "latency" reports.
package server

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"daw/audiodev"
	"daw/engine"
	"daw/meters"
	"daw/peaks"
	"daw/project"
	"daw/session"
)

//go:embed all:dist
var distFS embed.FS

// Transport is what the server drives directly, outside the project model.
type Transport interface {
	Play() error
	Stop() error
	SetPosition(sec float64) error
}

// Status is server-level state shown by every client.
type Status struct {
	Type   string          `json:"type"` // "status"
	Device string          `json:"device"`
	Audio  *audiodev.State `json:"audio,omitempty"` // device choice; nil until known
	// Inputs is what tracks can record from now; InputStatus says, per track with
	// an input, whether it is ready, pending or not connected.
	Inputs      *engine.Inputs       `json:"inputs,omitempty"`
	InputStatus []engine.InputStatus `json:"inputStatus"`
}

// InputSource reports recording inputs (engine.Engine implements it).
type InputSource interface {
	Inputs() (engine.Inputs, error)
	InputStatus() ([]engine.InputStatus, error)
}

// AudioDevices is the device chooser (audiodev.Manager implements it).
type AudioDevices interface {
	SetUser(project.Audio) error
	Rescan() error
}

// MaxImportBytes bounds an uploaded audio file.
const MaxImportBytes = 2 << 30

type Server struct {
	transport Transport
	sess      *session.Session
	poller    *meters.Poller
	peaks     *peaks.Service

	mu      sync.Mutex
	status  Status
	audio   AudioDevices
	rescan  func()
	clients map[*client]struct{}

	latMu      sync.Mutex
	meterLatMs []float64 // recent client-reported frame→paint latencies
}

type client struct {
	out  chan []byte // JSON messages
	kick func()      // closes the connection (client too slow)
}

func New(t Transport, sess *session.Session, p *meters.Poller, pk *peaks.Service) *Server {
	s := &Server{transport: t, sess: sess, poller: p, peaks: pk, clients: map[*client]struct{}{}}
	s.status.Type = "status"
	s.status.InputStatus = []engine.InputStatus{}
	sess.SetListener(s.publish)
	return s
}

// SetRescan installs what POST /api/plugins/rescan starts (a full plugin
// rescan, in the background).
func (s *Server) SetRescan(fn func()) {
	s.mu.Lock()
	s.rescan = fn
	s.mu.Unlock()
}

// POST /api/plugins/rescan: progress shows in info.pluginScan; info.effectsVersion
// changes when the catalogue does.
func (s *Server) handleRescan(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	fn := s.rescan
	s.mu.Unlock()
	if fn == nil {
		http.Error(w, "plugin scanning is not available", http.StatusServiceUnavailable)
		return
	}
	fn()
	w.WriteHeader(http.StatusAccepted)
}

// SetAudio installs the device chooser for setUserAudio/scanDevices; its
// listener should call SetAudioState.
func (s *Server) SetAudio(a AudioDevices) {
	s.mu.Lock()
	s.audio = a
	s.mu.Unlock()
}

// SetAudioState publishes a new device state to every client.
func (s *Server) SetAudioState(st audiodev.State) {
	s.mu.Lock()
	s.status.Audio = &st
	s.status.Device = ""
	if st.Current.Output != "" {
		s.status.Device = st.Current.Type + ": " + st.Current.Output
	}
	s.mu.Unlock()
	s.publish(s.statusMsg())
}

// WatchInputs polls src every interval until ctx ends, publishing a status
// message whenever the available inputs or any track's input state change.
func (s *Server) WatchInputs(ctx context.Context, src InputSource, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		s.pollInputs(src)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) pollInputs(src InputSource) {
	ins, err := src.Inputs()
	if err != nil {
		return
	}
	st, err := src.InputStatus()
	if err != nil {
		return
	}
	if st == nil {
		st = []engine.InputStatus{}
	}
	if ins.Audio == nil {
		ins.Audio = []engine.AudioInput{}
	}
	for i := range ins.Audio {
		if ins.Audio[i].Channels == nil {
			ins.Audio[i].Channels = []string{}
		}
	}
	if ins.MIDI == nil {
		ins.MIDI = []string{}
	}
	sort.Slice(st, func(i, j int) bool { return st[i].TrackID < st[j].TrackID })
	s.mu.Lock()
	changed := s.status.Inputs == nil || !reflect.DeepEqual(*s.status.Inputs, ins) || !reflect.DeepEqual(s.status.InputStatus, st)
	if changed {
		s.status.Inputs, s.status.InputStatus = &ins, st
	}
	s.mu.Unlock()
	if changed {
		s.publish(s.statusMsg())
	}
}

func (s *Server) SetDevice(name string) {
	s.mu.Lock()
	s.status.Device = name
	s.mu.Unlock()
	s.publish(s.statusMsg())
}

func (s *Server) statusMsg() *Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.status
	return &st
}

// publish sends a message to every client. It is called with the session lock
// held, so it never blocks: a client whose queue is full is disconnected and
// will resync with a snapshot when it reconnects.
func (s *Server) publish(msg any) {
	b, err := json.Marshal(msg)
	if err != nil {
		log.Printf("publish: %v", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.clients {
		select {
		case c.out <- b:
		default:
			delete(s.clients, c)
			c.kick()
		}
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	dist, _ := fs.Sub(distFS, "dist")
	mux.Handle("GET /", http.FileServerFS(dist))
	mux.HandleFunc("GET /ws", s.handleWS)
	mux.HandleFunc("GET /api/peaks", s.handlePeaks)
	mux.HandleFunc("POST /api/import", s.handleImport)
	mux.HandleFunc("GET /api/project", s.handleProject)
	mux.HandleFunc("GET /api/effects", s.handleEffects)
	mux.HandleFunc("POST /api/plugins/rescan", s.handleRescan)
	mux.HandleFunc("GET /api/stats", s.handleStats)
	return mux
}

// GET /api/peaks?source=audio/x.wav&spp=256
func (s *Server) handlePeaks(w http.ResponseWriter, r *http.Request) {
	path, err := s.sess.SourcePath(r.URL.Query().Get("source"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	spp, _ := strconv.Atoi(q.Get("spp"))
	var b []byte
	if q.Has("start") { // a stretch in detail (iss-qy8c43m): ?start=<frame>&spp=<1..256>&bins=<n>
		start, err1 := strconv.ParseInt(q.Get("start"), 10, 64)
		bins, err2 := strconv.Atoi(q.Get("bins"))
		if err1 != nil || err2 != nil {
			http.Error(w, "start and bins must be numbers", http.StatusBadRequest)
			return
		}
		b, err = s.peaks.EncodeRange(path, start, spp, bins)
	} else {
		b, err = s.peaks.Encode(path, max(spp, peaks.BaseSamplesPerBin))
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "max-age=3600")
	_, _ = w.Write(b)
}

// POST /api/import?name=take.wav[&trackId=N][&start=sec], body = the file.
// Imports into the open project like the importAudio command; replies with its result.
func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name := filepath.Base(q.Get("name"))
	if name == "." || name == "/" || name == "" {
		http.Error(w, "name required", http.StatusBadRequest)
		return
	}
	dir, err := os.MkdirTemp("", "daw-upload-*")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer os.RemoveAll(dir)
	tmp := filepath.Join(dir, name)
	f, err := os.Create(tmp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, err = io.Copy(f, http.MaxBytesReader(w, r.Body, MaxImportBytes))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cmd := session.Command{Type: "importAudio", Path: tmp}
	cmd.TrackID, _ = strconv.ParseInt(q.Get("trackId"), 10, 64)
	if v, err := strconv.ParseFloat(q.Get("start"), 64); err == nil {
		cmd.Start = &v
	}
	res, err := s.sess.Apply(cmd)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	writeJSON(w, res)
}

func (s *Server) handleProject(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, s.sess.Snapshot())
}

// handleEffects lists the effects tracks can use, with their parameters.
func (s *Server) handleEffects(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, s.sess.EffectTypes())
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// Stats is the measurement surface for the project's goals.
type Stats struct {
	DeviceSampleRate   float64 `json:"deviceSampleRate"`
	DeviceBufferSize   int     `json:"deviceBufferSize"`
	RoundTripLatencyMs float64 `json:"roundTripLatencyMs"` // in + out + 2 buffers
	XRunsTotal         int     `json:"xrunsTotal"`
	PlayingSeconds     float64 `json:"playingSeconds"`
	XRunsWhilePlaying  int     `json:"xrunsWhilePlaying"`
	UnderrunsPerHour   float64 `json:"underrunsPerHour"`
	MeterLatencyP50Ms  float64 `json:"meterLatencyP50Ms"`
	MeterLatencyP95Ms  float64 `json:"meterLatencyP95Ms"`
	MeterSamples       int     `json:"meterSamples"`
}

func (s *Server) Stats() Stats {
	ps := s.poller.Stats()
	st := Stats{
		DeviceSampleRate:  ps.DeviceSampleRate,
		DeviceBufferSize:  ps.DeviceBufferSize,
		XRunsTotal:        ps.XRuns,
		PlayingSeconds:    ps.PlayingSeconds,
		XRunsWhilePlaying: ps.XRunsPlaying,
	}
	if ps.DeviceSampleRate > 0 {
		st.RoundTripLatencyMs = float64(ps.InputLatency+ps.OutputLatency+2*ps.DeviceBufferSize) /
			ps.DeviceSampleRate * 1000
	}
	if ps.PlayingSeconds > 0 {
		st.UnderrunsPerHour = float64(ps.XRunsPlaying) / ps.PlayingSeconds * 3600
	}
	s.latMu.Lock()
	lat := append([]float64(nil), s.meterLatMs...)
	s.latMu.Unlock()
	if len(lat) > 0 {
		sort.Float64s(lat)
		st.MeterLatencyP50Ms = lat[len(lat)/2]
		st.MeterLatencyP95Ms = lat[len(lat)*95/100]
		st.MeterSamples = len(lat)
	}
	return st
}

func (s *Server) handleStats(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, s.Stats())
}

// inbound is a client message: a session command plus server-only fields.
type inbound struct {
	session.Command
	Sec     float64   `json:"sec"`
	Samples []float64 `json:"samples"` // latency report: frame serverTime → paint, ms
	DB      *float64  `json:"db"`      // legacy master gain (spike UI)
}

type result struct {
	Type  string `json:"type"` // "result"
	ReqID string `json:"reqId,omitempty"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	session.Result
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	// Localhost only for now; remote/tablet control needs its own security decision.
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	c := &client{out: make(chan []byte, 256), kick: cancel}
	// Register before taking the snapshot: a patch published in between is then
	// queued after an older-or-equal snapshot, which the client detects by
	// version and resolves by asking for "sync".
	s.mu.Lock()
	s.clients[c] = struct{}{}
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.clients, c); s.mu.Unlock() }()

	first, _ := json.Marshal(s.statusMsg())
	snap, _ := json.Marshal(s.sess.Snapshot())
	direct := make(chan []byte, 16) // replies to this client only
	direct <- first
	direct <- snap

	frames, unsub := s.poller.Subscribe()
	defer unsub()

	// Writer: the only goroutine that writes to the socket. Direct replies go
	// first so the initial snapshot precedes any queued patch.
	go func() {
		defer cancel()
		for {
			var (
				typ  = websocket.MessageText
				data []byte
			)
			select {
			case data = <-direct:
			default:
				select {
				case <-ctx.Done():
					return
				case data = <-direct:
				case data = <-c.out:
				case data = <-frames:
					typ = websocket.MessageBinary
				}
			}
			wctx, wcancel := context.WithTimeout(ctx, time.Second)
			err := conn.Write(wctx, typ, data)
			wcancel()
			if err != nil {
				return
			}
		}
	}()

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var in inbound
		if err := json.Unmarshal(data, &in); err != nil {
			continue
		}
		res, err := s.exec(in)
		var replies [][]byte
		if in.ReqID != "" || err != nil {
			reply := result{Type: "result", ReqID: in.ReqID, OK: err == nil, Result: res}
			if err != nil {
				reply.Error = err.Error()
			}
			b, _ := json.Marshal(reply)
			replies = append(replies, b)
		}
		if in.Type == "sync" {
			snap, _ := json.Marshal(s.sess.Snapshot())
			replies = append(replies, snap)
		}
		for _, b := range replies {
			select {
			case direct <- b:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (s *Server) exec(in inbound) (session.Result, error) {
	switch in.Type {
	case "play":
		return session.Result{}, s.transport.Play()
	case "stop":
		return session.Result{}, s.transport.Stop()
	case "seek":
		if s.sess.Recording() {
			return session.Result{}, fmt.Errorf("seek: %w", session.ErrRecording)
		}
		return session.Result{}, s.transport.SetPosition(in.Sec)
	case "sync":
		return session.Result{}, nil // the snapshot follows the result
	case "latency":
		s.latMu.Lock()
		s.meterLatMs = append(s.meterLatMs, in.Samples...)
		if n := len(s.meterLatMs); n > 5000 {
			s.meterLatMs = s.meterLatMs[n-5000:]
		}
		s.latMu.Unlock()
		return session.Result{}, nil
	case "setUserAudio", "scanDevices":
		if s.sess.Recording() { // reopening the device would end the pass
			return session.Result{}, fmt.Errorf("%s: %w", in.Type, session.ErrRecording)
		}
		s.mu.Lock()
		a := s.audio
		s.mu.Unlock()
		if a == nil {
			return session.Result{}, errors.New("no audio device control")
		}
		if in.Type == "scanDevices" {
			return session.Result{}, a.Rescan()
		}
		var pref project.Audio
		if in.Audio != nil {
			pref = *in.Audio
		}
		return session.Result{}, a.SetUser(pref)
	case "gain": // spike UI's master gain
		if in.DB == nil {
			return session.Result{}, errors.New("gain: no db")
		}
		in.Command = session.Command{Type: "setMaster", GainDB: in.DB}
	}
	return s.sess.Apply(in.Command)
}
