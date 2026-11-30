package v1

import (
	"net/http"
	"sync/atomic"

	"github.com/go-chi/chi/v5"
)

type req = http.Request
type wrt = http.ResponseWriter
type httpFunc = func(wrt, *req)

func (h *Handler) InitRoutes() {
	if !h.init.CompareAndSwap(false, true) {
		return
	}
	device := RequireDevice(h.health) // one instance: a failure seen by any route holds for all
	nonUploadMax := EnforceBodyLimitsKB(h.config.Limits.BodyPreferKB)
	uploadMax := EnforceBodyLimitsKB(h.config.Limits.UploadKBMax)

	h.Route("/api/v1", func(r chi.Router) {
		rnu := r.With(device, nonUploadMax)
		rnu.Route("/queue", func(r chi.Router) {
			r.Get("/", HTTPGetQueue(h))
			r.Post("/add", HTTPAddQueue(h))
			r.Post("/remove", HTTPRemoveQueue(h))
			r.Post("/remove-at", HTTPRemoveAtQueue(h))
		})

		rnu.Route("/volume", func(r chi.Router) {
			r.Get("/", HTTPGetVolume(h))
			r.Patch("/", HTTPSetVolume(h))
		})

		r.With(device).
			Route("/record", func(r chi.Router) {
				r.Get("/", HTTPRecordStatus(h))
				r.Post("/start", HTTPRecordStart(h))
				r.Post("/stop", HTTPRecordStop(h))
				r.Post("/cancel", HTTPRecordCancel(h))
			})

		r.Route("/files", func(r chi.Router) {
			r.Get("/", HTTPListFiles(h))
			r.With(uploadMax).Post("/new", HTTPUploadFile(h)) // static route: wins over /{id}
			r.Get("/{id}", HTTPGetFile(h))
			r.Head("/{id}", HTTPGetFile(h))
			r.Delete("/{id}", HTTPDeleteFile(h))
		})

		rnu.Route("/player", func(r chi.Router) {
			r.Get("/", HTTPGetPlayer(h))
			r.Patch("/", HTTPSetPlayer(h))
			r.Post("/next", HTTPNextPlayer(h))
		})
	})
}

// RequireDevice answers 503 once check fails. The first failure is kept and
// check isn't called again: nothing reconnects, so a lost device stays lost
// until the node restarts. nil check: always passes
func RequireDevice(check func() error) func(http.Handler) http.Handler {
	var failed atomic.Pointer[string]
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			msg := failed.Load()
			if msg == nil && check != nil {
				if err := check(); err != nil {
					s := "MIDI device unavailable: " + err.Error()
					failed.CompareAndSwap(nil, &s)
					msg = failed.Load()
				}
			}
			if msg != nil {
				writeError(w, http.StatusServiceUnavailable, *msg)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func EnforceBodyLimitsKB(limit uint) func(http.Handler) http.Handler {
	lim := int64(limit) * 1000
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, lim)
			next.ServeHTTP(w, r)
		})
	}
}
