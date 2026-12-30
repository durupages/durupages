// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package shim

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/durupages/durupages/pkg/api"
	"github.com/durupages/durupages/pkg/runtime"
	"github.com/durupages/durupages/pkg/workerauth"
)

func (h *harness) reusableLease(pod string) string {
	h.t.Helper()
	tok, err := workerauth.IssueLease(h.priv, workerauth.LeaseClaims{
		LeaseID: "lease-1", TenantID: "acme", PageID: "blog", DeploymentID: "dep1", RequestID: "first",
		Pod: pod, Reusable: true,
	}, time.Minute)
	if err != nil {
		h.t.Fatal(err)
	}
	return tok
}

func (h *harness) send(lease, requestID string) *http.Response {
	h.t.Helper()
	req, _ := http.NewRequest("GET", "http://"+h.shim.ProxyAddr()+"/api/x", nil)
	req.Header.Set(api.HeaderLease, lease)
	req.Header.Set(api.HeaderPage, "blog")
	req.Header.Set(api.HeaderDeployment, "dep1")
	req.Header.Set(api.HeaderRequestID, requestID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func dedicatedHarness(t *testing.T, hook func(runtime.InstanceSpec, http.ResponseWriter, *http.Request)) *harness {
	h, hub := newHarness(t, harnessOpts{runtimeHook: hook})
	hub.set("acme", "blog", "dep1", buildBundleTar(t, bundleSpec{tenant: "acme", page: "blog", dep: "dep1"}))
	if !waitFor(t, 2*time.Second, func() bool { return h.shim.registered.Load() }) {
		t.Fatal("not registered")
	}
	return h
}

func TestReusableLease(t *testing.T) {
	h := dedicatedHarness(t, nil)
	lease := h.reusableLease(h.shim.opts.PodName)
	for _, id := range []string{"first", "second"} {
		if resp := h.send(lease, id); resp.StatusCode != http.StatusOK || resp.Header.Get(api.HeaderRequestID) != id {
			t.Errorf("request %s: %d, ID %q", id, resp.StatusCode, resp.Header.Get(api.HeaderRequestID))
		}
	}
	waitFor(t, 2*time.Second, func() bool { return len(h.usageLines()) == 2 })
	var ids []string
	for _, u := range h.usageLines() {
		ids = append(ids, u.RequestID)
	}
	if slices.Sort(ids); !slices.Equal(ids, []string{"first", "second"}) {
		t.Errorf("usage of requests %v, want one each", ids)
	}
	// An ordinary lease is for the request it names.
	if resp := h.send(h.lease("blog", "dep1", "mine"), "other"); resp.Header.Get(api.HeaderRequestID) != "mine" {
		t.Errorf("ID = %q", resp.Header.Get(api.HeaderRequestID))
	}
}

// The address of a pod that is gone may belong to another one now.
func TestLeaseOfAnotherPodIsRefused(t *testing.T) {
	h := dedicatedHarness(t, nil)
	resp := h.send(h.reusableLease("another"), "x")
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get(api.HeaderRefused) == "" {
		t.Errorf("status %d, headers %v", resp.StatusCode, resp.Header)
	}
}

// What the shim tells the router in headers cannot come from a page.
func TestPageCannotSpeakForTheShim(t *testing.T) {
	h := dedicatedHarness(t, func(_ runtime.InstanceSpec, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(api.HeaderRefused, "1")
		w.Header().Set(api.HeaderMoveOn, "1")
	})
	lease := h.reusableLease("")
	resp := h.send(lease, "x")
	if resp.Header.Get(api.HeaderRefused) != "" || resp.Header.Get(api.HeaderMoveOn) != "" {
		t.Errorf("headers %v", resp.Header)
	}
	h.shim.tenant("acme").busy.Store(true)
	if resp := h.send(lease, "x"); len(resp.Header.Values(api.HeaderMoveOn)) != 1 {
		t.Errorf("busy pod: headers %v", resp.Header)
	}
}

// A tenant's own pod is told to stop: it goes on serving, says so, and leaves when
// there is nothing more to do.
func TestDedicatedPodLeavesGracefully(t *testing.T) {
	h := dedicatedHarness(t, func(_ runtime.InstanceSpec, w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") })
	h.cancel() // SIGTERM
	if !waitFor(t, 2*time.Second, func() bool { return h.worker.lastHeartbeat().GetLeaving() }) {
		t.Fatal("the controller was not told")
	}
	if resp := h.send(h.reusableLease(""), "x"); resp.StatusCode != http.StatusOK || resp.Header.Get(api.HeaderMoveOn) == "" {
		t.Errorf("status %d, headers %v", resp.StatusCode, resp.Header)
	}
	select {
	case err := <-h.done:
		h.done <- err // for the cleanup
	case <-time.After(2 * time.Second):
		t.Error("did not leave")
	}
}

// Without the controller a pod stays as long as routers use it.
func TestUnusedFor(t *testing.T) {
	h := dedicatedHarness(t, nil)
	h.send(h.reusableLease(""), "x")
	if d := h.shim.unusedFor(); d != 0 {
		t.Errorf("unused for %v right after a request", d)
	}
	tn := h.shim.tenant("acme")
	tn.mu.Lock()
	tn.lastUsed = tn.lastUsed.Add(-time.Hour)
	tn.mu.Unlock()
	if d := h.shim.unusedFor(); d < time.Hour {
		t.Errorf("unused for %v, want an hour", d)
	}
}

// Requests may be so short that none is ever seen in flight.
func TestLeavingPodStaysWhileUsed(t *testing.T) {
	h := dedicatedHarness(t, nil)
	lease := h.reusableLease("")
	h.send(lease, "x")
	h.cancel()
	for end := time.Now().Add(8 * leaveQuiet); time.Now().Before(end); time.Sleep(leaveQuiet / 4) {
		select {
		case <-h.done:
			t.Fatal("left while in use")
		default:
		}
		if resp := h.send(lease, "x"); resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
}
