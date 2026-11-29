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

	Path   string         `json:"-"` // what the channel opens, relative to data/
	Source lib.SourceType `json:"-"`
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
