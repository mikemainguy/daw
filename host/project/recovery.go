package project

// Crash safety (iss-4htgmd9). Two files beside project.json say what a crash
// would otherwise lose:
//
//	autosave.json    the model after the latest edit, while it differs from
//	                 project.json (unsaved work). Save removes it.
//	recording.json   a record pass in progress: where it started and on which
//	                 tracks. The pass's end removes it. If it is still there when
//	                 the bundle opens, the pass never finished: its take files
//	                 are on disk but no clip refers to them.
//
// Take files written up to a crash have a WAV header that says the audio is 0
// bytes long (the writer fixes the sizes when it closes the file); RepairWAV
// sets them from the file's length.

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"
)

const (
	AutosaveName = "autosave.json"
	JournalName  = "recording.json"
)

// SaveAutosave writes p as the bundle's autosave, atomically.
func SaveAutosave(dir string, p *Project) error {
	if err := p.Validate(); err != nil {
		return err
	}
	b, err := json.Marshal(normalized(p.Clone()))
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, AutosaveName), b)
}

// OpenAutosave reads the bundle's autosave; nil, nil if there is none.
func OpenAutosave(dir string) (*Project, error) {
	b, err := os.ReadFile(filepath.Join(dir, AutosaveName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p := &Project{}
	if err := json.Unmarshal(b, p); err != nil {
		return nil, fmt.Errorf("%s: %w", AutosaveName, err)
	}
	normalized(p)
	if err := p.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", AutosaveName, err)
	}
	return p, nil
}

// RemoveAutosave deletes the bundle's autosave, if any.
func RemoveAutosave(dir string) error {
	if err := os.Remove(filepath.Join(dir, AutosaveName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Journal describes a record pass in progress.
type Journal struct {
	Started  time.Time `json:"started"`
	StartSec float64   `json:"startSec"` // timeline position the takes start at
	Tracks   []int64   `json:"tracks"`   // armed tracks with an audio input
}

func WriteJournal(dir string, j Journal) error {
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, JournalName), b)
}

// ReadJournal returns the unfinished pass's journal; nil, nil if there is none.
func ReadJournal(dir string) (*Journal, error) {
	b, err := os.ReadFile(filepath.Join(dir, JournalName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	j := &Journal{}
	if err := json.Unmarshal(b, j); err != nil {
		return nil, fmt.Errorf("%s: %w", JournalName, err)
	}
	return j, nil
}

func RemoveJournal(dir string) error {
	if err := os.Remove(filepath.Join(dir, JournalName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ErrNotWAV: the file is not a RIFF/WAVE file RepairWAV understands.
var ErrNotWAV = errors.New("not a WAV file")

// RepairWAV makes a WAV file's RIFF and data chunk sizes match what is on disk,
// dropping a trailing partial frame. It reports whether anything changed. The
// data chunk must be the last chunk, which is how recorders write.
func RepairWAV(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	size := fi.Size()
	head := make([]byte, 12)
	if _, err := io.ReadFull(f, head); err != nil || string(head[0:4]) != "RIFF" || string(head[8:12]) != "WAVE" {
		return false, ErrNotWAV
	}
	blockAlign := int64(0)
	for pos := int64(12); pos+8 <= size; {
		ch := make([]byte, 8)
		if _, err := f.ReadAt(ch, pos); err != nil {
			return false, err
		}
		id, n := string(ch[0:4]), int64(binary.LittleEndian.Uint32(ch[4:8]))
		switch id {
		case "fmt ":
			fmtb := make([]byte, 16)
			if _, err := f.ReadAt(fmtb, pos+8); err != nil {
				return false, err
			}
			blockAlign = int64(binary.LittleEndian.Uint16(fmtb[12:14]))
		case "data":
			if blockAlign <= 0 {
				return false, fmt.Errorf("%w: data before fmt", ErrNotWAV)
			}
			present := size - (pos + 8)
			present -= present % blockAlign
			if pos+present > math.MaxUint32 {
				return false, fmt.Errorf("%s: over 4 GB; RF64 repair is not supported", path)
			}
			changed := n != present
			if changed {
				if err := putU32(f, pos+4, uint32(present)); err != nil {
					return false, err
				}
			}
			end := pos + 8 + present
			riff := uint32(end - 8)
			if binary.LittleEndian.Uint32(head[4:8]) != riff {
				if err := putU32(f, 4, riff); err != nil {
					return false, err
				}
				changed = true
			}
			if end < size {
				if err := f.Truncate(end); err != nil {
					return false, err
				}
				changed = true
			}
			if changed {
				return true, f.Sync()
			}
			return false, nil
		}
		pos += 8 + n + n%2
	}
	return false, fmt.Errorf("%w: no data chunk", ErrNotWAV)
}

func putU32(f *os.File, at int64, v uint32) error {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, v)
	_, err := f.WriteAt(b, at)
	return err
}
