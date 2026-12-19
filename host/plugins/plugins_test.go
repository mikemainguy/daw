package plugins

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"daw/engine"
)

func fakePlugin(id string) engine.ScannedPlugin {
	return engine.ScannedPlugin{Identifier: "AudioUnit-" + id, File: id, Name: id, Desc: "<PLUGIN/>"}
}

// TestScanner: only new plugins are scanned; failures are remembered and not
// retried until a full rescan; uninstalled plugins leave the cache; the cache
// survives a restart.
func TestScanner(t *testing.T) {
	installed := []string{"a", "b", "crash"}
	var scans atomic.Int32
	var got []engine.ScannedPlugin
	newScanner := func() *Scanner {
		return &Scanner{
			List:     func() ([]string, error) { return installed, nil },
			Parallel: 2,
			OnChange: func(l []engine.ScannedPlugin) { got = l },
			child: func(_ context.Context, id string) (engine.ScannedPlugin, error) {
				scans.Add(1)
				if id == "crash" {
					return engine.ScannedPlugin{}, errors.New("signal: segmentation fault")
				}
				return fakePlugin(id), nil
			},
		}
	}
	s := newScanner()
	path := filepath.Join(t.TempDir(), "plugins.json")
	s.Path = path
	if err := s.Scan(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if scans.Load() != 3 || len(got) != 2 || s.cache.Failed["crash"] == "" {
		t.Fatalf("first scan: %d scans, %v, failed %v", scans.Load(), got, s.cache.Failed)
	}

	installed = []string{"a", "crash", "c"} // b removed, c added
	s2 := newScanner()
	s2.Path = path
	if err := s2.Load(); err != nil || len(got) != 2 {
		t.Fatalf("load: %v %v", err, got)
	}
	scans.Store(0)
	if err := s2.Scan(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	names := func() (n []string) {
		for _, p := range got {
			n = append(n, p.Name)
		}
		return
	}
	if scans.Load() != 1 || !slices.Equal(names(), []string{"a", "c"}) {
		t.Fatalf("second scan: %d scans (want only c), plugins %v", scans.Load(), names())
	}
	scans.Store(0)
	if err := s2.Scan(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if scans.Load() != 3 {
		t.Fatalf("full rescan: %d scans, want 3 (the crash retried)", scans.Load())
	}
}

// TestStaleCache: a cache from an older daw still loads (its plugins work
// meanwhile) and the next scan redoes every plugin.
func TestStaleCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plugins.json")
	var scans atomic.Int32
	mk := func() *Scanner {
		return &Scanner{Path: path, List: func() ([]string, error) { return []string{"a"}, nil },
			child: func(_ context.Context, id string) (engine.ScannedPlugin, error) {
				scans.Add(1)
				return fakePlugin(id), nil
			}}
	}
	s := mk()
	s.cache = Cache{Version: 1, Plugins: []engine.ScannedPlugin{fakePlugin("a")}}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	s = mk()
	var loaded []engine.ScannedPlugin
	s.OnChange = func(l []engine.ScannedPlugin) { loaded = l }
	if err := s.Load(); err != nil || len(loaded) != 1 {
		t.Fatalf("stale cache load: %v %v", err, loaded)
	}
	if err := s.Scan(context.Background(), false); err != nil || scans.Load() != 1 {
		t.Fatalf("stale cache: %d scans, want 1 (%v)", scans.Load(), err)
	}
	s = mk()
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	if err := s.Scan(context.Background(), false); err != nil || scans.Load() != 1 {
		t.Fatalf("fresh cache rescanned: %d scans", scans.Load())
	}
}
