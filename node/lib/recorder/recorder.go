// Package recorder captures what's played on a MIDI input into the file store
// (Source "recording"), trimmed to at most Options.Pad of silence at each end,
// with a timestamped symlink per take in a links folder.
package recorder

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	compiled_drv "yamanode/drivers"
	"yamanode/lib/store"

	"gitlab.com/gomidi/midi/v2"
	"gitlab.com/gomidi/midi/v2/drivers"
)

var (
	ErrRecording       = errors.New("already recording")
	ErrNotRecording    = errors.New("not recording")
	ErrNothingRecorded = errors.New("nothing was played")
	ErrDropped         = errors.New("input events dropped (buffer full)") // the take is still saved
	ErrNoInput         = errors.New("no input port")
)

// why a session ended: Stop and auto-stop save, Cancel discards
var (
	errStopped  = errors.New("stopped")
	errCanceled = errors.New("canceled")
	errSilence  = errors.New("silence timeout")
	errMaxTake  = errors.New("max duration reached")
)

const Source = "recording" // store.Meta.Source of every take

// for Pad: keep no silence; for MaxSilence: never auto-stop on silence.
// (0 means "use the default" in Options, so "none" needs its own value)
const Off time.Duration = -1

type Options struct {
	Pad        time.Duration // max silence kept at each end; 0 = 1s, Off = none
	MaxSilence time.Duration // auto-stop after this long with nothing sounding; 0 = 1min, Off = never
	// auto-stop (and save) a take this long; 0 = 1h, capped at 70min to stay clear
	// of the ~71m35s files can hold (uint32 µs, also playback's limit)
	MaxDuration time.Duration
	Buffer      int // input events queued for the worker; 0 = 4096
}

const maxDurationCap = 70 * time.Minute

// what the recorder needs from the file store; *store.Disk satisfies it. Pass
// the instance the rest of the node uses: one Disk's mutex is what keeps
// publish, list and delete safe against each other
type Store interface {
	store.Creator
	Path(id string) (string, error)
}

// what Relink needs; *store.Disk satisfies it
type Library interface {
	List() ([]store.Meta, error)
	Path(id string) (string, error)
}

type Recorder struct {
	in      drivers.In
	st      Store
	linkDir string // e.g. data/recordings
	opts    Options

	mx   sync.Mutex
	sess *session // nil when idle
	err  error    // sticky: the last session's failure, cleared by Start
	last *Take    // the most recent finished session, whatever its outcome
}

// how a session ended. File is nil unless a take was saved: canceled,
// nothing played, or a failed save
type Take struct {
	Started, Ended time.Time
	Reason         string // stopped | silence | max-duration | canceled
	File           *store.Meta
	Err            error
}

func reason(cause error) string {
	switch {
	case errors.Is(cause, errCanceled):
		return "canceled"
	case errors.Is(cause, errSilence):
		return "silence"
	case errors.Is(cause, errMaxTake):
		return "max-duration"
	default:
		return "stopped"
	}
}

type session struct {
	t0       time.Time
	cancel   context.CancelCauseFunc
	staged   store.Staged
	events   chan event
	dropped  atomic.Int64
	unlisten func()
	closeIn  bool // we opened the port, so we close it

	done chan struct{}
	err  error       // result, readable once done is closed
	file *store.Meta // the committed take, if any
}

func New(in drivers.In, st Store, linkDir string, opts Options) *Recorder {
	switch {
	case opts.Pad == 0:
		opts.Pad = time.Second
	case opts.Pad < 0:
		opts.Pad = 0
	}
	switch {
	case opts.MaxSilence == 0:
		opts.MaxSilence = time.Minute
	case opts.MaxSilence < 0:
		opts.MaxSilence = Off // run() never arms the silence timer
	}
	if opts.MaxDuration == 0 {
		opts.MaxDuration = time.Hour
	}
	opts.MaxDuration = min(opts.MaxDuration, maxDurationCap)
	if opts.Buffer == 0 {
		opts.Buffer = 4096
	}
	if compiled_drv.MIDI == "midicatdrv" {
		log.Printf("recorder: built with %s, whose open input ports busy-spin a CPU core; build with cgo (rtmididrv) for recording", compiled_drv.MIDI)
	}
	return &Recorder{in: in, st: st, linkDir: linkDir, opts: opts}
}

// errors are setup only (port, store); once it returns nil the worker is running
// and anything that goes wrong later is reported by Stop/Cancel and Err
func (r *Recorder) Start() error {
	r.mx.Lock()
	defer r.mx.Unlock()
	if r.sess != nil {
		return ErrRecording
	}
	if r.in == nil {
		return ErrNoInput
	}
	t0 := time.Now()
	name := t0.Format("Recording_2006-01-02_15-04-05.mid")
	// not the session ctx: Stop cancels that, and Commit must still run
	staged, err := r.st.Create(context.Background(), name, Source)
	if err != nil {
		return fmt.Errorf("recorder: %w", err)
	}
	s := &session{t0: t0, staged: staged, events: make(chan event, r.opts.Buffer), done: make(chan struct{})}
	wasOpen := r.in.IsOpen()
	s.unlisten, err = midi.ListenTo(r.in, func(msg midi.Message, _ int32) {
		if len(msg) == 0 || msg[0] < 0x80 || msg[0] >= 0xF0 {
			return // channel voice messages only; no clock, sense or sysex
		}
		e, ok := newEvent(time.Since(t0), msg)
		if !ok {
			return
		}
		select { // runs on the driver's thread: never block it
		case s.events <- e:
		default:
			s.dropped.Add(1)
		}
	})
	if err != nil {
		_ = staged.Abort()
		if !wasOpen {
			_ = r.in.Close()
		}
		return fmt.Errorf("recorder: listening on %s: %w", r.in, err)
	}
	s.closeIn = !wasOpen
	var ctx context.Context
	ctx, s.cancel = context.WithCancelCause(context.Background())
	r.sess, r.err = s, nil
	go r.run(ctx, s)
	return nil
}

// end the take and save it; blocks until saved
func (r *Recorder) Stop() error { return r.end(errStopped) }

// end the take and discard it; blocks until the port is released
func (r *Recorder) Cancel() error { return r.end(errCanceled) }

func (r *Recorder) end(cause error) error {
	r.mx.Lock()
	s := r.sess
	r.mx.Unlock()
	if s == nil {
		return ErrNotRecording
	}
	s.cancel(cause) // first cause wins if auto-stop got there already
	<-s.done
	return s.err
}

func (r *Recorder) Err() error {
	r.mx.Lock()
	defer r.mx.Unlock()
	return r.err
}

// when the running session started
func (r *Recorder) Started() (time.Time, bool) {
	r.mx.Lock()
	defer r.mx.Unlock()
	if r.sess == nil {
		return time.Time{}, false
	}
	return r.sess.t0, true
}

// the most recent finished session; after Stop/Cancel return, it's that session
func (r *Recorder) Last() (Take, bool) {
	r.mx.Lock()
	defer r.mx.Unlock()
	if r.last == nil {
		return Take{}, false
	}
	return *r.last, true
}

// the effective options, defaults filled in
func (r *Recorder) Options() Options { return r.opts }

func (r *Recorder) Recording() bool {
	r.mx.Lock()
	defer r.mx.Unlock()
	return r.sess != nil
}

// wakes only on input, the silence deadline, or Stop/Cancel; every exit goes
// through ctx so context.Cause decides save vs discard
func (r *Recorder) run(ctx context.Context, s *session) {
	var evs []event
	var snd sounding
	// armed: silent until something's played. Off: never fires
	silence := time.NewTimer(max(r.opts.MaxSilence, 0))
	if r.opts.MaxSilence < 0 {
		silence.Stop()
	}
	defer silence.Stop()
	limit := time.NewTimer(r.opts.MaxDuration)
	defer limit.Stop()
loop:
	for {
		select {
		case e := <-s.events:
			was := snd.on()
			snd.apply(e)
			evs = append(evs, e)
			switch {
			case !was && snd.on():
				silence.Stop()
			case was && !snd.on() && r.opts.MaxSilence > 0:
				silence.Reset(r.opts.MaxSilence)
			}
		case <-silence.C:
			s.cancel(errSilence)
		case <-limit.C:
			s.cancel(errMaxTake)
		case <-ctx.Done():
			break loop
		}
	}
	end := min(time.Since(s.t0), r.opts.MaxDuration)
	s.unlisten()
	if s.closeIn {
		_ = r.in.Close()
	}
	for drained := false; !drained; { // whatever arrived before the listener stopped
		select {
		case e := <-s.events:
			if time.Duration(e.at)*time.Microsecond <= end {
				evs = append(evs, e)
			}
		default:
			drained = true
		}
	}

	cause := context.Cause(ctx)
	s.err = r.save(cause, s, evs, end)
	r.mx.Lock()
	r.sess, r.err = nil, s.err
	r.last = &Take{Started: s.t0, Ended: s.t0.Add(end), Reason: reason(cause), File: s.file, Err: s.err}
	r.mx.Unlock()
	close(s.done)
}

func (r *Recorder) save(cause error, s *session, evs []event, end time.Duration) error {
	if errors.Is(cause, errCanceled) {
		return s.staged.Abort()
	}
	evs, err := trim(evs, end, r.opts.Pad)
	if err != nil {
		_ = s.staged.Abort()
		return err
	}
	if err := writeSMF(s.staged, evs); err != nil {
		_ = s.staged.Abort()
		return fmt.Errorf("recorder: writing: %w", err)
	}
	meta, err := s.staged.Commit() // validates with playback's parse
	if err != nil {
		return fmt.Errorf("recorder: %w", err)
	}
	s.file = &meta
	log.Printf("recorder: saved %s as %s (%v, %s)", meta.Name, meta.ID, meta.Duration.Round(time.Millisecond), cause)

	var errs []error
	if n := s.dropped.Load(); n > 0 {
		errs = append(errs, fmt.Errorf("%w: %d", ErrDropped, n))
	}
	if _, err := r.link(meta); err != nil {
		errs = append(errs, fmt.Errorf("recorder: saved, but linking failed: %w", err))
	}
	return errors.Join(errs...)
}

func (r *Recorder) link(m store.Meta) (bool, error) { return link(r.st, r.linkDir, m) }

// linkDir/<Meta.Name> -> the stored file (relative, so the data folder can move).
// true if it created a link; a name taken by another target gets _2, _3...
func link(st interface{ Path(string) (string, error) }, linkDir string, m store.Meta) (bool, error) {
	p, err := st.Path(m.ID)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		return false, err
	}
	absDir, err := filepath.Abs(linkDir)
	if err != nil {
		return false, err
	}
	absP, err := filepath.Abs(p)
	if err != nil {
		return false, err
	}
	target, err := filepath.Rel(absDir, absP)
	if err != nil {
		return false, err
	}
	base := strings.TrimSuffix(filepath.Base(m.Name), ".mid") // never a path from metadata
	for i := 1; ; i++ {
		name := base + ".mid"
		if i > 1 {
			name = fmt.Sprintf("%s_%d.mid", base, i)
		}
		path := filepath.Join(linkDir, name)
		existing, err := os.Readlink(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			return true, os.Symlink(target, path)
		case err == nil && existing == target:
			return false, nil // already linked
		}
		// taken by another link or by a regular file: try the next name
	}
}

// for startup: deletes symlinks in linkDir whose target is gone, then links every
// stored recording that lacks one. Other files in linkDir are left alone.
func Relink(lib Library, linkDir string) (linked, pruned int, err error) {
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		return 0, 0, err
	}
	ents, err := os.ReadDir(linkDir)
	if err != nil {
		return 0, 0, err
	}
	for _, e := range ents {
		path := filepath.Join(linkDir, e.Name())
		if e.Type()&os.ModeSymlink == 0 {
			continue
		}
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) { // dangling
			if err := os.Remove(path); err != nil {
				return linked, pruned, err
			}
			pruned++
		}
	}
	metas, listErr := lib.List() // partial results still usable
	var errs []error
	if listErr != nil {
		errs = append(errs, listErr)
	}
	for _, m := range metas {
		if m.Source != Source {
			continue
		}
		made, err := link(lib, linkDir, m)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", m.ID, err))
			continue
		}
		if made {
			linked++
		}
	}
	return linked, pruned, errors.Join(errs...)
}
