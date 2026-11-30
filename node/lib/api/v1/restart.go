package v1

import (
	"encoding/json"
	"log"
	"net/http"
)

// POST /restart: 202, then the node shuts down as for SIGTERM (except uploads
// are canceled) and runs itself again. A repeat while one is pending is a no-op
func HTTPRestart(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		select {
		case h.restart <- struct{}{}:
			log.Println("restart requested")
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]bool{"restarting": true})
	}
}
