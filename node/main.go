package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"
	"yamanode/lib/node"
	"yamanode/lib/portwatch"
	"yamanode/lib/settings"

	"gitlab.com/gomidi/midi/v2"
)

func main() {
	a, err := setup()
	if err != nil {
		log.Fatal(err)
	}

	ctx, unhook := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer unhook()

	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()

	watch := a.watcher()
	autoRestart := setupAutoRestart(a.config, watch)
	go watch.Run(watchCtx)

	recOpts := a.config.MidiDevice.Recording.RecorderOptions()
	n, err := node.New(a.out, a.in, recOpts, a.config.HttpConfig, watch)
	if err != nil {
		a.shutdown(nil)
		log.Fatal(err)
	}

	served := make(chan error, 1)
	var restart <-chan struct{} // nil without HTTP: never fires
	if n != nil {
		go func() { served <- n.Start() }()
		restart = n.Restarts()
	}

	// OK
	log.Println("Node Ready")

	// shuts down as for SIGTERM, except uploads are canceled, then runs again
	restartNow := func() {
		unhook()
		log.Println("restarting (Ctrl-C to abort)")
		stopWatch()
		if n != nil {
			n.CancelUploads()
		}
		a.shutdown(n)
		err := reexec()
		log.Fatalf("restart: %v", err) // only reached if exec failed
	}

	select {
	case <-ctx.Done():
		unhook() // default signal handling again: a second Ctrl-C kills at once
		log.Println("shutting down (Ctrl-C again to force)")
	case <-restart:
		restartNow()
	case <-autoRestart:
		restartNow()
	case err := <-served: // e.g. the port was taken
		log.Printf("http server stopped: %v", err)
		a.shutdown(n)
		os.Exit(1) // a failure, so a supervisor (systemd) sees it
	}
	stopWatch()
	a.shutdown(n)
}

func setupAutoRestart(cfg settings.Config, watch *portwatch.Watcher) (ch chan struct{}) {
	ch = make(chan struct{}, 1) // POST /restart has its own
	if !cfg.Main.AutoRestart {
		return
	}

	match := cfg.Driver.PortName // direct: wait for the device's port
	if cfg.Main.Runtime != settings.Direct {
		match = "" // the runtime makes its port: restarting relaunches it
	}
	watch.AutoRestart(match, func() {
		select {
		case ch <- struct{}{}:
		default:
		}
	})
	return
}

// replaces this process with a fresh run of the same binary: same pid (systemd
// and docker keep tracking it), args, environment, working directory and
// stdio. Everything else Go opened is close-on-exec. Returns only on failure
func reexec() error {
	exe, err := os.Executable() // the new binary, if it was replaced on disk
	if err != nil {
		return err
	}
	return syscall.Exec(exe, os.Args, os.Environ())
}

// order: HTTP, player (notes released), a running recording (saved), then the
// MIDI runtime and driver
func (a *app) shutdown(n node.EdgeNode) {
	if n != nil {
		httpCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := n.Stop(httpCtx); err != nil && !errors.Is(err, node.ErrNodeUnstarted) {
			log.Printf("shutdown: http: %v", err)
		}
		cancel()
	}
	if err := a.stopRuntime(); err != nil {
		log.Printf("shutdown: runtime: %v", err)
	}
	midi.CloseDriver()
	log.Println("shutdown: done")
}
