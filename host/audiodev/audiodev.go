// Package audiodev chooses the audio device. Preferences come in layers, field
// by field:
//
//	project override (project.json "audio")  →  user default (settings.json)  →  base (flags)  →  system default
//
// A layer naming a device that is not connected is skipped for that field, with
// a warning; if the resolved device then fails to open, the user default alone
// and finally the system default are tried. The engine never knows about layers.
package audiodev

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"daw/engine"
	"daw/project"
)

// Engine is the part of the engine bridge this package drives.
type Engine interface {
	Devices() ([]engine.DeviceType, error)
	CurrentDevice() (engine.DeviceInfo, error)
	OpenDevice(engine.DeviceSetup) error
}

// Settings is the per-user settings file.
type Settings struct {
	Audio project.Audio `json:"audio"`
}

// DefaultSettingsPath is ~/Library/Application Support/daw/settings.json on macOS.
func DefaultSettingsPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "daw", "settings.json"), nil
}

// LoadSettings reads path; a missing file is empty settings.
func LoadSettings(path string) (Settings, error) {
	var s Settings
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("%s: %w", path, err)
	}
	return s, s.Audio.Validate()
}

// SaveSettings writes path atomically.
func SaveSettings(path string, s Settings) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".settings-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(append(b, '\n'))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// State is what clients show: the open device, what could be chosen, each
// layer's preference, and why the result differs from what was asked, if it does.
type State struct {
	Current   engine.DeviceInfo   `json:"current"`
	Available []engine.DeviceType `json:"available"`
	User      project.Audio       `json:"user"`
	Project   *project.Audio      `json:"project"` // nil: no project override
	Warnings  []string            `json:"warnings"`
}

// Manager owns the device choice. Safe for concurrent use.
type Manager struct {
	eng  Engine
	path string
	base project.Audio

	mu       sync.Mutex
	user     project.Audio
	proj     *project.Audio
	state    State
	listener func(State)
}

// New loads the user's settings from settingsPath. base holds defaults below the
// user's (e.g. a -buffer flag). Call Apply to open the device.
func New(eng Engine, settingsPath string, base project.Audio) (*Manager, error) {
	s, err := LoadSettings(settingsPath)
	m := &Manager{eng: eng, path: settingsPath, base: base, user: s.Audio}
	return m, err
}

// SetListener receives the state after every change. Called with the manager's
// lock held: keep it quick.
func (m *Manager) SetListener(l func(State)) {
	m.mu.Lock()
	m.listener = l
	m.mu.Unlock()
}

// State returns the current state.
func (m *Manager) State() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

// Apply (re)opens the device from the current layers.
func (m *Manager) Apply() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.applyLocked()
}

// SetUser saves a new user default and applies it.
func (m *Manager) SetUser(a project.Audio) error {
	if err := a.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := SaveSettings(m.path, Settings{Audio: a}); err != nil {
		return err
	}
	m.user = a
	return m.applyLocked()
}

// SetProject applies a project's override (nil for none). Not saved here: it is
// part of the project model.
func (m *Manager) SetProject(a *project.Audio) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a != nil {
		c := *a
		a = &c
	}
	m.proj = a
	return m.applyLocked()
}

// Rescan refreshes the device list (e.g. after plugging something in) and, if
// the open device is no longer what the layers ask for, reopens.
func (m *Manager) Rescan() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.applyLocked()
}

func (m *Manager) applyLocked() error {
	avail, err := m.eng.Devices()
	if err != nil {
		return err
	}
	var warnings []string
	want, w := resolve(avail, m.base, m.user, m.proj)
	warnings = append(warnings, w...)

	cur, _ := m.eng.CurrentDevice()
	var openErr error
	if !satisfies(cur, want, avail) {
		openErr = m.eng.OpenDevice(want)
		if openErr != nil {
			warnings = append(warnings, fmt.Sprintf("could not open %s: %v", describe(want, avail), openErr))
			// The user default alone, then the system default.
			fallbacks := []engine.DeviceSetup{}
			if m.proj != nil {
				u, _ := resolve(avail, m.base, m.user, nil)
				fallbacks = append(fallbacks, u)
			}
			fallbacks = append(fallbacks, engine.DeviceSetup{BufferSize: m.base.BufferSize})
			for _, fb := range fallbacks {
				if fb == want {
					continue
				}
				if err := m.eng.OpenDevice(fb); err == nil {
					warnings = append(warnings, "using "+describe(fb, avail)+" instead")
					openErr = nil
					break
				}
			}
		}
	}
	cur, _ = m.eng.CurrentDevice()
	m.state = State{Current: cur, Available: avail, User: m.user, Project: m.proj, Warnings: warnings}
	if m.listener != nil {
		m.listener(m.state)
	}
	return openErr
}

// resolve merges the layers into a setup, skipping (with a warning) any device
// name the chosen driver does not offer.
func resolve(avail []engine.DeviceType, base, user project.Audio, proj *project.Audio) (engine.DeviceSetup, []string) {
	layers := []struct {
		name string
		a    project.Audio
	}{{"base", base}, {"your default", user}}
	if proj != nil {
		layers = append(layers, struct {
			name string
			a    project.Audio
		}{"the project", *proj})
	}
	var warnings []string
	var d engine.DeviceSetup

	// Driver first: device names only mean something within one.
	for _, l := range layers {
		if l.a.Type == "" {
			continue
		}
		if findType(avail, l.a.Type) == nil {
			warnings = append(warnings, fmt.Sprintf("%s asks for driver %q, which is not available", l.name, l.a.Type))
			continue
		}
		d.Type = l.a.Type
	}
	t := findType(avail, d.Type)
	if t == nil && len(avail) > 0 {
		t = &avail[0]
	}
	for _, l := range layers {
		if l.a.Input != "" {
			if l.a.Input == engine.NoInput || (t != nil && slices.Contains(t.Inputs, l.a.Input)) {
				d.Input = l.a.Input
			} else {
				warnings = append(warnings, fmt.Sprintf("%s asks for input %q, which is not connected", l.name, l.a.Input))
			}
		}
		if l.a.Output != "" {
			if t != nil && slices.Contains(t.Outputs, l.a.Output) {
				d.Output = l.a.Output
			} else {
				warnings = append(warnings, fmt.Sprintf("%s asks for output %q, which is not connected", l.name, l.a.Output))
			}
		}
		if l.a.SampleRate != 0 {
			d.SampleRate = l.a.SampleRate
		}
		if l.a.BufferSize != 0 {
			d.BufferSize = l.a.BufferSize
		}
	}
	return d, warnings
}

func findType(avail []engine.DeviceType, name string) *engine.DeviceType {
	for i := range avail {
		if avail[i].Type == name {
			return &avail[i]
		}
	}
	return nil
}

// concrete fills in the system defaults a setup leaves empty.
func concrete(d engine.DeviceSetup, avail []engine.DeviceType, curType string) engine.DeviceSetup {
	if d.Type == "" {
		d.Type = curType
	}
	if t := findType(avail, d.Type); t != nil {
		if d.Input == "" {
			d.Input = t.DefaultInput
		}
		if d.Output == "" {
			d.Output = t.DefaultOutput
		}
	}
	if d.Input == engine.NoInput {
		d.Input = ""
	}
	return d
}

// satisfies reports whether the open device already is what d asks for, so an
// unchanged preference does not interrupt audio.
func satisfies(cur engine.DeviceInfo, d engine.DeviceSetup, avail []engine.DeviceType) bool {
	if cur.Output == "" {
		return false
	}
	c := concrete(d, avail, cur.Type)
	return c.Type == cur.Type && c.Input == cur.Input && c.Output == cur.Output &&
		(d.SampleRate == 0 || d.SampleRate == cur.SampleRate) &&
		(d.BufferSize == 0 || d.BufferSize == cur.BufferSize)
}

func describe(d engine.DeviceSetup, avail []engine.DeviceType) string {
	c := concrete(d, avail, d.Type)
	s := c.Output
	if s == "" {
		s = "the system default output"
	}
	if c.Input != "" && c.Input != c.Output {
		s += " with input " + c.Input
	}
	return s
}

// IsBuiltInSpeakers reports whether an output device is the computer's own
// speakers, where monitoring a microphone live would feed back.
func IsBuiltInSpeakers(output string) bool {
	o := strings.ToLower(output)
	if !strings.Contains(o, "speaker") {
		return false
	}
	for _, m := range []string{"macbook", "imac", "mac mini", "mac studio", "mac pro", "built-in", "studio display"} {
		if strings.Contains(o, m) {
			return true
		}
	}
	return false
}
