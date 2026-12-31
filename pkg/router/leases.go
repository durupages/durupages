// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package router

import (
	"context"
	"crypto/rand"
	"sync"
	"time"

	"github.com/durupages/durupages/pkg/api"
)

// leaseBook keeps the leases of worker pods between requests, much like an HTTP
// client keeps connections: a request takes one that is idle, and only when there
// is none the controller is asked for another. The controller goes on counting a
// kept lease as one request, so its limits hold.
//
// It also remembers the last lease of every pod for the time the controller cannot
// be reached. Such a one is used by any number of requests.
type leaseBook struct {
	now     func() time.Time
	release func(l *api.Lease, unreachable bool)

	mu       sync.Mutex
	pages    map[string]*pageLeases // by page ID
	releases sync.WaitGroup

	stop     chan struct{}
	stopOnce sync.Once
}

type pageLeases struct {
	idle    []*lease // the most recently used comes last
	standby []*lease // one per endpoint
}

// lease is one granted by the controller, with its times in the router's clock.
type lease struct {
	*api.Lease
	reuseUntil   time.Time
	idleUntil    time.Time
	standbyUntil time.Time

	used    bool // guarded by leaseBook.mu, as the following
	slot    bool // it stands for a slot that has to be released
	running int  // requests without a slot
}

func newLeaseBook(now func() time.Time, release func(*api.Lease, bool)) *leaseBook {
	b := &leaseBook{now: now, release: release, pages: map[string]*pageLeases{}, stop: make(chan struct{})}
	go b.janitor()
	return b
}

// granted registers a lease that the controller just gave to a request.
func (b *leaseBook) granted(l *api.Lease) *lease {
	now := b.now()
	k := &lease{
		Lease:        l,
		reuseUntil:   now.Add(ms(l.GetReuseMs())),
		standbyUntil: now.Add(ms(l.GetStandbyMs())),
		slot:         true,
	}
	if l.GetStandbyMs() <= 0 || l.GetDeploymentId() == "" {
		return k
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.page(l.GetPageId())
	p.standby = without(p.standby, l.GetEndpoint())
	p.standby = append(p.standby, &lease{Lease: l, standbyUntil: k.standbyUntil, used: true})
	return k
}

// take returns an idle lease for a page's deployment, or nil.
func (b *leaseBook) take(pageID, deploymentID string) *lease {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.pages[pageID]
	if p == nil {
		return nil
	}
	now := b.now()
	for len(p.idle) > 0 {
		k := p.idle[len(p.idle)-1]
		p.idle = p.idle[:len(p.idle)-1]
		if k.GetDeploymentId() == deploymentID && now.Before(k.reuseUntil) && now.Before(k.idleUntil) {
			return k
		}
		b.releaseLater(k)
	}
	return nil
}

// onStandby returns a lease to use without the controller, or nil. It prefers the
// deployment, then the pod with fewer requests.
func (b *leaseBook) onStandby(pageID, deploymentID string) *lease {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.pages[pageID]
	if p == nil {
		return nil
	}
	var best *lease
	now := b.now()
	for _, k := range p.standby {
		if !now.Before(k.standbyUntil) {
			continue
		}
		if best != nil {
			match, bestMatch := k.GetDeploymentId() == deploymentID, best.GetDeploymentId() == deploymentID
			if match != bestMatch && bestMatch || match == bestMatch && k.running >= best.running {
				continue
			}
		}
		best = k
	}
	if best != nil {
		best.running++
	}
	return best
}

// requestID returns the ID for the next request with the lease.
func (b *leaseBook) requestID(k *lease) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !k.used {
		k.used = true
		return k.GetRequestId()
	}
	return rand.Text()
}

// done takes a lease back after a request. With moveOn the pod asked for no more
// requests: then none of the page's leases for it are kept.
func (b *leaseBook) done(k *lease, moveOn bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !k.slot {
		k.running--
		return
	}
	now := b.now()
	if moveOn {
		b.releaseIdle(b.pages[k.GetPageId()], k.GetEndpoint())
	}
	if moveOn || b.stopped() || !now.Before(k.reuseUntil) {
		b.releaseLater(k)
		return
	}
	k.idleUntil = now.Add(ms(k.GetIdleMs()))
	p := b.page(k.GetPageId())
	p.idle = append(p.idle, k)
}

// failed takes a lease back whose pod did not accept the request, or is gone.
// Nothing is sent to its endpoint any more until the controller says so again. It
// waits for the controller to take note, so that the next lease is for another pod.
func (b *leaseBook) failed(k *lease) {
	b.drop(k.GetEndpoint())
	if k.slot {
		b.release(k.Lease, true)
	}
}

// drop forgets the leases for an endpoint that no request has.
func (b *leaseBook) drop(endpoint string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range b.pages {
		b.releaseIdle(p, endpoint)
		p.standby = without(p.standby, endpoint)
	}
}

func (b *leaseBook) page(id string) *pageLeases {
	p := b.pages[id]
	if p == nil {
		p = &pageLeases{}
		b.pages[id] = p
	}
	return p
}

// releaseIdle releases the idle leases of a page for an endpoint. The caller must
// hold mu, as for the next one.
func (b *leaseBook) releaseIdle(p *pageLeases, endpoint string) {
	if p == nil {
		return
	}
	for _, k := range p.idle {
		if k.GetEndpoint() == endpoint {
			b.releaseLater(k)
		}
	}
	p.idle = without(p.idle, endpoint)
}

func (b *leaseBook) releaseLater(k *lease) {
	if b.stopped() {
		// close no longer waits. A request outlived the router's patience.
		go b.release(k.Lease, false)
		return
	}
	b.releases.Go(func() { b.release(k.Lease, false) })
}

func without(ls []*lease, endpoint string) []*lease {
	var out []*lease
	for _, k := range ls {
		if k.GetEndpoint() != endpoint {
			out = append(out, k)
		}
	}
	return out
}

// sweep releases what was idle for too long.
func (b *leaseBook) sweep() {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	for id, p := range b.pages {
		var idle, standby []*lease
		for _, k := range p.idle {
			if now.Before(k.idleUntil) && now.Before(k.reuseUntil) {
				idle = append(idle, k)
			} else {
				b.releaseLater(k)
			}
		}
		for _, k := range p.standby {
			if now.Before(k.standbyUntil) {
				standby = append(standby, k)
			}
		}
		p.idle, p.standby = idle, standby
		if len(idle)+len(standby) == 0 {
			delete(b.pages, id)
		}
	}
}

func (b *leaseBook) janitor() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-ticker.C:
			b.sweep()
		}
	}
}

func (b *leaseBook) stopped() bool {
	select {
	case <-b.stop:
		return true
	default:
		return false
	}
}

// close releases all idle leases and waits for that.
func (b *leaseBook) close() {
	b.stopOnce.Do(func() {
		b.mu.Lock()
		for _, p := range b.pages {
			for _, k := range p.idle {
				b.releaseLater(k)
			}
			p.idle = nil
		}
		close(b.stop)
		b.mu.Unlock()
		b.releases.Wait()
	})
}

func ms(n int64) time.Duration { return time.Duration(n) * time.Millisecond }

// sleep waits for d and tells whether ctx is still alive.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
