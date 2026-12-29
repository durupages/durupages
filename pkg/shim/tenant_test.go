// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package shim

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/durupages/durupages/pkg/runtime"
	"github.com/durupages/durupages/pkg/workerauth"
)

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
