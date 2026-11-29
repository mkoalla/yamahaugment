// Package store keeps files on disk, content-addressed by SHA-256. Input is
// streamed: a Staged file is written (and may be seeked, e.g. by a recorder
// patching chunk lengths), then validated and atomically published on Commit.
// It knows nothing about HTTP or MIDI; the file format is injected.
package store

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	ErrBadFormat = errors.New("not the expected file format") // magic mismatch, while streaming
	ErrInvalid   = errors.New("file failed validation")       // full check, at Commit
	ErrTooLarge  = errors.New("file exceeds the size limit")
	ErrClosed    = errors.New("staged file already committed or aborted")
	ErrNotFound  = errors.New("no such file") // also for malformed ids
)

// what a Format's full check reports about a valid file
type Info struct {
	Duration time.Duration
	Warnings []string // valid but suspicious, e.g. junk that playback will ignore
}

type Format struct {
	Ext   string // e.g. ".mid"
	Magic []byte // the file must start with this; checked while bytes stream in
	// full check of the complete file, run at Commit
	Validate func(r io.ReadSeeker) (Info, error)
}

type Meta struct {
	ID       string        `json:"id"`   // hex SHA-256 of the content
	Name     string        `json:"name"` // display name; never used as a path
	Source   string        `json:"source"`
	Size     int64         `json:"size"`
	Duration time.Duration `json:"duration"`
	Warnings []string      `json:"warnings,omitempty"`
	Created  time.Time     `json:"created"`
}

// what callers stream into
type Creator interface {
	Create(ctx context.Context, name, source string) (Staged, error)
}

type Reader interface {
	Stat(id string) (Meta, error)
	// contents plus metadata; the file stays readable until closed, even if
	// deleted meanwhile (a song being played survives its deletion)
	Open(id string) (io.ReadSeekCloser, Meta, error)
	// every readable file, oldest first. a non-nil error names entries that
	// couldn't be read; the rest are still returned
	List() ([]Meta, error)
	// where the file is on the local filesystem, for readers that open by path
	Path(id string) (string, error)
}

// *Disk implements it
type Store interface {
	Creator
	Reader
	Delete(id string) error
}

// a file being written: invisible to readers until Commit
type Staged interface {
	io.Writer
	io.Seeker
	Commit() (Meta, error) // validate, hash, publish; returns the existing Meta for duplicate content
	Abort() error          // discard; safe to call after Commit or twice
}

// Create + copy + Commit, aborting on any error or ctx cancellation
func Put(ctx context.Context, s Creator, name, source string, r io.Reader) (Meta, error) {
	st, err := s.Create(ctx, name, source)
	if err != nil {
		return Meta{}, err
	}
	if _, err := io.Copy(st, r); err != nil {
		_ = st.Abort()
		return Meta{}, err
	}
	return st.Commit()
}

type Disk struct {
	dir     string
	staging string
	format  Format
	maxSize int64      // 0 = unlimited
	mx      sync.Mutex // serializes publishing and the read side's file+meta pairs
}

var _ Store = (*Disk)(nil)

// dir holds <id><ext> plus <id>.json metadata; staging files live in dir/.staging
// so publishing is a same-filesystem rename. Leftovers there are from a crash.
func NewDisk(dir string, f Format, maxSize int64) (*Disk, error) {
	staging := filepath.Join(dir, ".staging")
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return nil, err
	}
	return &Disk{dir: dir, staging: staging, format: f, maxSize: maxSize}, nil
}

func (d *Disk) path(id string) string     { return filepath.Join(d.dir, id+d.format.Ext) }
func (d *Disk) metaPath(id string) string { return filepath.Join(d.dir, id+".json") }

func (d *Disk) Create(ctx context.Context, name, source string) (Staged, error) {
	f, err := os.CreateTemp(d.staging, "*"+d.format.Ext)
	if err != nil {
		return nil, err
	}
	return &diskStaged{d: d, f: f, ctx: ctx, name: name, source: source}, nil
}

type diskStaged struct {
	d            *Disk
	f            *os.File
	ctx          context.Context
	name, source string

	pos     int64
	sniff   []byte // first bytes written from offset 0, until len(Magic)
	sniffed bool   // magic confirmed, or skipped because of an early seek
	closed  bool
}

func (s *diskStaged) Write(p []byte) (int, error) {
	if s.closed {
		return 0, ErrClosed
	}
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	if lim := s.d.maxSize; lim > 0 && s.pos+int64(len(p)) > lim {
		return 0, fmt.Errorf("%w (%d bytes)", ErrTooLarge, lim)
	}
	if magic := s.d.format.Magic; !s.sniffed && s.pos == int64(len(s.sniff)) {
		s.sniff = append(s.sniff, p[:min(len(p), len(magic)-len(s.sniff))]...)
		if !bytes.HasPrefix(magic, s.sniff) {
			return 0, ErrBadFormat
		}
		s.sniffed = len(s.sniff) == len(magic)
	}
	n, err := s.f.Write(p)
	s.pos += int64(n)
	return n, err
}

func (s *diskStaged) Seek(offset int64, whence int) (int64, error) {
	if s.closed {
		return 0, ErrClosed
	}
	pos, err := s.f.Seek(offset, whence)
	if err == nil {
		s.pos = pos
		if !s.sniffed && pos != int64(len(s.sniff)) {
			s.sniffed = true // non-sequential writer: leave it to Validate
		}
	}
	return pos, err
}

func (s *diskStaged) Abort() error {
	if s.closed {
		return nil
	}
	s.closed = true
	_ = s.f.Close()
	return os.Remove(s.f.Name())
}

func (s *diskStaged) Commit() (Meta, error) {
	if s.closed {
		return Meta{}, ErrClosed
	}
	if err := s.ctx.Err(); err != nil {
		_ = s.Abort()
		return Meta{}, err
	}
	meta, err := s.check()
	if err != nil {
		_ = s.Abort()
		return Meta{}, err
	}
	if err := s.f.Sync(); err != nil { // contents on disk before the rename makes them visible
		_ = s.Abort()
		return Meta{}, err
	}
	s.closed = true
	_ = s.f.Close()

	d := s.d
	d.mx.Lock()
	defer d.mx.Unlock()
	if existing, err := d.readMeta(meta.ID); err == nil { // same content already stored
		_ = os.Remove(s.f.Name())
		return existing, nil
	}
	if err := os.Rename(s.f.Name(), d.path(meta.ID)); err != nil {
		_ = os.Remove(s.f.Name())
		return Meta{}, err
	}
	if err := d.writeMeta(meta); err != nil {
		return Meta{}, err
	}
	return meta, nil
}

// full validation and hashing of the staged contents
func (s *diskStaged) check() (Meta, error) {
	f := s.d.format
	if !bytes.HasPrefix(s.headBytes(len(f.Magic)), f.Magic) {
		return Meta{}, ErrBadFormat
	}
	if _, err := s.f.Seek(0, io.SeekStart); err != nil {
		return Meta{}, err
	}
	var info Info
	if f.Validate != nil {
		var err error
		if info, err = f.Validate(s.f); err != nil {
			return Meta{}, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
	}
	if _, err := s.f.Seek(0, io.SeekStart); err != nil {
		return Meta{}, err
	}
	h := sha256.New()
	size, err := io.Copy(h, s.f)
	if err != nil {
		return Meta{}, err
	}
	return Meta{
		ID:       hex.EncodeToString(h.Sum(nil)),
		Name:     s.name,
		Source:   s.source,
		Size:     size,
		Duration: info.Duration,
		Warnings: info.Warnings,
		Created:  time.Now().UTC(),
	}, nil
}

// the file's first n bytes as they are now (a seeking writer may have rewritten them)
func (s *diskStaged) headBytes(n int) []byte {
	b := make([]byte, n)
	m, _ := s.f.ReadAt(b, 0)
	return b[:m]
}

func (d *Disk) readMeta(id string) (Meta, error) {
	b, err := os.ReadFile(d.metaPath(id))
	if err != nil {
		return Meta{}, err
	}
	var m Meta
	return m, json.Unmarshal(b, &m)
}

// temp + rename, so a crash never leaves half a metadata file
func (d *Disk) writeMeta(m Meta) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(d.staging, "*.json")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), d.metaPath(m.ID))
}

// ids become paths, so only accept exactly what Commit produces: 64 lowercase hex
func validID(id string) bool {
	if len(id) != sha256.Size*2 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (d *Disk) Stat(id string) (Meta, error) {
	if !validID(id) {
		return Meta{}, ErrNotFound
	}
	d.mx.Lock()
	defer d.mx.Unlock()
	return d.stat(id)
}

// caller holds d.mx. a file without readable metadata (a crash between
// Commit's rename and its metadata write) gets it rebuilt from the file
func (d *Disk) stat(id string) (Meta, error) {
	fi, err := os.Stat(d.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return Meta{}, ErrNotFound
	} else if err != nil {
		return Meta{}, err
	}
	if m, err := d.readMeta(id); err == nil {
		return m, nil
	}
	f, err := os.Open(d.path(id))
	if err != nil {
		return Meta{}, err
	}
	defer func() { _ = f.Close() }() // read-only: nothing to lose
	var info Info
	if d.format.Validate != nil {
		if info, err = d.format.Validate(f); err != nil {
			return Meta{}, fmt.Errorf("%w: stored %s: %w", ErrInvalid, id, err)
		}
	}
	m := Meta{
		ID:       id,
		Name:     id,
		Source:   "recovered",
		Size:     fi.Size(),
		Duration: info.Duration,
		Warnings: info.Warnings,
		Created:  fi.ModTime().UTC(),
	}
	return m, d.writeMeta(m)
}

func (d *Disk) Open(id string) (io.ReadSeekCloser, Meta, error) {
	if !validID(id) {
		return nil, Meta{}, ErrNotFound
	}
	d.mx.Lock()
	defer d.mx.Unlock()
	m, err := d.stat(id)
	if err != nil {
		return nil, Meta{}, err
	}
	f, err := os.Open(d.path(id))
	if err != nil {
		return nil, Meta{}, err
	}
	return f, m, nil
}

func (d *Disk) List() ([]Meta, error) {
	d.mx.Lock() // before ReadDir: a Delete in between would turn into a bogus error
	defer d.mx.Unlock()
	ents, err := os.ReadDir(d.dir)
	if err != nil {
		return nil, err
	}
	var out []Meta
	var errs []error
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), d.format.Ext)
		if !ok || !e.Type().IsRegular() || !validID(id) {
			continue // .staging, metadata, anything not ours
		}
		m, err := d.stat(id)
		if errors.Is(err, ErrNotFound) {
			continue
		} else if err != nil {
			errs = append(errs, err)
			continue
		}
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b Meta) int {
		return cmp.Or(a.Created.Compare(b.Created), cmp.Compare(a.ID, b.ID))
	})
	return out, errors.Join(errs...)
}

// file first, so a crash in between leaves orphan metadata (ignored by List,
// cleaned by the next Delete) rather than a file whose metadata is gone
func (d *Disk) Delete(id string) error {
	if !validID(id) {
		return ErrNotFound
	}
	d.mx.Lock()
	defer d.mx.Unlock()
	err := os.Remove(d.path(id))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if merr := os.Remove(d.metaPath(id)); merr != nil && !errors.Is(merr, fs.ErrNotExist) {
		return merr
	}
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNotFound
	}
	return nil
}

func (d *Disk) Path(id string) (string, error) {
	if !validID(id) {
		return "", ErrNotFound
	}
	p := d.path(id)
	if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
		return "", ErrNotFound
	} else if err != nil {
		return "", err
	}
	return p, nil
}

// for startup, before anything is created: deletes every file in .staging. One
// process owns a store directory, so whatever is there is from an earlier run
// that crashed or was killed mid-upload or mid-recording
func (d *Disk) SweepStaging() (int, error) {
	d.mx.Lock()
	defer d.mx.Unlock()
	ents, err := os.ReadDir(d.staging)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, e := range ents {
		if !e.Type().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(d.staging, e.Name())); err != nil {
			errs = append(errs, err)
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}
