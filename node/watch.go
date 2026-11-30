package main

import (
	"context"
	"log"
	"strings"
	"time"

	"gitlab.com/gomidi/midi/v2/drivers"
)

const portPollInterval = 5 * time.Second

// polls the port listings and warns when the out port (or the recording input)
// disappears or comes back. Detection only: nothing is reopened. Lists names
// instead of midi.FindOutPort, which opens the port it finds
func (a *app) watchPorts(ctx context.Context) {
	outName := a.config.OutPortName()
	inName := ""
	if a.in != nil {
		inName = a.config.Driver.InPortName
	}
	outUp, inUp := true, true // both were found at startup
	t := time.NewTicker(portPollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		outUp = checkPort("out", outName, outUp, listOuts)
		if inName != "" {
			inUp = checkPort("in", inName, inUp, listIns)
		}
	}
}

// logs a transition and returns the new state. A failed listing keeps the
// last known state
func checkPort(kind, name string, was bool, list func() ([]string, error)) bool {
	names, err := list()
	if err != nil {
		log.Printf("port watch: listing %s ports: %v", kind, err)
		return was
	}
	up := false
	for _, n := range names {
		if strings.Contains(n, name) {
			up = true
			break
		}
	}
	switch {
	case was && !up:
		log.Printf("WARNING: MIDI %s port %q disconnected", kind, name)
	case !was && up:
		log.Printf("MIDI %s port %q detected", kind, name)
	}
	return up
}

func listOuts() ([]string, error) {
	ports, err := drivers.Outs()
	names := make([]string, len(ports))
	for i, p := range ports {
		names[i] = p.String()
	}
	return names, err
}

func listIns() ([]string, error) {
	ports, err := drivers.Ins()
	names := make([]string, len(ports))
	for i, p := range ports {
		names[i] = p.String()
	}
	return names, err
}
