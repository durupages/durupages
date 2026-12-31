// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package router

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func init() {
	slowAfter = 50 * time.Millisecond
	probeTimeout = 20 * time.Millisecond
}

// silentPod is a pod that gets requests but never answers, and accepts no more
// connections once it is gone.
type silentPod struct {
	*httptest.Server
	gone     atomic.Bool
	requests atomic.Int32
	probes   atomic.Int32
	err      error // of a probe when it is gone; a timeout unless set
}

func newSilentPod(t *testing.T, h *harness, begin http.HandlerFunc) *silentPod {
	t.Helper()
	p := &silentPod{}
	end := make(chan struct{})
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.requests.Add(1)
		if begin != nil {
			begin(w, r)
		}
		<-end
	}))
	t.Cleanup(p.Close)
	t.Cleanup(func() { close(end) })
	h.rt.pods.dial = func(_ context.Context, addr string) error {
		if addr != p.Listener.Addr().String() || !p.gone.Load() {
			return nil
		}
		p.probes.Add(1)
		if p.err != nil {
			return p.err
		}
		return &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}
	}
	return p
}

// sequence has the controller name the endpoints in turn, the last one for good.
func (c *leasing) sequence(endpoints ...string) {
	c.calls.Lock()
	defer c.calls.Unlock()
	c.endpoint = func() string {
		ep := endpoints[0]
		if len(endpoints) > 1 {
			endpoints = endpoints[1:]
		}
		return ep
	}
}

func TestSilentPod(t *testing.T) {
	for name, tc := range map[string]struct {
		method, body string
		want         int
	}{
		"GET":             {"GET", "", http.StatusOK},
		"GET with a body": {"GET", "x", http.StatusBadGateway}, // the pod has it
		"POST":            {"POST", "x", http.StatusBadGateway},
		"empty POST":      {"POST", "", http.StatusBadGateway},
	} {
		t.Run(name, func(t *testing.T) {
			var second atomic.Int32
			h, c, srv := leaseHarness(t, func(http.ResponseWriter, *http.Request) { second.Add(1) })
			pod := newSilentPod(t, h, func(_ http.ResponseWriter, r *http.Request) { _, _ = io.ReadAll(r.Body) })
			pod.gone.Store(true)
			c.sequence(pod.URL, srv.URL)

			begin := time.Now()
			rec := h.do(httptest.NewRequest(tc.method, "http://"+testHost+"/api/x", strings.NewReader(tc.body)))
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d", rec.Code, tc.want)
			}
			if took := time.Since(begin); took > time.Second {
				t.Errorf("took %v", took)
			}
			if n := second.Load(); (n == 1) != (tc.want == http.StatusOK) || pod.requests.Load() != 1 {
				t.Errorf("%d requests on the first pod and %d on the second", pod.requests.Load(), n)
			}
			c.calls.Lock()
			if len(c.lost) != 1 || c.lost[0] != pod.URL {
				t.Errorf("reported as unreachable: %v", c.lost)
			}
			c.calls.Unlock()
			// The next request does not go there.
			if rec := h.do(get()); rec.Code != http.StatusOK || pod.requests.Load() != 1 {
				t.Errorf("then status = %d with %d requests on the silent pod", rec.Code, pod.requests.Load())
			}
		})
	}
}

// All requests to a pod end when it is found to be gone, also those that are not
// slow yet, and leases that are idle are not used any more.
func TestSilentPodWithManyRequests(t *testing.T) {
	h, c, srv := leaseHarness(t, func(http.ResponseWriter, *http.Request) {})
	pod := newSilentPod(t, h, nil)
	c.sequence(pod.URL)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if rec := h.do(get()); rec.Code != http.StatusOK {
				t.Errorf("status = %d", rec.Code)
			}
		})
		time.Sleep(slowAfter / 3)
	}
	c.sequence(srv.URL)
	pod.gone.Store(true)
	wg.Wait()
	if n := pod.requests.Load(); n != 5 {
		t.Errorf("%d requests on the silent pod", n)
	}
	h.rt.pods.mu.Lock()
	defer h.rt.pods.mu.Unlock()
	if len(h.rt.pods.pods) != 0 {
		t.Error("still watching")
	}
}

func TestSlowPodKeepsItsRequest(t *testing.T) {
	for name, probe := range map[string]error{
		"accepts": nil,
		// It is about to stop, and completes what it has.
		"refuses": &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)},
		// The router's own trouble.
		"no ports": &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.EADDRNOTAVAIL)},
	} {
		t.Run(name, func(t *testing.T) {
			h, c, srv := leaseHarness(t, func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(5 * slowAfter)
				w.WriteHeader(http.StatusTeapot)
			})
			var probes atomic.Int32
			h.rt.pods.dial = func(context.Context, string) error { probes.Add(1); return probe }
			c.sequence(srv.URL)
			if rec := h.do(req("POST", "http://"+testHost+"/api/x")); rec.Code != http.StatusTeapot {
				t.Errorf("status = %d", rec.Code)
			}
			if n := probes.Load(); n < 2 || n > 5 {
				t.Errorf("%d probes", n)
			}
		})
	}
}

// One lost packet is not the end.
func TestOneFailedProbe(t *testing.T) {
	var n atomic.Int32
	w := newPodWatch(nil)
	w.dial = func(context.Context, string) error {
		if n.Add(1) == 1 {
			return &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}
		}
		return nil
	}
	if w.silent("pod:1") || n.Load() != 2 {
		t.Errorf("gone after %d probes", n.Load())
	}
}

// The pod goes away in the middle of a response: the client has to notice.
func TestSilentPodDuringResponse(t *testing.T) {
	h, c, _ := leaseHarness(t, nil)
	pod := newSilentPod(t, h, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("begin"))
		w.(http.Flusher).Flush()
	})
	c.sequence(pod.URL)
	front := httptest.NewServer(h.rt)
	defer front.Close()
	r, err := http.NewRequest("GET", front.URL+"/api/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Host = testHost
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	pod.gone.Store(true)
	if b, err := io.ReadAll(resp.Body); err == nil || string(b) != "begin" {
		t.Errorf("read %q, %v", b, err)
	}
}
