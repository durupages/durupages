// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package shim

import (
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/durupages/durupages/pkg/runtime"
)

func TestReportsBusyTenants(t *testing.T) {
	interval, quiet := probeInterval, busyHold
	probeInterval, busyHold = 60*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() { probeInterval, busyHold = interval, quiet })

	end := make(chan struct{})
	var hold atomic.Bool
	var held atomic.Int32
	h, _ := newPoolHarness(t, harnessOpts{runtimeHook: func(_ runtime.InstanceSpec, w http.ResponseWriter, _ *http.Request) {
		if hold.Load() {
			held.Add(1)
			<-end
		}
		w.WriteHeader(http.StatusOK)
	}}, "a", "b")
	for _, id := range []string{"a", "b"} {
		if status, _ := h.poolRequest(id); status != http.StatusOK {
			t.Fatal(status)
		}
	}
	busy := func() []string { return h.worker.lastHeartbeat().GetBusyTenants() }

	// Both are slow to answer a probe, but only a has requests that could wait.
	h.rt.instanceAt(0).block.Store(int64(time.Second))
	h.rt.instanceAt(1).block.Store(int64(time.Second))
	hold.Store(true)
	for i, id := range []string{"a", "a", "b"} {
		go h.poolRequest(id)
		if !waitFor(t, 5*time.Second, func() bool { return held.Load() == int32(i+1) }) {
			t.Fatal("request did not arrive")
		}
	}
	if !waitFor(t, 5*time.Second, func() bool { return slices.Equal(busy(), []string{"a"}) }) {
		t.Errorf("busy = %v, want a", busy())
	}

	h.rt.instanceAt(0).block.Store(0)
	if !waitFor(t, 5*time.Second, func() bool { return len(busy()) == 0 }) {
		t.Error("a stays busy")
	}
	// Many requests that only wait for something do not make it busy again.
	time.Sleep(10 * probeInterval)
	if got := busy(); len(got) != 0 {
		t.Errorf("busy = %v while probes are answered at once", got)
	}
	close(end)
}
