// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package shim

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/durupages/durupages/pkg/api"
	"github.com/durupages/durupages/pkg/runtime"
	"github.com/durupages/durupages/pkg/workerauth"
)

func init() { leaveQuiet = 100 * time.Millisecond } // every pool test ends with one

// newPoolHarness starts a shim of a shared pool with one page per tenant: page-a
// of tenant a and so on, each with a Secret of the same name.
func newPoolHarness(t *testing.T, ho harnessOpts, tenants ...string) (*harness, *hubMux) {
	t.Helper()
	ho.pool = "free"
	h, hub := newHarness(t, ho)
	for _, id := range tenants {
		page := "page-" + id
		hub.set(id, page, "dep1", buildBundleTar(t, bundleSpec{tenant: id, page: page, dep: "dep1",
			secret: map[string]string{"TOKEN": "secret-of-" + id}}))
	}
	return h, hub
}

func (h *harness) poolRequest(tenant string) (int, string) {
	h.t.Helper()
	page := "page-" + tenant
	resp, body := h.proxyRequestWithLease(page, "dep1", h.poolLease(tenant, page, "dep1"))
	return resp.StatusCode, body
}

func (h *harness) mustServe(tenants ...string) {
	h.t.Helper()
	for _, id := range tenants {
		if status, body := h.poolRequest(id); status != http.StatusOK || body != "ok:page-"+id {
			h.t.Fatalf("tenant %s: %d %q", id, status, body)
		}
	}
}

func (h *harness) running() []string {
	var out []string
	for _, t := range h.shim.allTenants() {
		if _, _, running := t.status(); running {
			out = append(out, t.id)
		}
	}
	slices.Sort(out)
	return out
}

func TestPoolRunsEachTenantOnItsOwn(t *testing.T) {
	h, hub := newPoolHarness(t, harnessOpts{}, "a", "b")
	h.mustServe("a", "b", "a")

	// One instance each. Loading b must not have restarted a.
	if n := h.rt.launchCount(); n != 2 {
		t.Fatalf("%d launches, want 2", n)
	}
	for i, id := range []string{"a", "b"} {
		if spec := h.rt.specs[i]; len(spec.Pages) != 1 || spec.Pages[0].PageID != "page-"+id {
			t.Errorf("instance %d serves %+v, want only page-%s", i, spec.Pages, id)
		}
		if h.rt.instanceAt(i).wasDrained() {
			t.Errorf("the instance of %s was replaced", id)
		}
	}

	// Deployment IDs are only unique within a tenant.
	for _, id := range []string{"a", "b"} {
		if _, err := os.Stat(filepath.Join(h.shim.opts.BundleDir, "t-"+id, "dep1", "manifest.json")); err != nil {
			t.Error(err)
		}
	}

	// The pod shows the lease of the request, which is what entitles it.
	for i, tenant := range []string{"a", "b"} {
		claims, err := workerauth.VerifyLease(h.pub, hub.leases[i])
		if err != nil || claims.TenantID != tenant || claims.PageID != "page-"+tenant {
			t.Errorf("fetch %d: lease %+v (%v), want one for tenant %s", i, claims, err, tenant)
		}
	}

	// Usage is recorded under the tenant, and output says whose it is with only
	// that tenant's Secrets removed.
	var billed []string
	waitFor(t, 2*time.Second, func() bool { return len(h.usageLines()) == 3 })
	for _, u := range h.usageLines() {
		billed = append(billed, u.TenantID)
	}
	if !slices.Equal(billed, []string{"a", "b", "a"}) {
		t.Errorf("usage recorded for %v", billed)
	}
	got := h.rt.specs[0].RedactOutput("secret-of-a secret-of-b")
	if got != "a: [REDACTED:TOKEN] secret-of-b" {
		t.Errorf("output line = %q", got)
	}
}

func TestPoolRejectsForeignLeases(t *testing.T) {
	h, _ := newPoolHarness(t, harnessOpts{}, "a")
	issue := func(c workerauth.LeaseClaims) string {
		c.LeaseID, c.PageID, c.DeploymentID = "l", "page-a", "dep1"
		tok, err := workerauth.IssueLease(h.priv, c, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	for name, lease := range map[string]string{
		"another pool":        issue(workerauth.LeaseClaims{TenantID: "a", Pool: "other"}),
		"a tenant's own pods": issue(workerauth.LeaseClaims{TenantID: "a"}),
	} {
		if resp, _ := h.proxyRequestWithLease("page-a", "dep1", lease); resp.StatusCode != http.StatusForbidden {
			t.Errorf("lease for %s: status %d, want 403", name, resp.StatusCode)
		}
	}
	own, _ := newHarness(t, harnessOpts{})
	tok, _ := workerauth.IssueLease(own.priv, workerauth.LeaseClaims{LeaseID: "l", TenantID: "acme", PageID: "blog", DeploymentID: "dep1", Pool: "free"}, time.Minute)
	if resp, _ := own.proxyRequestWithLease("blog", "dep1", tok); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a pool's lease at a tenant's own pod: status %d, want 403", resp.StatusCode)
	}
}

func TestPoolStopsIdleTenants(t *testing.T) {
	h, hub := newPoolHarness(t, harnessOpts{}, "a", "b")
	h.mustServe("a", "b")
	h.clock.advance(5 * time.Minute)
	h.mustServe("b")
	for _, tn := range h.shim.allTenants() {
		tn.stopIfIdle(5 * time.Minute)
	}
	if got := h.running(); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("running: %v, want only b", got)
	}
	// It comes back without another download.
	fetches := len(hub.requestIDs())
	h.mustServe("a")
	if n := len(hub.requestIDs()); n != fetches {
		t.Errorf("%d more downloads after the restart, want 0", n-fetches)
	}
}

func TestPoolLimitsRunningTenants(t *testing.T) {
	release := make(chan struct{})
	h, _ := newPoolHarness(t, harnessOpts{maxTenants: 2, runtimeHook: func(_ runtime.InstanceSpec, w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-DuruPages-Page") == "page-a" {
			<-release
		}
		fmt.Fprint(w, "ok:", r.Header.Get("X-DuruPages-Page"))
	}}, "a", "b", "c", "d")

	// a is busy, so c has to push out b although a is the older one.
	served := make(chan int, 1)
	go func() { status, _ := h.poolRequest("a"); served <- status }()
	if !waitFor(t, 2*time.Second, func() bool { return slices.Equal(h.running(), []string{"a"}) }) {
		t.Fatal("a did not start")
	}
	h.clock.advance(time.Second)
	h.mustServe("b")
	h.clock.advance(time.Second)
	h.mustServe("c")
	if got := h.running(); !slices.Equal(got, []string{"a", "c"}) {
		t.Errorf("running: %v, want a and c", got)
	}
	close(release)
	if status := <-served; status != http.StatusOK {
		t.Errorf("the busy tenant got %d", status)
	}
}

func TestRestartsExitedInstance(t *testing.T) {
	h, _ := newPoolHarness(t, harnessOpts{}, "a")
	h.mustServe("a")
	h.rt.instanceAt(0).exit()
	h.mustServe("a")
	if n := h.rt.launchCount(); n != 2 {
		t.Errorf("%d launches, want 2", n)
	}
}

func TestTenantDirectoriesStayInside(t *testing.T) {
	h, _ := newPoolHarness(t, harnessOpts{})
	for _, id := range []string{"..", "../x", ".runtime", "a/b"} {
		dir := h.shim.tenant(id).dir
		if filepath.Dir(dir) != h.shim.opts.BundleDir || !strings.HasPrefix(filepath.Base(dir), "t-") {
			t.Errorf("tenant %q is kept in %s", id, dir)
		}
	}
}

// A pod that leaves tells the controller first, and still serves the requests
// that were on their way.
func TestPoolLeavesGracefully(t *testing.T) {
	release := make(chan struct{})
	h, _ := newPoolHarness(t, harnessOpts{runtimeHook: func(_ runtime.InstanceSpec, w http.ResponseWriter, r *http.Request) {
		<-release
		fmt.Fprint(w, "ok:", r.Header.Get("X-DuruPages-Page"))
	}}, "a", "b")
	if !waitFor(t, 2*time.Second, func() bool { return h.shim.registered.Load() }) {
		t.Fatal("not registered")
	}

	results := make(chan int, 2)
	request := func(tenant string) { status, _ := h.poolRequest(tenant); results <- status }
	go request("a")
	waitFor(t, 2*time.Second, func() bool { n, _ := h.shim.eachTenant(nil); return n == 1 })
	h.cancel() // SIGTERM
	announced := func() bool {
		h.worker.mu.Lock()
		defer h.worker.mu.Unlock()
		n := len(h.worker.heartbeats)
		return n > 0 && h.worker.heartbeats[n-1].GetState() == "draining"
	}
	if !waitFor(t, 2*time.Second, announced) {
		t.Fatal("the controller was not told")
	}
	go request("b") // assigned just before the controller knew
	waitFor(t, 2*time.Second, func() bool { n, _ := h.shim.eachTenant(nil); return n == 2 })
	select {
	case <-h.done:
		t.Fatal("left with requests running")
	case <-time.After(3 * leaveQuiet):
	}
	close(release)
	for range 2 {
		if status := <-results; status != http.StatusOK {
			t.Errorf("status %d, want 200", status)
		}
	}
	select {
	case err := <-h.done:
		h.done <- err // for the cleanup
	case <-time.After(2 * time.Second):
		t.Error("did not leave")
	}
}

func TestPoolReadiness(t *testing.T) {
	h, _ := newPoolHarness(t, harnessOpts{}, "a")
	get := func(path string) (int, string) {
		resp, err := http.Get("http://" + h.shim.HealthAddr() + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	if !waitFor(t, 2*time.Second, func() bool { status, _ := get("/readyz"); return status == http.StatusOK }) {
		t.Fatal("never ready")
	}
	h.shim.registered.Store(false)
	if status, _ := get("/readyz"); status != http.StatusServiceUnavailable {
		t.Errorf("unregistered pod: /readyz %d, want 503", status)
	}
	h.mustServe("a")
	if _, body := get("/metrics"); !strings.Contains(body, "\ndurupages_worker_requests_in_flight 0\n") ||
		!strings.Contains(body, "\ndurupages_worker_tenants_running 1\n") {
		t.Errorf("metrics:\n%s", body)
	}
}

type joinService struct {
	api.UnimplementedWorkerServiceServer
	resp *api.JoinResponse
	req  *api.JoinRequest
}

func (s *joinService) Join(_ context.Context, req *api.JoinRequest) (*api.JoinResponse, error) {
	s.req = req
	return s.resp, nil
}

func TestJoinPool(t *testing.T) {
	pub, _, _ := ed25519GenerateKey(t)
	svc := &joinService{resp: &api.JoinResponse{WorkerJwt: "jwt", LeasePublicKey: pub}}
	client := newWorkerClient(t, svc)
	token := func() (string, error) { return "sa-token", nil }

	m, err := Join(t.Context(), client, "free", token)
	if err != nil || m.WorkerJWT != "jwt" || !m.LeasePubKey.Equal(pub) {
		t.Fatalf("membership = %+v, %v", m, err)
	}
	if svc.req.GetPool() != "free" || svc.req.GetServiceAccountToken() != "sa-token" {
		t.Errorf("asked with %+v", svc.req)
	}

	// Without a usable answer it tries until it is told to stop.
	svc.resp = &api.JoinResponse{WorkerJwt: "jwt"}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := Join(ctx, client, "free", token); err == nil {
		t.Error("joined without a lease key")
	}
}
