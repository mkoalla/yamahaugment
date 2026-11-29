package v1

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

type req = http.Request
type wrt = http.ResponseWriter
type httpFunc = func(wrt, *req)

func (h *Handler) InitRoutes() {
	if !h.init.CompareAndSwap(false, true) {
		return
	}
	h.Route("/api/v1", func(r chi.Router) {

		r.With(
			EnforceBodyLimitsKB(h.config.Limits.BodyPreferKB),
		).Route("/queue", func(r chi.Router) {
			r.Get("/", HTTPGetQueue(h))
			r.Post("/add", HTTPAddQueue(h))
			r.Post("/remove", HTTPRemoveQueue(h))
			r.Post("/remove-at", HTTPRemoveAtQueue(h))
		})

		r.With(
			EnforceBodyLimitsKB(h.config.Limits.BodyPreferKB),
		).Route("/volume", func(r chi.Router) {
			r.Get("/", HTTPGetVolume(h))
			r.Patch("/", HTTPSetVolume(h))
		})

		r.Route("/record", func(r chi.Router) {
			r.Get("/", HTTPRecordStatus(h))
			r.Post("/start", HTTPRecordStart(h))
			r.Post("/stop", HTTPRecordStop(h))
			r.Post("/cancel", HTTPRecordCancel(h))
		})

		r.Route("/files", func(r chi.Router) {
			r.Get("/", HTTPListFiles(h))
			r.With(
				EnforceBodyLimitsKB(h.config.Limits.UploadKBMax),
			).Post("/new", HTTPUploadFile(h)) // static route: wins over /{id}
			r.Get("/{id}", HTTPGetFile(h))
			r.Head("/{id}", HTTPGetFile(h))
			r.Delete("/{id}", HTTPDeleteFile(h))
		})

		r.With(
			EnforceBodyLimitsKB(h.config.Limits.BodyPreferKB),
		).Route("/player", func(r chi.Router) {
			r.Get("/", HTTPGetPlayer(h))
			r.Patch("/", HTTPSetPlayer(h))
			r.Post("/next", HTTPNextPlayer(h))
		})
	})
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
