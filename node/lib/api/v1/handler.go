package v1

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"
	"yamanode/lib"
	"yamanode/lib/api"
	"yamanode/lib/channel"
	"yamanode/lib/portwatch"
	"yamanode/lib/recorder"
	"yamanode/lib/settings"
	"yamanode/lib/store"

	"github.com/go-chi/chi/v5"
	"gitlab.com/gomidi/midi/v2/drivers"
)

type Handler struct {
	api.NodeHandler
	*chi.Mux
	init   atomic.Bool
	mx     sync.RWMutex
	queue  *list.List
	config settings.HttpConfig

	qsubscribe chan struct{} // 1-slot level signal, never replaced; doesnt return element (subs compete to pop)
	channels   *channelCache
	worker     *queueWorker
	files      store.Store
	rec        *recorder.Recorder // nil: no input port, /record answers 503
	device     *channel.Device    // nil: output not wrapped, /volume answers 503
	gate       *deviceGate        // the MIDI output's state, shared by every gated route
	ports      PortStatus         // nil: no port watch

	restart       chan struct{}   // POST /restart; 1-slot, read by main
	closing       context.Context // canceled by CancelUploads
	cancelUploads context.CancelFunc
}

// the port watch (portwatch.Watcher), as the API uses it
type PortStatus interface {
	Check() error               // the output's state now
	Status() []portwatch.Report // every port, as of the last check
}

// relative to the working directory, like every other data path
const (
	dataDir   = "data"            // channel.Content paths are relative to this
	songsDir  = "data/songs"      // the file store
	manualDir = "data/manual"     // drop folder, imported into songsDir at startup
	recordDir = "data/recordings" // a timestamped symlink per take, into songsDir
)

// in may be nil (recording off); recOpts come from [midi-device.recording]
// ports: the port watch; every route but /files and /health answers 503 once
// its Check fails. nil: never gated
func NewHandler(driver *drivers.Out, in drivers.In, recOpts recorder.Options, config settings.HttpConfig, ports PortStatus) (*Handler, error) {
	files, err := store.NewDisk(songsDir, channel.MIDIFormat, 0) // size limit is per route (uploads)
	if err != nil {
		return nil, fmt.Errorf("file store: %w", err)
	}
	if n, err := files.SweepStaging(); err != nil {
		log.Printf("store: sweeping %s/.staging: %v", songsDir, err)
	} else if n > 0 {
		log.Printf("store: removed %d leftover staging file(s) from an earlier run", n)
	}
	if n, failed, err := store.Import(context.Background(), files, manualDir); err != nil {
		return nil, fmt.Errorf("importing %s: %w", manualDir, err)
	} else if n+failed > 0 {
		log.Printf("store: imported %d file(s) from %s, %d left in place", n, manualDir, failed)
	}

	cacheSize := config.SongCache
	chs := make([]*channel.Channel, 0, cacheSize)
	for range cacheSize {
		chs = append(chs, channel.New(driver))
	}
	ttl := time.Second * time.Duration(config.Limits.CacheExpirySeconds)
	closing, cancelUploads := context.WithCancel(context.Background())
	return &Handler{
		closing:       closing,
		cancelUploads: cancelUploads,
		Mux:           chi.NewRouter(),
		queue:         list.New(),
		config:        config,
		channels:      newChannelCache(chs, ttl),
		qsubscribe:    make(chan struct{}, 1),
		files:         files,
		rec:           newRecorder(in, files, recOpts),
		device:        deviceOf(driver),
		gate:          newDeviceGate(ports),
		ports:         ports,
		restart:       make(chan struct{}, 1),
	}, nil
}

// the same store instance as uploads: one Disk's mutex covers both
func newRecorder(in drivers.In, files *store.Disk, opts recorder.Options) *recorder.Recorder {
	if in == nil {
		return nil
	}
	if linked, pruned, err := recorder.Relink(files, recordDir); err != nil {
		log.Printf("recordings: relink %s: %v", recordDir, err)
	} else if linked+pruned > 0 {
		log.Printf("recordings: %d link(s) restored, %d dangling removed in %s", linked, pruned, recordDir)
	}
	rec := recorder.New(in, files, recordDir, opts)
	o := rec.Options()
	silence := "never"
	if o.MaxSilence > 0 {
		silence = o.MaxSilence.String()
	}
	log.Printf("recording: pad %v, auto-stop after %s of silence, max %v", o.Pad, silence, o.MaxDuration)
	return rec
}

// fires once per batch of pushes since the last receive; a push made while
// nobody is waiting stays pending instead of being missed
func (h *Handler) AwaitPush() <-chan struct{} {
	return h.qsubscribe
}

// caller must hold h.mx
func (h *Handler) newAPICCR() *api.QueueChangeResponse {
	return &api.QueueChangeResponse{Length: uint(h.queue.Len()), Capacity: h.config.QueueSize}
}
func (h *Handler) Peek(max uint) *api.Queue {
	h.mx.RLock()
	defer h.mx.RUnlock()
	slen := min(uint(h.queue.Len()), max, h.config.QueueSize)
	q := &api.Queue{
		QueueChangeResponse: *h.newAPICCR(),
		Songs:               make([]api.Song, 0, slen),
	}
	if slen == 0 {
		return q
	}

	cur := h.queue.Front()
	for cur != nil && uint(len(q.Songs)) < max {
		q.Songs = append(q.Songs, cur.Value.(api.Song))
		cur = cur.Next()
	}
	return q
}
func (h *Handler) Push(songs ...api.Song) (*api.QueueChangeResponse, error) {
	h.mx.Lock()
	defer h.mx.Unlock()
	if uint(h.queue.Len()+len(songs)) > h.config.QueueSize {
		return nil, api.ErrQueueFull
	}
	for _, s := range songs {
		if s.Source == lib.None || s.Path == "" { // not resolved by HTTPAddQueue
			continue
		}
		h.queue.PushBack(s)
	}

	//release .AwaitPush()
	select {
	case h.qsubscribe <- struct{}{}:
	default: // already pending
	}

	return h.newAPICCR(), nil
}

// peek + remove head under one lock
func (h *Handler) PopFront() (api.Song, bool) {
	h.mx.Lock()
	defer h.mx.Unlock()
	front := h.queue.Front()
	if front == nil {
		return api.Song{}, false
	}
	return h.queue.Remove(front).(api.Song), true
}

func (h *Handler) RemoveIndices(idxs ...uint) *api.QueueChangeResponse {
	h.mx.Lock()
	defer h.mx.Unlock()
	return h.removeIndices(idxs)
}

// like RemoveIndices, but negative idxs count from the back. resolved under the
// same lock as the removal so a concurrent push/pop can't shift them
func (h *Handler) RemoveAt(idxs ...int) (*api.QueueChangeResponse, error) {
	h.mx.Lock()
	defer h.mx.Unlock()
	queueLen := h.queue.Len()
	resolved := make([]uint, 0, min(queueLen, len(idxs)))
	for _, idx := range idxs {
		if len(resolved) >= queueLen {
			break
		}
		if idx < 0 {
			idx += queueLen
		}
		if idx < 0 || idx >= queueLen {
			return nil, api.ErrBadIndex
		}
		resolved = append(resolved, uint(idx))
	}
	return h.removeIndices(resolved), nil
}

// caller must hold h.mx
func (h *Handler) removeIndices(idxs []uint) *api.QueueChangeResponse {
	if len(idxs) == 0 {
		return h.newAPICCR()
	}
	imap := make(map[uint]int)
	var maxQi uint = 0
	for _, idx := range idxs {
		imap[idx] = 1
		maxQi = max(maxQi, idx) //break early
	}

	var qi uint = 0
	cur := h.queue.Front()
	for cur != nil {
		next := cur.Next()
		if _, ok := imap[qi]; ok {
			h.queue.Remove(cur)
		}
		if qi == maxQi {
			break
		}
		cur = next
		qi++
	}
	return h.newAPICCR()
}

// matched by ID: clients send {"id": ...} only
func (h *Handler) RemoveSongs(songs ...api.Song) *api.QueueChangeResponse {
	smap := make(map[string]int)
	maxDel := len(songs)
	for _, song := range songs {
		smap[song.ID]++
	}

	h.mx.Lock()
	defer h.mx.Unlock()

	cur := h.queue.Front()
	del := 0
	for cur != nil && del < maxDel {
		next := cur.Next()
		v := cur.Value.(api.Song)
		if count := smap[v.ID]; count > 0 {
			h.queue.Remove(cur)
			smap[v.ID]--
			del++
		}
		cur = next
	}
	return h.newAPICCR()

}
func (h *Handler) Clear() *api.QueueChangeResponse {
	h.mx.Lock()
	defer h.mx.Unlock()
	h.queue.Init()
	return h.newAPICCR()
}

// the live-adjustable wrapper main puts around the out port
func deviceOf(driver *drivers.Out) *channel.Device {
	if driver == nil {
		return nil
	}
	d, _ := (*driver).(*channel.Device)
	return d
}

// for shutdown, after HTTP has stopped: release the instrument first, then save
// a running take last, so everything else is already unloaded while it writes.
// A save isn't time-limited; if it ever outlasted the OS's stop timeout, the
// process is killed and the take lost, like before graceful shutdown existed
// Restarts delivers POST /restart requests; whoever reads it restarts the node
func (h *Handler) Restarts() <-chan struct{} { return h.restart }

// CancelUploads aborts uploads still receiving their body, before a restart's
// Shutdown, so a slow client can't hold it up. A plain shutdown doesn't call
// it: uploads get Shutdown's grace period to finish
func (h *Handler) CancelUploads() { h.cancelUploads() }

func (h *Handler) Close() {
	if h.worker != nil {
		h.worker.shutdown()
		log.Println("shutdown: player stopped, notes released")
	}
	if h.rec != nil && h.rec.Recording() {
		log.Println("shutdown: saving the running recording")
		if err := h.rec.Stop(); err != nil && !errors.Is(err, recorder.ErrNotRecording) {
			log.Printf("shutdown: recording: %v", err)
		}
	}
}
