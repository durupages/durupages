// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package router

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"github.com/durupages/durupages/pkg/api"
	"github.com/durupages/durupages/pkg/manifest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// connectWait is how long a request that no pod accepted goes on asking for
// another one. It is a variable so tests can shorten it.
var connectWait = 15 * time.Second

// errQueueTimeout: the page got no slot in time.
var errQueueTimeout = errors.New("router: worker slot queue timeout")

// serveDynamic handles a worker-routed request (docs/ARCHITECTURE.md 5.3): it
// takes a lease that an earlier request left or acquires one from the controller
// queue, and proxies the original request to the leased worker endpoint with the
// internal routing/lease headers. _redirects/_headers are NOT applied to worker
// responses (Cloudflare-compatible).
//
// This is the path with the most ways to fail that the client cannot see: the
// controller may be unreachable, the queue may time out, the leased endpoint
// may be unroutable, or the worker may itself answer 5xx. Each of those writes
// the same terse body to the client and the distinguishing detail to the
// operational log.
func (rt *Router) serveDynamic(w http.ResponseWriter, r *http.Request, rl *reqLog, page *api.PageInfo, _ *manifest.Manifest) {
	var body *replayable
	if r.Body != nil && r.Body != http.NoBody {
		body = &replayable{ReadCloser: r.Body}
		r.Body = body
	}
	k := rt.leases.take(page.GetPageId(), page.GetActiveDeploymentId())
	var giveUp time.Time
	for {
		if k == nil {
			var err error
			if k, err = rt.acquire(r.Context(), page); err != nil {
				rt.acquireFailed(w, r, rl, err)
				return
			}
		}
		// From here on every line carries the request ID, which is also the
		// X-DuruPages-Request-Id echoed to the client and forwarded to the worker:
		// one identifier correlates the client's failed response, this log and the
		// shim's log for the same request.
		rl.requestID = rt.leases.requestID(k)

		err := rt.proxyToWorker(w, r, rl, k, func() bool { return body == nil || !body.started.Load() })
		if err == nil {
			return
		}
		// The pod did not touch the request, so another one may have it. The
		// controller may not know yet that this one is gone.
		if giveUp.IsZero() {
			giveUp = time.Now().Add(connectWait)
		} else if time.Now().After(giveUp) || !sleep(r.Context(), controllerRetry) {
			rt.logEvent(r, rl, slog.LevelError, msgProxyFailed,
				slog.Int("status", http.StatusBadGateway),
				slog.String("endpoint", k.GetEndpoint()),
				slog.String("leaseId", k.GetLeaseId()),
				slog.Any("error", err))
			http.Error(w, "502 bad gateway", http.StatusBadGateway)
			return
		}
		k = nil
	}
}

// acquire gets a lease from the controller, or one on standby when that cannot be
// reached.
func (rt *Router) acquire(ctx context.Context, page *api.PageInfo) (*lease, error) {
	var k *lease
	err := rt.ask(ctx, func() error {
		l, err := rt.askForLease(ctx, page)
		if err == nil {
			k = rt.leases.granted(l)
		}
		return err
	}, func() bool {
		k = rt.leases.onStandby(page.GetPageId(), page.GetActiveDeploymentId())
		return k != nil
	})
	return k, err
}

// askForLease waits in the controller's queue for a lease. The controller says
// something at once, even if only that the request is queued; if it does not, it
// is not there.
func (rt *Router) askForLease(ctx context.Context, page *api.PageInfo) (*api.Lease, error) {
	// Returning (or the client disconnecting) closes the AcquireSlot stream and
	// cancels the queue wait.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	silence := time.AfterFunc(controllerPatience, func() { cancel(errSilent) })
	defer silence.Stop()
	fail := func(err error) error {
		if context.Cause(ctx) == errSilent {
			return errSilent
		}
		return err
	}

	stream, err := rt.resolver.AcquireSlot(ctx, &api.AcquireSlotRequest{
		TenantId: page.GetTenantId(),
		PageId:   page.GetPageId(),
	})
	if err != nil {
		return nil, fail(err)
	}
	for {
		ev, err := stream.Recv()
		if err != nil {
			return nil, fail(err)
		}
		silence.Stop()
		switch e := ev.Event.(type) {
		case *api.AcquireSlotEvent_Queued_:
			// Still waiting in the queue; keep receiving.
		case *api.AcquireSlotEvent_Timeout_:
			return nil, errQueueTimeout
		case *api.AcquireSlotEvent_Granted:
			return e.Granted, nil
		}
	}
}

var errSilent = status.Error(codes.Unavailable, "router: no answer from the controller")

// acquireFailed answers a request that got no lease.
func (rt *Router) acquireFailed(w http.ResponseWriter, r *http.Request, rl *reqLog, err error) {
	if r.Context().Err() != nil {
		return // the client went away
	}
	if errors.Is(err, errQueueTimeout) {
		// Capacity, not a fault: the page hit its concurrency limit and the queue
		// wait expired. Warn so it can be alerted on separately from the 502s.
		rt.logEvent(r, rl, slog.LevelWarn, msgQueueTimeout, slog.Int("status", http.StatusTooManyRequests))
		w.Header().Set("Retry-After", "1")
		http.Error(w, "429 too many requests", http.StatusTooManyRequests)
		return
	}
	rt.logEvent(r, rl, slog.LevelError, msgAcquireFailed,
		slog.Int("status", http.StatusBadGateway),
		slog.String("grpcCode", status.Code(err).String()),
		slog.Any("error", err))
	http.Error(w, "502 bad gateway", http.StatusBadGateway)
}

// releaseSlot tells the controller that a lease is no longer in use. It runs after
// the response, so it cannot change the reply — but a release that never lands
// leaks a slot, which shows up later as unexplained queue timeouts. Try more than
// once unless somebody waits, and record it.
func (rt *Router) releaseSlot(l *api.Lease, unreachable bool) {
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), controllerPatience)
		_, err = rt.resolver.ReleaseSlot(ctx, &api.ReleaseSlotRequest{LeaseId: l.GetLeaseId(), Unreachable: unreachable})
		cancel()
		if code := status.Code(err); code != codes.Unavailable && code != codes.DeadlineExceeded || unreachable || rt.leases.stopped() {
			break
		}
		time.Sleep(controllerRetry << attempt)
	}
	if err != nil {
		rt.log().Warn(msgReleaseFailed,
			slog.String("pageId", l.GetPageId()),
			slog.String("leaseId", l.GetLeaseId()),
			slog.String("grpcCode", status.Code(err).String()),
			slog.Any("error", err))
	}
}

// errRefused: the shim did not serve the request.
var errRefused = errors.New("router: the worker pod refused the request")

// proxyToWorker reverse-proxies r to the leased worker endpoint, injecting the
// internal routing/lease headers and echoing the request ID on the response. It
// returns an error if the pod did not get to the request and nothing was written
// to w, so that another pod can be tried. canRetry tells whether the request is
// still whole. In any case it gives the lease back.
//
// The lease signature is a bearer credential for the worker and is never
// logged; the endpoint is logged in redacted form (any URL userinfo stripped).
func (rt *Router) proxyToWorker(w http.ResponseWriter, r *http.Request, rl *reqLog, lease *lease, canRetry func() bool) (retry error) {
	moveOn := true // unless there is a response that says otherwise
	ctx := r.Context()
	podGone := func() bool { return context.Cause(ctx) == errPodGone }
	defer func() { // also when ServeHTTP panics because the client is gone
		if retry != nil || podGone() {
			rt.leases.failed(lease)
		} else {
			rt.leases.done(lease, moveOn)
		}
	}()

	target, err := url.Parse(lease.GetEndpoint())
	if err != nil {
		// Typically a scheme-less "host:port" endpoint: the failure is in the
		// lease, not in the worker, so log the endpoint we were handed.
		rt.logEvent(r, rl, slog.LevelError, msgBadEndpoint,
			slog.Int("status", http.StatusBadGateway),
			slog.String("endpoint", lease.GetEndpoint()),
			slog.String("leaseId", lease.GetLeaseId()),
			slog.Any("error", err))
		http.Error(w, "502 bad gateway", http.StatusBadGateway)
		return nil
	}
	endpoint := target.Redacted()
	requestID := rl.requestID
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = rt.workers
	origDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		origDirector(req)
		req.Header.Set(api.HeaderPage, lease.GetPageId())
		req.Header.Set(api.HeaderDeployment, lease.GetDeploymentId())
		req.Header.Set(api.HeaderLease, lease.GetSignature())
		req.Header.Set(api.HeaderRequestID, requestID)
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.Header.Get(api.HeaderRefused) != "" && canRetry() {
			return errRefused
		}
		moveOn = resp.Header.Get(api.HeaderMoveOn) != "" || resp.Header.Get(api.HeaderRefused) != ""
		stripInternalHeaders(resp.Header)
		resp.Header.Set(api.HeaderRequestID, requestID)
		if resp.StatusCode >= http.StatusInternalServerError {
			// The router reached the worker and the worker failed. Logging it
			// here is what separates "the data plane is broken" from "this
			// deployment's worker is broken" — without this line a shim that
			// answers 502 "load failed" is indistinguishable from a router that
			// could not proxy at all.
			rt.logEvent(r, rl, slog.LevelError, msgUpstream5xx,
				slog.Int("status", resp.StatusCode),
				slog.Int("upstreamStatus", resp.StatusCode),
				slog.String("endpoint", endpoint),
				slog.String("leaseId", lease.GetLeaseId()))
		}
		return nil
	}
	ctx, done := rt.pods.watch(ctx, lease.GetEndpoint(), target.Host)
	defer done()
	reqCtx, hadConn := watchConn(ctx)
	proxy.ErrorHandler = func(rw http.ResponseWriter, _ *http.Request, err error) {
		if podGone() {
			err = errPodGone
		}
		// Whether a pod that is gone began with the request is unknown.
		again := errors.Is(err, errRefused) ||
			(notConnected(err) || podGone()) && (!hadConn() || isSafe(r.Method) && canRetry())
		if r.Context().Err() == nil && again {
			rt.logEvent(r, rl, slog.LevelWarn, msgNextPod,
				slog.String("endpoint", endpoint),
				slog.String("leaseId", lease.GetLeaseId()),
				slog.Any("error", err))
			retry = err
			return
		}
		rt.logEvent(r, rl, slog.LevelError, msgProxyFailed,
			slog.Int("status", http.StatusBadGateway),
			slog.String("endpoint", endpoint),
			slog.String("leaseId", lease.GetLeaseId()),
			slog.Any("error", err))
		http.Error(rw, "502 bad gateway", http.StatusBadGateway)
	}
	proxy.ServeHTTP(w, r.WithContext(reqCtx))
	return retry
}

// podGone is called when a pod has gone silent, before its requests end. Nothing is
// to go there any more.
func (rt *Router) podGone(endpoint string, requests int) {
	if u, err := url.Parse(endpoint); err == nil {
		rt.log().Warn(msgPodGone, slog.String("endpoint", u.Redacted()), slog.Int("requests", requests))
	}
	rt.leases.drop(endpoint)
	// Of all pods, as there is no way to choose. The others get new ones.
	if t, ok := rt.workers.(interface{ CloseIdleConnections() }); ok {
		t.CloseIdleConnections()
	}
}
