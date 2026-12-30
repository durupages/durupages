// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package controller

import (
	"log/slog"
	"time"
)

const (
	// lostGrace is how long a tenant's own pod whose heartbeat stream ended is
	// expected back. Only then does another one take its place.
	lostGrace = 5 * time.Second
	// unreachableFor is how long a pod is avoided after a router could not connect
	// to it.
	unreachableFor = 10 * time.Second
	// minAdoptWindow is the least time pods have to register with a restarted
	// controller, or again after they lost it. They are deleted afterwards, and
	// trying again in vain is cheaper than deleting one that serves.
	minAdoptWindow = time.Minute
)

func (c *Controller) adoptWindow() time.Duration {
	return max(2*c.opts.HeartbeatInterval, minAdoptWindow)
}

// lostCheckInterval is a variable so tests can shorten it.
var lostCheckInterval = 500 * time.Millisecond

// watchLost finds out what became of a tenant's own pod whose heartbeat stream
// ended. If it is gone, it is forgotten at once, and requests that wait for it get
// a new one. If the cluster still has it, only the connection may be broken: it
// has until its adoptDeadline to register again.
func (c *Controller) watchLost(pl *pool, name string, session int) {
	for {
		pl.mu.Lock()
		p := pl.pods[name]
		if p == nil || p.registrations != session || p.lostAt.IsZero() {
			pl.mu.Unlock()
			return
		}
		overdue := c.now().Sub(p.lostAt) >= lostGrace || c.now().Before(p.unreachable)
		pl.mu.Unlock()

		if c.podGone(name) {
			slog.Warn("controller: worker pod is gone", "tenant", pl.tenantID, "pod", name)
			c.deletePod(pl, name)
			return
		}
		if overdue {
			c.refill(pl) // it no longer counts
			return
		}
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(lostCheckInterval):
		}
	}
}

// podGone tells whether a pod that sends no heartbeats will not come back.
func (c *Controller) podGone(name string) bool {
	pods, err := c.opts.Pods.List(c.ctx)
	if err != nil {
		return false
	}
	for _, p := range pods {
		if p.Name == name {
			return p.Failed || p.Deleting
		}
	}
	return true
}

// markUnreachable has a lease's pod avoided for a while. That is all when its
// heartbeats go on: it may be the router that has a problem.
func (c *Controller) markUnreachable(leaseID string) {
	c.leaseMu.Lock()
	lr := c.leases[leaseID]
	c.leaseMu.Unlock()
	if lr == nil {
		return
	}
	pl := c.getPool(lr.poolID)
	pl.mu.Lock()
	defer pl.mu.Unlock()
	if p := pl.pods[lr.podName]; p != nil {
		p.unreachable = c.now().Add(unreachableFor)
		time.AfterFunc(unreachableFor, pl.signalSlot)
		slog.Warn("controller: a router cannot connect to a worker pod", "pool", pl.id, "pod", p.name)
	}
}
