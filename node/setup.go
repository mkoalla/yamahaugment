package main

import (
	"fmt"
	"log"
	compiled_drv "yamanode/drivers"
	"yamanode/lib/channel"
	"yamanode/lib/settings"

	"gitlab.com/gomidi/midi/v2"
	"gitlab.com/gomidi/midi/v2/drivers"
)

// relative to the working directory, like every other data path
const (
	settingsFile = "settings.toml"
	programsFile = "programs.toml" // instrument overrides
)

// what setup opened; shutdown releases it
type app struct {
	config      settings.Config
	out         *drivers.Out // wrapped in a channel.Device
	in          drivers.In   // nil: recording off
	stopRuntime func() error
}

func setup() (*app, error) {
	fmt.Println(midi.GetOutPorts())
	a := &app{}
	log.Println("Load Settings")
	if _, err := settings.Decode(settingsFile, &a.config); err != nil {
		return nil, err
	}
	if err := a.openOutput(); err != nil {
		return nil, err
	}
	a.openInput()
	log.Println("Initialized")
	return a, nil
}

// launches the runtime (if any) and wraps its port in a channel.Device
func (a *app) openOutput() error {
	log.Printf("Load Runtime (midi driver: %s)", compiled_drv.MIDI)
	out, stop, err := a.config.LaunchDriverRuntime()
	if err != nil {
		return err
	}
	a.stopRuntime = stop
	dev, err := a.config.DeviceConfig(programsFile)
	if err != nil {
		_ = stop()
		return err
	}
	for from, to := range dev.Programs {
		log.Printf("instrument override: %s -> %s", channel.ProgramName(from), channel.ProgramName(to))
	}
	log.Printf("MIDI device: %s", dev)
	out = channel.NewDevice(out, dev)
	a.out = &out
	return nil
}

// a missing input only disables recording; the node still plays
func (a *app) openInput() {
	in, err := a.config.FindInPort()
	switch {
	case err != nil:
		log.Printf("recording unavailable: %v", err)
	case in != nil:
		log.Printf("recording from %q", in)
	}
	a.in = in
}
