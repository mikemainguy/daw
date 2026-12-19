// Package server serves the embedded SPA, the /ws command+meter socket and the
// peaks endpoint. The SPA is a thin client (pri-8y5txcq): all state lives here
// and in the engine; clients get a full snapshot on connect and on every change.
package server

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"daw/engine"
	"daw/meters"
	"daw/peaks"
)

//go:embed all:dist
var distFS embed.FS

// ClipInfo describes the loaded file to the spike UI (shape kept from the spike;
// replaced by the project snapshot in the edit-protocol work).
type ClipInfo struct {
	ClipID int `json:"clipId"`
	engine.AudioInfo
}

// State is the authoritative session snapshot sent to every client.
type State struct {
	Device  string    `json:"device"`
	Clip    *ClipInfo `json:"clip,omitempty"`
	Path    string    `json:"path,omitempty"`
	GainDB  float32   `json:"gainDb"`
	Looping bool      `json:"looping"`
	Error   string    `json:"error,omitempty"`
}

type Server struct {
	eng    *engine.Engine
	poller *meters.Poller
	peaks  *peaks.Service

	mu         sync.Mutex
	state      State
	clients    map[chan []byte]struct{}
	nextClipID int

	latMu      sync.Mutex
	meterLatMs []float64 // recent client-reported frame→paint latencies
}

func New(eng *engine.Engine, p *meters.Poller, pk *peaks.Service) *Server {
	s := &Server{eng: eng, poller: p, peaks: pk, clients: map[chan []byte]struct{}{}}
	s.state.Looping = true
	return s
}

func (s *Server) SetDevice(name string) {
	s.mu.Lock()
	s.state.Device = name
	s.mu.Unlock()
	s.broadcastState()
}

// Load replaces the session with a one-track edit playing path on a loop, and
// publishes the new state.
func (s *Server) Load(path string) error {
	err := s.load(path)
	if err != nil {
		s.mu.Lock()
		s.state.Error = err.Error()
		s.mu.Unlock()
	}
	s.broadcastState()
	return err
}

func (s *Server) load(path string) error {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	info, err := s.eng.AudioFileInfo(path)
	if err != nil {
		return err
	}
	s.mu.Lock()
	gain := s.state.GainDB
	s.mu.Unlock()
	err = s.eng.BuildEdit(engine.EditDesc{
		TempoBPM: 120, TimeSigNum: 4, TimeSigDen: 4, MasterGainDB: gain,
		Tracks: []engine.TrackDesc{{ID: 1}},
		Clips:  []engine.ClipDesc{{ID: 1, TrackID: 1, Path: path, LengthSec: info.LengthSec}},
	})
	if err != nil {
		return err
	}
	if err := s.eng.SetLoopRange(0, info.LengthSec); err != nil {
		return err
	}
	if err := s.eng.SetLooping(true); err != nil {
		return err
	}

	s.mu.Lock()
	s.nextClipID++
	clip := &ClipInfo{ClipID: s.nextClipID, AudioInfo: info}
	s.peaks.Register(clip.ClipID, path, info)
	s.state.Clip, s.state.Path, s.state.Error = clip, path, ""
	s.state.Looping = true
	s.mu.Unlock()
	return nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	dist, _ := fs.Sub(distFS, "dist")
	mux.Handle("GET /", http.FileServerFS(dist))
	mux.HandleFunc("GET /ws", s.handleWS)
	mux.HandleFunc("GET /audio/{clipId}/peaks", s.handlePeaks)
	mux.HandleFunc("GET /api/stats", s.handleStats)
	return mux
}

func (s *Server) handlePeaks(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("clipId"))
	if err != nil {
		http.Error(w, "bad clip id", http.StatusBadRequest)
		return
	}
	spp, _ := strconv.Atoi(r.URL.Query().Get("spp"))
	b, err := s.peaks.Encode(id, max(spp, peaks.BaseSamplesPerBin))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "max-age=3600")
	_, _ = w.Write(b)
}

// Stats is the measurement surface for the spike's goals.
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
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.Stats())
}

func (s *Server) snapshot() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, _ := json.Marshal(map[string]any{"type": "state", "state": s.state})
	return b
}

func (s *Server) broadcastState() {
	msg := s.snapshot()
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.clients {
		select {
		case ch <- msg:
		default:
		}
	}
}

type command struct {
	Type string  `json:"type"`
	Path string  `json:"path"`
	Sec  float64 `json:"sec"`
	DB   float32 `json:"db"`
	On   bool    `json:"on"`
	// latency report from the client: frame serverTime → paint, in ms
	Samples []float64 `json:"samples"`
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	// Localhost only for now; remote/tablet control needs its own security decision.
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	stateCh := make(chan []byte, 8)
	s.mu.Lock()
	s.clients[stateCh] = struct{}{}
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.clients, stateCh); s.mu.Unlock() }()
	stateCh <- s.snapshot()

	frames, unsub := s.poller.Subscribe()
	defer unsub()

	// Writer: the only goroutine that writes to the socket.
	go func() {
		defer cancel()
		for {
			var (
				typ  websocket.MessageType
				data []byte
			)
			select {
			case <-ctx.Done():
				return
			case data = <-stateCh:
				typ = websocket.MessageText
			case data = <-frames:
				typ = websocket.MessageBinary
			}
			wctx, wcancel := context.WithTimeout(ctx, time.Second)
			err := c.Write(wctx, typ, data)
			wcancel()
			if err != nil {
				return
			}
		}
	}()

	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		var cmd command
		if json.Unmarshal(data, &cmd) != nil {
			continue
		}
		s.exec(cmd)
	}
}

func (s *Server) exec(cmd command) {
	var err error
	switch cmd.Type {
	case "load":
		go func() { _ = s.Load(cmd.Path) }() // can take a moment; don't block the socket
		return
	case "play":
		err = s.eng.Play()
	case "stop":
		err = s.eng.Stop()
	case "seek":
		err = s.eng.SetPosition(cmd.Sec)
	case "gain":
		if err = s.eng.SetMasterGainDB(cmd.DB); err == nil {
			s.mu.Lock()
			s.state.GainDB = cmd.DB
			s.mu.Unlock()
			s.broadcastState()
		}
	case "loop":
		if err = s.eng.SetLooping(cmd.On); err == nil {
			s.mu.Lock()
			s.state.Looping = cmd.On
			s.mu.Unlock()
			s.broadcastState()
		}
	case "latency":
		s.latMu.Lock()
		s.meterLatMs = append(s.meterLatMs, cmd.Samples...)
		if n := len(s.meterLatMs); n > 5000 {
			s.meterLatMs = s.meterLatMs[n-5000:]
		}
		s.latMu.Unlock()
		return
	default:
		return
	}
	if err != nil && err != engine.ErrNoEdit {
		log.Printf("command %s: %v", cmd.Type, err)
	}
}
