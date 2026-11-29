package v1

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"
	"yamanode/lib/api"
	"yamanode/lib/recorder"
)

func recordStatus(h *Handler) api.RecordStatus {
	var st api.RecordStatus
	if t0, ok := h.rec.Started(); ok {
		st.Active, st.Started, st.Elapsed = true, &t0, time.Since(t0)
	}
	if t, ok := h.rec.Last(); ok {
		last := api.RecordTake{Started: t.Started, Ended: t.Ended, Reason: t.Reason, File: t.File}
		if t.Err != nil {
			last.Error = t.Err.Error()
		}
		st.Last = &last
	}
	return st
}

// nil recorder: no input port configured or found
func recordAvailable(h *Handler, w wrt) bool {
	if h.rec != nil {
		return true
	}
	writeError(w, http.StatusServiceUnavailable, "recording unavailable: no input port (driver.in-port-name)")
	return false
}

func writeError(w wrt, status int, msg string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func writeResult(w wrt, res api.RecordResult) {
	if err := json.NewEncoder(w).Encode(res); err != nil {
		log.Printf("record: writing response: %v", err)
	}
}

// GET /record
func HTTPRecordStatus(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		if !recordAvailable(h, w) {
			return
		}
		if err := json.NewEncoder(w).Encode(recordStatus(h)); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
}

// POST /record/start
func HTTPRecordStart(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		if !recordAvailable(h, w) {
			return
		}
		res := api.RecordResult{Action: "start"}
		switch err := h.rec.Start(); {
		case err == nil:
		case errors.Is(err, recorder.ErrRecording):
			res.Ignored = true
		case errors.Is(err, recorder.ErrNoInput):
			writeError(w, http.StatusServiceUnavailable, err.Error())
			return
		default: // the port refused to open, or the store couldn't stage
			log.Printf("record: start: %v", err)
			writeError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		res.Status = recordStatus(h)
		writeResult(w, res)
	}
}

// POST /record/stop: saves. Its file is the most recent take's, also when
// nothing was running (an auto-stop got there first); never an older take's
func HTTPRecordStop(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		if !recordAvailable(h, w) {
			return
		}
		res := api.RecordResult{Action: "stop"}
		err := h.rec.Stop()
		if errors.Is(err, recorder.ErrNotRecording) {
			res.Ignored, err = true, nil
		}
		t, ok := h.rec.Last()
		if ok {
			res.File = t.File
		}
		switch {
		case res.Ignored:
		case err == nil:
		case res.File != nil: // saved, with complaints (dropped events, link)
			res.Warnings = warnings(err)
		case errors.Is(err, recorder.ErrNothingRecorded):
			res.Warnings = []string{"nothing was played; nothing saved"}
		default:
			log.Printf("record: stop: %v", err)
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		res.Status = recordStatus(h)
		writeResult(w, res)
	}
}

// POST /record/cancel: discards the running take
func HTTPRecordCancel(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		if !recordAvailable(h, w) {
			return
		}
		res := api.RecordResult{Action: "cancel"}
		switch err := h.rec.Cancel(); {
		case err == nil:
		case errors.Is(err, recorder.ErrNotRecording):
			res.Ignored = true
		default: // removing the staged file failed; nothing was kept either way
			log.Printf("record: cancel: %v", err)
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		res.Status = recordStatus(h)
		writeResult(w, res)
	}
}

// one line per joined error
func warnings(err error) []string {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var out []string
		for _, e := range j.Unwrap() {
			out = append(out, e.Error())
		}
		return out
	}
	return []string{err.Error()}
}
