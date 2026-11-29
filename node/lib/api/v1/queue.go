package v1

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"yamanode/lib"
	"yamanode/lib/api"
	"yamanode/lib/recorder"
	"yamanode/lib/store"
)

func HTTPGetQueue(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		queryMaxVal := r.URL.Query().Get("max")
		var maxVal uint
		if queryMaxVal == "" {
			maxVal = h.config.QueueSize
		} else {
			val, _ := strconv.Atoi(queryMaxVal)
			maxVal = uint(max(0, val))
		}

		err := json.NewEncoder(w).Encode(h.Peek(maxVal))
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}
}
func HTTPAddQueue(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		var songs []api.Song
		var err error
		if err = json.NewDecoder(r.Body).Decode(&songs); err != nil {
			var e *http.MaxBytesError
			if errors.As(err, &e) {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
			} else {
				w.WriteHeader(http.StatusBadRequest) //not 500 bc sender's payload
			}
			return
		}

		songs, status, msg := h.resolveSongs(songs)
		if status != http.StatusOK {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(msg)
			return
		}
		resp, err := h.Push(songs...)
		if err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		err = json.NewEncoder(w).Encode(resp)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

	}
}

func HTTPRemoveQueue(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		var songs []api.Song
		var err error
		if err = json.NewDecoder(r.Body).Decode(&songs); err != nil {
			var e *http.MaxBytesError
			if errors.As(err, &e) {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
			} else {
				w.WriteHeader(http.StatusBadRequest) //not 500 bc sender's payload
			}
			return
		}

		err = json.NewEncoder(w).Encode(h.RemoveSongs(songs...))
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

	}
}

func HTTPRemoveAtQueue(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		var intSongs []int
		var err error
		if err = json.NewDecoder(r.Body).Decode(&intSongs); err != nil {
			var e *http.MaxBytesError
			if errors.As(err, &e) {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
			} else {
				w.WriteHeader(http.StatusBadRequest) //not 500 bc sender's payload
			}
			return
		}
		resp, err := h.RemoveAt(intSongs...)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		err = json.NewEncoder(w).Encode(resp)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

	}
}

type unresolved struct {
	Error string   `json:"error"`
	IDs   []string `json:"ids"`
}

// turns client-sent ids into songs the channel can open: all or nothing, so a
// bad id doesn't leave half a batch queued
func (h *Handler) resolveSongs(req []api.Song) ([]api.Song, int, *unresolved) {
	out := make([]api.Song, 0, len(req))
	var missing []string
	for _, s := range req {
		if s.ID == "" {
			return nil, http.StatusBadRequest, &unresolved{Error: "every song needs an id", IDs: []string{}}
		}
		meta, err := h.files.Stat(s.ID)
		if errors.Is(err, store.ErrNotFound) {
			missing = append(missing, s.ID)
			continue
		} else if err != nil {
			log.Printf("queue: stat %s: %v", s.ID, err)
			return nil, http.StatusInternalServerError, &unresolved{Error: "couldn't read the file store", IDs: []string{s.ID}}
		}
		path, err := h.files.Path(s.ID)
		if err != nil {
			missing = append(missing, s.ID) // deleted between Stat and Path
			continue
		}
		rel, err := filepath.Rel(dataDir, path)
		if err != nil {
			log.Printf("queue: %s is outside %s: %v", path, dataDir, err)
			return nil, http.StatusInternalServerError, &unresolved{Error: "file store misconfigured", IDs: []string{s.ID}}
		}
		out = append(out, api.Song{
			ID:        meta.ID,
			Name:      meta.Name,
			Duration:  meta.Duration,
			Path:      rel,
			Source:    lib.ContentFile,
			Recording: meta.Source == recorder.Source,
		})
	}
	if len(missing) > 0 {
		return nil, http.StatusNotFound, &unresolved{Error: "unknown file id(s); nothing was queued", IDs: missing}
	}
	return out, http.StatusOK, nil
}
