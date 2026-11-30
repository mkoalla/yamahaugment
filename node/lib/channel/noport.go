package channel

import "errors"

var ErrNoPort = errors.New("no MIDI out port")

// NoPort stands in for an out port that couldn't be found or opened at
// startup, so the Device (and every channel holding it) still has something to
// call; the API's device gate keeps playback from reaching it
type NoPort struct{}

func (NoPort) Open() error             { return ErrNoPort }
func (NoPort) Close() error            { return nil }
func (NoPort) IsOpen() bool            { return false }
func (NoPort) Number() int             { return -1 }
func (NoPort) String() string          { return ErrNoPort.Error() }
func (NoPort) Underlying() interface{} { return nil }
func (NoPort) Send([]byte) error       { return ErrNoPort }
