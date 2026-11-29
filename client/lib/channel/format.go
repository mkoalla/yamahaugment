package channel

import (
	"errors"
	"fmt"
	"io"
	"time"

	"yamaclient/lib/store"

	"gitlab.com/gomidi/midi/v2/smf"
)

var ErrNoPlayableEvents = errors.New("no playable events")

// how a store checks MIDI uploads and recordings: the same parse playback
// uses (newEvents), so anything that validates also loads
var MIDIFormat = store.Format{
	Ext:      ".mid",
	Magic:    []byte("MThd"),
	Validate: validateMIDI,
}

func validateMIDI(r io.ReadSeeker) (store.Info, error) {
	rd := smf.ReadTracksFrom(r)
	if err := rd.Error(); err != nil {
		return store.Info{}, err
	}
	evs, trim, err := newEvents(rd)
	if err != nil {
		return store.Info{}, err
	}
	if evs.len() == 0 {
		return store.Info{}, ErrNoPlayableEvents
	}
	info := store.Info{Duration: evs.duration()}
	if trim.n > 0 {
		info.Warnings = append(info.Warnings, fmt.Sprintf(
			"%d stray non-note events after the music ends will be ignored (latest at %v); damaged file?",
			trim.n, trim.last.Round(time.Second)))
	}
	return info, nil
}
