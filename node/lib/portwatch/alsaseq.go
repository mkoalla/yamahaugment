//go:build cgo && linux

package portwatch

/*
#cgo LDFLAGS: -lasound
#include <alsa/asoundlib.h>
#include "alsaseq.h"
*/
import "C"

import (
	"fmt"
	"os"
	"strconv"
	"sync"
	"unsafe"
)

// one query-only sequencer client for the process's lifetime: each check is a
// few ioctls on it, instead of a new client per listing
var (
	seqOnce sync.Once
	seq     *C.snd_seq_t
	seqErr  error
	seqMx   sync.Mutex // an alsa-lib handle isn't safe for concurrent use
)

func handle() (*C.snd_seq_t, error) {
	seqOnce.Do(func() {
		name := C.CString("default")
		defer C.free(unsafe.Pointer(name))
		if err := C.snd_seq_open(&seq, name, C.SND_SEQ_OPEN_OUTPUT, C.SND_SEQ_NONBLOCK); err < 0 {
			seqErr = fmt.Errorf("alsa seq: open: %s", C.GoString(C.snd_strerror(err)))
			return
		}
		cn := C.CString("yamanode portwatch")
		defer C.free(unsafe.Pointer(cn))
		C.snd_seq_set_client_name(seq, cn)
	})
	return seq, seqErr
}

func alsaErr(what string, r C.int) error {
	return fmt.Errorf("alsa seq: %s: %s", what, C.GoString(C.snd_strerror(r)))
}

// Probe checks the sequencer port at a (output: we send to it; input: we
// receive from it). Our connection is recognised by a subscriber whose client
// was opened by one of this process's threads (ALSA records the thread id, not
// the process id), then pinned by address in a.ours, so it no longer depends on
// that thread
func Probe(a *Addr, out bool) (Status, error) {
	h, err := handle()
	if err != nil {
		return Status{}, err
	}
	seqMx.Lock()
	defer seqMx.Unlock()
	var buf [128]C.char
	switch r := C.pw_port_name(h, C.int(a.Client), C.int(a.Port), &buf[0], C.size_t(len(buf))); {
	case r < 0:
		return Status{}, alsaErr("port "+a.String(), r)
	case r == 0:
		return Status{}, nil
	}
	st := Status{Exists: true, Name: C.GoString(&buf[0])}
	typ := C.SND_SEQ_QUERY_SUBS_READ
	if out {
		typ = C.SND_SEQ_QUERY_SUBS_WRITE
	}
	const max = 32
	var addrs, pids [max]C.int
	n := C.pw_subscribers(h, C.int(a.Client), C.int(a.Port), C.int(typ), &addrs[0], &pids[0], max)
	if n < 0 {
		return st, alsaErr("subscribers of "+a.String(), n)
	}
	for i := range int(n) {
		sub := int(addrs[i])
		if a.ours == 0 && ownThread(int(pids[i])) {
			a.ours = sub + 1
		}
		if sub+1 == a.ours {
			st.Connected = true
			break
		}
	}
	return st, nil
}

func ownThread(tid int) bool {
	if tid <= 0 {
		return false
	}
	_, err := os.Stat("/proc/self/task/" + strconv.Itoa(tid))
	return err == nil
}
