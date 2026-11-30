package main

import (
	"errors"
	"fmt"
	"log"
	"time"
	compiled_drv "yamanode/drivers"
	"yamanode/lib/channel"
	"yamanode/lib/portwatch"
	"yamanode/lib/settings"

	"gitlab.com/gomidi/midi/v2"
	"gitlab.com/gomidi/midi/v2/drivers"
)

// relative to the working directory, like every other data path
const (
	settingsFile = "settings.toml"
	programsFile = "programs.toml" // instrument overrides
)

const portPollInterval = 5 * time.Second

// what setup opened; shutdown releases it
type app struct {
	config      settings.Config
	out         *drivers.Out // holds dev
	dev         *channel.Device
	in          drivers.In // nil: recording off
	outErr      error      // the out port couldn't be found or opened: the API answers 503
	outAbsent   bool       // outErr: it wasn't listed at all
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
	switch {
	case errors.Is(err, settings.ErrLoadingRuntime): // no port: run on, answering 503
		out, stop = a.noOutput(err, true)
	case err != nil: // settings mistakes stay fatal
		return err
	default:
		// open now, not at the first song: the connection exists from here on,
		// so the port watch can identify it (and see it die) before anything plays
		if err := out.Open(); err != nil {
			_ = stop()
			out, stop = a.noOutput(fmt.Errorf("opening %q: %w", out, err), false)
		}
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
	a.dev = channel.NewDevice(out, dev)
	out = a.dev
	a.out = &out
	return nil
}

// warns when the output or the recording input disappears, or the output's
// connection dies; nothing is reopened
func (a *app) watcher() *portwatch.Watcher {
	w := portwatch.New(portPollInterval)
	if a.outErr != nil {
		w.Missing(a.config.OutPortName(), true, a.outErr, a.outAbsent)
	} else {
		w.Track(a.dev, true, true)
	}
	if a.in != nil {
		w.Track(a.in, false, false) // the recorder opens it only during takes
	}
	return w
}

// the stand-in when the out port is missing: the node still starts, with every
// route but /files and /health answering 503 until it's restarted
// absent: not listed at all (rather than refusing to open)
func (a *app) noOutput(err error, absent bool) (drivers.Out, func() error) {
	log.Printf("WARNING: no MIDI output: %v", err)
	a.outErr, a.outAbsent = err, absent
	return channel.NoPort{}, func() error { return nil }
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
