// Package portwatch polls the driver's port listings to notice MIDI devices
// disappearing and coming back. Tracked outputs are reconnected automatically
// through their Swap; inputs are only reported.
package portwatch

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	"gitlab.com/gomidi/midi/v2/drivers"
)

// an output that can be pointed at a new port: channel.Device
type Swapper interface {
	String() string // the current port's full name
	Swap(out drivers.Out) error
}

type output struct {
	dev  Swapper
	name string // substring the port is found by, as at startup
	up   bool
}

type input struct {
	name string
	up   bool
}

type Watcher struct {
	interval time.Duration
	mx       sync.Mutex
	outs     []*output
	ins      []*input
}

func New(interval time.Duration) *Watcher { return &Watcher{interval: interval} }

// Track reconnects dev whenever its port is gone and a port matching name (a
// substring, like driver.port-name) is listed. dev is assumed connected now
func (w *Watcher) Track(dev Swapper, name string) {
	w.mx.Lock()
	defer w.mx.Unlock()
	w.outs = append(w.outs, &output{dev: dev, name: name, up: true})
}

// TrackIn only warns when the in port matching name disappears or returns
func (w *Watcher) TrackIn(name string) {
	w.mx.Lock()
	defer w.mx.Unlock()
	w.ins = append(w.ins, &input{name: name, up: true})
}

// Run polls until ctx is done
func (w *Watcher) Run(ctx context.Context) {
	t := time.NewTicker(w.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		w.poll()
	}
}

// lists ports instead of using midi.FindOutPort, which opens the port it finds.
// A failed listing keeps the last known state
func (w *Watcher) poll() {
	w.mx.Lock()
	defer w.mx.Unlock()
	if len(w.outs) > 0 {
		if ports, err := drivers.Outs(); err != nil {
			log.Printf("port watch: listing out ports: %v", err)
		} else {
			for _, o := range w.outs {
				o.check(ports)
			}
		}
	}
	if len(w.ins) > 0 {
		if ports, err := drivers.Ins(); err != nil {
			log.Printf("port watch: listing in ports: %v", err)
		} else {
			for _, in := range w.ins {
				in.check(ports)
			}
		}
	}
}

// a port that was seen gone is always reopened, even under the same full name:
// ALSA gives a re-created client the same number again but doesn't restore the
// old connection to it. While up, the current port still listed under its full
// name is taken as unchanged; a different match means it came back between two
// polls with a new client number. Gone and back under the same name between
// two polls can't be told apart
func (o *output) check(ports []drivers.Out) {
	cur := o.dev.String()
	var match drivers.Out
	for _, p := range ports {
		if p.String() == cur {
			if o.up {
				return
			}
			match = p
			break
		}
		if match == nil && strings.Contains(p.String(), o.name) {
			match = p
		}
	}
	if match == nil {
		if o.up {
			o.up = false
			log.Printf("WARNING: MIDI out port %q disconnected", cur)
		}
		return
	}
	if err := o.dev.Swap(match); err != nil {
		log.Printf("WARNING: MIDI out port %q is listed but won't open: %v", match, err)
		o.up = false
		return
	}
	log.Printf("MIDI out port reconnected: %q (was %q)", match, cur)
	o.up = true
}

func (in *input) check(ports []drivers.In) {
	up := false
	for _, p := range ports {
		if strings.Contains(p.String(), in.name) {
			up = true
			break
		}
	}
	switch {
	case in.up && !up:
		log.Printf("WARNING: MIDI in port %q disconnected", in.name)
	case !in.up && up:
		log.Printf("MIDI in port %q is back (not reconnected: restart the node to record)", in.name)
	}
	in.up = up
}
