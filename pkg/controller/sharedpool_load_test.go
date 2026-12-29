// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/durupages/durupages/pkg/api"
	"github.com/durupages/durupages/pkg/provider"
)

func (e *testEnv) release(t *testing.T, leases ...*api.Lease) {
	t.Helper()
	for _, l := range leases {
		if _, err := e.router.ReleaseSlot(t.Context(), &api.ReleaseSlotRequest{LeaseId: l.GetLeaseId()}); err != nil {
			t.Fatal(err)
		}
	}
}

// beat sends a heartbeat with the pages of a and b loaded.
func (e *testEnv) beat(t *testing.T, pod context.Context, busy ...string) {
	t.Helper()
	hb, err := e.worker.Heartbeat(pod)
	if err != nil {
		t.Fatal(err)
	}
	if err := hb.Send(&api.HeartbeatRequest{State: "serving", BusyTenants: busy, LoadedPages: []*api.LoadedPage{
		{PageId: "page-a", TenantId: "a", DeploymentId: "dep1"},
		{PageId: "page-b", TenantId: "b", DeploymentId: "dep1"},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := hb.Recv(); err != nil {
		t.Fatal(err)
	}
}

func TestSharedPoolHasNoRequestLimitByDefault(t *testing.T) {
	e := poolEnv(t, nil)
	e.join(t, "t1", "p1")
	for range 200 {
		e.mustAcquire(t, "a")
	}
}

func TestTenantRequestLimitOverridesPool(t *testing.T) {
	e := poolEnv(t, func(o *Options) { o.SharedPools[0].MaxRequestsPerTenant = 1 })
	e.prov.PutTenant(provider.Tenant{ID: "a", Config: provider.TenantConfig{Pool: "free", MaxRequests: 2}})
	e.join(t, "t1", "p1")
	for tenant, limit := range map[string]int{"a": 2, "b": 1} {
		for range limit {
			e.mustAcquire(t, tenant)
		}
		if res := e.acquire(t.Context(), tenant, "page-"+tenant); !res.timeout {
			t.Errorf("%s, one more than %d: %+v, want to be turned away", tenant, limit, res)
		}
	}
}

// MaxConcurrency is how many pods of the pool a tenant's requests run on.
func TestSharedPoolLimitsPodsPerTenant(t *testing.T) {
	e := poolEnv(t, func(o *Options) { o.Defaults.MaxConcurrencyPerPod = 2 })
	e.prov.PutTenant(provider.Tenant{ID: "a", Config: provider.TenantConfig{Pool: "free", MaxConcurrency: 1}})
	e.join(t, "t1", "p1")
	e.join(t, "t2", "p2")
	first, second := e.mustAcquire(t, "a"), e.mustAcquire(t, "a")
	if first.GetEndpoint() != second.GetEndpoint() {
		t.Error("a second pod in spite of MaxConcurrency 1")
	}
	// Its pod is full and only the other one has room. The request does not wait
	// in line, where it would hold up b.
	start := time.Now()
	if res := e.acquire(t.Context(), "a", "page-a"); !res.timeout {
		t.Errorf("a third request: %+v, want to be turned away", res)
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("turned away after %v, want at once", took)
	}
	if other := e.mustAcquire(t, "b"); other.GetEndpoint() == first.GetEndpoint() {
		t.Error("b was sent to the full pod")
	}

	// A pod that is leaving does not count.
	pl := e.c.getPool(sharedPool("free"))
	pl.mu.Lock()
	for _, p := range pl.pods {
		if p.endpoint == first.GetEndpoint() {
			p.phase = phaseDraining
		}
	}
	pl.mu.Unlock()
	e.mustAcquire(t, "a")
}

// A request in the queue is turned away as well once only pods beyond the
// tenant's number have room, and the ones behind it get their turn.
func TestQueuedRequestBeyondPodLimit(t *testing.T) {
	e := poolEnv(t, func(o *Options) { o.Defaults.MaxConcurrencyPerPod = 1 })
	e.prov.PutTenant(provider.Tenant{ID: "a", Config: provider.TenantConfig{Pool: "free", MaxConcurrency: 1}})
	e.putPage("page-a", "a", "dep1", 10*time.Second)
	e.putPage("page-b", "b", "dep1", 10*time.Second)
	e.join(t, "t1", "p1")
	e.mustAcquire(t, "a")

	pl := e.c.getPool(sharedPool("free"))
	results := map[string]<-chan acquireResult{}
	for i, id := range []string{"a", "b"} {
		results[id] = e.acquireAsync(t.Context(), id, "page-"+id)
		waitFor(t, 2*time.Second, "request waiting", func() bool {
			pl.mu.Lock()
			defer pl.mu.Unlock()
			waiting := 0
			for _, sh := range pl.shares {
				waiting += sh.waiting
			}
			return waiting == i+1
		})
		time.Sleep(50 * time.Millisecond) // from there to the queue
	}
	e.join(t, "t2", "p2")
	for id, granted := range map[string]bool{"a": false, "b": true} {
		select {
		case res := <-results[id]:
			if (res.lease != nil) != granted || res.err != nil {
				t.Errorf("%s: %+v, want granted = %v", id, res, granted)
			}
		case <-time.After(3 * time.Second):
			t.Errorf("%s still waits", id)
		}
	}
}

func TestQuietTenantStaysOnOnePod(t *testing.T) {
	e := poolEnv(t, nil)
	for _, id := range []string{"1", "2"} {
		e.beat(t, e.join(t, "t"+id, "p"+id))
	}
	home := ""
	for range 20 {
		l := e.mustAcquire(t, "a")
		if home != "" && l.GetEndpoint() != home {
			t.Fatal("it moves between pods")
		}
		home = l.GetEndpoint()
		e.release(t, l)
	}
}

// Where a tenant's requests wait for the CPU it gets no more of them, as long as
// there is another pod for it.
func TestBusyTenantSpreads(t *testing.T) {
	e := poolEnv(t, nil)
	pods := map[string]context.Context{"p1:8080": e.join(t, "t1", "p1"), "p2:8080": e.join(t, "t2", "p2")}
	home := e.mustAcquire(t, "a").GetEndpoint()
	other := map[string]string{"p1:8080": "p2:8080", "p2:8080": "p1:8080"}[home]

	e.beat(t, pods[home], "a")
	for range 5 {
		if e.mustAcquire(t, "a").GetEndpoint() != other {
			t.Fatal("sent to the pod where its requests wait")
		}
	}
	// Busy on both: the pod with fewer of its requests.
	e.beat(t, pods[other], "a")
	if e.mustAcquire(t, "a").GetEndpoint() != home {
		t.Error("busy on both, but not sent to the pod with fewer of its requests")
	}

	// MaxConcurrency holds nevertheless.
	e.prov.PutTenant(provider.Tenant{ID: "b", Config: provider.TenantConfig{Pool: "free", MaxConcurrency: 1}})
	first := e.mustAcquire(t, "b").GetEndpoint()
	e.beat(t, pods[first], "b")
	if e.mustAcquire(t, "b").GetEndpoint() != first {
		t.Error("a busy tenant got more pods than MaxConcurrency")
	}
}

func TestBusyPodStartsAnother(t *testing.T) {
	e := poolEnv(t, nil)
	e.putTenant("own", 3)
	e.register(t, "o1", "own", "o1:8080")
	e.mustAcquire(t, "own")
	if n := len(e.pm.createdSpecs()); n != 0 {
		t.Fatalf("%d pods created without need", n)
	}
	e.beat(t, e.workerCtx(t.Context(), "o1", "own"), "own")
	for range 5 {
		e.mustAcquire(t, "own")
	}
	waitFor(t, 2*time.Second, "a second pod", func() bool { return len(e.pm.createdSpecs()) == 1 })
}
