// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

// Command durupages-worker-shim is PID 1 of a worker pod: it registers with
// the controller, lazily loads page bundles from the hub, runs the workerd
// runtime with graceful swaps, and emits per-request usage events.
//
// All configuration arrives via environment variables injected by the
// controller at pod creation.
package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/durupages/durupages/internal/version"
	"github.com/durupages/durupages/pkg/api"
	"github.com/durupages/durupages/pkg/runtime/workerdruntime"
	"github.com/durupages/durupages/pkg/shim"
)

// setupLogging installs the process-wide structured logger on stderr, matching
// durupages-controller so every component emits the same JSON shape. Setting it
// as the slog default also routes the standard log package (used for the
// startup fatals below) through the same handler, and lets any shim internals
// that fall back to slog.Default() land here.
//
// stderr, not stdout: stdout is the tenant-facing pod log (usage events as JSON
// lines), and the shim's own operational logs must not be mixed into it.
func setupLogging() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
		log.Printf("warning: invalid %s=%q, using %s", key, os.Getenv(key), def)
	}
	return def
}

func envInt64(key string, def int64) int64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
		log.Printf("warning: invalid %s=%q, using %d", key, os.Getenv(key), def)
	}
	return def
}

// proxyAdvertiseAddr returns the "<podIP>:8080" the shim should bind its request
// proxy to and advertise to the controller. It prefers an explicit
// DURUPAGES_PROXY_ADDR override, otherwise it picks the first non-loopback IPv4
// interface address (the pod IP inside Kubernetes). It falls back to ":8080"
// when no such interface exists (e.g. unit/dev runs), which binds every
// interface as before.
func proxyAdvertiseAddr() string {
	if v := os.Getenv("DURUPAGES_PROXY_ADDR"); v != "" {
		return v
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ":8080"
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.IsLoopback() {
			continue
		}
		if v4 := ipn.IP.To4(); v4 != nil {
			return net.JoinHostPort(v4.String(), "8080")
		}
	}
	return ":8080"
}

func main() {
	version.MaybePrint()
	setupLogging()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// A pod is born into one tenant, with its credentials in the environment, or
	// joins a shared pool and gets them there.
	tenantID := os.Getenv("DURUPAGES_TENANT_ID")
	pool := os.Getenv("DURUPAGES_POOL")
	podName := os.Getenv("DURUPAGES_POD_NAME")
	controllerAddr := os.Getenv("DURUPAGES_CONTROLLER_ADDR")
	hubAddr := os.Getenv("DURUPAGES_HUB_ADDR")
	if podName == "" || controllerAddr == "" || hubAddr == "" || (tenantID == "") == (pool == "") {
		fatalf("durupages-worker-shim: DURUPAGES_POD_NAME/CONTROLLER_ADDR/HUB_ADDR and one of DURUPAGES_TENANT_ID and DURUPAGES_POOL are required")
	}
	keepFromWorkerd()

	// Transport security, if any, is decided here rather than inside pkg/shim:
	// the shim library takes ready-made *tls.Config values so that reading the
	// environment stays in the command.
	logAddr := os.Getenv("DURUPAGES_HUB_LOG_ADDR")
	controllerTLS, err := clientTLS(controllerAddr, envBool(envControllerTLS), envControllerServerName)
	if err != nil {
		fatalf("durupages-worker-shim: controller TLS: %v", err)
	}
	hubTLS, err := clientTLS(hubAddr, hubTLSEnabled(hubAddr), envHubServerName)
	if err != nil {
		fatalf("durupages-worker-shim: hub TLS: %v", err)
	}
	hubLogTLS, err := clientTLS(logAddr, logAddr != "" && envBool(envHubLogTLS), envHubLogServerName)
	if err != nil {
		fatalf("durupages-worker-shim: hub log TLS: %v", err)
	}
	logTLSStatus(controllerTLS, hubTLS, hubLogTLS)

	member, err := membership(ctx, pool, controllerAddr, controllerTLS)
	if err != nil {
		fatalf("durupages-worker-shim: %v", err)
	}

	bundleDir := envOr("DURUPAGES_BUNDLE_DIR", "/bundles")
	workDir := envOr("DURUPAGES_RUNTIME_WORKDIR", bundleDir+"/.runtime")
	heapLimitMB := envInt64("DURUPAGES_ISOLATE_HEAP_LIMIT_MB", 0)
	if heapLimitMB < 0 || heapLimitMB > workerdruntime.MaxHeapLimitMB {
		fatalf("durupages-worker-shim: DURUPAGES_ISOLATE_HEAP_LIMIT_MB=%d is not between 0 and %d", heapLimitMB, workerdruntime.MaxHeapLimitMB)
	}
	threads := envInt64("DURUPAGES_WORKERD_THREADS", 4)
	if threads < 1 || threads > workerdruntime.MaxThreads {
		fatalf("durupages-worker-shim: DURUPAGES_WORKERD_THREADS=%d is not between 1 and %d", threads, workerdruntime.MaxThreads)
	}
	rt := workerdruntime.New(workerdruntime.Options{
		WorkerdBin: envOr("DURUPAGES_WORKERD_BIN", "workerd"),
		WorkDir:    workDir,
		DropToUID:  int(envInt64("DURUPAGES_WORKERD_UID", 0)),
		DropToGID:  int(envInt64("DURUPAGES_WORKERD_GID", 0)),

		HeapLimitMB: int(heapLimitMB),
		CPULimit:    envDuration("DURUPAGES_REQUEST_CPU_LIMIT", 30*time.Second),
		Threads:     int(threads),
	})

	opts := shim.Options{
		TenantID:       tenantID,
		Pool:           pool,
		MaxTenants:     int(envInt64("DURUPAGES_MAX_TENANTS", 20)),
		TenantIdle:     envDuration("DURUPAGES_TENANT_IDLE", 10*time.Minute),
		DrainTimeout:   envDuration("DURUPAGES_DRAIN_TIMEOUT", time.Minute),
		PodName:        podName,
		ControllerAddr: controllerAddr,
		HubAddr:        hubAddr,
		WorkerJWT:      member.WorkerJWT,
		LeasePubKey:    member.LeasePubKey,
		Runtime:        rt,
		// workerd assigns a thread per connection. On a reused one, a request
		// would wait behind whatever keeps that thread busy.
		DisableKeepAlives: threads > 1,
		BundleDir:         bundleDir,
		// The shim advertises this address to the controller (Register), which
		// hands it to the router as the lease endpoint. The controller does not
		// inject the pod IP, so the shim discovers its own routable pod IP here
		// and binds the proxy listener to it. Without this the default ":8080"
		// listener advertises the unroutable wildcard "[::]:8080".
		ProxyAddr:     proxyAdvertiseAddr(),
		MinIdle:       envDuration("DURUPAGES_BUNDLE_MIN_IDLE", time.Hour),
		CacheMaxBytes: envInt64("DURUPAGES_BUNDLE_CACHE_MAX_BYTES", 2<<30),
		SweepInterval: envDuration("DURUPAGES_BUNDLE_SWEEP_INTERVAL", 5*time.Minute),
		// LogWriter is the tenant-facing pod log (usage events) on stdout;
		// Logger is the shim's own operational log on stderr. Two different
		// streams on purpose.
		LogWriter: os.Stdout,
		Logger:    slog.Default(),

		ControllerTLS: controllerTLS,
		HubTLS:        hubTLS,
	}

	// Log ingest is enabled when the controller propagates the hub's log
	// address; otherwise the shim stays in pod-log mode.
	if logAddr != "" {
		creds := insecure.NewCredentials()
		if hubLogTLS != nil {
			creds = credentials.NewTLS(hubLogTLS)
		}
		conn, err := grpc.NewClient(logAddr, grpc.WithTransportCredentials(creds))
		if err != nil {
			fatalf("durupages-worker-shim: hub log dial: %v", err)
		}
		defer conn.Close()
		opts.LogClient = api.NewLogServiceClient(conn)
	}

	if pool == "" {
		opts.MaxTenants, opts.TenantIdle = 0, 0 // the controller removes the whole pod
	}
	s, err := shim.New(opts)
	if err != nil {
		fatalf("durupages-worker-shim: %v", err)
	}
	if err := s.Run(ctx); err != nil && ctx.Err() == nil {
		fatalf("durupages-worker-shim: %v", err)
	}
}

// fatalf reports a startup failure and exits. It exists because log.Fatalf
// routes through the slog bridge installed by setupLogging and lands at INFO,
// filing the failure that kills the process under the same level as routine
// progress -- exactly where an operator scanning for errors will not look.
func fatalf(format string, args ...any) {
	slog.Error(fmt.Sprintf(format, args...))
	os.Exit(1)
}
