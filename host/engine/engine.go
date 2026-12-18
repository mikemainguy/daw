// Package engine is the CGo bridge: the only Go code that touches C (pri-qja99gd).
//
// Real-time rule (pri-0f6tvp1): nothing here registers a callback with C. Go calls
// in; C never calls out. The audio thread therefore never enters the Go runtime.
package engine

/*
#cgo CFLAGS: -I${SRCDIR}/../../engine/include -mmacosx-version-min=13.0
#cgo LDFLAGS: -L${SRCDIR}/../../engine/build -lengine -lc++ -mmacosx-version-min=13.0
#cgo LDFLAGS: -framework Accelerate -framework AudioToolbox -framework Cocoa -framework CoreAudio
#cgo LDFLAGS: -framework CoreAudioKit -framework CoreMIDI -framework DiscRecording -framework Foundation
#cgo LDFLAGS: -framework IOKit -framework QuartzCore -framework Security -framework WebKit
#include <stdlib.h>
#include "engine_c_api.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"unsafe"
)

const MaxMeterChannels = C.ENGINE_MAX_METER_CHANNELS

var (
	ErrNoEdit = errors.New("engine: nothing loaded")
	ErrBadArg = errors.New("engine: bad argument")
	ErrBusy   = errors.New("engine: busy")
)

type Engine struct{ h *C.engine_t }

type ClipInfo struct {
	ClipID      int     `json:"clipId"`
	LengthSec   float64 `json:"lengthSec"`
	SampleRate  float64 `json:"sampleRate"`
	NumChannels int     `json:"numChannels"`
	NumFrames   int64   `json:"numFrames"`
}

type Meters struct {
	PositionSec      float64
	Playing          bool
	NumChannels      int
	PeakDB           [MaxMeterChannels]float32
	XRuns            int
	CPU              float32
	DeviceSampleRate float64
	DeviceBufferSize int
	OutputLatency    int // samples
	InputLatency     int // samples
}

// New initialises JUCE and the engine. Must be called on the OS main thread,
// which must later call RunLoop.
func New() (*Engine, error) {
	h := C.engine_create()
	if h == nil {
		return nil, errors.New("engine: create failed")
	}
	return &Engine{h: h}, nil
}

// RunLoop pumps the JUCE/Cocoa message loop on the main thread until Quit.
func RunLoop() { C.engine_run_loop() }

// Quit stops RunLoop; safe from any goroutine.
func Quit() { C.engine_quit_loop() }

func (e *Engine) Destroy() { C.engine_destroy(e.h); e.h = nil }

func (e *Engine) err(rc C.int) error {
	switch rc {
	case C.ENGINE_OK:
		return nil
	case C.ENGINE_ERR_NO_EDIT:
		return ErrNoEdit
	case C.ENGINE_ERR_BAD_ARG:
		return ErrBadArg
	case C.ENGINE_ERR_BUSY:
		return ErrBusy
	default:
		return fmt.Errorf("engine: %s", C.GoString(C.engine_last_error(e.h)))
	}
}

func (e *Engine) LoadFile(path string) (ClipInfo, error) {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	var info C.engine_clip_info_t
	if err := e.err(C.engine_load_file(e.h, cpath, &info)); err != nil {
		return ClipInfo{}, err
	}
	return ClipInfo{
		ClipID:      int(info.clip_id),
		LengthSec:   float64(info.length_sec),
		SampleRate:  float64(info.sample_rate),
		NumChannels: int(info.num_channels),
		NumFrames:   int64(info.num_frames),
	}, nil
}

func (e *Engine) Play() error                  { return e.err(C.engine_play(e.h)) }
func (e *Engine) Stop() error                  { return e.err(C.engine_stop(e.h)) }
func (e *Engine) SetPosition(sec float64) error { return e.err(C.engine_set_position(e.h, C.double(sec))) }
func (e *Engine) SetMasterGainDB(db float32) error {
	return e.err(C.engine_set_master_gain_db(e.h, C.float(db)))
}
func (e *Engine) SetLooping(on bool) error {
	v := C.int32_t(0)
	if on {
		v = 1
	}
	return e.err(C.engine_set_looping(e.h, v))
}

// ConfigureDevice requests a buffer size / sample rate (0 = keep current).
func (e *Engine) ConfigureDevice(bufferSize int, sampleRate float64) error {
	return e.err(C.engine_configure_device(e.h, C.int32_t(bufferSize), C.double(sampleRate)))
}

func (e *Engine) DeviceName() (string, error) {
	var buf [256]C.char
	if err := e.err(C.engine_device_name(e.h, &buf[0], C.int32_t(len(buf)))); err != nil {
		return "", err
	}
	return C.GoString(&buf[0]), nil
}

// ReadMeters fills m. It never blocks on the message thread; ErrBusy means
// state was being swapped and the caller should try again next tick.
// Device fields are filled even when ErrNoEdit/ErrBusy is returned.
func (e *Engine) ReadMeters(m *Meters) error {
	var c C.engine_meters_t
	rc := C.engine_get_meters(e.h, &c)
	m.DeviceSampleRate = float64(c.device_sample_rate)
	m.DeviceBufferSize = int(c.device_buffer_size)
	m.OutputLatency = int(c.output_latency_samples)
	m.InputLatency = int(c.input_latency_samples)
	m.XRuns = int(c.xruns)
	m.CPU = float32(c.cpu)
	if err := e.err(rc); err != nil {
		return err
	}
	m.PositionSec = float64(c.position_sec)
	m.Playing = c.playing != 0
	m.NumChannels = int(c.num_channels)
	for i := 0; i < m.NumChannels; i++ {
		m.PeakDB[i] = float32(c.peak_db[i])
	}
	return nil
}

// Peaks returns interleaved min/max pairs: [(bin*ch + c)*2 + {0,1}].
func (e *Engine) Peaks(clipID, samplesPerBin, maxBins int) (data []float32, numChannels int, err error) {
	buf := make([]float32, maxBins*2*2) // up to 2 channels
	var nch C.int32_t
	rc := C.engine_get_peaks(e.h, C.int32_t(clipID), C.int32_t(samplesPerBin),
		(*C.float)(unsafe.Pointer(&buf[0])), C.int32_t(maxBins), &nch)
	if rc < 0 {
		return nil, 0, e.err(rc)
	}
	n := int(rc)
	return buf[:n*int(nch)*2], int(nch), nil
}
