// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package router

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The controller is a single process that is gone for a moment when it restarts.
// The router then goes on with what it knows. Requests for what it does not know
// wait for the controller. These are variables so tests can shorten them.
var (
	// controllerWait is how long such a request waits.
	controllerWait = 30 * time.Second
	// controllerRetry is the time between two attempts, and for how long the
	// controller is not asked again when there is an alternative.
	controllerRetry = 500 * time.Millisecond
	// controllerPatience is how long an answer may take when there is an
	// alternative.
	controllerPatience = 2 * time.Second
	// staleResolve is for how long a host is still served after its entry expired.
	staleResolve = time.Hour
)

// controllerHealth remembers whether the controller could be reached last time.
type controllerHealth struct {
	mu        sync.Mutex
	down      bool
	downUntil time.Time
}

// avoid tells whether not to ask the controller if it can be helped.
func (h *controllerHealth) avoid() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return time.Now().Before(h.downUntil)
}

// note records the outcome of a call and tells whether err means that the
// controller could not be reached or could not look something up.
func (rt *Router) note(err error) (unavailable bool) {
	code := status.Code(err)
	unavailable = err != nil && (code == codes.Unavailable || code == codes.DeadlineExceeded)
	h := &rt.health
	h.mu.Lock()
	changed := h.down != unavailable
	h.down = unavailable
	h.downUntil = time.Time{}
	if unavailable {
		h.downUntil = time.Now().Add(controllerRetry)
	}
	h.mu.Unlock()
	if changed && unavailable {
		rt.log().Error(msgControllerDown, slog.Any("error", err))
	} else if changed {
		rt.log().Info(msgControllerBack)
	}
	return unavailable
}

// ask calls the controller. While it is unavailable and there is no alternative, it
// tries again, for controllerWait at most. alternative returns false when there is
// none.
func (rt *Router) ask(ctx context.Context, call func() error, alternative func() bool) error {
	if rt.health.avoid() && alternative() {
		return nil
	}
	deadline := time.Now().Add(controllerWait)
	for {
		err := call()
		if ctx.Err() != nil || !rt.note(err) {
			return err
		}
		if alternative() {
			return nil
		}
		if time.Now().After(deadline) || !sleep(ctx, controllerRetry) {
			return err
		}
	}
}
