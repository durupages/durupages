// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package adminapi

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/durupages/durupages/pkg/binding"
)

func TestTenantPool(t *testing.T) {
	f := newFakeProvider()
	s := newTestServer(t, Options{Provider: f, Admin: f, Pools: []string{"free"}})
	for pool, want := range map[string]int{"free": http.StatusOK, "": http.StatusOK, "typo": http.StatusBadRequest} {
		rec := doJSON(t, s, http.MethodPost, "/v1/tenants", map[string]any{"id": "acme", "config": map[string]any{"pool": pool}})
		if rec.Code != want {
			t.Errorf("pool %q: %d %s, want %d", pool, rec.Code, rec.Body, want)
		}
		if got, _ := f.GetTenant(t.Context(), "acme"); want == http.StatusOK && got.Config.Pool != pool {
			t.Errorf("stored pool = %q, want %q", got.Config.Pool, pool)
		}
	}
}

func TestPageBindings(t *testing.T) {
	f := newFakeProvider()
	f.seedTenant("acme")
	s := newTestServer(t, Options{Provider: f, Admin: f})
	post := func(config map[string]any) (int, string) {
		t.Helper()
		rec := doJSON(t, s, http.MethodPost, "/v1/pages", map[string]any{"id": "blog", "tenantId": "acme", "config": config})
		return rec.Code, rec.Body.String()
	}
	stored := func() []binding.Binding {
		t.Helper()
		p, _ := f.page("blog")
		return p.Config.Bindings
	}
	db := binding.Binding{Name: "DB", Type: binding.TypeHyperdrive, Address: "db:5432", Database: "site", User: "app", PasswordSecret: "DB_PASSWORD"}

	// Refused before anything is stored.
	if code, body := post(map[string]any{"bindings": []any{db}}); code != http.StatusBadRequest || !strings.Contains(body, "DB_PASSWORD") {
		t.Fatalf("binding without its secret: %d %s", code, body)
	}
	if _, ok := f.page("blog"); ok {
		t.Fatal("a refused page was stored")
	}

	code, body := post(map[string]any{"bindings": []any{db}, "secret": map[string]string{"DB_PASSWORD": "hunter2-value"}})
	if code != http.StatusOK || !strings.Contains(body, `"passwordSecret":"DB_PASSWORD"`) || strings.Contains(body, "hunter2-value") {
		t.Fatalf("create: %d %s", code, body)
	}
	if !slices.Equal(stored(), []binding.Binding{db}) {
		t.Fatalf("stored = %+v", stored())
	}

	// Leaving the field out keeps the bindings.
	if code, body := post(map[string]any{"requestTimeout": "10s"}); code != http.StatusOK || len(stored()) != 1 {
		t.Fatalf("partial update: %d %s, stored %+v", code, body, stored())
	}

	// Secret changes cannot leave a binding broken.
	for _, tc := range []struct {
		method, path string
		in           any
	}{
		{http.MethodDelete, "/v1/pages/blog/secrets/DB_PASSWORD", nil},
		{http.MethodPut, "/v1/pages/blog/secrets", map[string]any{"secrets": map[string]string{}}},
		{http.MethodPut, "/v1/pages/blog/secrets/DB", map[string]string{"value": "x"}},
	} {
		if rec := doJSON(t, s, tc.method, tc.path, tc.in); rec.Code != http.StatusBadRequest {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, rec.Code, rec.Body)
		}
	}
	if rec := doJSON(t, s, http.MethodPut, "/v1/pages/blog/secrets/DB_PASSWORD", map[string]string{"value": "rotated"}); rec.Code != http.StatusOK {
		t.Errorf("rotate the password: %d %s", rec.Code, rec.Body)
	}

	// An explicit empty list removes them.
	if code, body := post(map[string]any{"bindings": []any{}}); code != http.StatusOK || len(stored()) != 0 || strings.Contains(body, "bindings") {
		t.Fatalf("clear: %d %s, stored %+v", code, body, stored())
	}
}
