// Package meters polls the engine's meter state on a ticker and fans out compact
// binary frames. Pull-only: the engine never pushes (pri-0f6tvp1).
package meters

import (
	"context"
	"encoding/binary"
	"log"
	"math"
	"sync"
	"time"

	"daw/engine"
)

// Frame layout v1, little-endian (keep in sync with web/src/protocol.ts):
//
//	0  u8   version (1)
//	1  u8   flags: bit0 playing, bit1 has-edit
//	2  u8   numChannels (N)
//	3  u8   reserved
//	4  u32  seq
//	8  f64  positionSec
//	16 f64  serverTimeMs (unix ms, for meter-latency measurement)
//	24 u32  xruns
//	28 f32  cpu
//	32 f32  peakDB[N]
const (
	FrameVersion = 1
	headerSize   = 32
)

type Stats struct {
	DeviceSampleRate float64
	DeviceBufferSize int
	OutputLatency    int
	InputLatency     int
	XRuns            int
	// Underrun accounting for goal gol-gj1g6dz: only time spent playing counts.
	PlayingSeconds float64
	XRunsPlaying   int
}

type Poller struct {
	eng      *engine.Engine
	interval time.Duration

	mu    sync.Mutex
	subs  map[chan []byte]struct{}
	stats Stats
}

func NewPoller(eng *engine.Engine, interval time.Duration) *Poller {
	return &Poller{eng: eng, interval: interval, subs: map[chan []byte]struct{}{}}
}

// Subscribe returns a channel of frames. Slow subscribers drop frames rather than
// back-pressuring the poller.
func (p *Poller) Subscribe() (<-chan []byte, func()) {
	ch := make(chan []byte, 4)
	p.mu.Lock()
	p.subs[ch] = struct{}{}
	p.mu.Unlock()
	return ch, func() {
		p.mu.Lock()
		delete(p.subs, ch)
		p.mu.Unlock()
	}
}

func (p *Poller) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}

func (p *Poller) Run(ctx context.Context) {
	t := time.NewTicker(p.interval)
	defer t.Stop()

	var (
		m        engine.Meters
		seq      uint32
		lastX    = -1
		lastTick = time.Now()
	)
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			err := p.eng.ReadMeters(&m)
			hasEdit := err == nil
			if err == engine.ErrBusy {
				continue // state swap in progress; next tick
			}
			if err != nil && err != engine.ErrNoEdit {
				log.Printf("meters: %v", err)
			}

			p.mu.Lock()
			s := &p.stats
			s.DeviceSampleRate, s.DeviceBufferSize = m.DeviceSampleRate, m.DeviceBufferSize
			s.OutputLatency, s.InputLatency, s.XRuns = m.OutputLatency, m.InputLatency, m.XRuns
			if hasEdit && m.Playing {
				s.PlayingSeconds += now.Sub(lastTick).Seconds()
				if lastX >= 0 && m.XRuns > lastX {
					s.XRunsPlaying += m.XRuns - lastX
				}
			}
			lastX, lastTick = m.XRuns, now

			if len(p.subs) > 0 {
				seq++
				frame := encode(&m, seq, hasEdit, now)
				for ch := range p.subs {
					select {
					case ch <- frame:
					default: // subscriber is behind; drop
					}
				}
			}
			p.mu.Unlock()
		}
	}
}

func encode(m *engine.Meters, seq uint32, hasEdit bool, now time.Time) []byte {
	n := 0
	if hasEdit {
		n = m.NumChannels
	}
	b := make([]byte, headerSize+4*n)
	b[0] = FrameVersion
	if hasEdit && m.Playing {
		b[1] |= 1
	}
	if hasEdit {
		b[1] |= 2
	}
	b[2] = byte(n)
	le := binary.LittleEndian
	le.PutUint32(b[4:], seq)
	le.PutUint64(b[8:], math.Float64bits(m.PositionSec))
	le.PutUint64(b[16:], math.Float64bits(float64(now.UnixNano())/1e6))
	le.PutUint32(b[24:], uint32(m.XRuns))
	le.PutUint32(b[28:], math.Float32bits(m.CPU))
	for i := 0; i < n; i++ {
		le.PutUint32(b[headerSize+4*i:], math.Float32bits(m.PeakDB[i]))
	}
	return b
}
