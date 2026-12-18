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
)

// JUCE's message thread on macOS is the Cocoa main run loop, so the main
// goroutine must stay on the OS main thread and pump it (engine.RunLoop).
func init() { runtime.LockOSThread() }

func main() {
	addr := flag.String("addr", "127.0.0.1:7777", "listen address")
	file := flag.String("file", "", "audio file to load on startup")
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
	srv := server.New(eng, poller, peaks.NewService(eng))

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	httpSrv := &http.Server{Handler: srv.Handler()}

	pollerDone := make(chan struct{})
	go func() { poller.Run(ctx); close(pollerDone) }()
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("http: %v", err)
		}
	}()

	// Everything below needs the message loop running, so it happens off-main.
	go func() {
		if *bufferSize > 0 {
			if err := eng.ConfigureDevice(*bufferSize, 0); err != nil {
				log.Printf("buffer size %d: %v", *bufferSize, err)
			}
		}
		if name, err := eng.DeviceName(); err == nil {
			srv.SetDevice(name)
			log.Printf("audio device: %s", name)
		}
		if *file != "" {
			if err := srv.Load(*file); err != nil {
				log.Printf("load %s: %v", *file, err)
			}
		}
		fmt.Printf("daw listening on http://%s\n", ln.Addr())
	}()

	if *statsEvery > 0 {
		go func() {
			t := time.NewTicker(*statsEvery)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					log.Printf("stats: %+v", srv.Stats())
				}
			}
		}()
	}

	go func() {
		<-ctx.Done()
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
