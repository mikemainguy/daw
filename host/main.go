// Command daw is the single-binary host: C++ engine (CGo) + embedded SPA + HTTP/WS.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"daw/audiodev"
	"daw/engine"
	"daw/meters"
	"daw/peaks"
	"daw/plugins"
	"daw/project"
	"daw/server"
	"daw/session"
)

// JUCE's message thread on macOS is the Cocoa main run loop, so the main
// goroutine must stay on the OS main thread and pump it (engine.RunLoop).
func init() { runtime.LockOSThread() }

func main() {
	// A plugin scan child (iss-hm0wkg6) does that one job and exits.
	if plugins.RunChild(os.Args) {
		return
	}
	addr := flag.String("addr", "127.0.0.1:7777", "listen address")
	projectDir := flag.String("project", "", "project bundle (.dawproj) to open on startup")
	file := flag.String("file", "", "audio file to import into the startup project")
	bufferSize := flag.Int("buffer", 128, "audio buffer size in samples unless your settings or the project say otherwise (0 = device default)")
	settingsPath := flag.String("settings", "", "user settings file (default: the user config dir's daw/settings.json)")
	statsEvery := flag.Duration("stats", 0, "log measurement stats at this interval (0 = off)")
	flag.Parse()

	eng, err := engine.New()
	if err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	poller := meters.NewPoller(eng, 16*time.Millisecond)
	var srv *server.Server
	var sessRef *session.Session // for the shutdown flush; set once ready

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	httpSrv := &http.Server{}

	pollerDone := make(chan struct{})
	go func() { poller.Run(ctx); close(pollerDone) }()

	// Everything below needs the message loop running, so it happens off-main.
	ready := make(chan struct{})
	go func() {
		defer close(ready)
		if *settingsPath == "" {
			p, err := audiodev.DefaultSettingsPath()
			if err != nil {
				log.Printf("settings: %v", err)
				stop()
				return
			}
			*settingsPath = p
		}
		devices, err := audiodev.New(eng, *settingsPath, project.Audio{BufferSize: *bufferSize})
		if err != nil {
			log.Printf("settings: %v (using defaults)", err)
		}
		if err := devices.Apply(); err != nil {
			log.Printf("audio device: %v", err)
		}
		sess, err := session.New(eng)
		if err != nil {
			log.Printf("session: %v", err)
			stop()
			return
		}
		sessRef = sess
		srv = server.New(eng, sess, poller, peaks.NewService(eng))
		httpSrv.Handler = srv.Handler()
		srv.SetAudio(devices)
		devices.SetListener(func(st audiodev.State) {
			srv.SetAudioState(st)
			sess.SetBuiltInOutput(audiodev.IsBuiltInSpeakers(st.Current.Output))
			in := strings.Join(append([]string{st.Current.Input}, st.Current.ExtraInputs...), ", ")
			log.Printf("audio device: %s: %s (in: %s) %.0f Hz / %d", st.Current.Type, st.Current.Output,
				in, st.Current.SampleRate, st.Current.BufferSize)
			for _, w := range st.Warnings {
				log.Printf("audio device: %s", w)
			}
		})
		sess.SetAudioHook(func(a *project.Audio) { _ = devices.SetProject(a) })
		sess.SetInputsHook(func(devs []string) { _ = devices.SetTrackInputs(devs) })
		// AU effects: what earlier scans found loads now, before any project, so
		// its plugin effects play; new plugins are scanned in the background.
		scanner := &plugins.Scanner{
			Path:     filepath.Join(filepath.Dir(*settingsPath), "plugins.json"),
			List:     eng.ListPlugins,
			Timeout:  30 * time.Second,
			Parallel: 4,
			OnChange: func(l []engine.ScannedPlugin) {
				if err := sess.SetPlugins(l); err != nil {
					log.Printf("plugins: %v", err)
				}
			},
			OnStatus: func(st plugins.Status) {
				msg := ""
				if st.Scanning {
					msg = fmt.Sprintf("Scanning plugins %d/%d", st.Done, st.Total)
				}
				sess.SetPluginScan(msg)
			},
		}
		if exe, err := os.Executable(); err == nil {
			scanner.Exe = exe
		}
		if err := scanner.Load(); err != nil {
			log.Printf("plugins: %v", err)
		}
		rescan := func(all bool) {
			if err := scanner.Scan(ctx, all); err != nil {
				log.Printf("plugins: %v", err)
			}
			log.Printf("plugins: %d effects available", len(scanner.Plugins()))
		}
		srv.SetRescan(func() { go rescan(true) })
		go rescan(false)
		// Crash safety: remember the open bundle; with no project named, reopen the
		// last one if it holds unsaved changes or a cut-off recording.
		sess.SetStatePath(filepath.Join(filepath.Dir(*settingsPath), "session.json"))
		if *projectDir == "" && *file == "" {
			if ok, err := sess.RecoverLast(); err != nil {
				log.Printf("recovery: %v", err)
			} else if ok {
				log.Printf("recovery: reopened %s", sess.Snapshot().Info.Path)
			}
		} else {
			defer sess.RememberOpen() // after the named project or import below
		}
		if *projectDir != "" {
			if _, err := sess.Apply(session.Command{Type: "openProject", Path: *projectDir}); err != nil {
				log.Printf("open %s: %v", *projectDir, err)
			}
		}
		if *file != "" {
			if _, err := sess.Apply(session.Command{Type: "importAudio", Path: *file}); err != nil {
				log.Printf("import %s: %v", *file, err)
			}
		}
		go srv.WatchInputs(ctx, eng, 250*time.Millisecond)
		go sess.WatchRecording(ctx, 100*time.Millisecond)
		go sess.WatchEffectWindows(ctx, 250*time.Millisecond)
		go func() {
			if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("http: %v", err)
			}
		}()
		fmt.Printf("daw listening on http://%s\n", ln.Addr())
	}()

	if *statsEvery > 0 {
		go func() {
			<-ready
			t := time.NewTicker(*statsEvery)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if srv != nil {
						log.Printf("stats: %+v", srv.Stats())
					}
				}
			}
		}()
	}

	go func() {
		<-ctx.Done()
		<-ready
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
		if sessRef != nil {
			// Unsaved work survives quitting (Ctrl-C) too: the next start recovers it.
			if err := sessRef.FlushAutosave(); err != nil {
				log.Printf("autosave: %v", err)
			}
		}
		_ = eng.Stop()
		engine.Quit()
	}()

	engine.RunLoop() // blocks on the main thread until Quit
	stop()           // in case the loop ended for another reason
	<-pollerDone     // nothing may read the engine once it is destroyed
	eng.Destroy()
}
