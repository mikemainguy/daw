// Package peaks builds and caches waveform mipmaps per source file.
//
// Level 0 is read from the engine at BaseSamplesPerBin; each higher level halves
// the resolution by merging pairs of bins (min of mins, max of maxes), so the UI
// can pick the level closest to its zoom without re-reading audio.
package peaks

import (
	"encoding/binary"
	"fmt"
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

// Reader is what the service needs from the engine.
type Reader interface {
	AudioFileInfo(path string) (engine.AudioInfo, error)
	Peaks(path string, samplesPerBin, maxBins int) ([]float32, int, error)
	PeaksFrom(path string, startFrame int64, samplesPerBin, maxBins int) ([]float32, int, error)
}

// MaxRangeBins bounds one EncodeRange: a zoomed-in view asks for about its
// width in device pixels, plus margins.
const MaxRangeBins = 1 << 16

// Service caches mipmaps by absolute path. Bundle audio files never change
// content under the same name (import numbers clashes), so the path is the key.
type Service struct {
	eng Reader

	mu    sync.Mutex
	cache map[string]*mipmap
}

func NewService(eng Reader) *Service {
	return &Service{eng: eng, cache: map[string]*mipmap{}}
}

func (s *Service) get(path string) (*mipmap, error) {
	s.mu.Lock()
	mm, ok := s.cache[path]
	s.mu.Unlock()
	if ok {
		return mm, nil
	}
	info, err := s.eng.AudioFileInfo(path)
	if err != nil {
		return nil, err
	}
	frames := info.NumFrames
	if frames == 0 {
		frames = int64(info.LengthSec * info.SampleRate)
	}
	bins := int(frames/BaseSamplesPerBin) + 1
	if bins > maxBaseBins {
		bins = maxBaseBins
	}
	base, nch, err := s.eng.Peaks(path, BaseSamplesPerBin, bins)
	if err != nil {
		return nil, err
	}
	if nch <= 0 || len(base) < 2*nch {
		return nil, fmt.Errorf("no audio in %s", path)
	}
	mm = &mipmap{numChannels: nch, levels: [][]float32{base}, sampleRate: info.SampleRate}
	for cur := base; len(cur)/(2*nch) > 1; {
		cur = halve(cur, nch)
		mm.levels = append(mm.levels, cur)
	}

	s.mu.Lock()
	s.cache[path] = mm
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
func (s *Service) Encode(path string, wantSPP int) ([]byte, error) {
	mm, err := s.get(path)
	if err != nil {
		return nil, err
	}
	k := 0
	for k+1 < len(mm.levels) && BaseSamplesPerBin<<(k+1) <= wantSPP {
		k++
	}
	return encode(mm.levels[k], BaseSamplesPerBin<<k, mm.numChannels, mm.sampleRate), nil
}

// EncodeRange is finer than the mipmap's base level, for a stretch of the file:
// bins of spp frames from startFrame (iss-qy8c43m: a zoomed-in timeline). Read
// from the file each time; the browser caches the replies. Same layout as Encode.
func (s *Service) EncodeRange(path string, startFrame int64, spp, bins int) ([]byte, error) {
	if startFrame < 0 || spp < 1 || spp > BaseSamplesPerBin || bins < 1 || bins > MaxRangeBins {
		return nil, fmt.Errorf("peaks range: start %d, %d samples per bin, %d bins", startFrame, spp, bins)
	}
	mm, err := s.get(path) // the sample rate, and the file is known to be audio
	if err != nil {
		return nil, err
	}
	data, nch, err := s.eng.PeaksFrom(path, startFrame, spp, bins)
	if err != nil {
		return nil, err
	}
	if nch <= 0 {
		nch = mm.numChannels
	}
	return encode(data, spp, nch, mm.sampleRate), nil
}

func encode(lvl []float32, spp, nch int, sampleRate float64) []byte {
	b := make([]byte, 16+4*len(lvl))
	le := binary.LittleEndian
	le.PutUint32(b[0:], uint32(spp))
	le.PutUint32(b[4:], uint32(len(lvl)/(2*nch)))
	le.PutUint16(b[8:], uint16(nch))
	le.PutUint32(b[12:], math.Float32bits(float32(sampleRate)))
	for i, v := range lvl {
		le.PutUint32(b[16+4*i:], math.Float32bits(v))
	}
	return b
}
