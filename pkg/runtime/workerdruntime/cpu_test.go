// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package workerdruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/durupages/durupages/pkg/runtime"
)

// cpuPage burns CPU in the ways a page can. burn counts instead of watching the
// clock, which some machines set forward while a test runs. How long a million rounds
// take differs a lot between machines, from a quarter of a millisecond to several;
// see burnPath.
const cpuPage = `
let served = 0;
function burn(millions) { let x = 0; for (let i = 0; i < millions * 1e6; i++) x = (x + i) | 0; return x; }
export default { async fetch(request) {
  const { pathname, searchParams } = new URL(request.url);
  if (pathname === "/burn") burn(Number(searchParams.get("n") || 1));
  if (pathname === "/loop") for (;;);
  if (pathname === "/caught") for (;;) { try { for (;;); } catch {} finally { continue; } }
  if (pathname === "/microtasks") { const again = () => Promise.resolve().then(again); await again(); }
  if (pathname === "/slices") for (;;) { burn(5); await scheduler.wait(1); }
  if (pathname === "/wait") await scheduler.wait(300);
  return new Response("served " + ++served);
} };`

// burnPath returns a path that computes for at least that long on this machine. get
// requests a path.
func burnPath(t *testing.T, atLeast time.Duration, get func(path string)) string {
	t.Helper()
	get("/") // starts the page
	for n := 50; n < 1e6; n *= 2 {
		path := fmt.Sprintf("/burn?n=%d", n)
		start := time.Now()
		get(path)
		if time.Since(start) > atLeast {
			return path
		}
	}
	t.Fatal("the page does not compute")
	return ""
}

type cpuTrace struct {
	Outcome  string  `json:"outcome"`
	CPUTime  float64 `json:"cpuTime"`
	WallTime float64 `json:"wallTime"`
	Event    *struct {
		Request struct {
			URL string `json:"url"`
		} `json:"request"`
	} `json:"event"`
}

// startCPUPage serves cpuPage as "busy" and "neighbour" on a real workerd. get
// returns status and body; trace waits for the tail event of a path.
func startCPUPage(t *testing.T, opts Options) (get func(page, path string) (int, string), trace func(path string) cpuTrace) {
	t.Helper()
	var mu sync.Mutex
	var traces []cpuTrace
	tail := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var batch []cpuTrace
		_ = json.NewDecoder(r.Body).Decode(&batch)
		mu.Lock()
		defer mu.Unlock()
		traces = append(traces, batch...)
	}))
	t.Cleanup(tail.Close)

	dir := writeBundle(t, t.TempDir(), map[string]string{"worker/index.js": cpuPage})
	opts.WorkDir, opts.Stderr = t.TempDir(), io.Discard
	inst, err := New(opts).Launch(context.Background(), runtime.InstanceSpec{
		AssetsEndpoint: "127.0.0.1:8081", TailEndpoint: tail.Listener.Addr().String(),
		Pages: []runtime.PageWorker{{PageID: "busy", BundleDir: dir}, {PageID: "neighbour", BundleDir: dir}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := inst.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	get = func(page, path string) (int, string) {
		req, _ := http.NewRequest(http.MethodGet, "http://"+inst.Endpoint()+path, nil)
		req.Header.Set("X-DuruPages-Page", page)
		resp, err := client.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	trace = func(path string) cpuTrace {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			mu.Lock()
			for _, tr := range traces {
				if tr.Event != nil && strings.HasSuffix(tr.Event.Request.URL, path) {
					mu.Unlock()
					return tr
				}
			}
			mu.Unlock()
		}
		t.Fatalf("no trace for %s", path)
		return cpuTrace{}
	}
	return get, trace
}

// nativeWorkerd returns the path of durupages-workerd. The official binary does
// not measure or limit CPU time.
func nativeWorkerd(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("DURUPAGES_WORKERD_BIN")
	if bin == "" || os.Getenv("DURUPAGES_WORKERD_NATIVE") != "1" {
		t.Skip("DURUPAGES_WORKERD_BIN is not durupages-workerd (DURUPAGES_WORKERD_NATIVE=1)")
	}
	return bin
}

func TestIntegrationCPUTime(t *testing.T) {
	get, trace := startCPUPage(t, Options{WorkerdBin: nativeWorkerd(t)})
	path := burnPath(t, 400*time.Millisecond, func(path string) { get("neighbour", path) })
	path += "&measured"
	for _, path := range []string{path, "/wait"} {
		if status, body := get("busy", path); status != 200 {
			t.Fatalf("%s: %d %s", path, status, body)
		}
	}
	burn, wait := trace(path), trace("/wait")
	if burn.CPUTime < 100 || burn.WallTime < burn.CPUTime {
		t.Errorf("burn: %+v, want hundreds of milliseconds of CPU", burn)
	}
	if wait.CPUTime <= 0 || wait.CPUTime > burn.CPUTime/4 || wait.WallTime < 200 {
		t.Errorf("wait: %+v, want a little CPU over about 300 ms", wait)
	}
}

func TestIntegrationCPULimit(t *testing.T) {
	bin := nativeWorkerd(t)
	for _, threads := range []int{1, 4} {
		get, trace := startCPUPage(t, Options{WorkerdBin: bin, CPULimit: 200 * time.Millisecond, Threads: threads})
		get("busy", "/")
		for _, path := range []string{"/loop", "/caught", "/microtasks", "/slices"} {
			start := time.Now()
			status, body := get("busy", path)
			if took := time.Since(start); status != 500 || took > 5*time.Second {
				t.Errorf("%d threads, %s: %d %q after %v, want 500 soon after 200ms", threads, path, status, body, took)
			}
			if tr := trace(path); tr.Outcome != "exceededCpu" || tr.CPUTime < 200 {
				t.Errorf("%d threads, %s: %+v, want exceededCpu", threads, path, tr)
			}
			// The page and its neighbour go on, and requests that follow are not
			// hit by a termination meant for the one before.
			for range 20 {
				for _, page := range []string{"busy", "neighbour"} {
					if status, body := get(page, "/"); status != 200 {
						t.Fatalf("%d threads, %s after %s: %d %s", threads, page, path, status, body)
					}
				}
			}
		}
		if threads == 1 {
			if _, body := get("busy", "/"); body != "served 82" {
				t.Errorf("the page lost its state: %q", body)
			}
		}
	}
}

func TestIntegrationThreads(t *testing.T) {
	bin := os.Getenv("DURUPAGES_WORKERD_BIN")
	if bin == "" {
		t.Skip("DURUPAGES_WORKERD_BIN not set")
	}
	// The burn is long enough to be noticed and has to end by itself: the
	// official binary cannot stop it.
	dir := writeBundle(t, t.TempDir(), map[string]string{"worker/index.js": cpuPage})
	inst, err := New(Options{WorkerdBin: bin, WorkDir: t.TempDir(), Threads: 4, Stderr: io.Discard}).Launch(context.Background(), runtime.InstanceSpec{
		AssetsEndpoint: "127.0.0.1:8081", TailEndpoint: "127.0.0.1:8082",
		Pages: []runtime.PageWorker{{PageID: "busy", BundleDir: dir}, {PageID: "neighbour", BundleDir: dir}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := inst.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	get := func(page, path string) error {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+inst.Endpoint()+path, nil)
		req.Header.Set("X-DuruPages-Page", page)
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	burn := burnPath(t, 1500*time.Millisecond, func(path string) {
		if err := get("busy", path); err != nil {
			t.Fatal(err)
		}
	})
	var burnErr error
	burnt := make(chan struct{})
	go func() { burnErr = get("busy", burn); close(burnt) }()
	time.Sleep(300 * time.Millisecond)
	for range 10 {
		if err := get("neighbour", "/"); err != nil {
			t.Fatal(err)
		}
		// workerd counts the connection until it notices the close. Too many of
		// those at once would make the busy thread look as good as the others.
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case <-burnt:
		t.Error("the neighbour had to wait for the busy page")
	default:
	}
	if <-burnt; burnErr != nil {
		t.Error(burnErr)
	}
}

// A probe waits while a page computes, and does not while pages wait themselves.
func TestIntegrationProbe(t *testing.T) {
	bin := os.Getenv("DURUPAGES_WORKERD_BIN")
	if bin == "" {
		t.Skip("DURUPAGES_WORKERD_BIN not set")
	}
	dir := writeBundle(t, t.TempDir(), map[string]string{"worker/index.js": cpuPage})
	inst, err := New(Options{WorkerdBin: bin, WorkDir: t.TempDir(), Stderr: io.Discard}).Launch(t.Context(), runtime.InstanceSpec{
		AssetsEndpoint: "127.0.0.1:8081", TailEndpoint: "127.0.0.1:8082",
		Pages: []runtime.PageWorker{{PageID: "p", BundleDir: dir}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	if err := inst.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	during := func(path string, requests int) time.Duration {
		var wg sync.WaitGroup
		for range requests {
			wg.Go(func() {
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+inst.Endpoint()+path, nil)
				req.Header.Set("X-DuruPages-Page", "p")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				resp.Body.Close()
			})
		}
		defer wg.Wait()
		time.Sleep(50 * time.Millisecond) // the requests are on their way
		start := time.Now()
		if err := inst.(runtime.Prober).Probe(ctx); err != nil {
			t.Error(err)
		}
		return time.Since(start)
	}
	path := burnPath(t, 400*time.Millisecond, func(path string) { during(path, 1) })
	wait, burn := during("/wait", 50), during(path, 1)
	if burn < 150*time.Millisecond || wait > burn/2 {
		t.Errorf("a probe took %v next to waiting requests and %v next to a computing one", wait, burn)
	}
}
