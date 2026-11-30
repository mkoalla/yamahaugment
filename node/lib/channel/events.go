package channel

import (
	"cmp"
	"errors"
	"math"
	"slices"
	"time"

	"gitlab.com/gomidi/midi/v2/smf"
)

var ErrContentTooLong = errors.New("content longer than ~71min")

// non-note events further than this past the last note are dropped. damaged
// files can end a track with junk whose huge deltas put it hours in (one put a
// program change 66h into a 4min song); a pedal release or fade after the final
// chord still fits
const trailingTolerance = 10 * time.Second

// what newEvents dropped as junk
type trimmed struct {
	n    int
	last time.Duration // time of the latest dropped event
}

// playable events in time order, packed so a song costs ~12B/event instead of
// smf's ~40B (32B struct + an allocation per message). built once at load;
// the smf.TracksReader is dropped afterwards
type events struct {
	at   []uint32 // µs from start
	end  []uint32 // message i is data[end[i-1]:end[i]]
	data []byte

	velMedian uint8 // median note-on velocity; 0 if there are no notes
}

func newEvents(rd *smf.TracksReader) (*events, trimmed, error) {
	type ev struct {
		at    int64
		msg   []byte
		track int
	}
	type trackNotes struct {
		last  int64
		chans uint16 // bit n: notes played on channel n
	}
	var evs []ev // transient; points into rd's messages
	notes := map[int]*trackNotes{}
	rd.Do(func(te smf.TrackEvent) {
		if !te.Message.IsPlayable() {
			return
		}
		evs = append(evs, ev{te.AbsMicroSeconds, te.Message, te.TrackNo})
		if isNoteEvent(te.Message) {
			tn := notes[te.TrackNo]
			if tn == nil {
				tn = &trackNotes{}
				notes[te.TrackNo] = tn
			}
			tn.last = max(tn.last, te.AbsMicroSeconds)
			tn.chans |= 1 << (te.Message[0] & 0x0F)
		}
	})
	if err := rd.Error(); err != nil {
		return nil, trimmed{}, err
	}

	var trim trimmed
	drop := func(e ev) {
		trim.n++
		trim.last = max(trim.last, time.Duration(e.at)*time.Microsecond)
	}
	// junk tail inside a track: after that track's last note, a channel message
	// on a channel the track never plays notes on (format 1 tracks are almost
	// always one channel; one damaged drum track ended in program changes and
	// pitch bends for other channels)
	evs = slices.DeleteFunc(evs, func(e ev) bool {
		tn, s := notes[e.track], e.msg[0]
		if tn == nil || e.at <= tn.last || s < 0x80 || s >= 0xF0 || tn.chans&(1<<(s&0x0F)) != 0 {
			return false
		}
		drop(e)
		return true
	})

	// Do walks track by track; stable keeps same-time order within a track
	slices.SortStableFunc(evs, func(a, b ev) int { return cmp.Compare(a.at, b.at) })

	last := len(evs) - 1
	for last >= 0 && !isNoteEvent(evs[last].msg) {
		last--
	}
	if last >= 0 { // no notes at all: nothing to measure the tail against
		cutoff := evs[last].at + trailingTolerance.Microseconds()
		keep, _ := slices.BinarySearchFunc(evs, cutoff+1, func(e ev, t int64) int { return cmp.Compare(e.at, t) })
		for _, e := range evs[keep:] {
			drop(e)
		}
		evs = evs[:keep]
	}
	if len(evs) > 0 && evs[len(evs)-1].at > math.MaxUint32 {
		return nil, trim, ErrContentTooLong
	}

	size := 0
	for _, ev := range evs {
		size += len(ev.msg)
	}

	e := &events{
		at:   make([]uint32, len(evs)),
		end:  make([]uint32, len(evs)),
		data: make([]byte, 0, size),
	}
	var hist [128]int // note-on velocities, for the median
	nNotes := 0
	for i, ev := range evs {
		e.data = append(e.data, ev.msg...)
		e.at[i], e.end[i] = uint32(ev.at), uint32(len(e.data))
		if m := ev.msg; len(m) == 3 && m[0]&0xF0 == 0x90 && m[2] > 0 {
			hist[m[2]&0x7F]++
			nNotes++
		}
	}
	for v, seen := 1, 0; v < 128 && nNotes > 0; v++ { // lower median
		if seen += hist[v]; seen*2 >= nNotes {
			e.velMedian = uint8(v)
			break
		}
	}
	return e, trim, nil
}

func (e *events) len() int { return len(e.at) }

func (e *events) time(i int) time.Duration {
	return time.Duration(e.at[i]) * time.Microsecond
}

func (e *events) msg(i int) []byte {
	var from uint32
	if i > 0 {
		from = e.end[i-1]
	}
	return e.data[from:e.end[i]]
}

// time of the last playable event
func (e *events) duration() time.Duration {
	if e.len() == 0 {
		return 0
	}
	return e.time(e.len() - 1)
}
