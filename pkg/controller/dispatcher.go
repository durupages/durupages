// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package controller

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"hash/fnv"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/durupages/durupages/pkg/api"
	"github.com/durupages/durupages/pkg/provider"
	"github.com/durupages/durupages/pkg/queue"
	"github.com/durupages/durupages/pkg/scaler"
	"github.com/durupages/durupages/pkg/workerauth"
)

// podPhase is the lifecycle phase of a worker pod as tracked by the controller.
type podPhase int

const (
	// phaseCreating: Create issued (or reconcile-seeded), not yet Registered. Also
	// a pod whose heartbeat stream ended, until it registers again.
	phaseCreating podPhase = iota
	// phaseReady: Registered and accepting leases.
	phaseReady
	// phaseDraining: no new leases; awaiting in-flight drain then deletion.
	phaseDraining
)

// pod is the controller's view of a single worker pod. All fields are guarded
// by the owning pool's mutex.
type pod struct {
	name     string
	phase    podPhase
	endpoint string
	// inFlight is the number of outstanding leases (the authoritative slot
	// count; heartbeat-reported in-flight is informational only).
	inFlight int
	// idleSince is set when inFlight drops to zero and cleared when it rises.
	idleSince time.Time
	// loaded maps pageID -> deploymentID as last reported by heartbeats; drives
	// the "page already loaded" assignment preference.
	loaded map[string]string
	// tenants are those with a loaded page (pods of shared pools only).
	tenants map[string]bool
	// busy are the tenants whose requests wait for the CPU behind each other, as
	// last reported by heartbeats.
	busy map[string]bool
	// running is inFlight by tenant.
	running map[string]int
	// reported is the number of requests in flight as last reported by
	// heartbeats. It is what tells a restarted controller, which knows nothing of
	// the leases before, that a pod is in use.
	reported int64
	lastBeat time.Time // zero before the first heartbeat
	// leaving marks a pod that was told to stop and still serves. It gets requests
	// only while there is no other pod.
	leaving bool
	// reusable tells that the pod accepts a lease more than once.
	reusable bool
	// unreachable is until when the pod is avoided because a router could not
	// connect to it.
	unreachable time.Time
	// lostAt is when the heartbeat stream of a tenant's own pod ended.
	lostAt time.Time
	// lastSeen is when the pod last registered or sent a heartbeat.
	lastSeen time.Time
	// registrations counts how often the pod registered. It tells whether a
	// heartbeat stream that ends is still the current one.
	registrations int
	// jwtExpiry is when the pod's worker JWT expires. Zero means "unknown"
	// (adopted pod) and triggers renewal on the next heartbeat.
	jwtExpiry time.Time
	createdAt time.Time
	// seeded marks a pod discovered by reconcile that has not registered yet.
	seeded bool
	// adoptDeadline is when a still-creating pod is deleted if it never
	// registers. Set on both reconcile-seeded pods (a short window) and
	// freshly-created ones (PodRegistrationTimeout); zero means "no deadline".
	adoptDeadline time.Time
	// drainDeadline bounds the graceful drain of a draining pod.
	drainDeadline time.Time
}

// pool is a set of worker pods that serve the same requests, with the dispatcher
// that assigns requests to them. pods and pendingPlacement are guarded by mu.
//
// A tenant has a pool of its own unless TenantConfig.Pool names a shared one.
// Assigning requests is the same for both. The controller also creates and
// removes the pods of a tenant's own pool; see SharedPool for the others.
type pool struct {
	id string // also the key of its queue
	// tenantID is the tenant the pods belong to, empty for a shared pool.
	tenantID string
	c        *Controller
	shared   bool
	shares   map[string]share // by tenant, shared pools only; guarded by mu

	mu   sync.Mutex
	pods map[string]*pod
	// pendingPlacement is true while the dispatcher holds a dequeued item that
	// is waiting for a free slot. It blocks the AcquireSlot immediate-assignment
	// fast path so queued waiters keep strict FIFO priority.
	pendingPlacement bool

	// slotFreed is a coalescing signal raised whenever pod capacity may have
	// increased (release, register, drain/delete).
	slotFreed chan struct{}
}

// waiter couples a queued request to the goroutine serving its AcquireSlot
// stream. The settle handshake guarantees a reserved slot is never leaked: at
// most one of {dispatcher delivers a lease, waiter times out} wins.
type waiter struct {
	ctx      context.Context
	tenantID string
	pageID   string
	maxPods  int  // see tryReserve
	limited  bool // see buildLease

	mu      sync.Mutex
	settled bool
	result  chan *api.Lease // buffered (1); nil when the request is turned away
	err     error           // why, unless there is no room; set before result
}

// ---- signalling helpers -------------------------------------------------

// signalSlot raises the pool's slotFreed signal without blocking.
func (pl *pool) signalSlot() {
	select {
	case pl.slotFreed <- struct{}{}:
	default:
	}
}

// ---- slot reservation ---------------------------------------------------

// tryReserve picks the best ready pod with a free slot for a tenant's page and
// reserves a slot on it (increments inFlight). It returns nil when every pod is at
// the hard cap. The caller must hold pl.mu.
//
// maxPods (0 = no limit) is how many pods the tenant's requests may run on at a
// time. full tells that there is room, but only on pods beyond that number:
// waiting in line for the tenant's own would hold up all others.
//
// Preference: pods that already have the page loaded win, then those that run
// something else of the tenant. They lose it at the target concurrency, and when
// the tenant's requests wait for the CPU there: otherwise a busy page would stay
// where it is and never use the pods that were added because of it.
func (pl *pool) tryReserve(tenantID, pageID string, maxPods int) (best *pod, full bool) {
	limit := pl.c.opts.Defaults.MaxConcurrencyPerPod
	// A pod that routers cannot connect to is better than none, but not if its
	// replacement is on the way.
	replaced := false
	for _, p := range pl.pods {
		replaced = replaced || !pl.shared && p.phase == phaseCreating && p.lostAt.IsZero()
	}
	onlyOwn := false
	if maxPods > 0 {
		n := 0
		for _, p := range pl.pods {
			if p.phase == phaseReady && !p.leaving && p.running[tenantID] > 0 {
				n++
			}
		}
		onlyOwn = n >= maxPods
	}
	bestRank := 0
	for _, p := range pl.pods {
		if p.phase != phaseReady || p.inFlight >= limit {
			continue
		}
		if replaced && pl.c.now().Before(p.unreachable) {
			continue
		}
		if onlyOwn && (p.leaving || p.running[tenantID] == 0) {
			full = true
			continue
		}
		rank := pl.rank(p, tenantID, pageID)
		if best == nil || rank > bestRank || (rank == bestRank && p.before(best, tenantID, rank)) {
			best, bestRank = p, rank
		}
	}
	if best == nil {
		return nil, full
	}
	best.inFlight++
	if best.running == nil {
		best.running = make(map[string]int)
	}
	best.running[tenantID]++
	best.idleSince = time.Time{}
	return best, false
}

// rank tells how well a pod suits a request, more being better.
func (pl *pool) rank(p *pod, tenantID, pageID string) int {
	_, loaded := p.loaded[pageID]
	switch {
	case pl.c.now().Before(p.unreachable):
		return -3
	case p.leaving:
		return -2
	case p.busy[tenantID]:
		return -1
	case p.inFlight >= pl.c.opts.Defaults.TargetConcurrencyPerPod:
		return 0
	case loaded:
		return 2
	case p.tenants[tenantID] || p.running[tenantID] > 0:
		return 1
	}
	return 0
}

// before decides between two pods of the same rank. Where the tenant runs already,
// the one with fewer of its requests comes first, elsewhere the one with fewer
// requests. If they are equal it is always the same pod for a tenant, so that one
// with little traffic settles on a single pod and lets go of the others.
func (p *pod) before(other *pod, tenantID string, rank int) bool {
	if a, b := p.running[tenantID], other.running[tenantID]; rank != 0 && a != b {
		return a < b
	}
	if p.inFlight != other.inFlight {
		return p.inFlight < other.inFlight
	}
	return p.affinity(tenantID) > other.affinity(tenantID)
}

func (p *pod) affinity(tenantID string) uint64 {
	h := fnv.New64a()
	_, _ = io.WriteString(h, tenantID+"/"+p.name)
	return h.Sum64()
}

// releaseSlot decrements a pod's in-flight count (never below zero) and updates
// its idle timestamp. The caller must hold pl.mu.
func (pl *pool) releaseSlot(p *pod, tenantID string) {
	if p.running[tenantID]--; p.running[tenantID] <= 0 {
		delete(p.running, tenantID)
	}
	if p.inFlight > 0 {
		p.inFlight--
	}
	if p.inFlight == 0 {
		p.idleSince = pl.c.now()
	}
}

// ---- dispatcher loop ----------------------------------------------------

// dispatch is the single per-pool goroutine that pairs Queue.Dequeue with
// freed slots. It runs until the controller context is cancelled.
func (pl *pool) dispatch() {
	c := pl.c
	for {
		item, err := c.opts.Queue.Dequeue(c.ctx, pl.id)
		if err != nil {
			return // controller shutting down
		}
		w := c.takeWaiter(item.ID)
		if w == nil {
			continue // requester already gone
		}

		pl.mu.Lock()
		pl.pendingPlacement = true
		pl.mu.Unlock()

		p, full := pl.reserveBlocking(w)

		pl.mu.Lock()
		pl.pendingPlacement = false
		pl.mu.Unlock()

		if full {
			deliver(w, nil)
			continue
		}
		if p == nil {
			continue // waiter timed out; it emits TIMEOUT on its own
		}
		lease, err := c.buildLease(pl, p, w.tenantID, item.PageID, w.limited)
		if err != nil {
			pl.mu.Lock()
			pl.releaseSlot(p, w.tenantID)
			pl.mu.Unlock()
			pl.signalSlot()
			w.err = err
			deliver(w, nil)
			continue
		}
		if !deliver(w, lease) {
			// Waiter vanished between reservation and delivery: roll back.
			c.forceReleaseLease(lease.LeaseId)
		}
	}
}

// reserveBlocking waits until a slot is free for the waiter's page or the
// waiter's context is done. It returns the reserved pod, or nil on timeout /
// shutdown and when the request has to be turned away (full, see tryReserve).
func (pl *pool) reserveBlocking(w *waiter) (p *pod, full bool) {
	for {
		pl.mu.Lock()
		p, full = pl.tryReserve(w.tenantID, w.pageID, w.maxPods)
		pl.mu.Unlock()
		if p != nil || full {
			return p, full
		}
		select {
		case <-pl.slotFreed:
		case <-w.ctx.Done():
			return nil, false
		case <-pl.c.ctx.Done():
			return nil, false
		}
	}
}

// deliver hands lease (nil to turn it away) to the waiter under its settle lock. It returns false if
// the waiter already settled (timed out), in which case the caller must release
// the reserved slot.
func deliver(w *waiter, lease *api.Lease) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.settled {
		return false
	}
	w.settled = true
	w.result <- lease // buffered, never blocks
	return true
}

// ---- waiter registry ----------------------------------------------------

func (c *Controller) registerWaiter(id string, w *waiter) {
	c.waiterMu.Lock()
	c.waiters[id] = w
	c.waiterMu.Unlock()
}

func (c *Controller) unregisterWaiter(id string) {
	c.waiterMu.Lock()
	delete(c.waiters, id)
	c.waiterMu.Unlock()
}

// takeWaiter removes and returns the waiter for id (or nil).
func (c *Controller) takeWaiter(id string) *waiter {
	c.waiterMu.Lock()
	defer c.waiterMu.Unlock()
	w := c.waiters[id]
	delete(c.waiters, id)
	return w
}

// ---- lease building & release -------------------------------------------

// buildLease reserves nothing (the slot is already reserved); it re-reads the
// page's active deployment at grant time, signs a lease and records it for
// release/watchdog. On error the caller releases the slot.
//
// The lease names the page's tenant, not the pool: it is what the worker checks
// and what usage is billed to.
//
// Normally the router may keep the slot for a while and use it for further
// requests, so that only an increase of a page's concurrency has to come here. It
// may not when the slot could be missing elsewhere: when the pod is half full, or
// the tenant has a limit (limited).
func (c *Controller) buildLease(pl *pool, p *pod, tenantID, pageID string, limited bool) (*api.Lease, error) {
	deploymentID := ""
	requestTimeout := c.opts.Defaults.RequestTimeout
	pg, err := c.opts.Provider.GetPage(c.ctx, pageID)
	if err != nil {
		// Not a lease without a deployment: routers would keep it for the time
		// that the controller is gone.
		return nil, providerError(err, "page not found")
	}
	deploymentID = pg.ActiveDeploymentID
	if pg.Config.RequestTimeout > 0 {
		requestTimeout = pg.Config.RequestTimeout
	}

	pl.mu.Lock()
	reusable, podName, endpoint := p.reusable, p.name, p.endpoint
	var reuse time.Duration
	if reusable && !limited && !p.leaving && 2*p.inFlight <= c.opts.Defaults.MaxConcurrencyPerPod {
		reuse = max(c.opts.LeaseReuse, 0)
	}
	pl.mu.Unlock()
	validity := requestTimeout + c.opts.LeaseGrace
	claimPod := ""
	if reusable {
		validity = max(validity+reuse, leaseStandby)
		claimPod = podName
	}

	leaseID := randID()
	requestID := randID()
	deadline := c.now().Add(reuse + requestTimeout)

	sig, err := workerauth.IssueLease(c.opts.SigningKey, workerauth.LeaseClaims{
		LeaseID:      leaseID,
		TenantID:     tenantID,
		PageID:       pageID,
		DeploymentID: deploymentID,
		RequestID:    requestID,
		Pool:         pl.sharedName(),
		Pod:          claimPod,
		Reusable:     reusable,
	}, validity)
	if err != nil {
		return nil, status.Error(codes.Internal, "controller: lease signing failed")
	}

	c.leaseMu.Lock()
	c.leases[leaseID] = &leaseRec{
		id:       leaseID,
		poolID:   pl.id,
		tenantID: tenantID,
		podName:  podName,
		deadline: deadline,
	}
	c.leaseMu.Unlock()
	pl.count(tenantID, 0, 1)

	lease := &api.Lease{
		LeaseId:        leaseID,
		Endpoint:       endpoint,
		PageId:         pageID,
		DeploymentId:   deploymentID,
		DeadlineUnixMs: deadline.UnixMilli(),
		RequestId:      requestID,
		Signature:      sig,
	}
	if reuse > 0 {
		lease.ReuseMs, lease.IdleMs = reuse.Milliseconds(), api.LeaseIdle.Milliseconds()
	}
	if reusable {
		lease.StandbyMs = leaseStandby.Milliseconds()
	}
	return lease, nil
}

// leaseStandby is for how long routers go on without the controller. A worker pod
// gives up a little later (pkg/shim).
const leaseStandby = 10 * time.Minute

// releaseLease marks a lease released and decrements the owning pod's in-flight
// count. It is idempotent and treats an unknown lease as a no-op. Returns true
// if this call performed the release.
func (c *Controller) releaseLease(leaseID string) bool {
	c.leaseMu.Lock()
	lr := c.leases[leaseID]
	if lr == nil || lr.released {
		c.leaseMu.Unlock()
		return false
	}
	lr.released = true
	delete(c.leases, leaseID)
	poolID, tenantID, podName := lr.poolID, lr.tenantID, lr.podName
	c.leaseMu.Unlock()

	pl := c.getPool(poolID)
	pl.mu.Lock()
	if p := pl.pods[podName]; p != nil {
		pl.releaseSlot(p, tenantID)
	}
	pl.countLocked(tenantID, 0, -1)
	pl.mu.Unlock()
	pl.signalSlot()
	return true
}

// forceReleaseLease is releaseLease used on the rollback path.
func (c *Controller) forceReleaseLease(leaseID string) { c.releaseLease(leaseID) }

// dropLeasesForPod forgets any leases pointing at a now-deleted pod so later
// ReleaseSlot calls stay no-ops.
func (c *Controller) dropLeasesForPod(podName string) {
	var dropped []*leaseRec
	c.leaseMu.Lock()
	for id, lr := range c.leases {
		if lr.podName == podName {
			delete(c.leases, id)
			dropped = append(dropped, lr)
		}
	}
	c.leaseMu.Unlock()
	for _, lr := range dropped {
		c.getPool(lr.poolID).count(lr.tenantID, 0, -1)
	}
}

// ---- scale-up (per request) ---------------------------------------------

// maybeScaleUp runs the scaler's DesiredPods judgment for the pool and, when
// desired exceeds ready+creating pods, creates the shortfall (clamped to the
// tenant pod ceiling). Creation is asynchronous but the creating entry is added
// synchronously so concurrent requests don't over-provision.
func (c *Controller) maybeScaleUp(pl *pool, tenantObj *provider.Tenant) {
	maxPods := resolveMaxPods(tenantObj, c.opts.Defaults.MaxConcurrency)

	pl.mu.Lock()
	st := c.scaleStateLocked(pl, tenantObj)
	desired := c.opts.Scaler.DesiredPods(c.ctx, st)
	if desired > maxPods {
		desired = maxPods // controller enforces the ceiling
	}
	effective := pl.readyCreatingCountLocked()
	specs := make([]PodSpec, 0)
	// Pods that are leaving or lost do not count, so that they are replaced before
	// they are gone. The second condition is for a router that cannot connect to
	// any pod: it must not make the controller create more and more of them.
	for effective < desired && len(pl.pods) < 2*maxPods {
		name := podName(pl.tenantID)
		spec, err := c.buildPodSpec(tenantObj, pl.tenantID, name)
		if err != nil {
			// Requests keep queueing and eventually time out, which on its own
			// looks like a capacity problem; say what actually went wrong.
			slog.Error("controller: cannot build worker pod spec, skipping scale-up",
				"tenant", pl.tenantID, "err", err)
			break
		}
		pl.pods[name] = &pod{
			name:      name,
			phase:     phaseCreating,
			loaded:    map[string]string{},
			jwtExpiry: c.now().Add(c.opts.WorkerJWTTTL),
			createdAt: c.now(),
			// A pod that never registers (unschedulable, or stuck pulling) is
			// deleted once this passes, freeing its slot for a replacement.
			// Reconcile-seeded pods get a much shorter window (they are already
			// running and only need to re-register); a fresh pod needs room to
			// pull its image and start.
			adoptDeadline: c.now().Add(c.opts.PodRegistrationTimeout),
		}
		specs = append(specs, spec)
		effective++
	}
	pl.mu.Unlock()

	for _, spec := range specs {
		spec := spec
		go func() {
			if err := c.opts.Pods.Create(c.ctx, spec); err != nil {
				pl.mu.Lock()
				delete(pl.pods, spec.Name)
				pl.mu.Unlock()
			}
		}()
	}
}

// refill creates the pods that waiting requests need after some were lost. They
// had their scale judgment when they arrived.
func (c *Controller) refill(pl *pool) {
	if pl.shared || c.ctx.Err() != nil {
		return
	}
	pl.mu.Lock()
	waiting := pl.pendingPlacement
	pl.mu.Unlock()
	if n, _ := c.opts.Queue.Depth(c.ctx, pl.id); n > 0 {
		waiting = true
	}
	if waiting {
		c.maybeScaleUp(pl, c.tenantConfig(c.ctx, pl.tenantID))
	}
}

// scaleStateLocked builds a TenantScaleState snapshot. The caller must hold
// pl.mu.
func (c *Controller) scaleStateLocked(pl *pool, tenantObj *provider.Tenant) scaler.TenantScaleState {
	var inFlight int
	var ready []scaler.PodState
	var creating []scaler.PodRef
	for _, p := range pl.pods {
		switch p.phase {
		case phaseReady:
			n := max(p.inFlight, int(p.reported))
			inFlight += n
			if p.leaving {
				continue
			}
			ready = append(ready, scaler.PodState{
				Ref:         scaler.PodRef{Name: p.name},
				InFlight:    n,
				IdleSince:   p.idleSince,
				LoadedPages: pageKeys(p.loaded),
				Busy:        p.busy[pl.tenantID],
			})
		case phaseCreating:
			creating = append(creating, scaler.PodRef{Name: p.name})
		}
	}
	depth, _ := c.opts.Queue.Depth(c.ctx, pl.id)
	return scaler.TenantScaleState{
		Tenant:       tenantObj,
		InFlight:     inFlight,
		QueueDepth:   depth,
		ReadyPods:    ready,
		CreatingPods: creating,
		Defaults: scaler.ScaleDefaults{
			TargetConcurrencyPerPod: c.opts.Defaults.TargetConcurrencyPerPod,
			MaxConcurrencyPerPod:    c.opts.Defaults.MaxConcurrencyPerPod,
			DefaultMaxConcurrency:   c.opts.Defaults.MaxConcurrency,
			DefaultIdleTTL:          c.opts.Defaults.IdleTTL,
		},
		Now: c.now(),
	}
}

// readyCreatingCountLocked counts pods that count toward the pod ceiling
// (ready + creating), without those that are leaving or probably gone. The caller
// must hold pl.mu.
func (pl *pool) readyCreatingCountLocked() int {
	n := 0
	now := pl.c.now()
	for _, p := range pl.pods {
		switch {
		case p.phase == phaseDraining, p.leaving, now.Before(p.unreachable):
		case !p.lostAt.IsZero() && now.Sub(p.lostAt) >= lostGrace:
		default:
			n++
		}
	}
	return n
}

// buildPodSpec assembles the PodSpec (env, labels, resources) for a new pod.
func (c *Controller) buildPodSpec(tenantObj *provider.Tenant, tenantID, name string) (PodSpec, error) {
	jwt, err := workerauth.Issue(c.opts.SigningKey, name, tenantID, c.opts.WorkerJWTTTL)
	if err != nil {
		return PodSpec{}, err
	}
	env := map[string]string{
		"DURUPAGES_TENANT_ID":       tenantID,
		"DURUPAGES_POD_NAME":        name,
		"DURUPAGES_CONTROLLER_ADDR": c.opts.ControllerAddr,
		"DURUPAGES_HUB_ADDR":        c.opts.HubAddr,
		"DURUPAGES_WORKER_JWT":      jwt,
		"DURUPAGES_LEASE_PUBKEY":    base64.RawStdEncoding.EncodeToString(c.pub),
		"DURUPAGES_DRAIN_TIMEOUT":   c.opts.DrainGrace.String(),
	}
	if c.opts.HubLogAddr != "" {
		env["DURUPAGES_HUB_LOG_ADDR"] = c.opts.HubLogAddr
	}
	if c.opts.BundleMinIdle != "" {
		env["DURUPAGES_BUNDLE_MIN_IDLE"] = c.opts.BundleMinIdle
	}
	if c.opts.BundleCacheMaxBytes != "" {
		env["DURUPAGES_BUNDLE_CACHE_MAX_BYTES"] = c.opts.BundleCacheMaxBytes
	}
	if c.opts.BundleSweepInterval != "" {
		env["DURUPAGES_BUNDLE_SWEEP_INTERVAL"] = c.opts.BundleSweepInterval
	}
	if c.opts.IsolateHeapLimitMB > 0 {
		env["DURUPAGES_ISOLATE_HEAP_LIMIT_MB"] = strconv.Itoa(c.opts.IsolateHeapLimitMB)
	}
	if c.opts.RequestCPULimit != "" {
		env["DURUPAGES_REQUEST_CPU_LIMIT"] = c.opts.RequestCPULimit
	}
	if c.opts.WorkerdThreads != "" {
		env["DURUPAGES_WORKERD_THREADS"] = c.opts.WorkerdThreads
	}
	// TLS trust for the endpoints above. This can fail (unreadable CA file), and
	// the failure has to stop pod creation: with TLS on, a pod that starts
	// without the CA cannot reach the controller or the hub, so it would burn a
	// slot and a scheduling round only to fail its first dial.
	if err := c.workerTLSEnv(env); err != nil {
		return PodSpec{}, err
	}

	spec := PodSpec{Name: name, TenantID: tenantID, Env: env, TerminationGrace: c.opts.DrainGrace + 15*time.Second}
	if tenantObj != nil {
		spec.Labels = tenantObj.Config.PodLabels
		spec.Annotations = tenantObj.Config.PodAnnotations
		spec.CPULimit = tenantObj.Config.WorkerCPULimit
		spec.MemLimit = tenantObj.Config.WorkerMemLimit
	}
	return spec, nil
}

// ---- RouterService server -----------------------------------------------

type routerServer struct {
	api.UnimplementedRouterServiceServer
	c *Controller
}

var _ api.RouterServiceServer = (*routerServer)(nil)

// ResolvePage maps a host to its page/tenant/deployment for the router cache.
func (s *routerServer) ResolvePage(ctx context.Context, req *api.ResolvePageRequest) (*api.ResolvePageResponse, error) {
	pg, err := s.c.opts.Provider.ResolvePage(ctx, req.GetHost())
	if err != nil {
		return nil, providerError(err, "host not found")
	}
	return &api.ResolvePageResponse{
		Page: &api.PageInfo{
			PageId:             pg.ID,
			TenantId:           pg.TenantID,
			ActiveDeploymentId: pg.ActiveDeploymentID,
			HasWorker:          pg.ActiveDeploymentID != "",
		},
		TtlSeconds: int64(defaultResolveTTL / time.Second),
	}, nil
}

const defaultResolveTTL = 10 * time.Second

// providerError tells what is not there from what could not be looked up. Routers
// go on with what they know in the second case.
func providerError(err error, notFound string) error {
	if errors.Is(err, provider.ErrNotFound) {
		return status.Error(codes.NotFound, "controller: "+notFound)
	}
	slog.Error("controller: provider error", "err", err)
	return status.Error(codes.Unavailable, "controller: provider error")
}

// AcquireSlot enqueues a request for a worker slot and streams QUEUED ->
// GRANTED (or TIMEOUT).
func (s *routerServer) AcquireSlot(req *api.AcquireSlotRequest, stream api.RouterService_AcquireSlotServer) error {
	c := s.c
	pageID := req.GetPageId()
	page, err := c.opts.Provider.GetPage(stream.Context(), pageID)
	if err != nil {
		return providerError(err, "page not found")
	}
	tenantID := page.TenantID
	pl, tenantObj, err := c.poolFor(stream.Context(), tenantID)
	if err != nil {
		return err
	}

	// Queue timeout: page value clamped to the controller maximum.
	qt := c.opts.Defaults.QueueTimeout
	if page.Config.QueueTimeout > 0 {
		qt = page.Config.QueueTimeout
	}
	if qt > c.opts.Defaults.MaxQueueTimeout {
		qt = c.opts.Defaults.MaxQueueTimeout
	}
	ctx, cancel := context.WithTimeout(stream.Context(), qt)
	defer cancel()

	limit := pl.maxRequests(tenantObj)
	if !pl.enter(tenantID, limit) {
		return stream.Send(timeoutEvent())
	}
	defer pl.count(tenantID, -1, 0)

	maxPods := 0
	if pl.shared {
		maxPods = resolveMaxPods(tenantObj, c.opts.Defaults.MaxConcurrency)
	} else {
		// Scale judgment runs on every request (ARCHITECTURE 6.4).
		c.maybeScaleUp(pl, tenantObj)
	}

	// Immediate assignment fast path: only when nobody is waiting, to preserve
	// FIFO. Depth>0 or a pending placement means queued requests come first.
	pl.mu.Lock()
	depth, _ := c.opts.Queue.Depth(ctx, pl.id)
	if depth == 0 && !pl.pendingPlacement {
		p, full := pl.tryReserve(tenantID, pageID, maxPods)
		if full {
			pl.mu.Unlock()
			return stream.Send(timeoutEvent())
		}
		if p != nil {
			pl.mu.Unlock()
			lease, err := c.buildLease(pl, p, tenantID, pageID, limit > 0)
			if err != nil {
				pl.mu.Lock()
				pl.releaseSlot(p, tenantID)
				pl.mu.Unlock()
				pl.signalSlot()
				return err
			}
			return stream.Send(grantedEvent(lease))
		}
	}
	pl.mu.Unlock()

	// Enqueue and wait for the dispatcher to pair us with a slot.
	w := &waiter{ctx: ctx, tenantID: tenantID, pageID: pageID, maxPods: maxPods, limited: limit > 0, result: make(chan *api.Lease, 1)}
	item := queue.Item{
		ID:         randID(),
		PageID:     pageID,
		EnqueuedAt: c.now(),
		Deadline:   c.now().Add(qt),
	}
	c.registerWaiter(item.ID, w)
	defer c.unregisterWaiter(item.ID)

	ticket, err := c.opts.Queue.Enqueue(ctx, pl.id, item)
	if err != nil {
		if ctx.Err() != nil {
			return stream.Send(timeoutEvent())
		}
		return status.Error(codes.Internal, "controller: enqueue failed")
	}
	// Always say so, even if the dispatcher has the item already (-1): a router
	// takes silence for an outage.
	pos, _ := ticket.Position(ctx)
	if err := stream.Send(queuedEvent(max(pos, 0))); err != nil {
		return err
	}
	outcome := func(lease *api.Lease) error {
		if lease == nil && w.err != nil {
			return w.err
		}
		return stream.Send(resultEvent(lease))
	}

	select {
	case lease := <-w.result:
		return outcome(lease)
	case <-ctx.Done():
		w.mu.Lock()
		if w.settled {
			// The dispatcher delivered concurrently; honour the grant.
			w.mu.Unlock()
			return outcome(<-w.result)
		}
		w.settled = true
		w.mu.Unlock()
		return stream.Send(timeoutEvent())
	}
}

// ReleaseSlot releases a lease's slot. Unknown or already-released leases are a
// no-op (idempotent).
func (s *routerServer) ReleaseSlot(ctx context.Context, req *api.ReleaseSlotRequest) (*api.ReleaseSlotResponse, error) {
	if req.GetUnreachable() {
		s.c.markUnreachable(req.GetLeaseId())
	}
	s.c.releaseLease(req.GetLeaseId())
	return &api.ReleaseSlotResponse{}, nil
}

// ---- WorkerService server -----------------------------------------------

type workerServer struct {
	api.UnimplementedWorkerServiceServer
	c *Controller
}

var _ api.WorkerServiceServer = (*workerServer)(nil)

// Register authenticates the shim (worker JWT in the "authorization" metadata,
// verified with the controller public key; tenant/pod must match the claims),
// then moves the pod from creating to ready. Unknown pods bearing a valid JWT
// are adopted (the valid signature proves the controller created them).
func (s *workerServer) Register(ctx context.Context, req *api.RegisterRequest) (*api.RegisterResponse, error) {
	c := s.c
	claims, err := c.authClaims(ctx)
	if err != nil {
		return nil, err
	}
	if claims.Tenant != req.GetTenantId() || claims.Pod != req.GetPodName() {
		return nil, status.Error(codes.Unauthenticated, "controller: token does not match tenant/pod")
	}

	pl, err := c.poolOfClaims(claims)
	if err != nil {
		return nil, err
	}
	pl.mu.Lock()
	p := pl.pods[req.GetPodName()]
	if p == nil {
		// Adoption path (reconcile or restart): trust the valid JWT.
		p = &pod{name: req.GetPodName(), loaded: map[string]string{}, createdAt: c.now()}
		pl.pods[req.GetPodName()] = p
	}
	p.endpoint = req.GetEndpoint()
	if p.phase != phaseDraining {
		p.phase = phaseReady
	}
	p.reusable = req.GetReusableLeases()
	p.lostAt = time.Time{}
	p.lastSeen = c.now()
	p.registrations++
	p.seeded = false
	// Adopted / reconcile-seeded pods keep a zero jwtExpiry, which makes the
	// first heartbeat reissue a fresh, controller-signed JWT. Pods this run
	// created already carry their real expiry and keep it.
	if p.inFlight == 0 {
		p.idleSince = c.now()
	}
	pl.mu.Unlock()
	pl.signalSlot()

	return &api.RegisterResponse{
		HeartbeatIntervalSeconds: int64(c.opts.HeartbeatInterval / time.Second),
	}, nil
}

// GetPageConfig returns a page's Env, Secret and Bindings for lazy loading. The
// page must belong to the tenant of the caller's worker JWT, or be the one its
// lease names — Secret values never cross a tenant boundary.
func (s *workerServer) GetPageConfig(ctx context.Context, req *api.GetPageConfigRequest) (*api.GetPageConfigResponse, error) {
	c := s.c
	claims, err := c.authClaims(ctx)
	if err != nil {
		return nil, err
	}
	page, err := c.opts.Provider.GetPage(ctx, req.GetPageId())
	if err != nil {
		if errors.Is(err, provider.ErrNotFound) {
			return nil, status.Error(codes.NotFound, "controller: unknown page")
		}
		return nil, status.Error(codes.Internal, "controller: provider error")
	}
	if claims.Pool != "" {
		if err := c.checkPageLease(claims, page, req.GetLease()); err != nil {
			return nil, err
		}
	} else if page.TenantID != claims.Tenant {
		return nil, status.Error(codes.PermissionDenied, "controller: page belongs to another tenant")
	}
	resp := &api.GetPageConfigResponse{
		Env:    page.Config.Env,
		Secret: page.Config.Secret,
	}
	for _, b := range page.Config.Bindings {
		resp.Bindings = append(resp.Bindings, &api.Binding{
			Name: b.Name, Type: b.Type, Address: b.Address,
			Database: b.Database, User: b.User, PasswordSecret: b.PasswordSecret,
		})
	}
	return resp, nil
}

// Heartbeat streams shim liveness. It updates loaded pages, answers with a
// drain instruction while the pod is draining, and renews the worker JWT before
// it expires. When a draining pod reports no in-flight work it is deleted.
//
// A pod of a shared pool announces by itself that it is draining. The answer
// tells it that no new requests are coming, and when it closes the stream it is
// forgotten. If the stream ends without that, the pod gets no requests until it
// registers again: it probably died.
//
// A pod that says "leaving" as well goes on serving until its requests stop. It
// still gets some while there is no other pod.
func (s *workerServer) Heartbeat(stream api.WorkerService_HeartbeatServer) error {
	c := s.c
	claims, err := c.authClaims(stream.Context())
	if err != nil {
		return err
	}
	pl, err := c.poolOfClaims(claims)
	if err != nil {
		return err
	}
	podName := claims.Pod
	session := 0
	pl.mu.Lock()
	if p := pl.pods[podName]; p != nil {
		session = p.registrations
	}
	pl.mu.Unlock()

	for {
		req, err := stream.Recv()
		if err != nil {
			c.streamEnded(pl, podName, session)
			return nil // client closed or errored; end the stream
		}

		var resp api.HeartbeatResponse
		var deleteIdle bool

		pl.mu.Lock()
		p := pl.pods[podName]
		if p == nil && (pl.shared || req.GetState() != "draining") || p != nil && p.seeded {
			// It would get no requests. One of a tenant that is draining was
			// deleted, and only wants to hear that it may go.
			pl.mu.Unlock()
			return status.Error(codes.FailedPrecondition, "controller: pod is not registered")
		}
		if p != nil {
			p.lastSeen = c.now()
			p.reported, p.lastBeat = req.GetInFlight(), c.now()
			if p.reported > 0 && p.inFlight == 0 {
				p.idleSince = c.now()
			}
			switch {
			case req.GetLeaving():
				p.leaving = true
			case req.GetState() == "draining" && p.phase != phaseDraining:
				// It refuses requests: told so by a controller before this one, or
				// a shim of an older version that leaves.
				p.phase = phaseDraining
				p.drainDeadline = c.now().Add(c.opts.DrainGrace)
			}
			loaded := make(map[string]string, len(req.GetLoadedPages()))
			for _, lp := range req.GetLoadedPages() {
				loaded[lp.GetPageId()] = lp.GetDeploymentId()
			}
			p.loaded = loaded
			p.busy = make(map[string]bool, len(req.GetBusyTenants()))
			for _, id := range req.GetBusyTenants() {
				p.busy[id] = true
			}
			if pl.shared {
				p.tenants = make(map[string]bool)
				for _, lp := range req.GetLoadedPages() {
					p.tenants[lp.GetTenantId()] = true
				}
			}

			if p.phase == phaseDraining {
				resp.Drain = true
				deleteIdle = p.inFlight == 0 && p.reported == 0 && !pl.shared
			}
			if c.jwtNeedsRenewal(p) {
				if nj, ierr := workerauth.IssueClaims(c.opts.SigningKey, *claims, c.opts.WorkerJWTTTL); ierr == nil {
					resp.RenewedJwt = nj
					p.jwtExpiry = c.now().Add(c.opts.WorkerJWTTTL)
				}
			}
		}
		pl.mu.Unlock()

		if err := stream.Send(&resp); err != nil {
			c.streamEnded(pl, podName, session)
			return err
		}
		if deleteIdle {
			go c.deletePod(pl, podName)
		}
	}
}

// jwtNeedsRenewal reports whether the pod's worker JWT should be reissued: its
// expiry is unknown (adopted) or falls within the renewal window (15m).
func (c *Controller) jwtNeedsRenewal(p *pod) bool {
	if p.jwtExpiry.IsZero() {
		return true
	}
	return c.now().Add(15 * time.Minute).After(p.jwtExpiry)
}

// authClaims verifies the worker JWT carried in the incoming "authorization"
// metadata against the controller public key.
func (c *Controller) authClaims(ctx context.Context) (*workerauth.Claims, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "controller: missing metadata")
	}
	vals := md.Get("authorization")
	if len(vals) == 0 {
		return nil, status.Error(codes.Unauthenticated, "controller: missing authorization")
	}
	token := strings.TrimSpace(strings.TrimPrefix(vals[0], "Bearer "))
	claims, err := workerauth.Verify(c.pub, token)
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, "controller: invalid worker token")
	}
	return claims, nil
}

// ---- pod deletion -------------------------------------------------------

// deletePod removes a pod from the pool, deletes it via the PodManager and
// forgets its leases. Safe to call more than once for the same pod.
func (c *Controller) deletePod(pl *pool, name string) {
	pl.mu.Lock()
	p := pl.pods[name]
	if p == nil {
		pl.mu.Unlock()
		return
	}
	delete(pl.pods, name)
	pl.mu.Unlock()

	_ = c.opts.Pods.Delete(c.ctx, name)
	c.dropLeasesForPod(name)
	pl.signalSlot()
	c.refill(pl)
}

// ---- event constructors -------------------------------------------------

func grantedEvent(l *api.Lease) *api.AcquireSlotEvent {
	return &api.AcquireSlotEvent{Event: &api.AcquireSlotEvent_Granted{Granted: l}}
}

// resultEvent is what a waiter was given.
func resultEvent(l *api.Lease) *api.AcquireSlotEvent {
	if l == nil {
		return timeoutEvent()
	}
	return grantedEvent(l)
}

func queuedEvent(pos int) *api.AcquireSlotEvent {
	return &api.AcquireSlotEvent{Event: &api.AcquireSlotEvent_Queued_{Queued: &api.AcquireSlotEvent_Queued{Position: int64(pos)}}}
}

func timeoutEvent() *api.AcquireSlotEvent {
	return &api.AcquireSlotEvent{Event: &api.AcquireSlotEvent_Timeout_{Timeout: &api.AcquireSlotEvent_Timeout{}}}
}

// ---- misc helpers -------------------------------------------------------

// resolveMaxPods returns the tenant pod ceiling: the tenant override when
// positive, else the controller default.
func resolveMaxPods(tenantObj *provider.Tenant, def int) int {
	if tenantObj != nil && tenantObj.Config.MaxConcurrency > 0 {
		return tenantObj.Config.MaxConcurrency
	}
	if def < 1 {
		return 1
	}
	return def
}

// pageKeys returns the page IDs of a loaded map.
func pageKeys(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// podName builds a unique worker pod name: dpw-<tenant>-<rand6>.
func podName(tenantID string) string {
	return "dpw-" + sanitizeLabel(tenantID) + "-" + randSuffix(6)
}

// sanitizeLabel lowercases tenantID and keeps only DNS-safe characters.
func sanitizeLabel(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		out = "t"
	}
	if len(out) > 40 {
		out = out[:40]
	}
	return out
}

const randAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// randSuffix returns n random lowercase alphanumeric characters.
func randSuffix(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = randAlphabet[int(b[i])%len(randAlphabet)]
	}
	return string(b)
}

// randID returns a random identifier for lease/request/queue-item IDs.
func randID() string { return randSuffix(20) }
