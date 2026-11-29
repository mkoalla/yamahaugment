package v1

import (
	"encoding/json"
	"errors"
	"net/http"
	"yamanode/lib/api"
)

func volumeAvailable(h *Handler, w wrt) bool {
	if h.device != nil {
		return true
	}
	writeError(w, http.StatusServiceUnavailable, "volume control unavailable: output is not a channel.Device")
	return false
}

func writeVolume(w wrt, h *Handler) {
	v := api.Volume{Max: h.device.MaxVelocity(), Recordings: h.device.MaxRecordingVelocity()}
	if err := json.NewEncoder(w).Encode(v); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
	}
}

// GET /volume
func HTTPGetVolume(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		if volumeAvailable(h, w) {
			writeVolume(w, h)
		}
	}
}

// PATCH /volume {"max": 0-127, "recordings": 0-127}, either or both: live, from
// the next note-on (also mid-song).
// Not written back to settings.toml; a restart returns to its value
func HTTPSetVolume(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		if !volumeAvailable(h, w) {
			return
		}
		var p api.VolumePatch
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
			} else {
				writeError(w, http.StatusBadRequest, "body must be {\"max\": 0-127, \"recordings\": 0-127}")
			}
			return
		}
		inRange := func(v *int) bool { return v == nil || (*v >= 0 && *v <= 127) }
		if (p.Max == nil && p.Recordings == nil) || !inRange(p.Max) || !inRange(p.Recordings) {
			writeError(w, http.StatusBadRequest, "set max and/or recordings, each 0-127")
			return
		}
		if p.Max != nil {
			h.device.SetMaxVelocity(uint8(*p.Max))
		}
		if p.Recordings != nil {
			h.device.SetMaxRecordingVelocity(uint8(*p.Recordings))
		}
		writeVolume(w, h)
	}
}
