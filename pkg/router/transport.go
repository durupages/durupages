// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package router

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"
)

// newWorkerTransport returns the transport for requests to worker pods. A pod is
// near and answers at once or not at all: its machine may be gone.
func newWorkerTransport() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 0 // no limit
	tr.MaxIdleConnsPerHost = 64
	tr.DialContext = (&net.Dialer{
		// Long enough for a second attempt when the first packet is lost.
		Timeout:         2 * time.Second,
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 5 * time.Second, Interval: 2 * time.Second, Count: 3},
	}).DialContext
	return tr
}

// watchConn returns ctx for a request, and a function that tells whether the
// request ever had a connection. The error alone does not: net/http repeats some
// requests when a connection it kept breaks, and then fails to connect.
func watchConn(ctx context.Context) (context.Context, func() bool) {
	var had atomic.Bool
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { had.Store(true) },
	}), had.Load
}

// notConnected tells whether a request failed because there was no connection.
func notConnected(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// isSafe tells whether a request may be repeated although a pod may have begun
// with it (RFC 9110, 9.2.1). net/http does so by itself on the same pod.
func isSafe(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

// replayable is a request body that survives an attempt that did not get to it.
type replayable struct {
	io.ReadCloser
	started atomic.Bool
}

func (b *replayable) Read(p []byte) (int, error) {
	b.started.Store(true)
	return b.ReadCloser.Read(p)
}

// Close does nothing: the server closes the body after the request.
func (b *replayable) Close() error { return nil }
