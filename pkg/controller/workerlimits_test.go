// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package controller

import "testing"

func TestBuildPodSpecWorkerLimits(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(*Options)
		want map[string]string // "" = absent, so that the worker's default applies
	}{
		"unset": {func(*Options) {}, map[string]string{
			"DURUPAGES_ISOLATE_HEAP_LIMIT_MB": "", "DURUPAGES_REQUEST_CPU_LIMIT": "", "DURUPAGES_WORKERD_THREADS": "",
		}},
		"set": {func(o *Options) { o.IsolateHeapLimitMB, o.RequestCPULimit, o.WorkerdThreads = 128, "0", "2" }, map[string]string{
			"DURUPAGES_ISOLATE_HEAP_LIMIT_MB": "128", "DURUPAGES_REQUEST_CPU_LIMIT": "0", "DURUPAGES_WORKERD_THREADS": "2",
		}},
	} {
		e := setup(t, tc.set)
		spec, err := e.c.buildPodSpec(nil, "t1", "dpw-t1-aaaaaa")
		if err != nil {
			t.Fatal(err)
		}
		for key, want := range tc.want {
			if got, present := spec.Env[key]; got != want || present != (want != "") {
				t.Errorf("%s: env %s = %q (present: %v), want %q", name, key, got, present, want)
			}
		}
	}
}
