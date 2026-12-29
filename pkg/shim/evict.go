// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package shim

import (
	"context"
	"os"
	"sort"
	"time"
)

// runSweep runs the periodic LRU eviction sweep.
func (s *Shim) runSweep(ctx context.Context) {
	ticker := time.NewTicker(s.sweepEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sweep(ctx)
		}
	}
}

// sweep evicts deployments per the LRU + min-idle policy (docs 6.3):
//
//   - Superseded deployments (not in the active load set) that have been idle
//     for at least MinIdle are deleted immediately — no swap is needed since
//     they are not serving.
//   - When total bundle bytes exceed CacheMaxBytes, active deployments that are
//     idle for at least MinIdle are additionally evicted oldest-first until the
//     budget is met; because that shrinks the load set it triggers ONE swap.
//
// A deployment idle for less than MinIdle is never evicted, even under disk
// pressure.
func (s *Shim) sweep(ctx context.Context) {
	now := s.now()
	tenants := s.allTenants()

	// 1. Delete superseded, sufficiently-idle deployments (no swap).
	var total int64
	for _, t := range tenants {
		var deleted []*deployment
		t.mu.Lock()
		for id, d := range t.deployments {
			if t.active[d.pageID] != id && now.Sub(d.lastUsed) >= s.minIdle {
				delete(t.deployments, id)
				deleted = append(deleted, d)
				continue
			}
			total += d.sizeBytes
		}
		t.mu.Unlock()
		for _, d := range deleted {
			_ = os.RemoveAll(d.dir)
		}
	}
	if total <= s.cacheMax {
		return
	}

	// 2. Over budget: evict active idle deployments LRU-first, whoever's they are.
	type candidate struct {
		t        *tenant
		d        *deployment
		lastUsed time.Time
	}
	var cands []candidate
	for _, t := range tenants {
		t.mu.Lock()
		for _, id := range t.active {
			if d := t.deployments[id]; d != nil && now.Sub(d.lastUsed) >= s.minIdle {
				cands = append(cands, candidate{t, d, d.lastUsed})
			}
		}
		t.mu.Unlock()
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].lastUsed.Before(cands[j].lastUsed) })
	shrunk := map[*tenant][]*deployment{}
	for _, c := range cands {
		if total <= s.cacheMax {
			break
		}
		c.t.mu.Lock()
		// It may have been used or replaced since the scan above.
		if c.t.active[c.d.pageID] == c.d.deploymentID && c.t.deployments[c.d.deploymentID] == c.d && c.d.lastUsed.Equal(c.lastUsed) {
			delete(c.t.active, c.d.pageID)
			delete(c.t.deployments, c.d.deploymentID)
			total -= c.d.sizeBytes
			shrunk[c.t] = append(shrunk[c.t], c.d)
		}
		c.t.mu.Unlock()
	}
	for t, deleted := range shrunk {
		t.shrink(ctx)
		for _, d := range deleted {
			_ = os.RemoveAll(d.dir)
		}
	}
}

// shrink makes the running instance match a load set that got smaller.
func (t *tenant) shrink(ctx context.Context) {
	t.mu.Lock()
	running, left := t.current != nil, len(t.active)
	t.mu.Unlock()
	switch {
	case !running:
	case left == 0 && t.stopIfIdle(0):
	default:
		_ = t.swap(ctx, func(cur map[string]string) map[string]string { return cur })
	}
}
