// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/durupages/durupages/pkg/api"
	"github.com/durupages/durupages/pkg/provider"
	"github.com/durupages/durupages/pkg/workerauth"
)

func init() { lostCheckInterval = 5 * time.Millisecond }

// beating registers a pod of tenant acme that takes leases more than once, and
// returns a function that sends heartbeats and one that cuts the stream.
func (e *testEnv) beating(t *testing.T, name string) (beat func(*api.HeartbeatRequest) *api.HeartbeatResponse, cut func()) {
	t.Helper()
	ctx, cut := context.WithCancel(e.workerCtx(t.Context(), name, "acme"))
	if _, err := e.worker.Register(ctx, &api.RegisterRequest{TenantId: "acme", PodName: name, Endpoint: name + ":8080", ReusableLeases: true}); err != nil {
		t.Fatal(err)
	}
	hb, err := e.worker.Heartbeat(ctx)
	if err != nil {
		t.Fatal(err)
	}
	beat = func(req *api.HeartbeatRequest) *api.HeartbeatResponse {
		t.Helper()
		if err := hb.Send(req); err != nil {
			t.Fatal(err)
		}
		resp, err := hb.Recv()
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	beat(&api.HeartbeatRequest{State: "ready"})
	return beat, cut
}

func acmeEnv(t *testing.T, maxPods int, mutate func(*Options)) *testEnv {
	t.Helper()
	e := setup(t, mutate)
	e.putTenant("acme", maxPods)
	e.putPage("blog", "acme", "dep1", 2*time.Second)
	return e
}

func (e *testEnv) giveBack(t *testing.T, l *api.Lease, unreachable bool) {
	t.Helper()
	if _, err := e.router.ReleaseSlot(t.Context(), &api.ReleaseSlotRequest{LeaseId: l.GetLeaseId(), Unreachable: unreachable}); err != nil {
		t.Fatal(err)
	}
}

func (e *testEnv) get(t *testing.T) *api.Lease {
	t.Helper()
	res := e.acquire(t.Context(), "acme", "blog")
	if res.lease == nil {
		t.Fatalf("no lease: %+v", res)
	}
	return res.lease
}

func TestReusableLease(t *testing.T) {
	e := acmeEnv(t, 1, func(o *Options) { o.Defaults.MaxConcurrencyPerPod = 4 })
	e.beating(t, "p1")
	l := e.get(t)
	claims, err := workerauth.VerifyLease(e.pub, l.GetSignature())
	if err != nil || !claims.Reusable || claims.Pod != "p1" {
		t.Errorf("claims = %+v, %v", claims, err)
	}
	if l.GetReuseMs() != 30_000 || l.GetIdleMs() != 5000 || l.GetStandbyMs() != 600_000 {
		t.Errorf("lease = %+v", l)
	}
	e.get(t)
	if l := e.get(t); l.GetReuseMs() != 0 || l.GetStandbyMs() == 0 {
		t.Errorf("the pod is more than half full, lease = %+v", l)
	}
}

func TestLeaseOfOlderPodIsNotReusable(t *testing.T) {
	e := acmeEnv(t, 1, nil)
	e.register(t, "p1", "acme", "p1:8080")
	l := e.get(t)
	if l.GetReuseMs() != 0 || l.GetStandbyMs() != 0 {
		t.Errorf("lease = %+v", l)
	}
}

func TestLimitedTenantHasNoReusableLeases(t *testing.T) {
	e := poolEnv(t, func(o *Options) { o.SharedPools[0].MaxRequestsPerTenant = 5 })
	ctx := e.join(t, "t1", "p1")
	if _, err := e.worker.Register(ctx, &api.RegisterRequest{PodName: "p1", Endpoint: "p1:8080", ReusableLeases: true}); err != nil {
		t.Fatal(err)
	}
	if l := e.mustAcquire(t, "a"); l.GetReuseMs() != 0 {
		t.Errorf("lease = %+v", l)
	}
}

// The only pod of a tenant is told to stop: it serves until another one is ready.
func TestLeavingPodIsReplacedFirst(t *testing.T) {
	e := acmeEnv(t, 1, nil)
	beat, cut := e.beating(t, "p1")
	e.giveBack(t, e.get(t), false)
	if beat(&api.HeartbeatRequest{State: "draining", Leaving: true}).GetDrain() {
		t.Error("told to refuse requests")
	}
	l := e.get(t)
	if l.GetEndpoint() != "p1:8080" || l.GetReuseMs() != 0 {
		t.Errorf("lease = %+v, want one of the leaving pod for this request only", l)
	}
	waitFor(t, time.Second, "replacement", func() bool { return len(e.pm.createdNames()) == 1 })
	e.beating(t, e.pm.createdNames()[0])
	if l := e.get(t); l.GetEndpoint() == "p1:8080" {
		t.Error("the leaving pod still gets requests")
	}
	cut()
	waitFor(t, time.Second, "leaving pod forgotten", func() bool { return e.podInFlight("acme", "p1") == -1 })
	if n := len(e.pm.createdNames()); n != 1 {
		t.Errorf("%d pods created, want 1", n)
	}
}

// A pod disappears without a word while a request comes in.
func TestDeadPodIsReplacedForWaitingRequest(t *testing.T) {
	for name, listed := range map[string][]ExistingPod{
		"deleted": nil,
		"failed":  {{Name: "p1", TenantID: "acme", Failed: true}},
	} {
		t.Run(name, func(t *testing.T) {
			e := acmeEnv(t, 1, nil)
			e.pm.setList([]ExistingPod{{Name: "p1", TenantID: "acme"}})
			_, cut := e.beating(t, "p1")
			cut()
			waitFor(t, time.Second, "pod not ready", func() bool {
				pl := e.c.getPool("acme")
				pl.mu.Lock()
				defer pl.mu.Unlock()
				return pl.pods["p1"].phase == phaseCreating
			})
			res := e.acquireAsync(t.Context(), "acme", "blog")
			waitFor(t, time.Second, "request waiting", func() bool { return e.pendingPlacement("acme") })
			if n := len(e.pm.createdNames()); n != 0 {
				t.Fatal("replaced while it may come back")
			}
			e.pm.setList(listed)
			waitFor(t, time.Second, "replacement", func() bool { return len(e.pm.createdNames()) == 1 })
			e.beating(t, e.pm.createdNames()[0])
			if r := <-res; r.lease == nil {
				t.Errorf("waiting request got %+v", r)
			}
		})
	}
}

// Losing the connection is no reason to lose the pod.
func TestLostPodComesBack(t *testing.T) {
	e := acmeEnv(t, 1, nil)
	e.pm.setList([]ExistingPod{{Name: "p1", TenantID: "acme"}})
	_, cut := e.beating(t, "p1")
	cut()
	time.Sleep(50 * time.Millisecond)
	e.clock.Advance(30 * time.Second)
	e.c.scaleDownOnce(t.Context())
	if d := e.pm.deletedNames(); len(d) != 0 {
		t.Fatalf("deleted %v after 30s without a connection", d)
	}
	e.beating(t, "p1")
	if l := e.get(t); l.GetEndpoint() != "p1:8080" {
		t.Errorf("lease = %+v", l)
	}
	if n := len(e.pm.createdNames()); n != 0 {
		t.Errorf("%d pods created", n)
	}
}

func TestUnreachablePodIsReplaced(t *testing.T) {
	e := acmeEnv(t, 1, nil)
	e.pm.setList([]ExistingPod{{Name: "p1", TenantID: "acme"}})
	e.beating(t, "p1")
	e.giveBack(t, e.get(t), true)
	res := e.acquireAsync(t.Context(), "acme", "blog")
	waitFor(t, time.Second, "replacement", func() bool { return len(e.pm.createdNames()) == 1 })
	e.beating(t, e.pm.createdNames()[0])
	if r := <-res; r.lease.GetEndpoint() == "p1:8080" {
		t.Error("the same pod again although another one was on its way")
	}
}

// A router that cannot connect to anything does not fill the cluster with pods.
func TestUnreachablePodsHaveALimit(t *testing.T) {
	e := acmeEnv(t, 2, nil)
	e.beating(t, "p1")
	for range 10 {
		res := e.acquireAsync(t.Context(), "acme", "blog")
		var r acquireResult
		waitFor(t, time.Second, "lease", func() bool {
			for _, n := range e.pm.createdNames() {
				if e.podInFlight("acme", n) == 0 {
					e.register(t, n, "acme", n+":8080")
				}
			}
			select {
			case r = <-res:
				return true
			default:
				return false
			}
		})
		e.giveBack(t, r.lease, true)
	}
	if n := len(e.pm.createdNames()); n > 3 {
		t.Errorf("%d pods created for a tenant that may have 2", n)
	}
}

// After a restart the controller only knows from heartbeats that a pod is in use.
func TestReportedRequestsKeepAPod(t *testing.T) {
	e := acmeEnv(t, 1, nil)
	e.pm.setList([]ExistingPod{{Name: "p1", TenantID: "acme"}})
	beat, _ := e.beating(t, "p1")
	e.clock.Advance(time.Hour)
	beat(&api.HeartbeatRequest{State: "serving", InFlight: 1})
	e.c.scaleDownOnce(t.Context())
	if beat(&api.HeartbeatRequest{State: "serving", InFlight: 1}).GetDrain() {
		t.Error("drained while serving")
	}
	e.clock.Advance(time.Hour)
	beat(&api.HeartbeatRequest{State: "idle"})
	e.c.scaleDownOnce(t.Context())
	if !beat(&api.HeartbeatRequest{State: "idle"}).GetDrain() {
		t.Error("not drained when idle")
	}
}

// The router that had a lease is gone. Its pod is fine.
func TestAbandonedLease(t *testing.T) {
	e := acmeEnv(t, 1, nil)
	e.pm.setList([]ExistingPod{{Name: "p1", TenantID: "acme"}})
	beat, _ := e.beating(t, "p1")
	e.get(t)
	beat(&api.HeartbeatRequest{State: "idle"})
	e.clock.Advance(50 * time.Second)
	e.c.scaleDownOnce(t.Context())
	if d := e.pm.deletedNames(); len(d) != 0 {
		t.Errorf("deleted %v", d)
	}
	if n := e.podInFlight("acme", "p1"); n != 0 {
		t.Errorf("%d requests in flight, want the slot back", n)
	}
}

type brokenProvider struct{ provider.PageProvider }

func (brokenProvider) ResolvePage(context.Context, string) (*provider.Page, error) {
	return nil, errors.New("connection refused")
}
func (brokenProvider) GetPage(context.Context, string) (*provider.Page, error) {
	return nil, errors.New("connection refused")
}

// Routers must not take a database that is down for a site that does not exist.
func TestProviderOutageIsNotNotFound(t *testing.T) {
	e := acmeEnv(t, 1, func(o *Options) { o.Provider = brokenProvider{o.Provider} })
	if _, err := e.router.ResolvePage(t.Context(), &api.ResolvePageRequest{Host: "x"}); status.Code(err) != codes.Unavailable {
		t.Errorf("ResolvePage: %v, want Unavailable", err)
	}
	if res := e.acquire(t.Context(), "acme", "blog"); status.Code(res.err) != codes.Unavailable {
		t.Errorf("AcquireSlot: %v, want Unavailable", res.err)
	}
}

// A pod that is being deleted takes no place, and is not deleted once more.
func TestReconcileSkipsTerminatingPods(t *testing.T) {
	e := acmeEnv(t, 1, nil)
	e.pm.setList([]ExistingPod{{Name: "p1", TenantID: "acme", Deleting: true}})
	e.c.reconcile(t.Context())
	go e.acquire(t.Context(), "acme", "blog")
	waitFor(t, time.Second, "pod", func() bool { return len(e.pm.createdNames()) == 1 })
	if slices.Contains(e.pm.deletedNames(), "p1") {
		t.Error("deleted again")
	}
}

// A pod that only sends heartbeats after a restart of the controller would never
// get requests, and would be deleted as an orphan.
func TestHeartbeatNeedsRegistration(t *testing.T) {
	e := acmeEnv(t, 1, nil)
	e.pm.setList([]ExistingPod{{Name: "p1", TenantID: "acme"}})
	e.c.reconcile(t.Context())
	for pod, tc := range map[string]struct {
		state string
		want  codes.Code
	}{
		"p1": {"idle", codes.FailedPrecondition}, "p2": {"idle", codes.FailedPrecondition}, "p3": {"draining", codes.OK},
	} {
		hb, err := e.worker.Heartbeat(e.workerCtx(t.Context(), pod, "acme"))
		if err != nil {
			t.Fatal(err)
		}
		_ = hb.Send(&api.HeartbeatRequest{State: tc.state})
		if _, err := hb.Recv(); status.Code(err) != tc.want {
			t.Errorf("%s, %s: %v, want %v", pod, tc.state, err, tc.want)
		}
	}
}

// flakyProvider fails GetPage from the call failAt on.
type flakyProvider struct {
	provider.PageProvider
	calls, failAt atomic.Int32
}

func (p *flakyProvider) GetPage(ctx context.Context, id string) (*provider.Page, error) {
	if p.calls.Add(1) >= p.failAt.Load() {
		return nil, errors.New("connection refused")
	}
	return p.PageProvider.GetPage(ctx, id)
}

// Routers keep leases for an outage, so one without a deployment would be worse than
// none.
func TestNoLeaseWithoutDeployment(t *testing.T) {
	for name, queued := range map[string]bool{"at once": false, "after waiting": true} {
		t.Run(name, func(t *testing.T) {
			fp := &flakyProvider{}
			fp.failAt.Store(2) // when the lease is made
			e := acmeEnv(t, 1, func(o *Options) { fp.PageProvider = o.Provider; o.Provider = fp })
			if !queued {
				e.beating(t, "p1")
			}
			res := e.acquireAsync(t.Context(), "acme", "blog")
			if queued {
				waitFor(t, time.Second, "request waiting", func() bool { return e.pendingPlacement("acme") })
				e.beating(t, "p1")
			}
			if r := <-res; status.Code(r.err) != codes.Unavailable {
				t.Errorf("got %+v, want Unavailable", r)
			}
			waitFor(t, time.Second, "slot free", func() bool { return e.podInFlight("acme", "p1") == 0 })
		})
	}
}

// One router is gone with its lease while another one uses the same pod.
func TestAbandonedLeaseOfBusyPod(t *testing.T) {
	e := acmeEnv(t, 1, nil)
	e.pm.setList([]ExistingPod{{Name: "p1", TenantID: "acme"}})
	beat, _ := e.beating(t, "p1")
	e.get(t)
	e.clock.Advance(40 * time.Second)
	e.get(t)
	beat(&api.HeartbeatRequest{State: "serving", InFlight: 1})
	e.clock.Advance(10 * time.Second)
	e.c.scaleDownOnce(t.Context())
	if d := e.pm.deletedNames(); len(d) != 0 {
		t.Errorf("deleted %v", d)
	}
}

// The node of a tenant's only pod died together with the controller.
func TestSeededPodDoesNotBlockItsReplacement(t *testing.T) {
	e := acmeEnv(t, 1, nil)
	e.pm.setList([]ExistingPod{{Name: "p1", TenantID: "acme"}})
	e.c.reconcile(t.Context())
	go e.acquire(t.Context(), "acme", "blog")
	waitFor(t, time.Second, "request waiting", func() bool { return e.pendingPlacement("acme") })
	if n := len(e.pm.createdNames()); n != 0 {
		t.Fatal("replaced at once")
	}
	e.clock.Advance(lostGrace)
	e.c.refill(e.c.getPool("acme")) // what reconcile does then
	waitFor(t, time.Second, "replacement", func() bool { return len(e.pm.createdNames()) == 1 })
}

func TestWaitingIsAlwaysAnnounced(t *testing.T) {
	e := acmeEnv(t, 1, nil)
	for i := range 50 {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		stream, err := e.router.AcquireSlot(ctx, &api.AcquireSlotRequest{TenantId: "acme", PageId: "blog"})
		if err != nil {
			t.Fatal(err)
		}
		if ev, err := stream.Recv(); err != nil || ev.GetQueued() == nil {
			t.Errorf("request %d: %v, %v, want to be told that it waits", i, ev, err)
		}
		cancel()
	}
}
