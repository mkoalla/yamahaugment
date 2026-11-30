package portwatch

import (
	"errors"
	"fmt"
	"strings"
)

// Probe needs alsa-lib through cgo: midicat's connection belongs to its helper
// process, and other platforms have no ALSA sequencer
var ErrProbeUnsupported = errors.New("port probe needs the cgo build on Linux")

// Status of a sequencer port, from this process's point of view
type Status struct {
	Exists    bool   // something is at the address
	Name      string // its port name
	Connected bool   // our subscription to it is still there: the connection is live
}

// an ALSA sequencer address, plus which of its subscribers is ours once seen
type Addr struct {
	Client, Port int
	ours         int // our subscriber's client<<8|port, +1; 0 = not yet seen
}

// Forget which subscriber is ours; call after the port is reopened on purpose
// (a Swap), which makes a new subscription
func (a *Addr) Forget() { a.ours = 0 }

func (a *Addr) String() string { return fmt.Sprintf("%d:%d", a.Client, a.Port) }

// ParseAddr takes the address from a gomidi port name ("Digital Piano:Digital
// Piano MIDI 1 20:0"): its last field
func ParseAddr(portName string) (*Addr, error) {
	f := strings.Fields(portName)
	a := &Addr{}
	if len(f) == 0 {
		return nil, fmt.Errorf("no address in port name %q", portName)
	}
	if _, err := fmt.Sscanf(f[len(f)-1], "%d:%d", &a.Client, &a.Port); err != nil {
		return nil, fmt.Errorf("no address in port name %q", portName)
	}
	return a, nil
}
