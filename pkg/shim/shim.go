// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

// Package shim implements the worker-pod PID-1 library: the runtime-neutral
// control loop that turns a tenant worker pod into a Cloudflare Pages-compatible
// server. It owns the request proxy (:8080), the env.ASSETS service (:8081), the
// tail trace collector (:8082, loopback only) and the health endpoints (:9090),
// and it drives bundle lazy-loading, workerd graceful swap and LRU eviction on
// top of the runtime.Runtime interface.
//
// The shim is deliberately runtime-neutral: everything specific to workerd lives
// in pkg/runtime/workerdruntime. The shim only speaks the fixed contracts —
// the X-DuruPages-* headers, the per-deployment bundle layout and the pkg/usage
// event schema.
package shim

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/durupages/durupages/pkg/api"
	"github.com/durupages/durupages/pkg/runtime"
)

// Default configuration values (also overridable via the environment).
const (
	defaultMinIdle       = time.Hour
	defaultCacheMaxBytes = 2 << 30 // 2 GiB
	defaultSweepInterval = 5 * time.Minute

	heartbeatFailWindow  = 5 * time.Minute
	traceCorrelationWait = 150 * time.Millisecond
)

// heartbeatInterval is the heartbeat send period. It is a variable so tests can
// shorten it.
var heartbeatInterval = 5 * time.Second

// Options configures a Shim.
type Options struct {
	// TenantID is the tenant the pod belongs to. Pool is the shared pool it
	// belongs to instead; it then serves whatever tenant a lease names, each with
	// a runtime instance of its own. Exactly one of the two is set.
	TenantID string
	Pool     string
	// MaxTenants is how many tenants may have an instance at a time, and
	// TenantIdle how long one is kept without requests (0 = no limit). Both are
	// for pods of a shared pool.
	MaxTenants int
	TenantIdle time.Duration
	// DrainTimeout is how long a pod of a shared pool goes on serving after Run's
	// ctx ended (default 60s). It has to be shorter than the pod's termination
	// grace period.
	DrainTimeout time.Duration

	PodName        string
	ControllerAddr string
	HubAddr        string
	WorkerJWT      string
	LeasePubKey    ed25519.PublicKey
	Runtime        runtime.Runtime
	// DisableKeepAlives opens a new connection to the runtime for every request.
	DisableKeepAlives bool
	BundleDir         string

	// MinIdle is the minimum idle time before a deployment may be evicted
	// (env DURUPAGES_BUNDLE_MIN_IDLE, default 1h).
	MinIdle time.Duration
	// CacheMaxBytes triggers over-budget eviction (env
	// DURUPAGES_BUNDLE_CACHE_MAX_BYTES, default 2GiB).
	CacheMaxBytes int64
	// SweepInterval is the LRU sweep period (env DURUPAGES_BUNDLE_SWEEP_INTERVAL,
	// default 5m).
	SweepInterval time.Duration

	// LogClient, when non-nil, receives RequestUsage batches over gRPC.
	// When nil the shim runs in pod-log mode and writes JSON lines to LogWriter.
	LogClient api.LogServiceClient
	// LogWriter receives pod-log JSON lines (default os.Stdout).
	//
	// LogWriter is the *tenant-facing* log: one JSON usage event per request,
	// including the worker's own console output. It is not the shim's own
	// operational log — that is Logger below, and the two must not be mixed.
	LogWriter io.Writer

	// Logger receives the shim's own structured operational lines: the cause of
	// every 4xx/5xx it returns (warn for 4xx, error for 5xx) and one info line
	// per successful bundle load. It never carries worker output; that is
	// LogWriter's job.
	//
	// When nil the slog.Default() logger is resolved at the time of logging, so
	// a slog.SetDefault performed after New still takes effect. Defaulting to
	// slog.Default() rather than to "logging disabled" is deliberate: an
	// embedder that wires nothing at all still gets its 502 causes recorded,
	// which is exactly the operational gap this package used to have. Tests
	// that must stay quiet pass an explicit logger over io.Discard.
	Logger *slog.Logger

	// Now is the clock (default time.Now); tests inject a fake clock.
	Now func() time.Time

	// Listener addresses. Empty uses the production default; "127.0.0.1:0" (or
	// ":0") binds an ephemeral port for tests.
	ProxyAddr  string // default ":8080"
	AssetsAddr string // default "127.0.0.1:8081" (loopback only)
	TailAddr   string // default "127.0.0.1:8082" (loopback only)
	HealthAddr string // default ":9090"

	// WorkerClient, when non-nil, is used instead of dialing ControllerAddr
	// (tests inject a bufconn client).
	WorkerClient api.WorkerServiceClient
	// HTTPClient is used for hub bundle downloads (default http.DefaultClient).
	HTTPClient *http.Client

	// ControllerTLS, when non-nil, secures the gRPC connection to
	// ControllerAddr; nil dials plaintext. Transport security is opt-in, so an
	// untouched deployment keeps working unchanged.
	//
	// These are *tls.Config rather than tlsconf.ClientOptions on purpose:
	// turning environment variables into a verification policy is the command's
	// job (see cmd/durupages-worker-shim), which keeps this library from reading
	// the environment behind its embedder's back and lets a test hand in a
	// config built any way it likes.
	//
	// Ignored when WorkerClient is injected: that client carries its own
	// connection and its own credentials.
	ControllerTLS *tls.Config

	// HubTLS, when non-nil, secures bundle downloads; HubAddr must then be an
	// https:// URL. It is attached to a clone of HTTPClient's transport, or to
	// a transport built for the purpose when no HTTPClient is given.
	//
	// Passing an HTTPClient whose Transport is not an *http.Transport together
	// with HubTLS is rejected by New rather than ignored: silently dropping the
	// config would leave the shim trusting whatever that transport trusts.
	HubTLS *tls.Config
}

// Shim is the worker-pod control loop. Construct it with New and drive it with
// Run.
type Shim struct {
	opts       Options
	now        func() time.Time
	minIdle    time.Duration
	cacheMax   int64
	sweepEvery time.Duration
	httpClient *http.Client

	// logger may be nil, meaning "resolve slog.Default() per log call" so that a
	// later slog.SetDefault still takes effect (see (*Shim).log).
	logger *slog.Logger

	proxyLn, assetsLn, tailLn, healthLn net.Listener
	assetsEndpoint, tailEndpoint        string

	// mu guards tenants and pages. It is never held while taking a tenant's.
	mu      sync.Mutex
	tenants map[string]*tenant
	pages   map[string]*tenant // pageID -> tenant that last loaded it

	roomMu sync.Mutex // serializes makeRoom

	cor       *correlator
	emitter   *emitter
	transport http.RoundTripper

	stateMu   sync.Mutex
	draining  bool
	workerJWT string

	heartbeatNow chan struct{} // see beatNow

	// For pods of a shared pool; see leave.
	registered atomic.Bool
	leaving    atomic.Bool
	leaveSeen  chan struct{} // closed when the controller knows
	leaveOnce  sync.Once

	cancel     context.CancelFunc
	terminated atomic.Bool
}

// New validates opts, applies defaults and environment overrides, and binds the
// four listeners so their addresses are available before Run. It does not start
// serving.
func New(opts Options) (*Shim, error) {
	if (opts.TenantID == "") == (opts.Pool == "") {
		return nil, errors.New("shim: exactly one of TenantID and Pool required")
	}
	if opts.Runtime == nil {
		return nil, errors.New("shim: Runtime required")
	}
	if opts.BundleDir == "" {
		return nil, errors.New("shim: BundleDir required")
	}
	if len(opts.LeasePubKey) != ed25519.PublicKeySize {
		return nil, errors.New("shim: LeasePubKey required")
	}

	s := &Shim{
		opts:       opts,
		now:        opts.Now,
		minIdle:    opts.MinIdle,
		cacheMax:   opts.CacheMaxBytes,
		sweepEvery: opts.SweepInterval,
		httpClient: opts.HTTPClient,
		logger:     opts.Logger,
		tenants:    map[string]*tenant{},
		pages:      map[string]*tenant{},
		workerJWT:  opts.WorkerJWT,

		heartbeatNow: make(chan struct{}, 1),
		leaveSeen:    make(chan struct{}),
	}
	if s.opts.DrainTimeout <= 0 {
		s.opts.DrainTimeout = time.Minute
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.minIdle == 0 {
		s.minIdle = envDuration("DURUPAGES_BUNDLE_MIN_IDLE", defaultMinIdle)
	}
	if s.cacheMax == 0 {
		s.cacheMax = envBytes("DURUPAGES_BUNDLE_CACHE_MAX_BYTES", defaultCacheMaxBytes)
	}
	if s.sweepEvery == 0 {
		s.sweepEvery = envDuration("DURUPAGES_BUNDLE_SWEEP_INTERVAL", defaultSweepInterval)
	}
	if err := s.initHubClient(opts); err != nil {
		return nil, err
	}
	s.cor = newCorrelator(s.now)
	s.emitter = newEmitter(opts.LogClient, opts.LogWriter)
	s.transport = &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 100,
		DisableKeepAlives:   opts.DisableKeepAlives,
	}

	if opts.TenantID != "" {
		s.tenants[opts.TenantID] = s.newTenant(opts.TenantID, opts.BundleDir)
	}

	if opts.Pool != "" {
		// The volume outlives the container when it is restarted. Nothing would
		// ever use or remove the bundles of the run before.
		old, _ := filepath.Glob(filepath.Join(opts.BundleDir, "t-*"))
		for _, dir := range old {
			_ = os.RemoveAll(dir)
		}
	}
	if err := os.MkdirAll(opts.BundleDir, 0o700); err != nil {
		return nil, fmt.Errorf("shim: bundle dir: %w", err)
	}

	var err error
	if s.proxyLn, err = listen(opts.ProxyAddr, ":8080"); err != nil {
		return nil, err
	}
	if s.assetsLn, err = listen(opts.AssetsAddr, "127.0.0.1:8081"); err != nil {
		return nil, err
	}
	if s.tailLn, err = listen(opts.TailAddr, "127.0.0.1:8082"); err != nil {
		return nil, err
	}
	if s.healthLn, err = listen(opts.HealthAddr, ":9090"); err != nil {
		return nil, err
	}
	s.assetsEndpoint = loopbackHostPort(s.assetsLn)
	s.tailEndpoint = loopbackHostPort(s.tailLn)
	return s, nil
}

// ProxyAddr, AssetsAddr, TailAddr and HealthAddr expose the bound listener
// addresses (useful when an ephemeral port was requested in tests).
func (s *Shim) ProxyAddr() string  { return s.proxyLn.Addr().String() }
func (s *Shim) AssetsAddr() string { return s.assetsLn.Addr().String() }
func (s *Shim) TailAddr() string   { return s.tailLn.Addr().String() }
func (s *Shim) HealthAddr() string { return s.healthLn.Addr().String() }

// Run starts all servers and background loops and blocks until ctx is cancelled
// or the shim self-terminates after a sustained heartbeat outage. It always
// tears the servers and the current runtime instance down before returning.
//
// A pod of a shared pool goes on serving for a while after ctx is cancelled; see
// leave.
func (s *Shim) Run(ctx context.Context) error {
	stop := ctx.Done()
	if s.opts.Pool != "" {
		ctx = context.WithoutCancel(ctx)
	}
	ctx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	defer cancel()

	servers := []struct {
		ln net.Listener
		h  http.Handler
	}{
		{s.proxyLn, http.HandlerFunc(s.serveProxy)},
		{s.assetsLn, http.HandlerFunc(s.serveAssets)},
		{s.tailLn, http.HandlerFunc(s.serveCollector)},
		{s.healthLn, s.healthMux()},
	}
	httpServers := make([]*http.Server, len(servers))
	var wg sync.WaitGroup
	for i, sv := range servers {
		srv := &http.Server{Handler: sv.h}
		httpServers[i] = srv
		wg.Add(1)
		go func(srv *http.Server, ln net.Listener) {
			defer wg.Done()
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				// Serving errors are fatal for that listener; nothing to recover.
				s.log().Error("shim: http server stopped",
					slog.String("addr", ln.Addr().String()),
					slog.String("error", err.Error()))
			}
		}(srv, sv.ln)
	}

	wg.Add(1)
	go func() { defer wg.Done(); s.runController(ctx) }()
	wg.Add(1)
	go func() { defer wg.Done(); s.runSweep(ctx) }()
	wg.Add(1)
	go func() { defer wg.Done(); s.runIdleStop(ctx) }()
	wg.Add(1)
	go func() { defer wg.Done(); s.runLoadWatch(ctx) }()
	wg.Add(1)
	go func() { defer wg.Done(); s.cor.janitor(ctx) }()
	wg.Add(1)
	go func() { defer wg.Done(); s.emitter.run(ctx) }()

	select {
	case <-ctx.Done():
	case <-stop:
		if s.opts.Pool != "" {
			s.leave()
		}
		cancel()
	}

	// Graceful shutdown.
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	for _, srv := range httpServers {
		_ = srv.Shutdown(shutCtx)
	}
	shutCancel()
	s.closeAll()
	wg.Wait()

	if s.terminated.Load() {
		return errors.New("shim: self-terminated after heartbeat outage")
	}
	return nil
}

// closeAll closes the instances of all tenants. Each waits for its process, so do
// it side by side.
func (s *Shim) closeAll() {
	var wg sync.WaitGroup
	for _, t := range s.allTenants() {
		t.mu.Lock()
		li := t.current
		t.mu.Unlock()
		if li != nil {
			wg.Go(func() { _ = li.inst.Close() })
		}
	}
	wg.Wait()
}

// selfTerminate is invoked when the controller heartbeat has been failing for
// longer than heartbeatFailWindow; it stops Run so the pod exits (no orphans).
func (s *Shim) selfTerminate() {
	s.terminated.Store(true)
	if s.cancel != nil {
		s.cancel()
	}
}

// initHubClient resolves the HTTP client used for bundle downloads and applies
// HubTLS to it.
//
// Neither the supplied client nor http.DefaultClient is mutated: both are
// shared, and installing a TLS config into the default transport would change
// certificate verification for every other user of it in the process. The
// clone is cheap -- it happens once, at construction.
func (s *Shim) initHubClient(opts Options) error {
	if opts.HubTLS == nil {
		if s.httpClient == nil {
			s.httpClient = http.DefaultClient
		}
		return nil
	}
	if opts.HTTPClient == nil {
		s.httpClient = &http.Client{Transport: &http.Transport{TLSClientConfig: opts.HubTLS}}
		return nil
	}

	base, _ := http.DefaultTransport.(*http.Transport)
	if opts.HTTPClient.Transport != nil {
		t, ok := opts.HTTPClient.Transport.(*http.Transport)
		if !ok {
			return errors.New("shim: HubTLS needs an HTTPClient whose Transport is an *http.Transport (or no HTTPClient at all)")
		}
		base = t
	}
	if base == nil {
		return errors.New("shim: HubTLS: no *http.Transport to attach it to")
	}
	tr := base.Clone()
	tr.TLSClientConfig = opts.HubTLS
	clone := *opts.HTTPClient
	clone.Transport = tr
	s.httpClient = &clone
	return nil
}

// workerClient resolves the controller WorkerService client, dialing
// ControllerAddr when no client was injected.
func (s *Shim) workerClient() (api.WorkerServiceClient, func() error, error) {
	if s.opts.WorkerClient != nil {
		return s.opts.WorkerClient, func() error { return nil }, nil
	}
	if s.opts.ControllerAddr == "" {
		return nil, nil, errors.New("shim: no controller client or address")
	}
	creds := insecure.NewCredentials()
	if s.opts.ControllerTLS != nil {
		creds = credentials.NewTLS(s.opts.ControllerTLS)
	}
	conn, err := grpc.NewClient(s.opts.ControllerAddr, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, nil, err
	}
	return api.NewWorkerServiceClient(conn), conn.Close, nil
}

// listen binds addr (or def when addr is empty).
func listen(addr, def string) (net.Listener, error) {
	if addr == "" {
		addr = def
	}
	return net.Listen("tcp", addr)
}

// loopbackHostPort returns a 127.0.0.1:port endpoint for a bound listener,
// suitable for embedding in the runtime config (workerd dials it over loopback).
func loopbackHostPort(ln net.Listener) string {
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return net.JoinHostPort("127.0.0.1", port)
}
