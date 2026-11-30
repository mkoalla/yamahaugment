package v1

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
	"time"
	"yamanode/lib/store"

	"github.com/go-chi/chi/v5"
)

// GET /files
func HTTPListFiles(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		metas, err := h.files.List()
		if err != nil { // unreadable entries; the rest are still listed
			log.Printf("files: list: %v", err)
		}
		if metas == nil {
			metas = []store.Meta{} // [] rather than null
		}
		if err := json.NewEncoder(w).Encode(metas); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
}

// GET|HEAD /files/{id}: the file itself (ranges, conditional requests and HEAD
// come from http.ServeContent)
func HTTPGetFile(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		f, m, err := h.files.Open(chi.URLParam(r, "id"))
		if errors.Is(err, store.ErrNotFound) {
			w.WriteHeader(http.StatusNotFound)
			return
		} else if err != nil {
			log.Printf("files: open %s: %v", chi.URLParam(r, "id"), err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		defer func() { _ = f.Close() }()

		name := m.Name
		if ext := strings.ToLower(filepath.Ext(name)); ext != ".mid" && ext != ".midi" {
			name += ".mid"
		}
		disposition := mime.FormatMediaType("attachment", map[string]string{"filename": name})
		if disposition == "" {
			disposition = "attachment"
		}
		hd := w.Header()
		hd.Set("Content-Type", "audio/midi")
		hd.Set("Content-Disposition", disposition)
		hd.Set("ETag", `"`+m.ID+`"`)                                   // the id is the content hash, so
		hd.Set("Cache-Control", "public, max-age=31536000, immutable") // it never changes
		http.ServeContent(w, r, name, m.Created, f)
	}
}

// DELETE /files/{id}: 204 deleted, 404 unknown (or malformed) id. A file being
// read (a download, later playback) finishes from its open handle
func HTTPDeleteFile(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		id := chi.URLParam(r, "id")
		switch err := h.files.Delete(id); {
		case err == nil:
			w.WriteHeader(http.StatusNoContent)
		case errors.Is(err, store.ErrNotFound):
			w.WriteHeader(http.StatusNotFound)
		default:
			log.Printf("files: delete %s: %v", id, err)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
}

// POST /files/new?name=<display name>, body: the raw file (not multipart, not base64)
//
//	201 + Location + Meta: stored
//	200 + Location + Meta: same content was already stored; its Meta
//	413 too large, 415 not MIDI, 422 MIDI header but fails to parse
func HTTPUploadFile(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		// the content's MThd magic decides what's MIDI, not the header (curl
		// --data-binary labels bodies as form data); only multipart gets a hint
		if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); strings.HasPrefix(ct, "multipart/") {
			writeError(w, http.StatusUnsupportedMediaType, "send the raw file as the body, not a multipart form")
			return
		}
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		if name == "" {
			name = "upload"
		}
		if len(name) > 255 {
			name = name[:255]
		}

		// a restart cuts the body off: the read deadline fails a read that's
		// blocked waiting on the client, which the context alone wouldn't
		defer context.AfterFunc(h.closing, func() {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
		})()

		start := time.Now()
		m, err := store.Put(r.Context(), h.files, name, "upload", r.Body)
		var tooBig *http.MaxBytesError
		switch {
		case err == nil:
		case h.closing.Err() != nil: // restarting (first: the cut-off read also cancels r's context); Put already cleaned up
			writeError(w, http.StatusServiceUnavailable, "upload canceled: the node is restarting")
			return
		case r.Context().Err() != nil: // client went away; Put already cleaned up
			return
		case errors.As(err, &tooBig) || errors.Is(err, store.ErrTooLarge):
			writeError(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		case errors.Is(err, store.ErrBadFormat):
			writeError(w, http.StatusUnsupportedMediaType, "not a MIDI file")
			return
		case errors.Is(err, store.ErrInvalid):
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		default:
			log.Printf("files: upload %q: %v", name, err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		status := http.StatusCreated
		if m.Created.Before(start) { // Put returned the existing entry
			status = http.StatusOK
		}
		w.Header().Set("Location", "/api/v1/files/"+m.ID)
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(m); err != nil {
			log.Printf("files: upload %q: writing response: %v", name, err)
		}
	}
}
