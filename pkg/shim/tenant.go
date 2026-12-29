// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package shim

import (
	"context"
	"log/slog"
	"net/url"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/durupages/durupages/pkg/runtime"
)

// tenant is one tenant's part of the shim: its bundles on disk and the runtime
// instance that serves its pages. Tenants share nothing but the pod, so loading a
// page of one never restarts the pages of another.
//
// A pod of a tenant's own has exactly one of these. A pod of a shared pool gets
// one per tenant it has seen, and keeps it: without an instance and bundles it is
// a few hundred bytes.
type tenant struct {
	s   *Shim
	id  string
	dir string // holds a directory per deployment

	// mu guards the fields below.
	mu          sync.Mutex
	deployments map[string]*deployment // keyed by deploymentID
	active      map[string]string      // pageID -> deploymentID, what current serves
	current     *liveInstance          // nil before the first load and while stopped
	starting    bool                   // a first instance is on its way
	lastUsed    time.Time

	// swapMu serializes graceful swaps (loads and evictions).
	swapMu sync.Mutex

	loadingMu sync.Mutex
	loading   map[string]*loadCall

	redactor atomic.Pointer[redactor]

	busy atomic.Bool // see runLoadWatch
	wait loadWatch   // used by runLoadWatch only
}

func (s *Shim) newTenant(id, dir string) *tenant {
	t := &tenant{
		s: s, id: id, dir: dir,
		deployments: map[string]*deployment{},
		active:      map[string]string{},
		loading:     map[string]*loadCall{},
		lastUsed:    s.now(),
	}
	t.redactor.Store(newRedactor())
	return t
}

// tenant returns the state of a tenant, creating it on first use. Only call it
// with an ID from a verified lease.
func (s *Shim) tenant(id string) *tenant {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tenants[id]
	if t == nil {
		// The prefix keeps an ID such as ".." or ".runtime" a plain name.
		t = s.newTenant(id, filepath.Join(s.opts.BundleDir, "t-"+url.PathEscape(id)))
		s.tenants[id] = t
	}
	return t
}

// allTenants returns the tenants the pod has seen.
func (s *Shim) allTenants() []*tenant {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*tenant, 0, len(s.tenants))
	for _, t := range s.tenants {
		out = append(out, t)
	}
	return out
}

// tenantOfPage returns the tenant whose instance serves pageID, or nil.
func (s *Shim) tenantOfPage(pageID string) *tenant {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pages[pageID]
}

// liveInstance couples a runtime instance with its shim-tracked in-flight count.
type liveInstance struct {
	inst     exitedInstance
	inFlight int64
}

// take returns the current instance for one more request, or nil when a load has
// to come first. An empty pageID takes whatever is current. The count goes up
// under mu, so an instance is never stopped between take and the request.
func (t *tenant) take(pageID, deploymentID string) *liveInstance {
	t.mu.Lock()
	defer t.mu.Unlock()
	if pageID != "" && t.active[pageID] != deploymentID {
		return nil
	}
	if t.current == nil || t.current.inst.exited() {
		return nil
	}
	t.lastUsed = t.s.now()
	if d := t.deployments[deploymentID]; d != nil {
		d.lastUsed = t.lastUsed
	}
	atomic.AddInt64(&t.current.inFlight, 1)
	return t.current
}

// release ends a request that began with take.
func (t *tenant) release(li *liveInstance, deploymentID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	atomic.AddInt64(&li.inFlight, -1)
	t.lastUsed = t.s.now()
	if d := t.deployments[deploymentID]; d != nil {
		d.lastUsed = t.lastUsed
	}
}

// status returns the number of requests in flight, the pages that are loaded and
// whether an instance is running.
func (t *tenant) status() (inFlight int64, loaded map[string]string, running bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.current != nil {
		inFlight, running = atomic.LoadInt64(&t.current.inFlight), true
	}
	return inFlight, copyStringMap(t.active), running
}

// stopIfIdle stops the instance unless it is serving or was used less than idle
// ago. The bundles stay, so the next request only has to start it again.
func (t *tenant) stopIfIdle(idle time.Duration) bool {
	t.mu.Lock()
	li := t.current
	if li == nil || atomic.LoadInt64(&li.inFlight) > 0 || t.s.now().Sub(t.lastUsed) < idle {
		t.mu.Unlock()
		return false
	}
	t.current = nil
	t.mu.Unlock()
	_ = li.inst.Close()
	t.s.log().Info(logMsgTenantStopped, slog.String("tenantId", t.id))
	return true
}

// makeRoom stops the least recently used idle instances until t can start one
// within MaxTenants. When all are busy it lets t exceed the limit: turning a
// request away would not free any memory either.
func (s *Shim) makeRoom(t *tenant) {
	if s.opts.MaxTenants <= 0 {
		return
	}
	s.roomMu.Lock()
	defer s.roomMu.Unlock()

	t.mu.Lock()
	if t.current != nil || t.starting {
		t.mu.Unlock()
		return // it replaces an instance that is already counted
	}
	t.starting = true
	t.mu.Unlock()

	for {
		running := 0
		var oldest *tenant
		var oldestUsed time.Time
		for _, o := range s.allTenants() {
			o.mu.Lock()
			if o.current != nil || o.starting {
				running++
			}
			if o.current != nil && atomic.LoadInt64(&o.current.inFlight) == 0 &&
				(oldest == nil || o.lastUsed.Before(oldestUsed)) {
				oldest, oldestUsed = o, o.lastUsed
			}
			o.mu.Unlock()
		}
		if running <= s.opts.MaxTenants {
			return
		}
		if oldest == nil {
			s.log().Warn(logMsgTooManyTenants, slog.Int("running", running), slog.Int("max", s.opts.MaxTenants))
			return
		}
		oldest.stopIfIdle(0)
	}
}

// runIdleStop stops the instances of tenants that had no request for TenantIdle.
func (s *Shim) runIdleStop(ctx context.Context) {
	if s.opts.TenantIdle <= 0 {
		return
	}
	ticker := time.NewTicker(max(s.opts.TenantIdle/4, time.Second))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, t := range s.allTenants() {
				t.stopIfIdle(s.opts.TenantIdle)
			}
		}
	}
}

// eachTenant adds up the requests in flight and the running instances of all
// tenants, and calls fn (optional) with the pages each has loaded.
func (s *Shim) eachTenant(fn func(t *tenant, loaded map[string]string)) (inFlight int64, running int) {
	for _, t := range s.allTenants() {
		n, loaded, r := t.status()
		inFlight += n
		if r {
			running++
		}
		if fn != nil {
			fn(t, loaded)
		}
	}
	return inFlight, running
}

// exitedInstance is a runtime instance that can tell whether it is gone.
type exitedInstance struct {
	runtime.Instance
	done <-chan struct{} // nil when the runtime does not tell
}

// watchExit uses the optional runtime.Instance extension Exited.
func watchExit(inst runtime.Instance) exitedInstance {
	e := exitedInstance{Instance: inst}
	if x, ok := inst.(interface{ Exited() <-chan struct{} }); ok {
		e.done = x.Exited()
	}
	return e
}

func (e exitedInstance) exited() bool {
	select {
	case <-e.done: // never ready when nil
		return true
	default:
		return false
	}
}
