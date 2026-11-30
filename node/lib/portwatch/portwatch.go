// Package portwatch checks MIDI ports every interval and warns when one is gone
// or our connection to it has died. Detection only: nothing is reopened.
package portwatch

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"gitlab.com/gomidi/midi/v2/drivers"
)

// a gomidi port, or a channel.Device: String is the full name, address included
type Port interface{ String() string }

type watched struct {
	port Port
	out  bool   // we send to it
	held bool   // we keep it open, so a missing connection is a fault
	full string // full name at Track, for the listing fallback
	addr *Addr  // nil: no address in the name
	base Status // at Track: what the port should keep looking like
	last Status
	err  string // current problem; "" = fine
	gone bool   // never found: err is fixed, nothing is probed
}

type Watcher struct {
	interval time.Duration
	mx       sync.Mutex
	ports    []*watched

	// AutoRestart
	restart func()
	match   string // "": restart at once
	absent  bool   // the output has been seen gone (or lost) since startup
	fired   bool
}

func New(interval time.Duration) *Watcher { return &Watcher{interval: interval} }

// Track watches port, which must already be open if held: its connection is
// identified by this first check. out: we send to it (an output), else we
// receive from it. held: we keep it open (the Device); an input the recorder
// opens only during takes isn't held, so only its existence is checked
func (w *Watcher) Track(port Port, out, held bool) {
	p := &watched{port: port, out: out, held: held, full: port.String()}
	if a, err := ParseAddr(p.full); err == nil {
		p.addr = a
	} else {
		log.Printf("port watch: %v; only checking the listing", err)
	}
	p.base = p.probe()
	if held && !p.base.Connected && p.err == "" {
		log.Printf("port watch: %s: not connected at start", p)
	}
	p.check()
	w.mx.Lock()
	defer w.mx.Unlock()
	w.ports = append(w.ports, p)
}

// Missing records an out port that couldn't be found or opened at startup:
// it's reported with err as its problem and, if held, fails Check, for good
// (nothing reconnects). name: what it was looked up by. absent: it wasn't
// listed (rather than listed but refusing to open), so its appearing is news
func (w *Watcher) Missing(name string, held bool, err error, absent bool) {
	w.mx.Lock()
	defer w.mx.Unlock()
	w.ports = append(w.ports, &watched{full: name, out: true, held: held, gone: true, err: "not found at startup: " + err.Error()})
	w.absent = w.absent || absent
}

// AutoRestart calls restart (once) from the poll when a held port has failed
// and is back: an out port whose name contains match is listed again after
// having been seen gone. A port that was lost while running counts as gone,
// as it may have come back between two polls. match "": restart as soon as a
// held port is lost while running (the runtime creates the port itself, so
// only a restart brings it back); a port missing at startup then never
// restarts, since starting failed already. A port that is listed but wouldn't
// open never restarts either: it would fail the same way
func (w *Watcher) AutoRestart(match string, restart func()) {
	w.mx.Lock()
	defer w.mx.Unlock()
	w.match, w.restart = match, restart
}

// Run checks every interval until ctx is done
func (w *Watcher) Run(ctx context.Context) {
	t := time.NewTicker(w.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		w.mx.Lock()
		for _, p := range w.ports {
			p.check()
		}
		w.autoRestart()
		w.mx.Unlock()
	}
}

// caller holds w.mx
func (w *Watcher) autoRestart() {
	if w.restart == nil || w.fired {
		return
	}
	var lost, failing bool
	for _, p := range w.ports {
		if p.held && p.err != "" {
			failing = true
			lost = lost || !p.gone
		}
	}
	if !failing {
		return
	}
	w.absent = w.absent || lost
	if w.match == "" {
		if lost {
			w.fire("the runtime's port was lost; restarting to relaunch it")
		}
		return
	}
	ports, err := drivers.Outs() // only while failing: a listing costs a new ALSA client
	if err != nil {
		log.Printf("port watch: autorestart: listing out ports: %v", err)
		return
	}
	for _, o := range ports {
		if strings.Contains(o.String(), w.match) {
			if w.absent {
				w.fire(fmt.Sprintf("%q is back; restarting", o.String()))
			}
			return
		}
	}
	w.absent = true
}

func (w *Watcher) fire(why string) {
	w.fired = true
	log.Printf("autorestart: %s", why)
	w.restart()
}

// Check re-probes the held ports now and returns the first problem, for callers
// that must not act on a dead port. Probing costs ~1µs; without Probe (no cgo)
// it returns the last poll's result instead, since listing ports is costly
func (w *Watcher) Check() error {
	w.mx.Lock()
	defer w.mx.Unlock()
	for _, p := range w.ports {
		if !p.held {
			continue
		}
		if p.addr != nil {
			p.check()
		}
		if p.err != "" {
			return fmt.Errorf("%s: %s", p, p.err)
		}
	}
	return nil
}

// Report is one port's state as of the last check
type Report struct {
	Port    string
	Out     bool
	Status  Status
	Problem string // "" = fine
}

func (w *Watcher) Status() []Report {
	w.mx.Lock()
	defer w.mx.Unlock()
	r := make([]Report, len(w.ports))
	for i, p := range w.ports {
		r[i] = Report{Port: p.full, Out: p.out, Status: p.last, Problem: p.err}
	}
	return r
}

func (p *watched) String() string {
	kind := "in"
	if p.out {
		kind = "out"
	}
	return fmt.Sprintf("MIDI %s port %q", kind, p.full)
}

// the address's state, by Probe where it works, else by the port listing
// (existence only: Connected is assumed while the port is listed)
func (p *watched) probe() Status {
	if p.addr != nil {
		st, err := Probe(p.addr, p.out)
		if err == nil {
			return st
		}
		if !errors.Is(err, ErrProbeUnsupported) {
			log.Printf("port watch: %s: %v", p, err)
			return p.last // unknown: keep the last state
		}
		p.addr = nil // the listing from now on
	}
	listed, err := p.listed()
	if err != nil {
		log.Printf("port watch: %s: %v", p, err)
		return p.last
	}
	return Status{Exists: listed, Connected: listed, Name: p.base.Name}
}

func (p *watched) listed() (bool, error) {
	var names []string
	if p.out {
		ports, err := drivers.Outs()
		if err != nil {
			return false, err
		}
		for _, x := range ports {
			names = append(names, x.String())
		}
	} else {
		ports, err := drivers.Ins()
		if err != nil {
			return false, err
		}
		for _, x := range ports {
			names = append(names, x.String())
		}
	}
	for _, n := range names {
		if n == p.full {
			return true, nil
		}
	}
	return false, nil
}

// logs when the problem changes
func (p *watched) check() {
	if p.gone {
		return
	}
	st := p.probe()
	p.last = st
	var problem string
	switch {
	case !st.Exists:
		problem = "disconnected"
	case st.Name != p.base.Name:
		problem = fmt.Sprintf("address now taken by %q", st.Name)
	case p.held && p.base.Connected && !st.Connected:
		// the port went away and something re-created it, possibly the same
		// device under the same name and address: ALSA never restores a lost
		// connection, so sends now go nowhere
		problem = "connection lost (the port was re-created; restart the node)"
	}
	if problem == p.err {
		return
	}
	if problem != "" {
		log.Printf("WARNING: %s: %s", p, problem)
	} else {
		log.Printf("%s: OK again", p)
	}
	p.err = problem
}
