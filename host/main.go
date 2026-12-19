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
	"runtime"
	"syscall"
	"time"

	"daw/engine"
	"daw/meters"
	"daw/peaks"
	"daw/server"
	"daw/session"
)

// JUCE's message thread on macOS is the Cocoa main run loop, so the main
// goroutine must stay on the OS main thread and pump it (engine.RunLoop).
func init() { runtime.LockOSThread() }

func main() {
	addr := flag.String("addr", "127.0.0.1:7777", "listen address")
	projectDir := flag.String("project", "", "project bundle (.dawproj) to open on startup")
	file := flag.String("file", "", "audio file to import into the startup project")
	bufferSize := flag.Int("buffer", 128, "audio buffer size in samples (0 = device default)")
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
		if *bufferSize > 0 {
			if err := eng.ConfigureDevice(*bufferSize, 0); err != nil {
				log.Printf("buffer size %d: %v", *bufferSize, err)
			}
		}
		sess, err := session.New(eng)
		if err != nil {
			log.Printf("session: %v", err)
			stop()
			return
		}
		srv = server.New(eng, sess, poller, peaks.NewService(eng))
		httpSrv.Handler = srv.Handler()
		if name, err := eng.DeviceName(); err == nil {
			srv.SetDevice(name)
			log.Printf("audio device: %s", name)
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
		_ = eng.Stop()
		engine.Quit()
	}()

	engine.RunLoop() // blocks on the main thread until Quit
	stop()           // in case the loop ended for another reason
	<-pollerDone     // nothing may read the engine once it is destroyed
	eng.Destroy()
}
