// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package controller

import "testing"

func TestBuildPodSpecIsolateHeapLimit(t *testing.T) {
	for limit, want := range map[int]string{0: "", 128: "128"} {
		e := setup(t, func(o *Options) { o.IsolateHeapLimitMB = limit })
		spec, err := e.c.buildPodSpec(nil, "t1", "dpw-t1-aaaaaa")
		if err != nil {
			t.Fatal(err)
		}
		if got := spec.Env["DURUPAGES_ISOLATE_HEAP_LIMIT_MB"]; got != want {
			t.Errorf("limit %d: env = %q, want %q", limit, got, want)
		}
	}
}
