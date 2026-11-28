package channel

// drivers.Out impl to detect delayed buffering

import (
	"fmt"
	"log"
	"sync"
	"time"

	"gitlab.com/gomidi/midi/v2/drivers"
)

// what playback does once a PacedOut's estimated backlog passes MaxBacklog
type Overload uint8

const (
	OverloadWait Overload = iota // hold the song back until the device catches up
	OverloadDrop                 // skip note-ons while behind; never offs/CCs
	OverloadWarn                 // send anyway, only log
)

func (o Overload) String() string {
	switch o {
	case OverloadWait:
		return "wait"
	case OverloadDrop:
		return "drop"
	case OverloadWarn:
		return "warn"
	default:
		return "unknown"
	}
}

func ParseOverload(s string) (Overload, error) {
	switch s {
	case "", "wait":
		return OverloadWait, nil
	case "drop":
		return OverloadDrop, nil
	case "warn":
		return OverloadWarn, nil
	}
	return 0, fmt.Errorf("unknown overload mode %q (want wait, drop or warn)", s)
}

type PaceConfig struct {
	BytesPerSec uint // device intake rate; 0 = unlimited (no pacing)
	MaxBacklog  time.Duration
	Overload    Overload
}

// Sends nothing itself: it models a device that takes MIDI at a fixed byte
// rate (USB pianos often drain at 5-pin speed, ~3125B/s, once their small input
// buffer fills). A send never fails when the device falls behind; events just
// queue, so the backlog has to be estimated rather than observed.
type PacedOut struct {
	drivers.Out
	cfg PaceConfig

	mx        sync.Mutex
	drainedAt time.Time // when the device will have taken everything sent so far
	status    byte      // running status, as ALSA encodes the stream
	lastWarn  time.Time
}

// returns out unchanged when cfg.BytesPerSec is 0
func NewPacedOut(out drivers.Out, cfg PaceConfig) drivers.Out {
	if cfg.BytesPerSec == 0 {
		return out
	}
	return &PacedOut{Out: out, cfg: cfg}
}

func (p *PacedOut) Send(data []byte) error {
	if err := p.Out.Send(data); err != nil {
		return err
	}
	p.mx.Lock()
	defer p.mx.Unlock()
	now := time.Now()
	from := p.drainedAt
	if from.Before(now) {
		from = now
	}
	n := time.Duration(p.wireLen(data))
	p.drainedAt = from.Add(n * time.Second / time.Duration(p.cfg.BytesPerSec))
	return nil
}

// bytes on the wire: a repeated channel status byte is omitted (running status)
func (p *PacedOut) wireLen(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	switch s := data[0]; {
	case s >= 0xF8: // realtime leaves running status alone
	case s >= 0xF0: // sysex / system common cancel it
		p.status = 0
	case s == p.status:
		return len(data) - 1
	default:
		p.status = s
	}
	return len(data)
}

func (p *PacedOut) Backlog() time.Duration {
	p.mx.Lock()
	defer p.mx.Unlock()
	return max(time.Until(p.drainedAt), 0)
}

// called before sending a timed song event: how long to hold the song back
// (OverloadWait), or whether to skip the event (OverloadDrop)
func (p *PacedOut) admit(data []byte) (wait time.Duration, skip bool) {
	p.mx.Lock()
	defer p.mx.Unlock()
	now := time.Now()
	// clamp first: before any send drainedAt is the zero Time, Sub saturates at
	// MinInt64, and subtracting MaxBacklog would wrap to a ~292 year wait
	backlog := max(p.drainedAt.Sub(now), 0)
	over := backlog - p.cfg.MaxBacklog
	if over <= 0 {
		return 0, false
	}
	switch p.cfg.Overload {
	case OverloadWait:
		wait = over
	case OverloadDrop:
		skip = isNoteOn(data)
	}
	p.warn(now, backlog)
	return wait, skip
}

// at most once a second; caller holds p.mx
func (p *PacedOut) warn(now time.Time, backlog time.Duration) {
	if now.Sub(p.lastWarn) < time.Second {
		return
	}
	p.lastWarn = now
	action := map[Overload]string{
		OverloadWait: "holding playback back",
		OverloadDrop: "dropping note-ons until it catches up",
		OverloadWarn: "sending anyway",
	}[p.cfg.Overload]
	log.Printf("midi: %q is ~%v behind (limit %v): %s",
		p.String(), backlog.Round(time.Millisecond), p.cfg.MaxBacklog, action)
}

func isNoteOn(data []byte) bool {
	return len(data) >= 3 && data[0]&0xF0 == 0x90 && data[2] > 0
}
