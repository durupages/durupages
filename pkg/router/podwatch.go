// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package router

import (
	"context"
	"errors"
	"net"
	"sync"
	"syscall"
	"time"
)

// These are variables so tests can shorten them.
var (
	// slowAfter is how long a request may take before its pod is checked, and the
	// time between two checks after that.
	slowAfter = time.Second
	// probeTimeout is how long a pod has to accept a connection. It has two
	// attempts.
	probeTimeout = time.Second
)

// errPodGone: a pod went silent while it had the request.
var errPodGone = errors.New("router: the worker pod no longer answers")

// podWatch finds out when a pod is gone that has requests. If its machine or its
// address disappears, nothing closes the connections to it, and what was sent on
// them is repeated for many minutes. So while a request takes long, the router
// checks whether the pod still accepts connections. One that is only slow does:
// that is up to its kernel, however busy the pod is.
type podWatch struct {
	dial func(ctx context.Context, addr string) error
	// gone is called before the requests to a pod end because it is gone.
	gone func(endpoint string, requests int)

	mu   sync.Mutex
	pods map[string]*watchedPod // by endpoint
}

type watchedPod struct {
	requests map[*watchedRequest]struct{}
	checking bool
}

type watchedRequest struct {
	begin  time.Time
	cancel context.CancelCauseFunc
}

func newPodWatch(gone func(endpoint string, requests int)) *podWatch {
	return &podWatch{dial: dialPod, gone: gone, pods: map[string]*watchedPod{}}
}

func dialPod(ctx context.Context, addr string) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return conn.Close()
}

// watch returns a context for a request to a pod, which is cancelled with
// errPodGone as its cause if the pod is gone. addr is the endpoint's host and port.
// done has to be called after the request.
func (w *podWatch) watch(ctx context.Context, endpoint, addr string) (_ context.Context, done func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	r := &watchedRequest{begin: time.Now(), cancel: cancel}
	w.mu.Lock()
	p := w.pods[endpoint]
	if p == nil {
		p = &watchedPod{requests: map[*watchedRequest]struct{}{}}
		w.pods[endpoint] = p
	}
	p.requests[r] = struct{}{}
	w.mu.Unlock()
	timer := time.AfterFunc(slowAfter, func() { w.check(p, endpoint, addr) })
	return ctx, func() {
		timer.Stop()
		cancel(nil)
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(p.requests, r)
		if len(p.requests) == 0 && w.pods[endpoint] == p {
			delete(w.pods, endpoint)
		}
	}
}

// check probes a pod for as long as it has a slow request.
func (w *podWatch) check(p *watchedPod, endpoint, addr string) {
	w.mu.Lock()
	if p.checking {
		w.mu.Unlock()
		return
	}
	p.checking = true
	for p.slow() {
		w.mu.Unlock()
		silent := w.silent(addr)
		if !silent {
			time.Sleep(slowAfter)
		}
		w.mu.Lock()
		if silent {
			w.giveUp(p, endpoint)
			return
		}
	}
	p.checking = false
	w.mu.Unlock()
}

// slow tells whether a request has been running for long. The caller must hold mu.
func (p *watchedPod) slow() bool {
	for r := range p.requests {
		if time.Since(r.begin) >= slowAfter {
			return true
		}
	}
	return false
}

// giveUp ends all requests to a pod. The caller must hold mu, which it releases.
func (w *podWatch) giveUp(p *watchedPod, endpoint string) {
	var requests []*watchedRequest
	for r := range p.requests {
		requests = append(requests, r)
	}
	// Requests from now on are none of p's: should there be any, they are watched
	// anew.
	if w.pods[endpoint] == p {
		delete(w.pods, endpoint)
	}
	w.mu.Unlock()
	if len(requests) == 0 {
		return
	}
	w.gone(endpoint, len(requests))
	for _, r := range requests {
		r.cancel(errPodGone)
	}
}

// silent tells whether nothing answers at addr. Two attempts, as a packet may get
// lost.
func (w *podWatch) silent(addr string) bool {
	for attempt := range 2 {
		begin := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
		err := w.dial(ctx, addr)
		cancel()
		if !isSilence(err) {
			return false
		}
		if attempt == 0 {
			time.Sleep(probeTimeout - time.Since(begin))
		}
	}
	return true
}

// isSilence tells whether a failure to connect means that nothing is there. A
// refusal does not: something answers, and it also ends the connections that it
// does not know. A pod that is about to stop refuses new ones and still completes
// its requests. Errors of the router itself say nothing about the pod.
func isSilence(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout() ||
		errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTDOWN)
}
