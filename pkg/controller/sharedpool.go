// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package controller

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/durupages/durupages/pkg/api"
	"github.com/durupages/durupages/pkg/provider"
	"github.com/durupages/durupages/pkg/workerauth"
)

// SharedPool is a pool that several tenants use, those with its name in
// TenantConfig.Pool. The controller only assigns requests to its pods. Something
// else runs them, a Deployment with an HPA for example, and they join and leave
// by themselves.
type SharedPool struct {
	Name string
	// ServiceAccount is what the pool's pods run as, and how they are told from
	// others when they join.
	ServiceAccount string
	// MaxRequestsPerTenant is how many requests one tenant may have running and
	// waiting in the pool (0 = no limit). Further ones get 429 at once.
	// TenantConfig.MaxRequests overrides it.
	MaxRequestsPerTenant int
}

// PodAuthenticator tells which pod a service account token belongs to.
type PodAuthenticator interface {
	AuthenticatePod(ctx context.Context, token string) (PodIdentity, error)
}

// PodIdentity is a pod in the worker namespace.
type PodIdentity struct {
	Name           string
	ServiceAccount string
}

// JoinTokenAudience is the audience a token for Join must be issued for, so that
// one made for something else is of no use here.
const JoinTokenAudience = "durupages-controller"

// AuthenticatePod implements PodAuthenticator with a TokenReview.
func (k *kubePods) AuthenticatePod(ctx context.Context, token string) (PodIdentity, error) {
	review, err := k.opts.Client.AuthenticationV1().TokenReviews().Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{JoinTokenAudience}},
	}, metav1.CreateOptions{})
	if err != nil {
		return PodIdentity{}, err
	}
	st := review.Status
	if !st.Authenticated || !slices.Contains(st.Audiences, JoinTokenAudience) {
		return PodIdentity{}, errors.New("controller: service account token rejected: " + st.Error)
	}
	sa, ok := strings.CutPrefix(st.User.Username, "system:serviceaccount:"+k.opts.Namespace+":")
	if !ok {
		return PodIdentity{}, errors.New("controller: not a service account of the worker namespace: " + st.User.Username)
	}
	pod := st.User.Extra["authentication.kubernetes.io/pod-name"]
	if len(pod) != 1 || pod[0] == "" {
		return PodIdentity{}, errors.New("controller: the token is not bound to a pod")
	}
	return PodIdentity{Name: pod[0], ServiceAccount: sa}, nil
}

const sharedPoolPrefix = "pool:" // not possible in a tenant ID

// sharedPool is the ID of a shared pool.
func sharedPool(name string) string { return sharedPoolPrefix + name }

// sharedName is the name of a shared pool, empty for a tenant's own.
func (pl *pool) sharedName() string {
	name, _ := strings.CutPrefix(pl.id, sharedPoolPrefix)
	if !pl.shared {
		return ""
	}
	return name
}

// poolFor returns the pool that serves a tenant, and the tenant (nil when the
// provider does not know it).
func (c *Controller) poolFor(ctx context.Context, tenantID string) (*pool, *provider.Tenant, error) {
	t, err := c.opts.Provider.GetTenant(ctx, tenantID)
	if err != nil {
		if len(c.shared) > 0 && !errors.Is(err, provider.ErrNotFound) {
			// It may belong to a shared pool. Do not start pods for it on a guess.
			return nil, nil, status.Error(codes.Unavailable, "controller: provider error")
		}
		return c.getPool(dedicatedPool(tenantID)), nil, nil
	}
	name := t.Config.Pool
	if name == "" {
		return c.getPool(dedicatedPool(tenantID)), t, nil
	}
	if _, ok := c.shared[name]; !ok {
		// Not a pool of its own instead: every tenant of a pool that was removed
		// by mistake would start pods at once.
		slog.Error("controller: tenant is in a pool that is not configured", "tenant", tenantID, "pool", name)
		return nil, nil, status.Errorf(codes.FailedPrecondition, "controller: pool %q is not configured", name)
	}
	return c.getPool(sharedPool(name)), t, nil
}

// poolOfClaims returns the pool a worker token belongs to.
func (c *Controller) poolOfClaims(claims *workerauth.Claims) (*pool, error) {
	if claims.Pool == "" {
		return c.getPool(dedicatedPool(claims.Tenant)), nil
	}
	if _, ok := c.shared[claims.Pool]; !ok {
		return nil, status.Errorf(codes.PermissionDenied, "controller: pool %q is not configured", claims.Pool)
	}
	return c.getPool(sharedPool(claims.Pool)), nil
}

// Join gives a pod of a shared pool its worker JWT.
func (s *workerServer) Join(ctx context.Context, req *api.JoinRequest) (*api.JoinResponse, error) {
	c := s.c
	want, ok := c.shared[req.GetPool()]
	if !ok {
		return nil, status.Errorf(codes.PermissionDenied, "controller: pool %q is not configured", req.GetPool())
	}
	pod, err := c.opts.PodAuth.AuthenticatePod(ctx, req.GetServiceAccountToken())
	if err == nil && pod.ServiceAccount != want.ServiceAccount {
		err = errors.New("service account " + pod.ServiceAccount + " does not belong to the pool")
	}
	if err != nil {
		slog.Warn("controller: pod refused", "pool", want.Name, "err", err)
		return nil, status.Error(codes.PermissionDenied, "controller: pod not accepted into the pool")
	}
	jwt, err := workerauth.IssueClaims(c.opts.SigningKey, workerauth.Claims{Pod: pod.Name, Pool: want.Name}, c.opts.WorkerJWTTTL)
	if err != nil {
		return nil, status.Error(codes.Internal, "controller: cannot issue a token")
	}
	return &api.JoinResponse{WorkerJwt: jwt, LeasePublicKey: c.pub}, nil
}

// checkPageLease decides whether a pod of a shared pool may have a page's
// configuration: only with the lease of a request for that page.
func (c *Controller) checkPageLease(claims *workerauth.Claims, page *provider.Page, token string) error {
	lease, err := workerauth.VerifyLease(c.pub, token)
	if err != nil || lease.Pool != claims.Pool || lease.PageID != page.ID || lease.TenantID != page.TenantID {
		return status.Error(codes.PermissionDenied, "controller: no lease for this page")
	}
	return nil
}

// share counts what one tenant has going in a shared pool.
type share struct {
	waiting int // in AcquireSlot
	leases  int
}

// maxRequests is the limit of a tenant's requests in a shared pool, 0 for none.
func (pl *pool) maxRequests(t *provider.Tenant) int {
	if t != nil && t.Config.MaxRequests > 0 {
		return t.Config.MaxRequests
	}
	return pl.c.shared[pl.sharedName()].MaxRequestsPerTenant
}

// enter counts a request in, unless its tenant already uses its share (0 = no
// limit). A tenant with more traffic than that gets an answer at once, instead of
// filling the pods and the queue that others wait in too.
func (pl *pool) enter(tenantID string, limit int) bool {
	if !pl.shared {
		return true
	}
	pl.mu.Lock()
	defer pl.mu.Unlock()
	sh := pl.shares[tenantID]
	if limit > 0 && sh.waiting+sh.leases >= limit {
		return false
	}
	sh.waiting++
	pl.shares[tenantID] = sh
	return true
}

// countLocked adjusts a tenant's share. The caller must hold pl.mu.
func (pl *pool) countLocked(tenantID string, waiting, leases int) {
	if !pl.shared {
		return
	}
	sh := pl.shares[tenantID]
	sh.waiting += waiting
	sh.leases += leases
	if sh == (share{}) {
		delete(pl.shares, tenantID)
		return
	}
	pl.shares[tenantID] = sh
}

func (pl *pool) count(tenantID string, waiting, leases int) {
	pl.mu.Lock()
	defer pl.mu.Unlock()
	pl.countLocked(tenantID, waiting, leases)
}

// forgetPod stops assigning requests to a pod of a shared pool that left. The
// pod itself is not the controller's to delete.
func (c *Controller) forgetPod(pl *pool, name string) {
	pl.mu.Lock()
	delete(pl.pods, name)
	pl.mu.Unlock()
	c.dropLeasesForPod(name)
	pl.signalSlot()
}

// streamEnded handles the end of a pod's heartbeat stream. session is the pod's
// registration that the stream belongs to.
func (c *Controller) streamEnded(pl *pool, name string, session int) {
	pl.mu.Lock()
	p := pl.pods[name]
	if p == nil || p.registrations != session {
		pl.mu.Unlock()
		return // it has registered again since
	}
	left := p.phase == phaseDraining || p.leaving
	if pl.shared || left {
		if !left {
			p.phase = phaseCreating // not ready; forgotten if it stays silent
		}
		pl.mu.Unlock()
		if left {
			c.forgetPod(pl, name)
			c.refill(pl)
		}
		return
	}
	p.phase = phaseCreating
	p.lostAt = c.now()
	p.adoptDeadline = c.now().Add(c.adoptWindow())
	pl.mu.Unlock()
	go c.watchLost(pl, name, session)
}

// forgetSilentPods drops the pods of a shared pool that no longer send
// heartbeats: they were killed, or cannot reach the controller.
func (c *Controller) forgetSilentPods(pl *pool) {
	var silent []string
	pl.mu.Lock()
	for name, p := range pl.pods {
		if c.now().Sub(p.lastSeen) > 3*c.opts.HeartbeatInterval {
			silent = append(silent, name)
		}
	}
	pl.mu.Unlock()
	for _, name := range silent {
		slog.Warn("controller: pod of a shared pool is gone", "pool", pl.id, "pod", name)
		c.forgetPod(pl, name)
	}
}

// runSharedPools looks for silent pods more often than the maintenance loop does:
// until one is noticed, requests are sent to it and fail.
func (c *Controller) runSharedPools(ctx context.Context) {
	ticker := time.NewTicker(c.opts.HeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, pl := range c.snapshotPools() {
				if pl.shared {
					c.forgetSilentPods(pl)
				}
			}
		}
	}
}
