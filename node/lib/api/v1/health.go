package v1

import (
	"encoding/json"
	"log"
	"net/http"
	"sync/atomic"
	"yamanode/lib/api"
)

// the MIDI output's state for every gated route and /health. The first failure
// is kept and the check isn't called again: nothing reconnects, so a lost
// device stays lost until the node restarts
type deviceGate struct {
	ports  PortStatus // nil: always fine
	failed atomic.Pointer[string]
}

func newDeviceGate(ports PortStatus) *deviceGate { return &deviceGate{ports: ports} }

// "" while the output is usable
func (g *deviceGate) err() string {
	if msg := g.failed.Load(); msg != nil {
		return *msg
	}
	if g.ports == nil {
		return ""
	}
	if err := g.ports.Check(); err != nil {
		s := "MIDI device unavailable (restart the node): " + err.Error()
		g.failed.CompareAndSwap(nil, &s)
		return *g.failed.Load()
	}
	return ""
}

// middleware: 503 once the output has failed
func (g *deviceGate) require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if msg := g.err(); msg != "" {
			writeError(w, http.StatusServiceUnavailable, msg)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func driverHealth(h *Handler) api.DriverHealth {
	d := api.DriverHealth{Error: h.gate.err(), Ports: []api.DriverPort{}}
	d.OK = d.Error == ""
	if h.ports != nil {
		for _, r := range h.ports.Status() {
			dir := "in"
			if r.Out {
				dir = "out"
			}
			d.Ports = append(d.Ports, api.DriverPort{
				Name: r.Port, Direction: dir, Exists: r.Status.Exists,
				Connected: r.Status.Connected, Problem: r.Problem,
			})
		}
	}
	return d
}

// GET|HEAD /health: player, recorder and driver state in one; 503 when the
// output has failed, so a bare HEAD works as a container health check
func HTTPHealth(h *Handler) httpFunc {
	return func(w wrt, r *req) {
		hl := api.Health{Player: h.worker.State(), Driver: driverHealth(h)}
		hl.OK = hl.Driver.OK
		if h.rec != nil {
			st := recordStatus(h)
			hl.Record = &st
		}
		w.Header().Set("Content-Type", "application/json")
		if !hl.OK {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		if err := json.NewEncoder(w).Encode(hl); err != nil {
			log.Printf("health: writing response: %v", err)
		}
	}
}
