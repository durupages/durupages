// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package shim

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/durupages/durupages/pkg/api"
)

// Membership is what a pod gets when it joins a shared pool: Options.WorkerJWT
// and Options.LeasePubKey.
type Membership struct {
	WorkerJWT   string
	LeasePubKey ed25519.PublicKey
}

// Join asks the controller to let the pod into a shared pool. It keeps trying
// until ctx ends, because the controller may be starting as well. token returns
// the pod's current service account token.
func Join(ctx context.Context, client api.WorkerServiceClient, pool string, token func() (string, error)) (*Membership, error) {
	for {
		m, err := join(ctx, client, pool, token)
		if err == nil {
			return m, nil
		}
		slog.Warn("shim: cannot join the pool yet", slog.String("pool", pool), slog.String("error", err.Error()))
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(2 * time.Second):
		}
	}
}

func join(ctx context.Context, client api.WorkerServiceClient, pool string, token func() (string, error)) (*Membership, error) {
	tok, err := token()
	if err != nil {
		return nil, fmt.Errorf("shim: service account token: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := client.Join(ctx, &api.JoinRequest{Pool: pool, ServiceAccountToken: tok})
	if err != nil {
		return nil, err
	}
	if len(resp.GetLeasePublicKey()) != ed25519.PublicKeySize {
		return nil, errors.New("shim: the controller sent no valid lease key")
	}
	return &Membership{WorkerJWT: resp.GetWorkerJwt(), LeasePubKey: resp.GetLeasePublicKey()}, nil
}

// leaveQuiet is how long a pod that is leaving has to be without requests before
// it goes. A router may still use a slot it kept, for LeaseIdle at most. It is a
// variable so tests can shorten it.
var leaveQuiet = api.LeaseIdle + time.Second

// leave prepares the pod for its end. It announces that it is leaving and goes on
// serving until the controller has taken note and no requests come any more, or
// DrainTimeout has passed. Nobody notices then that an autoscaler, an update or
// the drain of a node removed the pod.
func (s *Shim) leave() {
	if !s.registered.Load() {
		return // nobody knows it
	}
	s.log().Info(logMsgLeaving, slog.String("pool", s.opts.Pool))
	deadline := time.After(s.opts.DrainTimeout)
	s.leaving.Store(true)
	s.beatNow()

	select {
	case <-s.leaveSeen:
	case <-deadline:
		s.log().Warn(logMsgLeftEarly, slog.String("reason", "the controller did not answer"))
		return
	}
	quiet := 0
	var last time.Time
	for quiet < 10 {
		used, busy := s.lastUse()
		if busy || !used.Equal(last) {
			quiet = 0
		} else {
			quiet++
		}
		last = used
		select {
		case <-time.After(leaveQuiet / 10):
		case <-deadline:
			n, _ := s.eachTenant(nil)
			s.log().Warn(logMsgLeftEarly, slog.String("reason", "requests still running"), slog.Int64("inFlight", n))
			return
		}
	}
}

// handleMetrics reports what an autoscaler can act on, in Prometheus' text format.
func (s *Shim) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	busy := 0
	inFlight, running := s.eachTenant(func(t *tenant, _ map[string]string) {
		if t.busy.Load() {
			busy++
		}
	})
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, `# HELP durupages_worker_requests_in_flight Requests the pod is serving.
# TYPE durupages_worker_requests_in_flight gauge
durupages_worker_requests_in_flight %d
# HELP durupages_worker_tenants_running Tenants with a running instance.
# TYPE durupages_worker_tenants_running gauge
durupages_worker_tenants_running %d
# HELP durupages_worker_tenants_busy Tenants whose requests wait for the CPU behind each other.
# TYPE durupages_worker_tenants_busy gauge
durupages_worker_tenants_busy %d
`, inFlight, running, busy)
}
