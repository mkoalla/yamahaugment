package api

import (
	"errors"
	"fmt"
	"time"
	"yamanode/lib"
	"yamanode/lib/store"
)

var (
	ErrBadRequest = errors.New("")
	ErrQueueFull  = fmt.Errorf("queue will not fit request%w", ErrBadRequest)
	ErrBadIndex   = fmt.Errorf("queue index out of range%w", ErrBadRequest)
	ErrQueueEmpty = errors.New("queue is empty")
)

type SourceType = lib.SourceType
type PlayerStatus = lib.PlayerStatus

type NodeHandlerQueue interface {
	Peek(max uint) *Queue
	Push(songs ...Song) (*QueueChangeResponse, error)
	RemoveIndices(idxs ...uint) *QueueChangeResponse
	RemoveSongs(songs ...Song) *QueueChangeResponse
	Clear() *QueueChangeResponse
}
type NodeHandler interface {
	NodeHandlerQueue
}

// clients send only ID. Name and Duration are filled from the store for
// display; Path and Source are set server-side (HTTPAddQueue) and never
// decoded, so a request can't point the channel at an arbitrary file
type Song struct {
	ID       string        `json:"id"`
	Name     string        `json:"name,omitempty"`
	Duration time.Duration `json:"duration,omitempty"`

	Path      string         `json:"-"` // what the channel opens, relative to data/
	Source    lib.SourceType `json:"-"`
	Recording bool           `json:"-"` // store source "recording": its own velocity limit
}

type QueueChangeResponse struct {
	Length   uint `json:"length"`
	Capacity uint `json:"capacity"`
}

// Length/Capacity always based off queue size (not peeked)
type Queue struct {
	QueueChangeResponse
	Songs []Song `json:"songs"`
}

type Active interface{} // placeholder for types not crossing boundary (see player.go)

type PlayerPatchable struct {
	Elapsed *time.Duration `json:"elapsed"`
	Delta   *time.Duration `json:"delta"`
	Status  *string        `json:"status"` //player status; only (omit)/Paused/Playing/Stopped
}
type PlayerSongMetadata struct {
	Start   time.Time     `json:"start"`
	Elapsed time.Duration `json:"elapsed"`
	End     time.Duration `json:"remaining"`
}
type Player struct {
	Current  *Song              `json:"current-song"`
	Status   string             `json:"status"`
	Metadata PlayerSongMetadata `json:"metadata"`
	Active   Active             `json:"-"`
}

// GET /files, POST /files/new; defined by the store, which stays free of project imports
type FileMetadata = store.Meta

// GET /volume, and the response to PATCH /volume
// all live; a song's note-on velocity goes out as v*(bound/median)*(max/127)
type Volume struct {
	Max        uint8 `json:"max"`        // 0-127; scales every song proportionally (master volume)
	Recordings uint8 `json:"recordings"` // the same, for songs recorded on this node
	// [min, max]: songs whose median velocity is above max are scaled down to
	// it, below min scaled up to it; in range, and recordings, are untouched.
	// [0, 127] = off
	TargetMedianRange [2]uint8 `json:"target-median-range"`
	ChannelVolume     uint8    `json:"channel-volume"` // CC 7 values above this are clamped; 127 = off
}

// PATCH /volume body: any subset of the fields, each value 0-127
type VolumePatch struct {
	Max               *int  `json:"max"`
	Recordings        *int  `json:"recordings"`
	TargetMedianRange []int `json:"target-median-range"` // [min, max], min <= max, max >= 1
	ChannelVolume     *int  `json:"channel-volume"`
}

// GET /record
type RecordStatus struct {
	Active  bool          `json:"active"`
	Started *time.Time    `json:"started,omitempty"` // nil when idle
	Elapsed time.Duration `json:"elapsed"`           // 0 when idle
	Last    *RecordTake   `json:"last,omitempty"`    // the most recent finished take
}

// how a take ended; File is nil when nothing was saved (canceled, nothing played, failed)
type RecordTake struct {
	Started time.Time     `json:"started"`
	Ended   time.Time     `json:"ended"`
	Reason  string        `json:"reason"` // stopped | silence | max-duration | canceled
	File    *FileMetadata `json:"file,omitempty"`
	Error   string        `json:"error,omitempty"`
}

// GET|HEAD /health: 200 while the MIDI output is usable, else 503
type Health struct {
	OK     bool          `json:"ok"` // = Driver.OK: everything else only reports
	Player Player        `json:"player"`
	Record *RecordStatus `json:"record"` // null: no input port
	Driver DriverHealth  `json:"driver"`
}

type DriverHealth struct {
	OK    bool         `json:"ok"`              // false stays false until the node restarts
	Error string       `json:"error,omitempty"` // why the device routes answer 503
	Ports []DriverPort `json:"ports"`           // as of the last check
}

type DriverPort struct {
	Name      string `json:"name"`
	Direction string `json:"direction"` // out | in
	Exists    bool   `json:"exists"`
	Connected bool   `json:"connected"`         // an input is connected only during a take
	Problem   string `json:"problem,omitempty"` // e.g. disconnected
}

// POST /record/start, /record/stop, /record/cancel: always 200 unless recording
// is unavailable (503) or saving failed (500)
type RecordResult struct {
	Action  string       `json:"action"`  // start | stop | cancel
	Ignored bool         `json:"ignored"` // nothing to do: already recording / not recording
	Status  RecordStatus `json:"status"`  // state after the command
	// stop: the most recent take's file, also when ignored (an auto-stop got
	// there first). nil if that take saved nothing, e.g. it was canceled
	File     *FileMetadata `json:"file,omitempty"`
	Warnings []string      `json:"warnings,omitempty"` // saved, but: nothing played, events dropped, link failed
}
