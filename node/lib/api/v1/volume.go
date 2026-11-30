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
	d := h.device
	lo, hi := d.TargetMedianRange()
	v := api.Volume{Max: d.MaxVelocity(), Recordings: d.MaxRecordingVelocity(), TargetMedianRange: [2]uint8{lo, hi}, ChannelVolume: d.MaxChannelVolume()}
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

// PATCH /volume, any of {"max", "recordings", "target-median-range": [min, max],
// "channel-volume"}, each value 0-127: live, from the next message (also mid-song).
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
				writeError(w, http.StatusBadRequest, "body must be JSON with max, recordings, target-median-range and/or channel-volume (each value 0-127)")
			}
			return
		}
		inRange := func(v *int) bool { return v == nil || (*v >= 0 && *v <= 127) }
		tr := p.TargetMedianRange
		rangeOK := tr == nil || (len(tr) == 2 && tr[0] >= 0 && tr[0] <= tr[1] && tr[1] >= 1 && tr[1] <= 127)
		if (p.Max == nil && p.Recordings == nil && tr == nil && p.ChannelVolume == nil) ||
			!inRange(p.Max) || !inRange(p.Recordings) || !inRange(p.ChannelVolume) || !rangeOK {
			writeError(w, http.StatusBadRequest, "set max, recordings, channel-volume (each 0-127) and/or target-median-range [min, max] (0 <= min <= max <= 127, max >= 1)")
			return
		}
		if p.Max != nil {
			h.device.SetMaxVelocity(uint8(*p.Max))
		}
		if p.Recordings != nil {
			h.device.SetMaxRecordingVelocity(uint8(*p.Recordings))
		}
		if tr != nil {
			h.device.SetTargetMedianRange(uint8(tr[0]), uint8(tr[1]))
		}
		if p.ChannelVolume != nil {
			h.device.SetMaxChannelVolume(uint8(*p.ChannelVolume))
		}
		writeVolume(w, h)
	}
}
