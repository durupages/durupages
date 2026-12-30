// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package router

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/durupages/durupages/pkg/api"
)

func init() {
	controllerRetry = 20 * time.Millisecond
	controllerWait = 2 * time.Second
	controllerPatience = 300 * time.Millisecond
	connectWait = time.Second
}

// leasing is a controller that grants a lease per call, on the endpoint that
// endpoint returns, and may be gone.
type leasing struct {
	*fakeController
	endpoint   func() string
	reuse      time.Duration
	down, mute atomic.Bool

	calls sync.Mutex
	n     int
	lost  []string // endpoints reported as unreachable
	by    map[string]string
}

func (c *leasing) ResolvePage(ctx context.Context, req *api.ResolvePageRequest) (*api.ResolvePageResponse, error) {
	if c.down.Load() {
		return nil, status.Error(codes.Unavailable, "down")
	}
	return c.fakeController.ResolvePage(ctx, req)
}

func (c *leasing) AcquireSlot(req *api.AcquireSlotRequest, stream grpc.ServerStreamingServer[api.AcquireSlotEvent]) error {
	if c.mute.Load() {
		<-stream.Context().Done()
		return nil
	}
	if c.down.Load() {
		return status.Error(codes.Unavailable, "down")
	}
	c.calls.Lock()
	c.n++
	id := fmt.Sprint("lease-", c.n)
	ep := c.endpoint()
	if c.by == nil {
		c.by = map[string]string{}
	}
	c.by[id] = ep
	c.calls.Unlock()
	return stream.Send(grantedEvent(&api.Lease{
		LeaseId: id, RequestId: "req-" + id, Endpoint: ep, Signature: "sig",
		PageId: req.GetPageId(), DeploymentId: testDep,
		ReuseMs: c.reuse.Milliseconds(), IdleMs: 5000, StandbyMs: 600_000,
	}))
}

func (c *leasing) ReleaseSlot(ctx context.Context, req *api.ReleaseSlotRequest) (*api.ReleaseSlotResponse, error) {
	if req.GetUnreachable() {
		c.calls.Lock()
		c.lost = append(c.lost, c.by[req.GetLeaseId()])
		c.calls.Unlock()
	}
	return c.fakeController.ReleaseSlot(ctx, req)
}

func (c *leasing) acquired() int {
	c.calls.Lock()
	defer c.calls.Unlock()
	return c.n
}

func leaseHarness(t *testing.T, worker http.HandlerFunc) (*harness, *leasing, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(worker)
	t.Cleanup(srv.Close)
	c := &leasing{fakeController: ctrlWithPage(), endpoint: func() string { return srv.URL }, reuse: 30 * time.Second}
	m := newManifest()
	m.HasWorker = true
	return newHarnessWith(t, c, c.fakeController, m), c, srv
}

func get() *http.Request { return req("GET", "http://"+testHost+"/api/x") }

func TestLeaseIsReused(t *testing.T) {
	var mu sync.Mutex
	var ids []string
	h, c, _ := leaseHarness(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ids = append(ids, r.Header.Get(api.HeaderRequestID))
		mu.Unlock()
	})
	for range 5 {
		if rec := h.do(get()); rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
	}
	if n := c.acquired(); n != 1 {
		t.Errorf("%d leases for 5 requests in a row, want 1", n)
	}
	if ids[0] != "req-lease-1" || len(slices.Compact(slices.Sorted(slices.Values(ids)))) != 5 {
		t.Errorf("request IDs = %v, want the lease's own and four others", ids)
	}
	if rel := c.releasedLeases(); len(rel) != 0 {
		t.Errorf("released %v while in use", rel)
	}
	h.rt.Close()
	if rel := c.releasedLeases(); len(rel) != 1 {
		t.Errorf("released at the end: %v, want one", rel)
	}
}

// The controller has to learn of every request more at a time.
func TestConcurrentRequestsNeedLeases(t *testing.T) {
	var running sync.WaitGroup
	running.Add(3)
	h, c, _ := leaseHarness(t, func(http.ResponseWriter, *http.Request) {
		running.Done()
		running.Wait()
	})
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() { h.do(get()) })
	}
	wg.Wait()
	if n := c.acquired(); n != 3 {
		t.Errorf("%d leases for 3 requests at a time", n)
	}
}

func TestLeaseIsNotReused(t *testing.T) {
	t.Run("not allowed", func(t *testing.T) {
		h, c, _ := leaseHarness(t, func(http.ResponseWriter, *http.Request) {})
		c.reuse = 0
		h.do(get())
		h.do(get())
		if n := c.acquired(); n != 2 {
			t.Errorf("%d leases, want 2", n)
		}
	})
	t.Run("the pod wants to move on", func(t *testing.T) {
		h, c, _ := leaseHarness(t, func(w http.ResponseWriter, _ *http.Request) { w.Header().Set(api.HeaderMoveOn, "1") })
		if rec := h.do(get()); rec.Header().Get(api.HeaderMoveOn) != "" {
			t.Error("the client sees an internal header")
		}
		h.do(get())
		if n := c.acquired(); n != 2 {
			t.Errorf("%d leases, want 2", n)
		}
	})
	t.Run("new deployment", func(t *testing.T) {
		h, c, _ := leaseHarness(t, func(http.ResponseWriter, *http.Request) {})
		h.do(get())
		if k := h.rt.leases.take(testPage, "dep_2"); k != nil {
			t.Error("got a lease for the previous deployment")
		}
		h.rt.leases.releases.Wait()
		if rel := c.releasedLeases(); len(rel) != 1 {
			t.Errorf("released %v, want the one of the previous deployment", rel)
		}
	})
	t.Run("idle for too long", func(t *testing.T) {
		h, c, _ := leaseHarness(t, func(http.ResponseWriter, *http.Request) {})
		h.do(get())
		start := h.rt.leases.now()
		h.rt.leases.mu.Lock()
		h.rt.leases.now = func() time.Time { return start.Add(api.LeaseIdle) }
		h.rt.leases.mu.Unlock()
		h.rt.leases.sweep()
		h.rt.leases.releases.Wait()
		if rel := c.releasedLeases(); len(rel) != 1 {
			t.Errorf("released %v, want the idle one", rel)
		}
	})
}

// Pages that were in use go on while the controller is gone, whether it refuses
// connections or does not answer. The others wait for it.
func TestControllerOutage(t *testing.T) {
	for name, silent := range map[string]bool{"refuses": false, "silent": true} {
		t.Run(name, func(t *testing.T) {
			h, c, _ := leaseHarness(t, func(http.ResponseWriter, *http.Request) {})
			c.reuse = 0 // so that every request asks
			c.pages[testHost] = pageResolve{page: defaultPage(), ttl: 30}
			other := defaultPage()
			other.PageId = "other"
			c.pages["other.example.com"] = pageResolve{page: other, ttl: 30}
			h.do(get())

			start := h.rt.now()
			h.rt.now = func() time.Time { return start.Add(time.Minute) } // the host's entry expired
			c.down.Store(true)
			c.mute.Store(silent)
			begin := time.Now()
			var wg sync.WaitGroup
			for range 20 {
				wg.Go(func() {
					if rec := h.do(get()); rec.Code != http.StatusOK {
						t.Errorf("status = %d, want 200", rec.Code)
					}
				})
			}
			wg.Wait()
			if took := time.Since(begin); took > controllerPatience+500*time.Millisecond {
				t.Errorf("took %v", took)
			}
			h.oplog.find(t, msgControllerDown) // once, not per request

			time.AfterFunc(200*time.Millisecond, func() { c.down.Store(false); c.mute.Store(false) })
			seedOther(t, h)
			if rec := h.do(req("GET", "http://other.example.com/api/x")); rec.Code != http.StatusOK {
				t.Errorf("a page the router does not know: status = %d, want 200 once the controller is back", rec.Code)
			}
			h.oplog.find(t, msgControllerBack)
		})
	}
}

func seedOther(t *testing.T, h *harness) {
	m := newManifest()
	m.PageID = "other"
	m.HasWorker = true
	seedManifest(t, h.store, m)
}

func TestOutageHasAnEnd(t *testing.T) {
	h, c, _ := leaseHarness(t, func(http.ResponseWriter, *http.Request) {})
	controllerWait = 100 * time.Millisecond
	defer func() { controllerWait = 2 * time.Second }()
	c.down.Store(true)
	if rec := h.do(get()); rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
}

// A request that did not reach its pod goes to another one, body and all.
func TestRequestMovesToAnotherPod(t *testing.T) {
	gone := httptest.NewServer(nil)
	gone.Close()
	refuses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(api.HeaderRefused, "1")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer refuses.Close()

	for name, tc := range map[string]struct {
		first, method string
		want          int
	}{
		"gone":              {gone.URL, "GET", http.StatusOK},
		"gone, with a body": {gone.URL, "POST", http.StatusOK},
		"refused":           {refuses.URL, "GET", http.StatusOK},
		// The body may be used up already.
		"refused, with a body": {refuses.URL, "POST", http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			var got string
			h, c, srv := leaseHarness(t, func(_ http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				got = string(b)
			})
			next := []string{tc.first, srv.URL}
			c.endpoint = func() string {
				ep := next[0]
				next = next[1:]
				return ep
			}
			r := httptest.NewRequest(tc.method, "http://"+testHost+"/api/x", nil)
			body := ""
			if tc.method == "POST" {
				body = strings.Repeat("x", 10_000)
				r = httptest.NewRequest(tc.method, "http://"+testHost+"/api/x", strings.NewReader(body))
			}
			rec := h.do(r)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			if rec.Header().Get(api.HeaderRefused) != "" {
				t.Error("the client sees an internal header")
			}
			if tc.want == http.StatusOK && (got != body || !slices.Equal(c.lost, []string{tc.first})) {
				t.Errorf("body of %d bytes, reported %v", len(got), c.lost)
			}
		})
	}
}

func TestNoPodAccepts(t *testing.T) {
	gone := httptest.NewServer(nil)
	gone.Close()
	h, c, _ := leaseHarness(t, nil)
	c.endpoint = func() string { return gone.URL }
	begin := time.Now()
	if rec := h.do(get()); rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
	if took := time.Since(begin); took > 2*connectWait {
		t.Errorf("gave up after %v", took)
	}
}

// The pod dies while it works on a request that came over a kept connection. Only a
// request that changes nothing may go to another one.
func TestPodDiesDuringRequest(t *testing.T) {
	for method, want := range map[string]int{"GET": http.StatusOK, "DELETE": http.StatusBadGateway} {
		t.Run(method, func(t *testing.T) {
			var dying *httptest.Server
			var began atomic.Int32
			dying = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/die" {
					began.Add(1)
					_ = dying.Listener.Close()
					panic(http.ErrAbortHandler)
				}
			}))
			defer dying.Close()
			var second atomic.Int32
			h, c, srv := leaseHarness(t, func(http.ResponseWriter, *http.Request) { second.Add(1) })
			c.endpoint = func() string { return dying.URL }
			h.do(get())
			c.calls.Lock()
			c.endpoint = func() string { return srv.URL }
			c.calls.Unlock()
			r := httptest.NewRequest(method, "http://"+testHost+"/die", nil)
			r.Header.Set("Idempotency-Key", "1") // has net/http repeat it
			if rec := h.do(r); rec.Code != want {
				t.Errorf("status = %d, want %d", rec.Code, want)
			}
			if n := second.Load(); began.Load() != 1 || (n == 1) != (want == http.StatusOK) {
				t.Errorf("begun %d times on the first pod and %d on the second", began.Load(), n)
			}
		})
	}
}

func TestCloseWhileRequestsEnd(t *testing.T) {
	for range 50 {
		b := newLeaseBook(time.Now, func(*api.Lease, bool) {})
		var wg sync.WaitGroup
		for range 20 {
			k := b.granted(&api.Lease{PageId: "p", DeploymentId: "d", ReuseMs: 1000, IdleMs: 1000})
			wg.Go(func() { b.done(k, true) })
		}
		b.close()
		wg.Wait()
	}
}
