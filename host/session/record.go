package session

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"daw/engine"
	"daw/project"
)

// Recording, session side. The engine records armed tracks into the bundle's
// audio/ directory; when the pass is over, its takes become clips in one
// undoable "Record" edit, each on top of what it was recorded over (que-smwjfjd).
// While a pass runs, commands that would disturb it are refused (whileRecording).

// record starts a record pass at the current position. With nothing armed and
// exactly one track that has an audio input, it arms that track first.
func (s *Session) record() error {
	if s.info.Recording {
		return nil
	}
	armedAudio := false
	var withAudio []int64
	for _, t := range s.model.Tracks {
		if t.Input != nil && t.Input.Kind == project.InputAudio {
			withAudio = append(withAudio, t.ID)
			armedAudio = armedAudio || s.armed[t.ID]
		}
	}
	if !armedAudio {
		switch {
		case len(withAudio) == 0:
			return errors.New("record: choose an audio input for a track first (the menu next to its name)")
		case len(withAudio) > 1:
			return errors.New("record: arm the tracks to record (the red ● next to M and S)")
		}
		if err := s.arm(withAudio[0], true); err != nil {
			return err
		}
	}
	dir := filepath.Join(s.info.Path, project.AudioDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := s.eng.SetRecordFolder(dir); err != nil {
		return err
	}
	// The tracks this pass records onto must be on disk if the daw dies mid-take.
	if err := s.flushAutosaveLocked(); err != nil {
		return fmt.Errorf("record: autosave: %w", err)
	}
	startSec, err := s.eng.Record()
	if err != nil {
		return err
	}
	j := project.Journal{Started: time.Now(), StartSec: startSec}
	for _, id := range withAudio {
		if s.armed[id] {
			j.Tracks = append(j.Tracks, id)
		}
	}
	if err := project.WriteJournal(s.info.Path, j); err != nil {
		log.Printf("record: journal: %v (a crash now would lose this take)", err)
	}
	s.recordDir, s.takes = dir, nil
	s.info.Recording, s.info.RecordError = true, ""
	s.recording.Store(true)
	s.publishInfo()
	return nil
}

// Recording reports whether a record pass is running.
func (s *Session) Recording() bool { return s.recording.Load() }

// WatchRecording polls the engine while a pass runs and turns its takes into
// clips when it ends. Run it for the session's lifetime.
func (s *Session) WatchRecording(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if s.recording.Load() {
				if err := s.pollRecording(); err != nil {
					log.Printf("recording: %v", err)
				}
			}
		}
	}
}

// pollRecording collects finished takes; once the engine says the pass is
// over, it adds them all as one edit and ends the session's recording state.
func (s *Session) pollRecording() error {
	st, err := s.eng.PollRecording() // hops to the engine's thread: not under s.mu
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.info.Recording {
		return nil
	}
	s.takes = append(s.takes, st.Takes...)
	if st.Recording {
		return nil
	}
	takes := s.takes
	s.takes = nil
	s.info.Recording = false
	if st.Interrupted {
		s.info.RecordError = "Recording stopped on its own (an audio or MIDI device changed); the take may be lost."
		log.Printf("recording: pass interrupted, %d takes kept", len(takes))
	}
	s.recording.Store(false)
	_ = s.eng.SetLooping(s.info.Looping) // the engine turned it off for the pass
	defer func() {
		if err := project.RemoveJournal(s.info.Path); err != nil {
			log.Printf("record: %v", err)
		}
	}()
	if len(takes) == 0 {
		s.publishInfo()
		return nil
	}
	if err := s.addTakes(takes); err != nil {
		s.publishInfo()
		return fmt.Errorf("adding %d takes: %w", len(takes), err)
	}
	return nil
}

// addTakes adds each take as a clip on its track, newest on top, in one edit.
func (s *Session) addTakes(takes []engine.Take) error {
	var errs []error
	err := s.edit("Record", "", func(p *project.Project) error {
		for _, tk := range takes {
			t, _ := p.Track(tk.TrackID)
			if t == nil {
				errs = append(errs, fmt.Errorf("take %s: no track %d", tk.Path, tk.TrackID))
				continue
			}
			if filepath.Dir(tk.Path) != s.recordDir {
				errs = append(errs, fmt.Errorf("take %s is not in %s", tk.Path, s.recordDir))
				continue
			}
			source := project.AudioDir + "/" + filepath.Base(tk.Path)
			if err := project.CheckSource(source); err != nil {
				errs = append(errs, err)
				continue
			}
			cl := project.Clip{
				ID: p.NewID(), Name: takeName(t), Source: source,
				Start: tk.Start, Offset: tk.Offset, Length: tk.Length,
			}
			cl.Layer = cl.ID
			t.Clips = append(t.Clips, cl)
		}
		return nil
	})
	return errors.Join(append(errs, err)...)
}

// takeName names a track's next take: "<track> take <n>".
func takeName(t *project.Track) string {
	n := 1
	for _, c := range t.Clips {
		if strings.HasPrefix(filepath.Base(c.Source), "take-") {
			n++
		}
	}
	return fmt.Sprintf("%s take %d", t.Name, n)
}
