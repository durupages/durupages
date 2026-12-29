// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/durupages/durupages/pkg/api"
	"github.com/durupages/durupages/pkg/provider"
	"github.com/durupages/durupages/pkg/workerauth"
)

// fakePodAuth accepts the tokens it is given.
type fakePodAuth map[string]PodIdentity

func (f fakePodAuth) AuthenticatePod(_ context.Context, token string) (PodIdentity, error) {
	if id, ok := f[token]; ok {
		return id, nil
	}
	return PodIdentity{}, errors.New("unknown token")
}

// poolEnv is a controller with the shared pool "free", used by the tenants a and
// b with one page each. Tenant own has pods of its own.
func poolEnv(t *testing.T, mutate func(*Options)) *testEnv {
	t.Helper()
	e := setup(t, func(o *Options) {
		o.SharedPools = []SharedPool{{Name: "free", ServiceAccount: "sa-free"}, {Name: "trial", ServiceAccount: "sa-trial"}}
		o.PodAuth = fakePodAuth{"t1": {"p1", "sa-free"}, "t2": {"p2", "sa-free"}, "stranger": {"px", "sa-other"}}
		if mutate != nil {
			mutate(o)
		}
	})
	for _, id := range []string{"a", "b"} {
		e.prov.PutTenant(provider.Tenant{ID: id, Config: provider.TenantConfig{Pool: "free"}})
		e.putPage("page-"+id, id, "dep1", time.Second)
	}
	e.putTenant("own", 1)
	e.putPage("page-own", "own", "dep1", time.Second)
	return e
}

// join lets a pod in and registers it, and returns its context for further calls.
func (e *testEnv) join(t *testing.T, token, pod string) context.Context {
	t.Helper()
	resp, err := e.worker.Join(t.Context(), &api.JoinRequest{Pool: "free", ServiceAccountToken: token})
	if err != nil {
		t.Fatal(err)
	}
	ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+resp.GetWorkerJwt())
	if _, err := e.worker.Register(ctx, &api.RegisterRequest{PodName: pod, Endpoint: pod + ":8080"}); err != nil {
		t.Fatal(err)
	}
	return ctx
}

func (e *testEnv) mustAcquire(t *testing.T, tenant string) *api.Lease {
	t.Helper()
	res := e.acquire(t.Context(), tenant, "page-"+tenant)
	if res.lease == nil {
		t.Fatalf("tenant %s got no slot: %+v", tenant, res)
	}
	return res.lease
}

func TestJoin(t *testing.T) {
	e := poolEnv(t, nil)
	resp, err := e.worker.Join(t.Context(), &api.JoinRequest{Pool: "free", ServiceAccountToken: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	claims, err := workerauth.Verify(resp.GetLeasePublicKey(), resp.GetWorkerJwt())
	if err != nil || *claims != (workerauth.Claims{Pod: "p1", Pool: "free"}) {
		t.Errorf("claims = %+v, %v", claims, err)
	}
	for name, req := range map[string]*api.JoinRequest{
		"unknown token":           {Pool: "free", ServiceAccountToken: "?"},
		"other service account":   {Pool: "free", ServiceAccountToken: "stranger"},
		"pool of another account": {Pool: "trial", ServiceAccountToken: "t1"},
		"unknown pool":            {Pool: "nope", ServiceAccountToken: "t1"},
	} {
		if _, err := e.worker.Join(t.Context(), req); status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: %v, want PermissionDenied", name, err)
		}
	}
}

func TestSharedPoolServesItsTenants(t *testing.T) {
	e := poolEnv(t, nil)
	pod := e.join(t, "t1", "p1")

	leases := map[string]*api.Lease{}
	for _, tenant := range []string{"a", "b"} {
		leases[tenant] = e.mustAcquire(t, tenant)
		claims, err := workerauth.VerifyLease(e.pub, leases[tenant].GetSignature())
		if err != nil || claims.TenantID != tenant || claims.Pool != "free" {
			t.Errorf("lease of %s = %+v, %v", tenant, claims, err)
		}
	}
	if specs := e.pm.createdSpecs(); len(specs) != 0 {
		t.Errorf("the controller created %d pods for a shared pool", len(specs))
	}

	// A page's configuration only comes with a lease for that page.
	config := func(page string, lease string) codes.Code {
		_, err := e.worker.GetPageConfig(pod, &api.GetPageConfigRequest{PageId: page, Lease: lease})
		return status.Code(err)
	}
	if c := config("page-a", leases["a"].GetSignature()); c != codes.OK {
		t.Errorf("with its lease: %v", c)
	}
	for name, lease := range map[string]string{"none": "", "another page's": leases["b"].GetSignature()} {
		if c := config("page-a", lease); c != codes.PermissionDenied {
			t.Errorf("lease: %s: %v, want PermissionDenied", name, c)
		}
	}
	// The lease itself is no worker token.
	asToken := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+leases["a"].GetSignature())
	if _, err := e.worker.GetPageConfig(asToken, &api.GetPageConfigRequest{PageId: "page-a"}); status.Code(err) != codes.Unauthenticated {
		t.Errorf("a lease as worker token: %v, want Unauthenticated", err)
	}

	// Other tenants still get pods of their own.
	go e.acquire(t.Context(), "own", "page-own")
	waitFor(t, 2*time.Second, "pod for the dedicated tenant", func() bool { return len(e.pm.createdSpecs()) == 1 })
}

func TestSharedPoolSharesFairly(t *testing.T) {
	e := poolEnv(t, func(o *Options) { o.SharedPools[0].MaxRequestsPerTenant = 2 })
	e.join(t, "t1", "p1")
	first := e.mustAcquire(t, "a")
	e.mustAcquire(t, "a")
	start := time.Now()
	if res := e.acquire(t.Context(), "a", "page-a"); !res.timeout {
		t.Fatalf("a third request of the same tenant: %+v, want to be turned away", res)
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("turned away after %v, want at once", took)
	}
	e.mustAcquire(t, "b")
	if _, err := e.router.ReleaseSlot(t.Context(), &api.ReleaseSlotRequest{LeaseId: first.GetLeaseId()}); err != nil {
		t.Fatal(err)
	}
	e.mustAcquire(t, "a")
}

func TestUnknownPoolIsRefused(t *testing.T) {
	e := poolEnv(t, nil)
	e.prov.PutTenant(provider.Tenant{ID: "a", Config: provider.TenantConfig{Pool: "gone"}})
	if res := e.acquire(t.Context(), "a", "page-a"); status.Code(res.err) != codes.FailedPrecondition {
		t.Errorf("err = %v, want FailedPrecondition", res.err)
	}
	if n := len(e.pm.createdSpecs()); n != 0 {
		t.Errorf("%d pods created instead", n)
	}
}

func TestSharedPoolPodLeaves(t *testing.T) {
	e := poolEnv(t, nil)
	pod := e.join(t, "t1", "p1")
	pl := e.c.getPool(sharedPool("free"))
	tracked := func() bool {
		pl.mu.Lock()
		defer pl.mu.Unlock()
		return pl.pods["p1"] != nil
	}
	hb, err := e.worker.Heartbeat(pod)
	if err != nil {
		t.Fatal(err)
	}
	beat := func(state string) *api.HeartbeatResponse {
		t.Helper()
		if err := hb.Send(&api.HeartbeatRequest{State: state}); err != nil {
			t.Fatal(err)
		}
		resp, err := hb.Recv()
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if beat("idle").GetDrain() {
		t.Error("told to drain while idle")
	}
	if !beat("draining").GetDrain() {
		t.Error("no confirmation that the pod is draining")
	}
	if res := e.acquire(t.Context(), "a", "page-a"); !res.timeout {
		t.Errorf("a draining pod still gets requests: %+v", res)
	}
	if !tracked() {
		t.Error("forgotten before it left")
	}
	_ = hb.CloseSend()
	waitFor(t, 2*time.Second, "pod forgotten", func() bool { return !tracked() })
	if deleted := e.pm.deletedNames(); len(deleted) != 0 {
		t.Errorf("the controller deleted %v, which is not its to delete", deleted)
	}

	// Without a word it is forgotten as well, and may come back.
	pod = e.join(t, "t1", "p1")
	e.clock.Advance(time.Hour)
	e.c.forgetSilentPods(pl)
	if tracked() {
		t.Error("a silent pod is still tracked")
	}
	hb, _ = e.worker.Heartbeat(pod)
	_ = hb.Send(&api.HeartbeatRequest{State: "idle"})
	if _, err := hb.Recv(); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("heartbeat of an unknown pod: %v, want FailedPrecondition so that it registers again", err)
	}
}

// A pod whose stream breaks gets nothing until it registers again. The end of an
// old stream does not count against it afterwards.
func TestSharedPoolPodDies(t *testing.T) {
	e := poolEnv(t, nil)
	pod := e.join(t, "t1", "p1")
	streamCtx, kill := context.WithCancel(pod)
	hb, err := e.worker.Heartbeat(streamCtx)
	if err != nil {
		t.Fatal(err)
	}
	_ = hb.Send(&api.HeartbeatRequest{State: "idle"})
	if _, err := hb.Recv(); err != nil {
		t.Fatal(err)
	}
	pl := e.c.getPool(sharedPool("free"))
	phase := func() podPhase {
		pl.mu.Lock()
		defer pl.mu.Unlock()
		return pl.pods["p1"].phase
	}
	kill()
	waitFor(t, 2*time.Second, "pod not ready", func() bool { return phase() == phaseCreating })
	if res := e.acquire(t.Context(), "a", "page-a"); !res.timeout {
		t.Errorf("a dead pod still gets requests: %+v", res)
	}

	e.join(t, "t1", "p1")
	e.c.streamEnded(pl, "p1", 1)
	if phase() != phaseReady {
		t.Error("the end of an earlier stream took the pod out")
	}
	e.mustAcquire(t, "a")
}

// The periodic maintenance is for pods the controller owns.
func TestMaintenanceLeavesSharedPoolsAlone(t *testing.T) {
	e := poolEnv(t, nil)
	e.join(t, "t1", "p1")
	e.mustAcquire(t, "a")
	e.clock.Advance(time.Hour) // past the lease's deadline
	e.c.scaleDownOnce(t.Context())
	pl := e.c.getPool(sharedPool("free"))
	pl.mu.Lock()
	defer pl.mu.Unlock()
	p := pl.pods["p1"]
	if p == nil || p.phase != phaseReady || p.inFlight != 0 || len(pl.shares) != 0 {
		t.Errorf("pod = %+v, shares = %v, want ready with its slot freed", p, pl.shares)
	}
	if deleted := e.pm.deletedNames(); len(deleted) != 0 {
		t.Errorf("deleted %v", deleted)
	}
}

func TestReservePrefersPodsOfThePageUntilTarget(t *testing.T) {
	e := setup(t, func(o *Options) { o.Defaults.TargetConcurrencyPerPod = 2 })
	pl := e.c.getPool("x")
	pl.pods = map[string]*pod{
		"page":   {name: "page", phase: phaseReady, inFlight: 1, loaded: map[string]string{"blog": "d"}},
		"tenant": {name: "tenant", phase: phaseReady, inFlight: 1, tenants: map[string]bool{"acme": true}},
		"empty":  {name: "empty", phase: phaseReady},
	}
	var got []string
	for range 4 {
		p, _ := pl.tryReserve("acme", "blog", 0)
		got = append(got, p.name)
	}
	// The page's pod up to 2, the tenant's up to 2, then the least loaded.
	if want := []string{"page", "tenant", "empty", "empty"}; !slices.Equal(got, want) {
		t.Errorf("assigned to %v, want %v", got, want)
	}
}

func TestAuthenticatePod(t *testing.T) {
	good := authenticationv1.TokenReviewStatus{
		Authenticated: true, Audiences: []string{JoinTokenAudience},
		User: authenticationv1.UserInfo{
			Username: "system:serviceaccount:workers:sa-free",
			Extra:    map[string]authenticationv1.ExtraValue{"authentication.kubernetes.io/pod-name": {"p1"}},
		},
	}
	for name, tc := range map[string]struct {
		change func(*authenticationv1.TokenReviewStatus)
		ok     bool
	}{
		"valid":              {func(*authenticationv1.TokenReviewStatus) {}, true},
		"not authenticated":  {func(s *authenticationv1.TokenReviewStatus) { s.Authenticated = false }, false},
		"other audience":     {func(s *authenticationv1.TokenReviewStatus) { s.Audiences = []string{"x"} }, false},
		"other namespace":    {func(s *authenticationv1.TokenReviewStatus) { s.User.Username = "system:serviceaccount:default:sa-free" }, false},
		"not bound to a pod": {func(s *authenticationv1.TokenReviewStatus) { s.User.Extra = nil }, false},
	} {
		st := *good.DeepCopy()
		tc.change(&st)
		client := fake.NewClientset()
		client.PrependReactor("create", "tokenreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
			spec := a.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview).Spec
			if spec.Token != "tok" || len(spec.Audiences) != 1 || spec.Audiences[0] != JoinTokenAudience {
				t.Errorf("reviewed %+v", spec)
			}
			return true, &authenticationv1.TokenReview{Status: st}, nil
		})
		k, err := NewKubePods(KubePodsOptions{Client: client, Namespace: "workers", Image: "i"})
		if err != nil {
			t.Fatal(err)
		}
		id, err := k.AuthenticatePod(t.Context(), "tok")
		if (err == nil) != tc.ok || (tc.ok && id != (PodIdentity{Name: "p1", ServiceAccount: "sa-free"})) {
			t.Errorf("%s: %+v, %v", name, id, err)
		}
	}
}
