// Package plugins finds the installed AU effects and scans them (iss-hm0wkg6).
//
// Scanning a plugin runs its code, which can hang or crash, so each one is
// scanned in a child process (the daw binary with -scan-plugin) under a time
// limit. What a scan finds is cached in the user config dir: later starts scan
// only plugins that are new, and a plugin that crashed or timed out is not
// retried until a rescan is asked for.
package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"daw/engine"
)

// ScanFlag is the command-line flag that makes the daw a scan child:
//
//	daw -scan-plugin <format> <identifier>
//
// It prints the engine.ScannedPlugin as JSON, or exits non-zero with the reason.
const ScanFlag = "-scan-plugin"

// RunChild handles a ScanFlag command line; it reports false for any other.
// Call it first in main, on the main thread.
func RunChild(args []string) bool {
	if len(args) != 4 || args[1] != ScanFlag {
		return false
	}
	sp, err := engine.ScanPlugin(args[2], args[3])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if err := json.NewEncoder(os.Stdout).Encode(sp); err != nil {
		os.Exit(3)
	}
	os.Exit(0)
	return true
}

// cacheVersion changes when scans learn more (2: parameter value texts); an
// older cache is still used, and fully rescanned on the next Scan.
const cacheVersion = 2

// Cache is the scan results file.
type Cache struct {
	Version int                    `json:"version"`
	Plugins []engine.ScannedPlugin `json:"plugins"`
	Failed  map[string]string      `json:"failed,omitempty"` // identifier -> why
}

// Status is the scanner's state, for the UI.
type Status struct {
	Scanning bool   `json:"scanning"`
	Done     int    `json:"done"`
	Total    int    `json:"total"`
	Current  string `json:"current,omitempty"`
	Error    string `json:"error,omitempty"`
}

// Scanner scans plugins and keeps the cache.
type Scanner struct {
	Path     string                                                             // the cache file
	Exe      string                                                             // the binary to run as the scan child
	List     func() ([]string, error)                                           // installed identifiers (engine.ListPlugins)
	Timeout  time.Duration                                                      // per plugin
	Parallel int                                                                // children at once
	OnChange func([]engine.ScannedPlugin)                                       // after Load and after each scan
	OnStatus func(Status)                                                       // progress
	child    func(ctx context.Context, id string) (engine.ScannedPlugin, error) // tests swap it

	mu       sync.Mutex
	cache    Cache
	scanning bool
	stale    bool // the cache predates cacheVersion
}

// DefaultPath is the cache in the user config dir.
func DefaultPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "daw", "plugins.json")
}

// Load reads the cache (a missing file is an empty cache) and reports it.
func (s *Scanner) Load() error {
	s.mu.Lock()
	b, err := os.ReadFile(s.Path)
	if err == nil {
		err = json.Unmarshal(b, &s.cache)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	s.stale = len(s.cache.Plugins)+len(s.cache.Failed) > 0 && s.cache.Version != cacheVersion
	list := slices.Clone(s.cache.Plugins)
	s.mu.Unlock()
	if s.OnChange != nil {
		s.OnChange(list)
	}
	return err
}

// Plugins is the scanned plugins.
func (s *Scanner) Plugins() []engine.ScannedPlugin {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.cache.Plugins)
}

// Scan scans installed plugins not yet in the cache; all reruns every plugin,
// including ones that failed before. Uninstalled plugins leave the cache. A scan
// already running makes this a no-op.
func (s *Scanner) Scan(ctx context.Context, all bool) error {
	s.mu.Lock()
	if s.scanning {
		s.mu.Unlock()
		return nil
	}
	s.scanning = true
	all = all || s.stale
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.scanning = false
		s.mu.Unlock()
	}()

	ids, err := s.List()
	if err != nil {
		s.status(Status{Error: err.Error()})
		return err
	}
	s.mu.Lock()
	known := map[string]bool{}
	var keep []engine.ScannedPlugin
	for _, p := range s.cache.Plugins {
		if slices.Contains(ids, desc(p)) && !all {
			keep = append(keep, p)
			known[desc(p)] = true
		}
	}
	failed := map[string]string{}
	var todo []string
	for _, id := range ids {
		switch {
		case known[id]:
		case s.cache.Failed[id] != "" && !all:
			failed[id] = s.cache.Failed[id]
		default:
			todo = append(todo, id)
		}
	}
	s.cache = Cache{Version: cacheVersion, Plugins: keep, Failed: failed}
	s.mu.Unlock()

	st := Status{Scanning: true, Total: len(todo)}
	s.status(st)
	jobs := make(chan string)
	var wg sync.WaitGroup
	var smu sync.Mutex
	for range max(1, s.Parallel) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				smu.Lock()
				st.Current = id
				s.status(st)
				smu.Unlock()
				sp, err := s.scanOne(ctx, id)
				s.mu.Lock()
				if err != nil {
					s.cache.Failed[id] = err.Error()
					log.Printf("plugins: %s: %v", id, err)
				} else {
					s.cache.Plugins = append(s.cache.Plugins, sp)
				}
				s.mu.Unlock()
				smu.Lock()
				st.Done++
				s.status(st)
				smu.Unlock()
			}
		}()
	}
	for _, id := range todo {
		if ctx.Err() != nil {
			break
		}
		jobs <- id
	}
	close(jobs)
	wg.Wait()

	s.mu.Lock()
	slices.SortFunc(s.cache.Plugins, func(a, b engine.ScannedPlugin) int {
		return strings.Compare(strings.ToLower(a.Manufacturer+" "+a.Name), strings.ToLower(b.Manufacturer+" "+b.Name))
	})
	list := slices.Clone(s.cache.Plugins)
	err = s.save()
	if err == nil {
		s.stale = false
	}
	s.mu.Unlock()
	s.status(Status{Done: st.Done, Total: st.Total})
	if s.OnChange != nil {
		s.OnChange(list)
	}
	return err
}

// desc is what ListPlugins lists a scanned plugin as.
func desc(p engine.ScannedPlugin) string { return p.File }

func (s *Scanner) scanOne(ctx context.Context, id string) (engine.ScannedPlugin, error) {
	if s.child != nil {
		return s.child(ctx, id)
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, s.Exe, ScanFlag, "AudioUnit", id)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if cctx.Err() == context.DeadlineExceeded {
		return engine.ScannedPlugin{}, fmt.Errorf("timed out after %v (a plugin waiting for a dialog?)", timeout)
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if lines := strings.Split(msg, "\n"); len(lines) > 0 {
			msg = lines[len(lines)-1]
		}
		return engine.ScannedPlugin{}, fmt.Errorf("%v: %s", err, msg)
	}
	var sp engine.ScannedPlugin
	if err := json.Unmarshal(stdout.Bytes(), &sp); err != nil {
		return sp, fmt.Errorf("bad scan output: %w", err)
	}
	if sp.Identifier == "" || sp.Desc == "" || sp.File != id {
		return sp, errors.New("scan found no plugin")
	}
	return sp, nil
}

// save writes the cache atomically. s.mu held.
func (s *Scanner) save() error {
	if s.Path == "" {
		return nil
	}
	b, err := json.MarshalIndent(s.cache, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return err
	}
	tmp := s.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.Path)
}

func (s *Scanner) status(st Status) {
	if s.OnStatus != nil {
		s.OnStatus(st)
	}
}
