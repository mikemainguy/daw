package session

// Crash safety (iss-4htgmd9). Plugins run in-process (que-sgsse3s), so the daw
// can die at any moment; this makes that cost seconds, not a session:
//
//   - Autosave: shortly after every edit, the model goes to the bundle's
//     autosave.json; saving (or undoing back to the saved state) removes it.
//     project.json is only ever written by Save, so Save keeps its meaning.
//   - Record journal: a pass writes recording.json when it starts and removes it
//     when its takes are clips. Takes are written to disk as they record.
//   - Recovery: opening a bundle that still has either file applies the autosave
//     as one undoable edit and adds the unfinished pass's takes (headers repaired)
//     as another, then says so in Info.Notice.
//   - Last session: a small state file names the open bundle, so a restart
//     without -project reopens it when it has something to recover.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"daw/project"
)

// autosaveDelay batches a burst of edits (a knob drag) into one write.
const autosaveDelay = 500 * time.Millisecond

// autosaveLater schedules an autosave. s.mu held.
func (s *Session) autosaveLater() {
	if s.autoTimer == nil {
		s.autoTimer = time.AfterFunc(autosaveDelay, func() {
			if err := s.FlushAutosave(); err != nil {
				log.Printf("autosave: %v", err)
			}
		})
	}
}

// FlushAutosave writes (or removes) the autosave now. Call on shutdown.
func (s *Session) FlushAutosave() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flushAutosaveLocked()
}

func (s *Session) flushAutosaveLocked() error {
	if s.autoTimer != nil {
		s.autoTimer.Stop()
		s.autoTimer = nil
	}
	if s.info.Path == "" || s.model == nil {
		return nil
	}
	if s.model == s.saved {
		return project.RemoveAutosave(s.info.Path)
	}
	return project.SaveAutosave(s.info.Path, s.withPluginStates(s.model))
}

// lastSession is the state file's content.
type lastSession struct {
	Bundle   string `json:"bundle"`
	Untitled bool   `json:"untitled,omitempty"`
}

// SetStatePath names the file that remembers the open bundle across restarts
// (e.g. the user config dir's daw/session.json). "" turns it off. Call
// RecoverLast next: the file is first written when it has been read.
func (s *Session) SetStatePath(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statePath = path
}

// RememberOpen records the open bundle in the state file now.
func (s *Session) RememberOpen() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writeStateLocked()
}

func (s *Session) writeStateLocked() {
	if s.statePath == "" || s.info.Path == "" {
		return
	}
	b, _ := json.Marshal(lastSession{Bundle: s.info.Path, Untitled: s.info.Untitled})
	if err := os.MkdirAll(filepath.Dir(s.statePath), 0o755); err == nil {
		err = os.WriteFile(s.statePath, b, 0o644)
	}
}

// RecoverLast reopens the bundle that was open when the daw last stopped, if it
// has unsaved changes or an unfinished recording; otherwise it changes nothing.
// It reports whether it reopened anything.
func (s *Session) RecoverLast() (ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.statePath == "" {
		return false, nil
	}
	defer func() {
		if !ok {
			s.writeStateLocked() // now the open bundle is the one to remember
		}
	}()
	b, err := os.ReadFile(s.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var last lastSession
	if err := json.Unmarshal(b, &last); err != nil || last.Bundle == "" || last.Bundle == s.info.Path {
		return false, nil
	}
	if _, err := os.Stat(filepath.Join(last.Bundle, project.FileName)); err != nil {
		return false, nil // moved or deleted since
	}
	if !hasRecovery(last.Bundle) {
		if last.Untitled {
			removeUntitled(last.Bundle) // an untouched scratch project: nothing to keep
		}
		return false, nil
	}
	if err := s.openBundle(last.Bundle, last.Untitled); err != nil {
		return false, err
	}
	return true, nil
}

func hasRecovery(dir string) bool {
	for _, name := range []string{project.AutosaveName, project.JournalName} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

// openBundle opens dir and recovers what a crash left there. s.mu held.
func (s *Session) openBundle(dir string, untitled bool) error {
	p, err := project.Open(dir)
	if err != nil {
		return err // includes *project.MissingAudioError; relinking is future work
	}
	if err := s.install(p, dir, untitled); err != nil {
		return err
	}
	s.recover()
	return nil
}

// recover applies the bundle's autosave and adds an unfinished pass's takes,
// each as one undoable edit. s.mu held; the project was just installed.
func (s *Session) recover() {
	dir := s.info.Path
	var notes []string
	if a, err := project.OpenAutosave(dir); err != nil {
		notes = append(notes, "Unsaved changes could not be recovered ("+err.Error()+").")
	} else if a != nil {
		err := s.edit("Recover Unsaved Changes", "", func(p *project.Project) error {
			*p = *a
			return nil
		})
		if err != nil {
			notes = append(notes, "Unsaved changes could not be recovered ("+err.Error()+").")
		} else {
			notes = append(notes, "Recovered unsaved changes from when the daw last stopped.")
		}
	}
	if j, err := project.ReadJournal(dir); err != nil {
		notes = append(notes, "An unfinished recording could not be read ("+err.Error()+").")
	} else if j != nil {
		n, err := s.recoverTakes(*j)
		switch {
		case err != nil:
			notes = append(notes, fmt.Sprintf("Recovered %d takes from an unfinished recording; some failed (%v).", n, err))
		case n > 0:
			notes = append(notes, fmt.Sprintf("Recovered %d %s from a recording that was cut off.", n, plural(n, "take", "takes")))
		}
		if err := project.RemoveJournal(dir); err != nil {
			log.Printf("recovery: %v", err)
		}
	}
	if len(notes) > 0 {
		s.info.Notice = strings.Join(notes, " ")
		log.Printf("recovery: %s", s.info.Notice)
		s.publishInfo()
	}
	if err := s.flushAutosaveLocked(); err != nil {
		log.Printf("autosave: %v", err)
	}
}

var takeFile = regexp.MustCompile(`^take-.*-t(\d+)\.wav$`)

// recoverTakes adds the take files of an unfinished pass as clips, in one edit.
func (s *Session) recoverTakes(j project.Journal) (int, error) {
	audioDir := filepath.Join(s.info.Path, project.AudioDir)
	entries, err := os.ReadDir(audioDir)
	if err != nil {
		return 0, err
	}
	used := map[string]bool{}
	for _, src := range s.model.Sources() {
		used[src] = true
	}
	type found struct {
		track  int64
		source string
		length float64
	}
	var takes []found
	var errs []error
	for _, e := range entries {
		m := takeFile.FindStringSubmatch(e.Name())
		if m == nil || e.IsDir() {
			continue
		}
		id, _ := strconv.ParseInt(m[1], 10, 64)
		source := project.AudioDir + "/" + e.Name()
		fi, err := e.Info()
		if err != nil || used[source] || !slices.Contains(j.Tracks, id) || fi.ModTime().Before(j.Started.Add(-2*time.Second)) {
			continue
		}
		path := filepath.Join(audioDir, e.Name())
		if _, err := s.repairTake(path); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", e.Name(), err))
			continue
		}
		info, err := s.eng.AudioFileInfo(path)
		if err != nil || info.LengthSec <= 0 {
			if err == nil {
				err = errors.New("no audio")
			}
			errs = append(errs, fmt.Errorf("%s: %w", e.Name(), err))
			continue
		}
		takes = append(takes, found{id, source, info.LengthSec})
	}
	if len(takes) == 0 {
		return 0, errors.Join(errs...)
	}
	n := 0
	err = s.edit("Recover Takes", "", func(p *project.Project) error {
		n = 0
		for _, tk := range takes {
			t, _ := p.Track(tk.track)
			if t == nil {
				continue // the track is gone (the autosave predates it)
			}
			cl := project.Clip{ID: p.NewID(), Name: takeName(t) + " (recovered)", Source: tk.source,
				Start: j.StartSec, Length: tk.length}
			cl.Layer = cl.ID
			t.Clips = append(t.Clips, cl)
			n++
		}
		return nil
	})
	if err != nil {
		return 0, errors.Join(append(errs, err)...)
	}
	return n, errors.Join(errs...)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
