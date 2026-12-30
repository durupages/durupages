// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package controller

import (
	"testing"

	"github.com/durupages/durupages/pkg/provider"
	"github.com/durupages/durupages/pkg/workerauth"
)

// A lease is billed to and checked against the page's tenant, and its slot goes
// back to the pool it came from. The two only differ once pools are shared.
func TestLeaseSeparatesTenantFromPool(t *testing.T) {
	e := setup(t, nil)
	e.putTenant("acme", 1)
	e.prov.PutPage(provider.Page{ID: "blog", TenantID: "acme", ActiveDeploymentID: "dep1"})

	pl := e.c.getPool("some-pool")
	p := &pod{name: "p1", phase: phaseReady, endpoint: "10.0.0.1:8080", loaded: map[string]string{}}
	pl.mu.Lock()
	pl.pods[p.name] = p
	reserved, _ := pl.tryReserve("acme", "blog", 0)
	pl.mu.Unlock()
	if reserved != p {
		t.Fatal("no slot reserved")
	}

	lease, err := e.c.buildLease(pl, p, "acme", "blog", false)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := workerauth.VerifyLease(e.c.PublicKey(), lease.GetSignature())
	if err != nil {
		t.Fatal(err)
	}
	if claims.TenantID != "acme" || claims.PageID != "blog" || claims.DeploymentID != "dep1" {
		t.Errorf("claims = %+v, want tenant acme, page blog, deployment dep1", claims)
	}

	if !e.c.releaseLease(lease.GetLeaseId()) {
		t.Fatal("lease not released")
	}
	pl.mu.Lock()
	defer pl.mu.Unlock()
	if p.inFlight != 0 {
		t.Errorf("inFlight = %d after the release, want 0", p.inFlight)
	}
}
