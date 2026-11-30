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

	"gitlab.com/gomidi/midi/v2"
)

func main() {
	a, err := setup()
	if err != nil {
		log.Fatal(err)
	}
	ctx, unhook := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer unhook()
	watch := a.watcher()
	go watch.Run(ctx)

	recOpts := a.config.MidiDevice.Recording.RecorderOptions()
	n, err := node.New(a.out, a.in, recOpts, a.config.HttpConfig, watch.Check)
	if err != nil {
		a.shutdown(nil)
		log.Fatal(err)
	}
	served := make(chan error, 1)
	if n != nil {
		go func() { served <- n.Start() }()
	}
	log.Println("Node Ready")

	select {
	case <-ctx.Done():
		unhook() // default signal handling again: a second Ctrl-C kills at once
		log.Println("shutting down (Ctrl-C again to force)")
	case err := <-served: // e.g. the port was taken
		log.Printf("http server stopped: %v", err)
		a.shutdown(n)
		os.Exit(1) // a failure, so a supervisor (systemd) sees it
	}
	a.shutdown(n)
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
