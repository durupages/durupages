// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package shim

import (
	"encoding/json"
	"net/http"
)

// healthResponse is the /healthz body the controller reconcile loop reads.
type healthResponse struct {
	TenantID    string            `json:"tenantId"`
	Pool        string            `json:"pool,omitempty"`
	State       string            `json:"state"`
	InFlight    int64             `json:"inFlight"`
	LoadedPages map[string]string `json:"loadedPages"`
}

// healthMux builds the :9090 health server: /healthz, /readyz, /drain and /metrics.
func (s *Shim) healthMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/readyz", s.handleReadyz)
	mux.HandleFunc("/drain", s.handleDrain)
	mux.HandleFunc("/metrics", s.handleMetrics)
	return mux
}

func (s *Shim) handleHealthz(w http.ResponseWriter, r *http.Request) {
	loaded := map[string]string{}
	inFlight, _ := s.eachTenant(func(_ *tenant, pages map[string]string) {
		for pageID, depID := range pages {
			loaded[pageID] = depID
		}
	})

	resp := healthResponse{
		TenantID:    s.opts.TenantID,
		Pool:        s.opts.Pool,
		State:       s.state(inFlight),
		InFlight:    inFlight,
		LoadedPages: loaded,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleReadyz reports readiness. The pod is ready as soon as the shim is
// serving: it boots bundle-less and lazy-loads on first request. A pod of a
// shared pool also has to be known to the controller, so that an update does not
// remove the pods before it while this one is of no use yet.
func (s *Shim) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if s.opts.Pool != "" && !s.registered.Load() {
		http.Error(w, "not registered", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

// handleDrain lets the controller mark the pod draining (POST) or read the
// current drain state (GET).
func (s *Shim) handleDrain(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.setDraining(true)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"draining": s.isDraining()})
}
