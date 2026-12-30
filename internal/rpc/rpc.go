// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

// Package rpc holds the gRPC connection settings the components share. gRPC's own
// defaults suit neither side here: a client waits up to two minutes before it
// connects again, and nobody notices when the other machine is gone.
package rpc

import (
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/keepalive"
)

const (
	pingAfter   = 10 * time.Second // the least grpc-go lets a client use
	pingTimeout = 5 * time.Second
)

// DialOptions are for connections to the controller: it is a single process, and
// everything waits for it when it comes back after a restart.
func DialOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff:           backoff.Config{BaseDelay: 200 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 1500 * time.Millisecond},
			MinConnectTimeout: 3 * time.Second,
		}),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: pingAfter, Timeout: pingTimeout, PermitWithoutStream: true}),
	}
}

// ServerOptions belong to DialOptions: a server refuses clients that ping often
// unless it is told otherwise.
func ServerOptions() []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: pingAfter / 2, PermitWithoutStream: true}),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: pingAfter, Timeout: pingTimeout}),
	}
}

// Stop ends s. Requests that are nearly done get grace to finish; streams that
// never end by themselves, like heartbeats, are cut off then.
func Stop(s *grpc.Server, grace time.Duration) {
	t := time.AfterFunc(grace, s.Stop)
	defer t.Stop()
	s.GracefulStop()
}
