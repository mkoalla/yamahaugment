package recorder

import (
	"bufio"
	"encoding/binary"
	"io"
	"math"
	"time"
)

// longest a take can be: event times are uint32 µs, the same cap playback has
// (channel.ErrContentTooLong), so a longer take would fail validation on save
const maxTake = time.Duration(math.MaxUint32) * time.Microsecond // ~71m35s

// 8 bytes, no allocation per message: channel voice messages are 2 or 3 bytes
type event struct {
	at  uint32 // µs since recording started
	n   uint8  // used bytes of msg
	msg [3]byte
}

func newEvent(at time.Duration, msg []byte) (event, bool) {
	if len(msg) < 2 || len(msg) > 3 || at < 0 || at > maxTake {
		return event{}, false
	}
	e := event{at: uint32(at.Microseconds()), n: uint8(len(msg))}
	copy(e.msg[:], msg)
	return e, true
}

func (e event) status() byte { return e.msg[0] }
func (e event) kind() byte   { return e.msg[0] & 0xF0 }

func (e event) isNoteOn() bool { return e.n == 3 && e.kind() == 0x90 && e.msg[2] > 0 }
func (e event) isNote() bool   { return e.kind() == 0x80 || e.kind() == 0x90 }

// whether anything is audible, from the messages sent: a held key, or a
// released key still ringing under the sustain pedal
type sounding struct {
	held, ringing [16][128]bool
	nHeld         int
	nRinging      int
	sustain       [16]bool
}

func (s *sounding) on() bool { return s.nHeld > 0 || s.nRinging > 0 }

func (s *sounding) apply(e event) {
	if e.n < 3 {
		return
	}
	ch, k, v := e.msg[0]&0x0F, e.msg[1]&0x7F, e.msg[2]
	switch e.kind() {
	case 0x90:
		if v == 0 {
			s.release(ch, k)
			return
		}
		if s.ringing[ch][k] { // struck again while ringing: held now
			s.ringing[ch][k] = false
			s.nRinging--
		}
		if !s.held[ch][k] {
			s.held[ch][k] = true
			s.nHeld++
		}
	case 0x80:
		s.release(ch, k)
	case 0xB0:
		switch e.msg[1] {
		case 64: // sustain
			if s.sustain[ch] = v >= 64; !s.sustain[ch] {
				s.clear(&s.ringing, &s.nRinging, ch)
			}
		case 120, 123: // all sound / all notes off
			s.clear(&s.held, &s.nHeld, ch)
			s.clear(&s.ringing, &s.nRinging, ch)
		}
	}
}

func (s *sounding) release(ch, k uint8) {
	if !s.held[ch][k] {
		return
	}
	s.held[ch][k] = false
	s.nHeld--
	if s.sustain[ch] {
		s.ringing[ch][k] = true
		s.nRinging++
	}
}

func (s *sounding) clear(set *[16][128]bool, n *int, ch uint8) {
	for k := range set[ch] {
		if set[ch][k] {
			set[ch][k] = false
			*n--
		}
	}
}

// keeps at most pad of silence at each end, reusing evs' backing array. silence
// = nothing sounding, so a held or pedalled final chord is never cut. events
// before the window: notes dropped, everything else (programs, CCs, pitch bend)
// kept at time 0 so the instrument's setup survives. end is when recording
// stopped (it may stop mid-chord). evs must be in time order
func trim(evs []event, end, pad time.Duration) ([]event, error) {
	first := -1
	var snd sounding
	var silentAt uint32 // latest transition to silent
	for i, e := range evs {
		if first < 0 && e.isNoteOn() {
			first = i
		}
		was := snd.on()
		snd.apply(e)
		if was && !snd.on() {
			silentAt = e.at
		}
	}
	if first < 0 {
		return nil, ErrNothingRecorded
	}
	padUs := uint32(min(pad, maxTake).Microseconds())
	endUs := uint32(min(end, maxTake).Microseconds())
	last := silentAt
	if snd.on() { // stopped while something was still sounding
		last = endUs
	}
	var start uint32
	if f := evs[first].at; f > padUs {
		start = f - padUs
	}
	stop := endUs
	if last <= math.MaxUint32-padUs {
		stop = min(last+padUs, endUs)
	}

	out := evs[:0] // write index never passes the read index
	for _, e := range evs {
		switch {
		case e.at < start:
			if !e.isNote() {
				e.at = 0
				out = append(out, e)
			}
		case e.at <= stop:
			e.at -= start
			out = append(out, e)
		}
	}
	return out, nil
}

// format 0, 960 ticks per quarter at 120bpm (1 tick = 1/1920 s), written straight
// to w. The track length goes before the track, so a first pass sizes it.
func writeSMF(w io.Writer, evs []event) error {
	const ticksPerSec = 1920
	tempo := []byte{0x00, 0xFF, 0x51, 0x03, 0x07, 0xA1, 0x20} // delta 0, 500000 µs per quarter
	eot := []byte{0x00, 0xFF, 0x2F, 0x00}

	var vlq [binary.MaxVarintLen32]byte
	enc := func(v uint32) []byte { // MIDI variable-length quantity
		i := len(vlq) - 1
		vlq[i] = byte(v & 0x7F)
		for v >>= 7; v > 0; v >>= 7 {
			i--
			vlq[i] = byte(v&0x7F) | 0x80
		}
		return vlq[i:]
	}
	tick := func(at uint32) uint32 { return uint32((uint64(at)*ticksPerSec + 500_000) / 1_000_000) }

	// pass 1: track length, with running status (a repeated status byte is omitted)
	size := len(tempo) + len(eot)
	var status byte
	var last uint32
	for _, e := range evs {
		t := tick(e.at)
		size += len(enc(t-last)) + int(e.n)
		if e.status() == status {
			size--
		}
		status, last = e.status(), t
	}

	bw := bufio.NewWriter(w)
	_, _ = bw.Write([]byte{'M', 'T', 'h', 'd', 0, 0, 0, 6, 0, 0, 0, 1, 0x03, 0xC0}) // format 0, 1 track, 960 tpq
	_, _ = bw.Write([]byte{'M', 'T', 'r', 'k'})
	_ = binary.Write(bw, binary.BigEndian, uint32(size))
	_, _ = bw.Write(tempo)
	status, last = 0, 0
	for _, e := range evs {
		t := tick(e.at)
		_, _ = bw.Write(enc(t - last))
		b := e.msg[:e.n]
		if e.status() == status {
			b = b[1:]
		}
		_, _ = bw.Write(b)
		status, last = e.status(), t
	}
	_, _ = bw.Write(eot)
	return bw.Flush() // bufio keeps the first write error; Flush returns it
}
