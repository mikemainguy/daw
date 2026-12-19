// Package peaks builds and caches waveform mipmaps per clip.
//
// Level 0 is read from the engine at BaseSamplesPerBin; each higher level halves
// the resolution by merging pairs of bins (min of mins, max of maxes), so the UI
// can pick the level closest to its zoom without re-reading audio.
package peaks

import (
	"encoding/binary"
	"errors"
	"math"
	"sync"

	"daw/engine"
)

const (
	BaseSamplesPerBin = 256
	maxBaseBins       = 1 << 22 // ~18 min at 48k/256... plenty for the spike
)

type mipmap struct {
	numChannels int
	levels      [][]float32 // levels[k] has bins at BaseSamplesPerBin<<k
	sampleRate  float64
}

type Service struct {
	eng *engine.Engine

	mu    sync.Mutex
	cache map[int]*mipmap
	clips map[int]source
}

type source struct {
	path string
	info engine.AudioInfo
}

func NewService(eng *engine.Engine) *Service {
	return &Service{eng: eng, cache: map[int]*mipmap{}, clips: map[int]source{}}
}

// Register makes a source file available under id; peaks are computed lazily.
func (s *Service) Register(id int, path string, info engine.AudioInfo) {
	s.mu.Lock()
	s.clips[id] = source{path, info}
	delete(s.cache, id)
	s.mu.Unlock()
}

func (s *Service) get(clipID int) (*mipmap, error) {
	s.mu.Lock()
	mm, ok := s.cache[clipID]
	src, known := s.clips[clipID]
	s.mu.Unlock()
	if ok {
		return mm, nil
	}
	if !known {
		return nil, errors.New("unknown clip")
	}

	info := src.info
	bins := int(info.NumFrames/BaseSamplesPerBin) + 1
	if bins > maxBaseBins {
		bins = maxBaseBins
	}
	base, nch, err := s.eng.Peaks(src.path, BaseSamplesPerBin, bins)
	if err != nil {
		return nil, err
	}
	mm = &mipmap{numChannels: nch, levels: [][]float32{base}, sampleRate: info.SampleRate}
	for cur := base; len(cur)/(2*nch) > 1; {
		cur = halve(cur, nch)
		mm.levels = append(mm.levels, cur)
	}

	s.mu.Lock()
	s.cache[clipID] = mm
	s.mu.Unlock()
	return mm, nil
}

func halve(src []float32, nch int) []float32 {
	stride := 2 * nch
	n := len(src) / stride
	out := make([]float32, ((n+1)/2)*stride)
	for b := 0; b < n; b += 2 {
		for c := 0; c < nch; c++ {
			lo, hi := src[b*stride+2*c], src[b*stride+2*c+1]
			if b+1 < n {
				lo = min(lo, src[(b+1)*stride+2*c])
				hi = max(hi, src[(b+1)*stride+2*c+1])
			}
			out[(b/2)*stride+2*c] = lo
			out[(b/2)*stride+2*c+1] = hi
		}
	}
	return out
}

// Encode returns the level whose samples-per-bin is the largest not exceeding
// wantSPP (so the UI never gets less detail than asked for).
//
// Layout, little-endian (keep in sync with web/src/protocol.ts):
//
//	u32 samplesPerBin, u32 numBins, u16 numChannels, u16 reserved, f32 sampleRate,
//	then f32 min/max pairs: [(bin*numChannels + ch)*2 + {0,1}]
func (s *Service) Encode(clipID, wantSPP int) ([]byte, error) {
	mm, err := s.get(clipID)
	if err != nil {
		return nil, err
	}
	k := 0
	for k+1 < len(mm.levels) && BaseSamplesPerBin<<(k+1) <= wantSPP {
		k++
	}
	lvl := mm.levels[k]
	numBins := len(lvl) / (2 * mm.numChannels)

	b := make([]byte, 16+4*len(lvl))
	le := binary.LittleEndian
	le.PutUint32(b[0:], uint32(BaseSamplesPerBin<<k))
	le.PutUint32(b[4:], uint32(numBins))
	le.PutUint16(b[8:], uint16(mm.numChannels))
	le.PutUint32(b[12:], math.Float32bits(float32(mm.sampleRate)))
	for i, v := range lvl {
		le.PutUint32(b[16+4*i:], math.Float32bits(v))
	}
	return b, nil
}
