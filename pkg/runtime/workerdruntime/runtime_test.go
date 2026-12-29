// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package workerdruntime

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/durupages/durupages/pkg/binding"
	"github.com/durupages/durupages/pkg/runtime"
)

// fakeWorkerdSrc is a stand-in for workerd used by lifecycle tests. It parses
// the entry socket address out of config.capnp, dumps its environment for
// assertions, serves HTTP 200 on every path, and exits on SIGTERM unless a
// "stubborn" marker exists in the parent (WorkDir) directory.
const fakeWorkerdSrc = `package main

import (
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
)

func main() {
	cfg, err := os.ReadFile("config.capnp")
	if err != nil { os.Exit(2) }
	m := regexp.MustCompile(` + "`" + `name = "http", address = "([^"]+)"` + "`" + `).FindSubmatch(cfg)
	if m == nil { os.Exit(3) }
	addr := string(m[1])

	os.WriteFile("env.dump", []byte(strings.Join(os.Environ(), "\n")), 0644)

	ln, err := net.Listen("tcp", addr)
	if err != nil { os.Exit(4) }

	if _, err := os.Stat(filepath("stubborn")); err == nil {
		signal.Ignore(syscall.SIGTERM)
	} else {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM)
		go func() { <-ch; os.Exit(0) }()
	}

	http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte("ok"))
	}))
}

func filepath(name string) string { return ".." + string(os.PathSeparator) + name }
`

// buildFakeWorkerd compiles fakeWorkerdSrc into a binary and returns its path.
func buildFakeWorkerd(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(fakeWorkerdSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "workerd-fake")
	cmd := exec.Command("go", "build", "-o", bin, src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake workerd: %v\n%s", err, out)
	}
	return bin
}

func lifecycleSpec(t *testing.T) runtime.InstanceSpec {
	dir := writeBundle(t, filepath.Join(t.TempDir(), "blog"), map[string]string{
		"worker/index.js": "export default { async fetch() { return new Response('ok'); } }\n",
	})
	return runtime.InstanceSpec{
		AssetsEndpoint: "127.0.0.1:8081",
		TailEndpoint:   "127.0.0.1:8082",
		Pages: []runtime.PageWorker{
			{PageID: "blog", DeploymentID: "dep1", BundleDir: dir},
		},
	}
}

func TestLaunchWaitReadyClose(t *testing.T) {
	bin := buildFakeWorkerd(t)
	workDir := t.TempDir()
	var stderr bytes.Buffer
	rt := New(Options{WorkerdBin: bin, WorkDir: workDir, Stderr: &stderr})

	// A sentinel that must NOT leak into the cleared child environment.
	t.Setenv("DURUPAGES_SENTINEL", "leak-me")

	ctx := context.Background()
	inst, err := rt.Launch(ctx, lifecycleSpec(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer inst.Close()

	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := inst.WaitReady(wctx); err != nil {
		t.Fatalf("WaitReady: %v\nstderr:\n%s", err, stderr.String())
	}

	// The instance serves requests.
	resp, err := http.Get("http://" + inst.Endpoint() + "/")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}

	// The child environment was cleared: PATH present, sentinel absent.
	assertEnvCleared(t, workDir)

	if err := inst.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	// Close is idempotent.
	if err := inst.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func assertEnvCleared(t *testing.T, workDir string) {
	t.Helper()
	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatal(err)
	}
	var dump []byte
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "inst-") {
			b, rerr := os.ReadFile(filepath.Join(workDir, e.Name(), "env.dump"))
			if rerr == nil {
				dump = b
				break
			}
		}
	}
	if dump == nil {
		t.Fatal("no env.dump found")
	}
	env := string(dump)
	if strings.Contains(env, "DURUPAGES_SENTINEL") {
		t.Errorf("child env leaked sentinel:\n%s", env)
	}
	if !strings.Contains(env, "PATH=") {
		t.Errorf("child env missing PATH:\n%s", env)
	}
}

// TestCloseEscalatesToKill verifies Close escalates to SIGKILL when the process
// ignores SIGTERM.
func TestCloseEscalatesToKill(t *testing.T) {
	bin := buildFakeWorkerd(t)
	workDir := t.TempDir()
	// Marker makes the fake ignore SIGTERM.
	if err := os.WriteFile(filepath.Join(workDir, "stubborn"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	old := killGrace
	killGrace = 200 * time.Millisecond
	defer func() { killGrace = old }()

	rt := New(Options{WorkerdBin: bin, WorkDir: workDir, Stderr: &bytes.Buffer{}})
	inst, err := rt.Launch(context.Background(), lifecycleSpec(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	wctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := inst.WaitReady(wctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}

	done := make(chan struct{})
	go func() { inst.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not escalate to SIGKILL in time")
	}
}

// TestDrainWaitsForInFlight verifies Drain blocks until the in-flight func hits 0.
func TestDrainWaitsForInFlight(t *testing.T) {
	bin := buildFakeWorkerd(t)
	rt := New(Options{WorkerdBin: bin, WorkDir: t.TempDir(), Stderr: &bytes.Buffer{}})
	inst, err := rt.Launch(context.Background(), lifecycleSpec(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer inst.Close()

	var mu sync.Mutex
	n := 2
	inst.(interface{ SetInFlightFunc(func() int) }).SetInFlightFunc(func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	})

	drained := make(chan error, 1)
	go func() { drained <- inst.Drain(context.Background()) }()

	select {
	case <-drained:
		t.Fatal("Drain returned while in-flight > 0")
	case <-time.After(100 * time.Millisecond):
	}

	mu.Lock()
	n = 0
	mu.Unlock()

	select {
	case err := <-drained:
		if err != nil {
			t.Errorf("Drain: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Drain did not return after in-flight reached 0")
	}
}

// TestIntegrationRealWorkerd runs against a real workerd if DURUPAGES_WORKERD_BIN
// points at an existing binary; otherwise it is skipped.
func TestIntegrationRealWorkerd(t *testing.T) {
	bin := os.Getenv("DURUPAGES_WORKERD_BIN")
	if bin == "" {
		t.Skip("DURUPAGES_WORKERD_BIN not set")
	}
	if _, err := os.Stat(bin); err != nil {
		t.Skipf("workerd binary not found: %v", err)
	}
	rt := New(Options{WorkerdBin: bin, WorkDir: t.TempDir()})
	inst, err := rt.Launch(context.Background(), lifecycleSpec(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer inst.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := inst.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	req, _ := http.NewRequest(http.MethodGet, "http://"+inst.Endpoint()+"/", nil)
	req.Header.Set("X-DuruPages-Page", "blog")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
}

// TestPipePrefixedSurvivesLongLines guards against the pipe being abandoned:
// once nobody reads it, workerd blocks on its next write and stops serving.
func TestPipePrefixedSurvivesLongLines(t *testing.T) {
	atLimit := strings.Repeat("a", maxOutputLine)
	tooLong := strings.Repeat("b", maxOutputLine+1)
	huge := strings.Repeat("c", 5*maxOutputLine)

	for _, tc := range []struct{ name, in, want string }{
		{"short", "one\ntwo\n", "[workerd] one\n[workerd] two\n"},
		{"empty line", "one\n\ntwo\n", "[workerd] one\n[workerd] \n[workerd] two\n"},
		{"crlf", "one\r\n", "[workerd] one\n"},
		{"no final newline", "one\ntwo", "[workerd] one\n[workerd] two\n"},
		{"at the limit", atLimit + "\nnext\n", "[workerd] " + atLimit + "\n[workerd] next\n"},
		{"over the limit", tooLong + "\nnext\n",
			fmt.Sprintf("[workerd] (line of %d bytes omitted)\n[workerd] next\n", len(tooLong))},
		{"far over the limit, no final newline", "prev\n" + huge,
			fmt.Sprintf("[workerd] prev\n[workerd] (line of %d bytes omitted)\n", len(huge))},
		{"nothing", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr, pw := io.Pipe()
			go func() {
				_, _ = io.WriteString(pw, tc.in)
				pw.Close()
			}()
			var out bytes.Buffer
			pipePrefixed(&out, pr, nil)

			// An early return leaves input unread, and the writer blocked.
			if n, _ := pr.Read(make([]byte, 1)); n != 0 {
				t.Fatal("pipePrefixed returned before the end of the output")
			}
			if out.String() != tc.want {
				t.Errorf("output differs: got %d bytes %.80q, want %d bytes %.80q", out.Len(), out.String(), len(tc.want), tc.want)
			}
		})
	}
}

// TestIntegrationLongConsoleLine is the same guard end to end: a page that logs
// one very long line must not stop the pages that share its workerd.
func TestIntegrationLongConsoleLine(t *testing.T) {
	bin := os.Getenv("DURUPAGES_WORKERD_BIN")
	if bin == "" {
		t.Skip("DURUPAGES_WORKERD_BIN not set")
	}
	spec := lifecycleSpec(t)
	spec.Pages[0].BundleDir = writeBundle(t, filepath.Join(t.TempDir(), "blog"), map[string]string{
		"worker/index.js": "export default { async fetch() { console.log('x'.repeat(3 << 20)); return new Response('ok'); } }\n",
	})
	rt := New(Options{WorkerdBin: bin, WorkDir: t.TempDir(), Stderr: io.Discard})
	inst, err := rt.Launch(context.Background(), spec)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer inst.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := inst.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	for i := 1; i <= 3; i++ {
		req, _ := http.NewRequest(http.MethodGet, "http://"+inst.Endpoint()+"/", nil)
		req.Header.Set("X-DuruPages-Page", "blog")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("request %d: status = %d, want 200", i, resp.StatusCode)
		}
	}
}

// workerd prints console output on its own stdout, outside the tail trace.
func TestIntegrationOutputIsRedacted(t *testing.T) {
	bin := os.Getenv("DURUPAGES_WORKERD_BIN")
	if bin == "" {
		t.Skip("DURUPAGES_WORKERD_BIN not set")
	}
	dir := writeBundle(t, t.TempDir(), map[string]string{"worker/index.js": `
export default { fetch(request, env) { console.log("token is", env.TOKEN); return new Response("ok"); } };
`})
	out, w := io.Pipe()
	inst, err := New(Options{WorkerdBin: bin, WorkDir: t.TempDir(), Stderr: w}).Launch(context.Background(), runtime.InstanceSpec{
		AssetsEndpoint: "127.0.0.1:8081", TailEndpoint: "127.0.0.1:8082",
		Pages:        []runtime.PageWorker{{PageID: "blog", BundleDir: dir, Secret: map[string]string{"TOKEN": "secret-value"}}},
		RedactOutput: func(line string) string { return strings.ReplaceAll(line, "secret-value", "[gone]") },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	defer out.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { out.Close() })
	defer stop()
	if err := inst.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+inst.Endpoint()+"/", nil)
	req.Header.Set("X-DuruPages-Page", "blog")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for sc := bufio.NewScanner(out); sc.Scan(); {
		if line := sc.Text(); strings.Contains(line, "token is") {
			if line != "[workerd] token is [gone]" {
				t.Errorf("got %q", line)
			}
			return
		}
	}
	t.Error("console output not found")
}

// TestIntegrationBindings checks, on a real workerd, that a page reaches what
// its bindings name and nothing else on a private address.
func TestIntegrationBindings(t *testing.T) {
	bin := os.Getenv("DURUPAGES_WORKERD_BIN")
	if bin == "" {
		t.Skip("DURUPAGES_WORKERD_BIN not set")
	}
	greeter := func(greeting string) string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_, _ = c.Write([]byte(greeting))
				_ = c.Close()
			}
		}()
		return ln.Addr().String()
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "api "+r.URL.Path)
	}))
	defer api.Close()
	db, cache := greeter("database"), greeter("cache")

	dir := writeBundle(t, t.TempDir(), map[string]string{"worker/index.js": `
import { connect } from "cloudflare:sockets";
async function read(open) {
  try {
    const socket = open();
    await socket.opened;
    return await new Response(socket.readable).text();
  } catch (e) { return "refused"; }
}
export default {
  async fetch(request, env) {
    const own = new URL(env.DB.connectionString);
    return Response.json({
      db: await read(() => connect(own.host)),
      cache: await read(() => env.CACHE.connect("ignored:1")),
      api: await (await env.API.fetch("http://ignored/path")).text(),
      directTCP: await read(() => connect(env.CACHE_ADDRESS)),
      directHTTP: await fetch("http://" + env.API_ADDRESS + "/").then(r => r.text(), () => "refused"),
      user: own.username, database: own.pathname,
      // Every character binding.Validate allows has to survive as it is: the
      // redactor looks for the stored value.
      password: env.DB.password === env.DB_PASSWORD && decodeURIComponent(own.password) === env.DB_PASSWORD &&
        env.DB.connectionString.includes(":" + env.DB_PASSWORD + "@"),
      addressHidden: !env.DB.connectionString.includes(env.DB_ADDRESS),
    });
  }
};
`})
	inst, err := New(Options{WorkerdBin: bin, WorkDir: t.TempDir(), Stderr: io.Discard}).Launch(context.Background(), runtime.InstanceSpec{
		AssetsEndpoint: "127.0.0.1:8081", TailEndpoint: "127.0.0.1:8082",
		Pages: []runtime.PageWorker{{
			PageID: "blog", BundleDir: dir,
			Env:    map[string]string{"DB_ADDRESS": db, "CACHE_ADDRESS": cache, "API_ADDRESS": api.Listener.Addr().String()},
			Secret: map[string]string{"DB_PASSWORD": "p-._~!$&'()*+,;=w"},
			Bindings: []binding.Binding{
				{Name: "DB", Type: binding.TypeHyperdrive, Address: db, Database: "site", User: "app", PasswordSecret: "DB_PASSWORD"},
				{Name: "CACHE", Type: binding.TypeTCP, Address: cache},
				{Name: "API", Type: binding.TypeHTTP, Address: api.Listener.Addr().String()},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := inst.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+inst.Endpoint()+"/", nil)
	req.Header.Set("X-DuruPages-Page", "blog")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	want := `{"db":"database","cache":"cache","api":"api /path","directTCP":"refused","directHTTP":"refused",` +
		`"user":"app","database":"/site","password":true,"addressHidden":true}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// TestIntegrationHeapLimit checks, on a real workerd, that a page that runs out
// of memory fails alone, whether it fills the JavaScript heap or ArrayBuffers.
func TestIntegrationHeapLimit(t *testing.T) {
	bin := os.Getenv("DURUPAGES_WORKERD_BIN")
	if bin == "" {
		t.Skip("DURUPAGES_WORKERD_BIN not set")
	}
	page := func(id, js string) runtime.PageWorker {
		return runtime.PageWorker{PageID: id, BundleDir: writeBundle(t, t.TempDir(), map[string]string{"worker/index.js": js})}
	}
	inst, err := New(Options{WorkerdBin: bin, WorkDir: t.TempDir(), HeapLimitMB: 64, Stderr: io.Discard}).Launch(context.Background(), runtime.InstanceSpec{
		AssetsEndpoint: "127.0.0.1:8081", TailEndpoint: "127.0.0.1:8082",
		Pages: []runtime.PageWorker{
			page("greedy", `
const kept = [];
export default { async fetch(request) {
  const { pathname } = new URL(request.url);
  if (pathname === "/objects") for (let i = 0; i < 5e6; i++) kept.push({ i });
  if (pathname === "/buffers") for (let i = 0; i < 20; i++) { kept.push(new Uint8Array(16 << 20).fill(1)); await scheduler.wait(1); }
  return new Response("kept " + kept.length);
} };`),
			page("neighbour", `
let served = 0;
export default { fetch() { return new Response("served " + ++served); } };`),
		},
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
	for _, step := range []struct {
		page, path string
		status     int
		body       string // checked when status is 200
	}{
		{"neighbour", "/", 200, "served 1"},
		{"greedy", "/objects", 500, ""},
		{"greedy", "/", 200, "kept 0"},
		{"greedy", "/buffers", 500, ""},
		{"greedy", "/", 200, "kept 0"},
		{"neighbour", "/", 200, "served 2"}, // same isolate as before
	} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+inst.Endpoint()+step.path, nil)
		req.Header.Set("X-DuruPages-Page", step.page)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s%s: %v", step.page, step.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != step.status || (step.status == 200 && string(body) != step.body) {
			t.Errorf("%s%s: got %d %q, want %d %q", step.page, step.path, resp.StatusCode, body, step.status, step.body)
		}
	}
}
