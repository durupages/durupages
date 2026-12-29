// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package shim

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/durupages/durupages/pkg/runtime"
)

// A page that waits for something, a database for example, can serve many requests
// at a time. One that computes serves one per thread, and the others wait behind
// it. The number of requests does not tell the two apart, so the shim measures the
// wait: while a tenant has several requests, it sends probes to its instance.
//
// These are variables so tests can shorten them.
var (
	// probeInterval is how often a tenant is looked at.
	probeInterval = 200 * time.Millisecond
	// probeSlow is the wait from which a probe counts as blocked.
	probeSlow = 50 * time.Millisecond
	// busyHold is how long a tenant stays busy after the last blocked probe. The
	// controller sends its requests elsewhere meanwhile, so that a shorter time
	// would have them come back too early, again and again.
	busyHold = 10 * time.Second
)

const (
	// A tenant is busy when it was blocked at busyAt of the last busyOf looks. A
	// short burst is not enough.
	busyOf = 5
	busyAt = 3
	// probeTimeout ends a probe that gets no answer at all.
	probeTimeout = time.Minute
)

// loadWatch is what runLoadWatch remembers of a tenant.
type loadWatch struct {
	probe       *probe // the latest one
	recent      uint   // a bit per look, 1 for blocked
	lastBlocked time.Time
}

// probe is a request to an instance that is only sent to see how long it takes.
type probe struct {
	sent time.Time
	took atomic.Int64 // 0 while there is no answer
}

func startProbe(ctx context.Context, inst runtime.Prober) *probe {
	p := &probe{sent: time.Now()}
	go func() {
		ctx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		_ = inst.Probe(ctx) // an instance that is gone answers at once
		p.took.Store(max(int64(time.Since(p.sent)), 1))
	}()
	return p
}

func (p *probe) blocked() bool {
	took := time.Duration(p.took.Load())
	if took == 0 {
		took = time.Since(p.sent)
	}
	return took >= probeSlow
}

// runLoadWatch keeps tenant.busy up to date and tells the controller about
// changes at once.
func (s *Shim) runLoadWatch(ctx context.Context) {
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, t := range s.allTenants() {
				t.look(ctx)
			}
		}
	}
}

// look judges the last probe and sends the next one.
func (t *tenant) look(ctx context.Context) {
	w := &t.wait
	blocked := w.probe != nil && w.probe.blocked()
	w.recent = w.recent << 1 & (1<<busyOf - 1)
	if blocked {
		w.recent |= 1
		w.lastBlocked = time.Now()
	}
	n := 0
	for bits := w.recent; bits != 0; bits >>= 1 {
		n += int(bits & 1)
	}
	switch busy := t.busy.Load(); {
	case !busy && n >= busyAt:
		t.setBusy(true)
	case busy && time.Since(w.lastBlocked) >= busyHold:
		t.setBusy(false)
	}

	if w.probe != nil && w.probe.took.Load() == 0 {
		return // still waiting for an answer
	}
	w.probe = nil
	t.mu.Lock()
	li := t.current
	t.mu.Unlock()
	// A single request has nobody to hold up.
	if li == nil || atomic.LoadInt64(&li.inFlight) < 2 {
		return
	}
	if inst, ok := li.inst.Instance.(runtime.Prober); ok {
		w.probe = startProbe(ctx, inst)
	}
}

func (t *tenant) setBusy(busy bool) {
	t.busy.Store(busy)
	t.s.log().Info(logMsgTenantBusy, slog.String("tenantId", t.id), slog.Bool("busy", busy))
	t.s.beatNow()
}
