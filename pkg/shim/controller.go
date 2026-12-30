// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package shim

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/metadata"

	"github.com/durupages/durupages/pkg/api"
)

// authCtx attaches the worker JWT as gRPC "authorization" metadata; the
// controller's WorkerService requires it on every call.
func (s *Shim) authCtx(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+s.currentJWT())
}

// runController registers the pod with the controller and maintains the
// heartbeat stream. If heartbeats fail continuously for heartbeatFailWindow, and
// no requests came for as long, the shim self-terminates so no orphan pod lingers
// when the controller is gone. Routers go on without it for a while.
func (s *Shim) runController(ctx context.Context) {
	client, closeConn, err := s.workerClient()
	if err != nil {
		// Without a controller the pod cannot receive drain/renewal signals;
		// self-terminate so it does not run unmanaged.
		s.log().Error(logMsgControllerDialFailed,
			slog.String("controllerAddr", s.opts.ControllerAddr),
			slog.Bool("tls", s.opts.ControllerTLS != nil),
			slog.String("error", err.Error()))
		s.selfTerminate()
		return
	}
	defer closeConn()

	var firstFail time.Time
	for ctx.Err() == nil {
		// Again after every interruption: a controller that restarted knows
		// nothing of this pod. One that is leaving has no reason to be known.
		// Heartbeats without a registration would keep it from ever trying again.
		var err error
		if !s.leaving.Load() {
			err = s.register(ctx, client)
		}
		if err == nil {
			var sentOK bool
			if sentOK, err = s.heartbeatSession(ctx, client); sentOK {
				firstFail = time.Time{}
			}
		}
		if err == nil || ctx.Err() != nil {
			return // ctx cancelled: clean stop
		}
		if firstFail.IsZero() {
			firstFail = s.now()
		}
		s.log().Warn(logMsgHeartbeatFailed,
			slog.String("controllerAddr", s.opts.ControllerAddr),
			slog.Bool("tls", s.opts.ControllerTLS != nil),
			slog.Duration("failingFor", s.now().Sub(firstFail)),
			slog.String("error", err.Error()))
		if s.now().Sub(firstFail) >= heartbeatFailWindow && s.unusedFor() >= heartbeatFailWindow {
			// The pod is about to remove itself. Say so, with the reason: from
			// the outside this looks like a pod that vanished on its own.
			s.log().Error(logMsgSelfTerminate,
				slog.String("controllerAddr", s.opts.ControllerAddr),
				slog.Bool("tls", s.opts.ControllerTLS != nil),
				slog.Duration("failingFor", s.now().Sub(firstFail)),
				slog.String("error", err.Error()))
			s.selfTerminate()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// register performs the one-shot Register RPC, retrying briefly. Registration
// failures are non-fatal: runController keeps trying.
func (s *Shim) register(ctx context.Context, client api.WorkerServiceClient) (err error) {
	req := &api.RegisterRequest{
		TenantId: s.opts.TenantID,
		PodName:  s.opts.PodName,
		Endpoint: s.ProxyAddr(),

		ReusableLeases: true,
	}
	for attempt := 0; attempt < 3 && ctx.Err() == nil; attempt++ {
		_, err = client.Register(s.authCtx(ctx), req)
		if err == nil {
			s.registered.Store(true)
			return nil
		}
		// The last attempt is the one that decides this pod's fate, so it is
		// the one worth an error. Earlier ones are warnings: a controller that
		// is still starting is a normal race, not a fault.
		level := slog.LevelWarn
		if attempt == 2 {
			level = slog.LevelError
		}
		s.log().LogAttrs(ctx, level, logMsgRegisterFailed,
			slog.String("controllerAddr", s.opts.ControllerAddr),
			slog.Bool("tls", s.opts.ControllerTLS != nil),
			slog.Int("attempt", attempt+1),
			slog.String("error", err.Error()))
		if attempt == 2 {
			break // runController waits as well
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
		}
	}
	return err
}

// heartbeatSession runs one heartbeat stream until it errors or ctx is
// cancelled. It reports whether at least one heartbeat was sent (used to reset
// the failure window) and the terminal error (nil on clean ctx cancellation).
func (s *Shim) heartbeatSession(ctx context.Context, client api.WorkerServiceClient) (sentOK bool, err error) {
	// Stream metadata is fixed at stream start; a renewed JWT takes effect on
	// the next heartbeat session.
	stream, err := client.Heartbeat(s.authCtx(ctx))
	if err != nil {
		return false, err
	}

	// The controller answers heartbeats one by one, in order. leaveAt is the first
	// one that announced that the pod is leaving.
	var sent, leaveAt atomic.Int64
	send := func() error {
		req := s.heartbeatRequest()
		n := sent.Add(1)
		if s.leaving.Load() && req.GetState() == "draining" {
			leaveAt.CompareAndSwap(0, n)
		}
		return stream.Send(req)
	}

	recvErr := make(chan error, 1)
	go func() {
		received := int64(0)
		for {
			resp, rerr := stream.Recv()
			if rerr != nil {
				recvErr <- rerr
				return
			}
			s.applyHeartbeatResponse(resp)
			received++
			if at := leaveAt.Load(); at > 0 && received >= at {
				s.leaveOnce.Do(func() { close(s.leaveSeen) })
			}
		}
	}()

	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()

	// Send the first heartbeat immediately.
	if err := send(); err != nil {
		return false, err
	}
	sentOK = true

	for {
		select {
		case <-ctx.Done():
			_ = stream.CloseSend()
			return sentOK, nil
		case rerr := <-recvErr:
			return sentOK, rerr
		case <-ticker.C:
			if err := send(); err != nil {
				return sentOK, err
			}
		case <-s.heartbeatNow:
			if err := send(); err != nil {
				return sentOK, err
			}
		}
	}
}

// lastUse is when a request last began or ended, and whether there is one now.
func (s *Shim) lastUse() (last time.Time, busy bool) {
	for _, t := range s.allTenants() {
		t.mu.Lock()
		if t.current != nil && atomic.LoadInt64(&t.current.inFlight) > 0 {
			busy = true
		}
		if t.lastUsed.After(last) {
			last = t.lastUsed
		}
		t.mu.Unlock()
	}
	return last, busy
}

// unusedFor is how long the pod has had no request.
func (s *Shim) unusedFor() time.Duration {
	last, busy := s.lastUse()
	if busy {
		return 0
	}
	return s.now().Sub(last)
}

// beatNow sends the next heartbeat without waiting for its turn.
func (s *Shim) beatNow() {
	select {
	case s.heartbeatNow <- struct{}{}:
	default: // one is due already
	}
}

// heartbeatRequest snapshots the current pod state for a heartbeat.
func (s *Shim) heartbeatRequest() *api.HeartbeatRequest {
	var loaded []*api.LoadedPage
	var busy []string
	inFlight, _ := s.eachTenant(func(t *tenant, pages map[string]string) {
		if t.busy.Load() {
			busy = append(busy, t.id)
		}
		for pageID, depID := range pages {
			page := &api.LoadedPage{PageId: pageID, DeploymentId: depID}
			if s.opts.Pool != "" {
				page.TenantId = t.id
			}
			loaded = append(loaded, page)
		}
	})

	return &api.HeartbeatRequest{
		State:       s.state(inFlight),
		InFlight:    inFlight,
		LoadedPages: loaded,
		BusyTenants: busy,
		Leaving:     s.leaving.Load() && !s.isDraining(),
	}
}

// applyHeartbeatResponse honors a drain instruction and JWT renewal.
func (s *Shim) applyHeartbeatResponse(resp *api.HeartbeatResponse) {
	if resp == nil {
		return
	}
	if resp.GetDrain() && s.opts.Pool == "" && !s.leaving.Load() {
		s.setDraining(true)
	}
	if jwt := resp.GetRenewedJwt(); jwt != "" {
		s.stateMu.Lock()
		s.workerJWT = jwt
		s.stateMu.Unlock()
	}
}

// state returns the reported lifecycle state string.
func (s *Shim) state(inFlight int64) string {
	if s.isDraining() || s.leaving.Load() {
		return "draining"
	}
	if inFlight > 0 {
		return "serving"
	}
	if _, running := s.eachTenant(nil); running > 0 {
		return "idle"
	}
	return "ready"
}

func (s *Shim) setDraining(v bool) {
	s.stateMu.Lock()
	s.draining = v
	s.stateMu.Unlock()
}

func (s *Shim) isDraining() bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.draining
}

func (s *Shim) currentJWT() string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.workerJWT
}
