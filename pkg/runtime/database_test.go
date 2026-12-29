// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package runtime

import (
	"strings"
	"testing"
)

func TestParseDatabaseSecret(t *testing.T) {
	cases := []struct {
		name, key, value string
		want             Database
		ok               bool
		errPart          string
	}{
		{name: "full", key: "HYPERDRIVE_DB", value: "postgres://app:p%40ss@db.internal:6432/site?sslmode=disable",
			want: Database{"DB", "db.internal:6432", "site", "app", "p@ss"}, ok: true},
		{name: "default port", key: "HYPERDRIVE_DB", value: "postgresql://app:x@10.0.0.7/site",
			want: Database{"DB", "10.0.0.7:5432", "site", "app", "x"}, ok: true},
		{name: "ipv6", key: "HYPERDRIVE_DB", value: "postgres://app:x@[fd00::1]:5432/site",
			want: Database{"DB", "[fd00::1]:5432", "site", "app", "x"}, ok: true},
		{name: "other secret", key: "TOKEN", value: "postgres://app:x@h/site"},
		{name: "no binding name", key: "HYPERDRIVE_", value: "postgres://app:x@h/site", ok: true, errPart: "binding name"},
		{name: "not a url", key: "HYPERDRIVE_DB", value: "leaky-value", ok: true, errPart: "postgres://"},
		{name: "unparsable", key: "HYPERDRIVE_DB", value: "postgres://app:leaky-value@h:port/site", ok: true, errPart: "postgres://"},
		{name: "no database", key: "HYPERDRIVE_DB", value: "postgres://app:leaky-value@h", ok: true, errPart: "required"},
		{name: "no user", key: "HYPERDRIVE_DB", value: "postgres://h/site", ok: true, errPart: "required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := ParseDatabaseSecret(tc.key, tc.value)
			if ok != tc.ok || got != tc.want {
				t.Errorf("got %+v, ok %v; want %+v, ok %v", got, ok, tc.want, tc.ok)
			}
			if tc.errPart == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.errPart) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.errPart)
			}
			if strings.Contains(err.Error(), "leaky-value") {
				t.Errorf("error quotes the secret: %v", err)
			}
		})
	}
}
