// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/durupages/durupages/internal/rpc"
	"github.com/durupages/durupages/pkg/api"
	"github.com/durupages/durupages/pkg/shim"
)

// membership returns the pod's credentials: from the environment for a pod of one
// tenant, from the controller for a pod of a shared pool.
func membership(ctx context.Context, pool, controllerAddr string, controllerTLS *tls.Config) (*shim.Membership, error) {
	if pool == "" {
		jwt, key := os.Getenv("DURUPAGES_WORKER_JWT"), os.Getenv("DURUPAGES_LEASE_PUBKEY")
		if jwt == "" || key == "" {
			return nil, errors.New("DURUPAGES_WORKER_JWT and DURUPAGES_LEASE_PUBKEY are required")
		}
		// The controller encodes the key with raw (unpadded) std encoding.
		pub, err := base64.RawStdEncoding.DecodeString(key)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("invalid DURUPAGES_LEASE_PUBKEY: %v", err)
		}
		return &shim.Membership{WorkerJWT: jwt, LeasePubKey: pub}, nil
	}

	creds := insecure.NewCredentials()
	if controllerTLS != nil {
		creds = credentials.NewTLS(controllerTLS)
	}
	conn, err := grpc.NewClient(controllerAddr, append(rpc.DialOptions(), grpc.WithTransportCredentials(creds))...)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	file := envOr("DURUPAGES_POOL_TOKEN_FILE", "/var/run/secrets/durupages/token")
	return shim.Join(ctx, api.NewWorkerServiceClient(conn), pool, func() (string, error) {
		b, err := os.ReadFile(file) // the kubelet renews it
		return strings.TrimSpace(string(b)), err
	})
}

// keepFromWorkerd makes the kernel deny other processes of the same user access
// to this one's memory and environment. workerd runs page code and may run as the
// same user; the shim holds credentials.
func keepFromWorkerd() {
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		slog.Warn("durupages-worker-shim: cannot protect the process from others", "error", err)
	}
}
