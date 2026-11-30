package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"
	compiled_drv "yamanode/drivers"
	"yamanode/lib"
	"yamanode/lib/channel"
	"yamanode/lib/node"
	"yamanode/lib/settings"

	"gitlab.com/gomidi/midi/v2"

	"gitlab.com/gomidi/midi/v2/drivers"
)

var config settings.Config
var driver *drivers.Out
var input drivers.In // nil: recording off
var stopRuntime func() error

func init() {
	printPorts()
	log.Println("Load Settings")
	if _, err := settings.Decode("settings.toml", &config); err != nil {
		log.Fatal(err)
	}
	log.Printf("Load Runtime (midi driver: %s)", compiled_drv.MIDI)
	out, stop, err := config.LaunchDriverRuntime()
	if err != nil {
		log.Fatal(err)
	}
	stopRuntime = stop
	dev, _ := config.Driver.Device() // validated by Decode
	dev.MaxVelocity = config.MidiDevice.Output.MaxVelocity()
	dev.MaxRecordingVelocity = config.MidiDevice.Output.MaxRecordingVelocity()
	dev.TargetVelocity = config.MidiDevice.Output.TargetVelocity()
	dev.MaxChannelVolume = config.MidiDevice.Output.MaxChannelVolume()
	if dev.Programs, err = settings.LoadPrograms("programs.toml"); err != nil {
		log.Fatal(err)
	}
	for from, to := range dev.Programs {
		log.Printf("instrument override: %s -> %s", channel.ProgramName(from), channel.ProgramName(to))
	}
	log.Printf("MIDI device: %s", dev)
	out = channel.NewDevice(out, dev)
	driver = &out
	if input, err = config.FindInPort(); err != nil {
		log.Printf("recording unavailable: %v", err) // the node still plays
	} else if input != nil {
		log.Printf("recording from %q", input)
	}
	log.Println("Initialized")
}

func NewPlayer(content *channel.Content) (*channel.Channel, error) {
	file := config.Main.DefaultTrack

	if content == nil {
		content = &channel.Content{Name: file, Source: lib.ContentFile, Data: file}
	} else if file == "" {
		return nil, errors.New("no file provided")
	}
	player := channel.New(driver)
	if err := player.Load(*content, true); err != nil {
		return nil, err
	}
	return player, nil
}

func printPorts() {
	fmt.Println(midi.GetOutPorts())
}
func RunDefaultTrack() error {
	player, err := NewPlayer(nil)
	if err != nil {
		return err
	}

	log.Printf("DRIVER: %s", config.Main.Runtime)
	log.Printf("Now Playing: %s", config.Main.DefaultTrack)
	start, err := player.GetPlayer()
	if err != nil {
		return err
	}
	go start() //nolint
	return player.Await()
}

func main() {
	ctx, unhook := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer unhook()

	recOpts := config.MidiDevice.Recording.RecorderOptions()
	n, err := node.New(driver, input, recOpts, config.HttpConfig)
	if err != nil {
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
		shutdown(n)
		os.Exit(1) // a failure, so a supervisor (systemd) sees it
	}
	shutdown(n)
}

// order: HTTP, player (notes released), a running recording (saved), then the
// MIDI runtime and driver
func shutdown(n node.EdgeNode) {
	if n != nil {
		httpCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := n.Stop(httpCtx); err != nil && !errors.Is(err, node.ErrNodeUnstarted) {
			log.Printf("shutdown: http: %v", err)
		}
		cancel()
	}
	if err := stopRuntime(); err != nil {
		log.Printf("shutdown: runtime: %v", err)
	}
	midi.CloseDriver()
	log.Println("shutdown: done")
}
