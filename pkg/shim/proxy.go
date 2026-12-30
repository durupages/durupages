// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package shim

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/durupages/durupages/pkg/api"
	"github.com/durupages/durupages/pkg/usage"
	"github.com/durupages/durupages/pkg/workerauth"
)

// eventHeaderAllow is the small allowlist of request headers recorded in usage
// events (in addition to the always-redacted sensitive names).
var eventHeaderAllow = map[string]bool{
	"content-type": true,
	"accept":       true,
	"user-agent":   true,
	"referer":      true,
}

// serveProxy is the :8080 request handler. It verifies the lease, lazy-loads the
// target deployment, forwards to the current runtime instance and emits a
// RequestUsage event.
func (s *Shim) serveProxy(w http.ResponseWriter, r *http.Request) {
	// Before the lease is verified the only correlation id available is the one
	// the router put on the wire; after verification the lease claim wins.
	if s.isDraining() {
		s.refuse(w, r, http.StatusServiceUnavailable, "draining", logMsgProxyRejected,
			attrIf(nil, "requestId", requestIDOf(r))...)
		return
	}

	leaseTok := r.Header.Get(api.HeaderLease)
	if leaseTok == "" {
		s.httpError(w, r, http.StatusUnauthorized, "missing lease", logMsgProxyRejected,
			attrIf([]slog.Attr{slog.String("reason", "no "+api.HeaderLease+" header")},
				"requestId", requestIDOf(r))...)
		return
	}
	// Never log leaseTok itself: it is a bearer credential. Only the verifier's
	// reason string is safe to record.
	claims, err := workerauth.VerifyLease(s.opts.LeasePubKey, leaseTok)
	if err != nil {
		s.refuse(w, r, http.StatusForbidden, "invalid lease", logMsgProxyRejected,
			attrIf([]slog.Attr{slog.String("error", err.Error())},
				"requestId", requestIDOf(r))...)
		return
	}
	if claims.Pod != "" && claims.Pod != s.opts.PodName {
		s.refuse(w, r, http.StatusForbidden, "pod mismatch", logMsgProxyRejected,
			slog.String("requestId", claims.RequestID),
			slog.String("tenantId", claims.TenantID),
			slog.String("leasePod", claims.Pod))
		return
	}
	if claims.Pool != s.opts.Pool || (s.opts.Pool == "" && claims.TenantID != s.opts.TenantID) {
		s.refuse(w, r, http.StatusForbidden, "tenant mismatch", logMsgProxyRejected,
			slog.String("requestId", claims.RequestID),
			slog.String("tenantId", s.opts.TenantID),
			slog.String("leaseTenantId", claims.TenantID),
			slog.String("pool", s.opts.Pool),
			slog.String("leasePool", claims.Pool),
			slog.String("pageId", claims.PageID))
		return
	}
	t := s.tenant(claims.TenantID)
	if hp := r.Header.Get(api.HeaderPage); hp != claims.PageID {
		s.httpError(w, r, http.StatusForbidden, "page mismatch", logMsgProxyRejected,
			slog.String("requestId", claims.RequestID),
			slog.String("tenantId", claims.TenantID),
			slog.String("pageId", claims.PageID),
			slog.String("headerPageId", hp))
		return
	}

	pageID := claims.PageID
	requestID := claims.RequestID
	if id := requestIDOf(r); claims.Reusable && id != "" {
		requestID = id // the lease only names its first request
	}
	deploymentID := r.Header.Get(api.HeaderDeployment)
	if deploymentID == "" {
		s.httpError(w, r, http.StatusBadRequest, "missing deployment", logMsgProxyRejected,
			slog.String("requestId", requestID),
			slog.String("tenantId", claims.TenantID),
			slog.String("pageId", pageID),
			slog.String("reason", "no "+api.HeaderDeployment+" header"))
		return
	}

	// Tag the context so the bundle load path can stamp the same requestId on
	// its own log lines (the load is where the interesting failures live).
	s.hintMoveOn(w, t)
	ctx := withLease(withRequestID(r.Context(), requestID), leaseTok)
	li, err := t.acquire(ctx, pageID, deploymentID)
	if err != nil {
		s.httpError(w, r, http.StatusBadGateway, "load failed", logMsgLoadFailed,
			slog.String("requestId", requestID),
			slog.String("tenantId", claims.TenantID),
			slog.String("pageId", pageID),
			slog.String("deploymentId", deploymentID),
			slog.String("hubAddr", s.opts.HubAddr),
			slog.String("error", err.Error()))
		return
	}
	defer t.release(li, deploymentID)

	s.cor.expect(requestID)

	start := s.now()
	status := s.forward(w, r, li.inst.Endpoint(), pageID, requestID, deploymentID, t)
	wall := s.now().Sub(start)

	s.recordUsage(r, t, claims, deploymentID, status, start, wall, requestID)
}

// refuse answers a request that the pod did not touch. The router may send it to
// another one.
func (s *Shim) refuse(w http.ResponseWriter, r *http.Request, status int, body, msg string, attrs ...slog.Attr) {
	w.Header().Set(api.HeaderRefused, "1")
	s.httpError(w, r, status, body, msg, attrs...)
}

// hintMoveOn tells the router when further requests are better off elsewhere.
func (s *Shim) hintMoveOn(w http.ResponseWriter, t *tenant) {
	if t.busy.Load() || s.leaving.Load() {
		w.Header().Set(api.HeaderMoveOn, "1")
	}
}

// forward proxies r to the runtime instance at endpoint, injecting the trusted
// page and request-id headers and stripping the lease. It returns the upstream
// status (or 502 on transport failure).
func (s *Shim) forward(w http.ResponseWriter, r *http.Request, endpoint, pageID, requestID, deploymentID string, t *tenant) int {
	out := r.Clone(r.Context())
	out.URL.Scheme = "http"
	out.URL.Host = endpoint
	out.RequestURI = ""
	out.Header.Set(api.HeaderPage, pageID)
	out.Header.Del(api.HeaderLease)
	if requestID != "" {
		out.Header.Set(api.HeaderRequestID, requestID)
	} else {
		out.Header.Del(api.HeaderRequestID)
	}

	resp, err := s.transport.RoundTrip(out)
	if err != nil {
		// The runtime instance is up but did not answer: workerd crashed,
		// closed the connection or timed out mid-request.
		s.httpError(w, r, http.StatusBadGateway, "bad gateway", logMsgProxyFailed,
			slog.String("requestId", requestID),
			slog.String("tenantId", t.id),
			slog.String("pageId", pageID),
			slog.String("deploymentId", deploymentID),
			slog.String("endpoint", endpoint),
			slog.String("error", err.Error()))
		return http.StatusBadGateway
	}
	defer resp.Body.Close()

	// These speak for the shim. A page must not.
	resp.Header.Del(api.HeaderRefused)
	resp.Header.Del(api.HeaderMoveOn)
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	if requestID != "" {
		w.Header().Set(api.HeaderRequestID, requestID)
	}
	s.hintMoveOn(w, t)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
	return resp.StatusCode
}

// recordUsage builds, redacts and emits the RequestUsage event, merging the
// correlated tail trace (cpu time, logs, exceptions) when it arrives in time.
func (s *Shim) recordUsage(r *http.Request, t *tenant, claims *workerauth.LeaseClaims, deploymentID string, status int, start time.Time, wall time.Duration, requestID string) {
	u := usage.RequestUsage{
		RequestID:    requestID,
		TenantID:     t.id,
		PageID:       claims.PageID,
		DeploymentID: deploymentID,
		WorkerPod:    s.opts.PodName,
		Timestamp:    start,
		WallTime:     wall,
		Event: usage.Event{
			Request: usage.RequestInfo{
				URL:     originalURL(r),
				Method:  r.Method,
				Headers: eventHeaders(r),
			},
			Response: usage.ResponseInfo{Status: status},
		},
	}

	if trace := s.cor.wait(r.Context(), requestID, traceCorrelationWait); trace != nil {
		u.CPUTime = trace.CPUTime
		u.Logs = trace.Logs
		u.Exceptions = trace.Exceptions
	}

	t.redactor.Load().apply(&u)
	// A 5xx the worker itself produced is not a shim failure, so none of the
	// error paths above logged it -- yet from the outside it is indistinguishable
	// from one, and the router can only report "the worker returned 5xx".
	// Record it here, where the correlated trace has already supplied the
	// worker's own exception, and after redaction so page secrets that appear in
	// an exception message do not reach the operational log.
	if status >= 500 {
		s.log().Error(logMsgWorkerError,
			slog.String("requestId", requestID),
			slog.String("tenantId", t.id),
			slog.String("pageId", claims.PageID),
			slog.String("deploymentId", deploymentID),
			slog.Int("status", status),
			slog.String("exception", firstException(u.Exceptions)))
	}
	s.emitter.emit(u)
}

// firstException renders the worker exception that explains a 5xx. Workers
// usually throw one; the rest are in the usage event. The empty string means
// the worker returned the status without throwing (or the trace did not
// correlate in time), which is itself the useful signal.
func firstException(exs []usage.Exception) string {
	if len(exs) == 0 {
		return ""
	}
	e := exs[0]
	switch {
	case e.Name != "" && e.Message != "":
		return e.Name + ": " + e.Message
	case e.Message != "":
		return e.Message
	default:
		return e.Name
	}
}

// originalURL reconstructs the client-facing URL of the request.
func originalURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host + r.URL.RequestURI()
}

// eventHeaders captures the allowlisted plus always-redacted request headers.
func eventHeaders(r *http.Request) map[string]string {
	h := map[string]string{}
	if r.Host != "" {
		h["Host"] = r.Host
	}
	for name := range r.Header {
		lower := strings.ToLower(name)
		if eventHeaderAllow[lower] || redactHeaderNames[lower] {
			h[name] = r.Header.Get(name)
		}
	}
	return h
}
