package channel

import (
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"gitlab.com/gomidi/midi/v2/drivers"
)

// what playback does once a Device's estimated backlog passes MaxBacklog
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

// sent before each song starts from the top, so one song's instrument/bank
// choices can't leak into the next (Reset All Controllers, used by
// HaltNotesNow, leaves bank and program alone by spec)
type Reset uint8

const (
	ResetGM   Reset = iota // GM System On: every channel back to GM defaults
	ResetNone              // trust each file to set the device up
)

func (r Reset) String() string {
	if r == ResetNone {
		return "none"
	}
	return "gm"
}

func ParseReset(s string) (Reset, error) {
	switch s {
	case "", "gm":
		return ResetGM, nil
	case "none":
		return ResetNone, nil
	}
	return 0, fmt.Errorf("unknown reset %q (want gm or none)", s)
}

var gmSystemOn = []byte{0xF0, 0x7E, 0x7F, 0x09, 0x01, 0xF7}

// which bank selects (CC0 MSB, plus the CC32 LSB after it) reach the device.
// a bank the device lacks can leave a channel without a voice: one file
// selected bank 20 everywhere, which a P-105 couldn't resolve
type BankPolicy uint8

const (
	BanksStandard BankPolicy = iota // keep GM/GM2/XG banks, drop the rest
	BanksKeep                       // send everything
	BanksStrip                      // drop all; programs pick from the default bank
)

func (b BankPolicy) String() string {
	switch b {
	case BanksKeep:
		return "keep"
	case BanksStrip:
		return "strip"
	default:
		return "standard"
	}
}

func ParseBankPolicy(s string) (BankPolicy, error) {
	switch s {
	case "", "standard":
		return BanksStandard, nil
	case "keep":
		return BanksKeep, nil
	case "strip":
		return BanksStrip, nil
	}
	return 0, fmt.Errorf("unknown bank-select %q (want standard, keep or strip)", s)
}

// bank MSBs defined by GM (0), GM2 (120 drums, 121 melodic) and XG
// (0 normal, 64 SFX, 126 SFX kits, 127 drum kits)
func standardBank(msb uint8) bool {
	switch msb {
	case 0, 64, 120, 121, 126, 127:
		return true
	}
	return false
}

type PaceConfig struct {
	BytesPerSec uint // device intake rate; 0 = unlimited (no pacing)
	MaxBacklog  time.Duration
	Overload    Overload
}

type DeviceConfig struct {
	Pace                 PaceConfig
	Reset                Reset
	ResetSettle          time.Duration // how long the device gets after a reset before the first note
	Banks                BankPolicy
	MaxVelocity          uint8 // note-on velocities scale by MaxVelocity/127; 127 = untouched, 0 = mute
	MaxRecordingVelocity uint8 // the same, for recordings (already at the player's own level)
	// songs (not recordings) whose median note-on velocity is outside
	// [TargetMedianMin, TargetMedianMax] are scaled by bound/median, before
	// MaxVelocity: down when above the max, up when below the min. min 0 = no
	// floor; max 127 = no ceiling (max 0, the zero value, also means no ceiling)
	TargetMedianMin  uint8
	TargetMedianMax  uint8
	MaxChannelVolume uint8 // CC 7 values above this are clamped to it; 127 = off
	// program change remaps (GM program -> replacement), fixed at startup. the
	// drum channel (MIDI 10) is never remapped: there programs pick a drum kit
	Programs map[uint8]uint8
}

func (c DeviceConfig) String() string {
	pace := "off"
	if c.Pace.BytesPerSec > 0 {
		pace = fmt.Sprintf("%d B/s, max backlog %v, overload=%s", c.Pace.BytesPerSec, c.Pace.MaxBacklog, c.Pace.Overload)
	}
	return fmt.Sprintf("pacing %s | reset=%s (settle %v) | bank-select=%s | max velocity %d (recordings %d), target median range %s, channel volume max %d",
		pace, c.Reset, c.ResetSettle, c.Banks, c.MaxVelocity, c.MaxRecordingVelocity, fmt.Sprintf("[%d,%d]", c.TargetMedianMin, c.TargetMedianMax), c.MaxChannelVolume)
}

// Device wraps the out port with what the instrument needs, so every send goes
// through it. Pacing: a device that takes MIDI at a fixed byte rate (USB pianos
// often drain at 5-pin speed or slower once their small input buffer fills)
// never makes a send fail when it falls behind; events just queue, so the
// backlog has to be estimated rather than observed.
//
// The port itself is swappable (Swap), so channels holding the Device never
// need updating when the device reconnects.
type Device struct {
	port atomic.Pointer[port]
	cfg  DeviceConfig

	mx          sync.Mutex
	drainedAt   time.Time // when the device will have taken everything sent so far
	status      byte      // running status, as ALSA encodes the stream
	lastWarn    time.Time
	bankDropped uint16         // bit n: channel n's last MSB was dropped, so its LSB goes too
	loggedBanks map[uint8]bool // dropped MSBs already logged since the last reset

	// live: read on every note-on. which one applies is set per song by play()
	maxVel, maxRecVel  atomic.Uint32
	recording          atomic.Bool
	tMin, tMax, median atomic.Uint32 // median: of the song playing, set by play()
	maxChVol           atomic.Uint32

	programs [128]uint8 // identity unless remapped; read-only after NewDevice
}

// always wraps, even when cfg asks for nothing: the velocity limit can change
// at runtime (PATCH /volume)
func NewDevice(out drivers.Out, cfg DeviceConfig) *Device {
	d := &Device{cfg: cfg, loggedBanks: map[uint8]bool{}}
	d.port.Store(&port{out})
	d.maxVel.Store(uint32(min(cfg.MaxVelocity, 127)))
	d.maxRecVel.Store(uint32(min(cfg.MaxRecordingVelocity, 127)))
	d.SetTargetMedianRange(cfg.TargetMedianMin, cfg.TargetMedianMax)
	d.maxChVol.Store(uint32(min(cfg.MaxChannelVolume, 127)))
	for i := range d.programs {
		d.programs[i] = uint8(i)
	}
	for from, to := range cfg.Programs {
		if from < 128 && to < 128 {
			d.programs[from] = to
		}
	}
	return d
}

// atomic.Pointer needs a concrete type, and drivers.Out is an interface
type port struct{ drivers.Out }

func (d *Device) out() drivers.Out { return d.port.Load().Out }

// the drivers.Port methods, on whichever port is current
func (d *Device) Open() error             { return d.out().Open() }
func (d *Device) Close() error            { return d.out().Close() }
func (d *Device) IsOpen() bool            { return d.out().IsOpen() }
func (d *Device) Number() int             { return d.out().Number() }
func (d *Device) String() string          { return d.out().String() }
func (d *Device) Underlying() interface{} { return d.out().Underlying() }

// Swap opens out and makes it the port every send goes to, then closes the old
// one. If out won't open, the old port stays. Pause the player first: a send
// racing the swap may reach either port. Pacing and bank state start over,
// since the new port has nothing queued; the live volume settings carry over.
// No reset is sent: a song resumed mid-way replays its own setup, and one
// started from the top gets the usual reset
func (d *Device) Swap(out drivers.Out) error {
	if err := out.Open(); err != nil {
		return err
	}
	old := d.port.Swap(&port{out})
	d.mx.Lock()
	d.drainedAt, d.status, d.bankDropped = time.Time{}, 0, 0
	clear(d.loggedBanks)
	d.mx.Unlock()
	if err := old.Close(); err != nil {
		log.Printf("midi: closing old port %q: %v", old.String(), err)
	}
	return nil
}

func (d *Device) TargetMedianRange() (lo, hi uint8) {
	return uint8(d.tMin.Load()), uint8(d.tMax.Load())
}
func (d *Device) MaxChannelVolume() uint8 { return uint8(d.maxChVol.Load()) }

// live, like the velocity limits. [0,127] = off; hi 0 is taken as 127, and a
// lo above hi is lowered to it
func (d *Device) SetTargetMedianRange(lo, hi uint8) {
	if hi == 0 || hi > 127 {
		hi = 127
	}
	d.tMin.Store(uint32(min(lo, hi)))
	d.tMax.Store(uint32(hi))
}

// channel volume 127 = off
func (d *Device) SetMaxChannelVolume(v uint8) { d.maxChVol.Store(uint32(min(v, 127))) }

func (d *Device) MaxVelocity() uint8          { return uint8(d.maxVel.Load()) }
func (d *Device) MaxRecordingVelocity() uint8 { return uint8(d.maxRecVel.Load()) }

// both take effect on the next note-on, also mid-song
func (d *Device) SetMaxVelocity(v uint8)          { d.maxVel.Store(uint32(min(v, 127))) }
func (d *Device) SetMaxRecordingVelocity(v uint8) { d.maxRecVel.Store(uint32(min(v, 127))) }

// which limit applies to what's playing; one song plays at a time
func (d *Device) playing(recording bool, median uint8) {
	d.recording.Store(recording)
	d.median.Store(uint32(median))
}

// the target range's factor for the song playing, as num/den: max/median when
// its median is above the range, min/median when below, else 1. never for
// recordings or songs without notes
func (d *Device) targetFactor() (num, den uint32) {
	med := d.median.Load()
	if med == 0 || d.recording.Load() {
		return 1, 1
	}
	if hi := d.tMax.Load(); med > hi {
		return hi, med
	}
	if lo := d.tMin.Load(); med < lo {
		return lo, med
	}
	return 1, 1
}

// note-on velocity v becomes v*(bound/median)*(max/127), rounded, kept within
// 1-127 (a velocity of 0 means note-off). max 0 mutes: note-ons are dropped,
// note-offs still go out so nothing hangs. never mutates data, which belongs
// to the caller
func (d *Device) scaleVelocity(data []byte) ([]byte, bool) {
	if len(data) < 3 || data[0]&0xF0 != 0x90 || data[2] == 0 {
		return data, true
	}
	m := d.maxVel.Load()
	if d.recording.Load() {
		m = d.maxRecVel.Load()
	}
	if m == 0 {
		return nil, false
	}
	num, den := d.targetFactor()
	if m >= 127 && num == den {
		return data, true
	}
	v := min((uint32(data[2])*num+den/2)/den, 127) // a boost can overshoot
	if m < 127 {
		v = (v*m + 63) / 127
	}
	return []byte{data[0], data[1], byte(max(v, 1))}, true
}

// applies the program remaps, except on the drum channel; never mutates data
func (d *Device) remapProgram(data []byte) []byte {
	if len(data) < 2 || data[0]&0xF0 != 0xC0 || data[0]&0x0F == 9 {
		return data
	}
	if to := d.programs[data[1]&0x7F]; to != data[1] {
		return []byte{data[0], to}
	}
	return data
}

// clamps channel volume (CC 7) to MaxChannelVolume; never mutates data
func (d *Device) capChannelVolume(data []byte) []byte {
	if len(data) < 3 || data[0]&0xF0 != 0xB0 || data[1] != 7 {
		return data
	}
	if c := d.maxChVol.Load(); uint32(data[2]) > c {
		return []byte{data[0], 7, byte(c)}
	}
	return data
}

func (d *Device) Send(data []byte) error {
	if d.dropBank(data) {
		return nil
	}
	data, ok := d.scaleVelocity(data)
	if !ok {
		return nil
	}
	data = d.capChannelVolume(data)
	data = d.remapProgram(data)
	if err := d.out().Send(data); err != nil {
		return err
	}
	if d.cfg.Pace.BytesPerSec == 0 {
		return nil
	}
	d.mx.Lock()
	defer d.mx.Unlock()
	now := time.Now()
	from := d.drainedAt
	if from.Before(now) {
		from = now
	}
	n := time.Duration(d.wireLen(data))
	d.drainedAt = from.Add(n * time.Second / time.Duration(d.cfg.Pace.BytesPerSec))
	return nil
}

func (d *Device) dropBank(data []byte) bool {
	if d.cfg.Banks == BanksKeep || len(data) < 3 || data[0]&0xF0 != 0xB0 {
		return false
	}
	bit := uint16(1) << (data[0] & 0x0F)
	d.mx.Lock()
	defer d.mx.Unlock()
	switch data[1] {
	case 0: // MSB
		if d.cfg.Banks == BanksStandard && standardBank(data[2]) {
			d.bankDropped &^= bit
			return false
		}
		d.bankDropped |= bit
		if !d.loggedBanks[data[2]] {
			d.loggedBanks[data[2]] = true
			log.Printf("midi: dropping bank select %d (bank-select=%s; programs pick from the default bank)", data[2], d.cfg.Banks)
		}
		return true
	case 32: // LSB follows its MSB
		return d.bankDropped&bit != 0
	}
	return false
}

// sends the configured reset and returns how long the device needs before the
// song's first event
func (d *Device) reset() (settle time.Duration, err error) {
	if d.cfg.Reset == ResetNone {
		return 0, nil
	}
	if err := d.Send(gmSystemOn); err != nil {
		return 0, err
	}
	d.mx.Lock()
	d.bankDropped = 0 // every channel is back on bank 0
	clear(d.loggedBanks)
	d.mx.Unlock()
	return d.cfg.ResetSettle, nil
}

// bytes on the wire: a repeated channel status byte is omitted (running status)
func (d *Device) wireLen(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	switch s := data[0]; {
	case s >= 0xF8: // realtime leaves running status alone
	case s >= 0xF0: // sysex / system common cancel it
		d.status = 0
	case s == d.status:
		return len(data) - 1
	default:
		d.status = s
	}
	return len(data)
}

func (d *Device) Backlog() time.Duration {
	d.mx.Lock()
	defer d.mx.Unlock()
	return max(time.Until(d.drainedAt), 0)
}

// called before sending a timed song event: how long to hold the song back
// (OverloadWait), or whether to skip the event (OverloadDrop)
func (d *Device) admit(data []byte) (wait time.Duration, skip bool) {
	if d.cfg.Pace.BytesPerSec == 0 {
		return 0, false
	}
	d.mx.Lock()
	defer d.mx.Unlock()
	now := time.Now()
	// clamp first: before any send drainedAt is the zero Time, Sub saturates at
	// MinInt64, and subtracting MaxBacklog would wrap to a ~292 year wait
	backlog := max(d.drainedAt.Sub(now), 0)
	over := backlog - d.cfg.Pace.MaxBacklog
	if over <= 0 {
		return 0, false
	}
	switch d.cfg.Pace.Overload {
	case OverloadWait:
		wait = over
	case OverloadDrop:
		skip = isNoteOn(data)
	}
	d.warn(now, backlog)
	return wait, skip
}

// at most once a second; caller holds d.mx
func (d *Device) warn(now time.Time, backlog time.Duration) {
	if now.Sub(d.lastWarn) < time.Second {
		return
	}
	d.lastWarn = now
	action := map[Overload]string{
		OverloadWait: "holding playback back",
		OverloadDrop: "dropping note-ons until it catches up",
		OverloadWarn: "sending anyway",
	}[d.cfg.Pace.Overload]
	log.Printf("midi: %q is ~%v behind (limit %v): %s",
		d.String(), backlog.Round(time.Millisecond), d.cfg.Pace.MaxBacklog, action)
}

func isNoteOn(data []byte) bool {
	return len(data) >= 3 && data[0]&0xF0 == 0x90 && data[2] > 0
}
