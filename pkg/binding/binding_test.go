// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package binding

import (
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	env := map[string]string{"STAGE": "prod"}
	secret := map[string]string{"DB_PASSWORD": "hunter2-value", "SLASH": "leaky/value", "EMPTY": ""}
	db := Binding{Name: "DB", Type: TypeHyperdrive, Address: "db.internal:5432", Database: "site", User: "app", PasswordSecret: "DB_PASSWORD"}
	tcp := func(name, address string) Binding { return Binding{Name: name, Type: TypeTCP, Address: address} }
	with := func(change func(*Binding)) Binding { b := db; change(&b); return b }

	for _, tc := range []struct {
		name    string
		in      []Binding
		wantErr string // "" = valid
	}{
		{"none", nil, ""},
		{"every type", []Binding{db, tcp("CACHE", "10.0.0.7:6379"), {Name: "API", Type: TypeHTTP, Address: "[fd00::1]:80"}}, ""},
		{"bad name", []Binding{tcp("a-b", "h:1")}, "invalid binding name"},
		{"reserved name", []Binding{tcp("ASSETS", "h:1")}, "reserved"},
		{"duplicate", []Binding{tcp("A", "h:1"), tcp("A", "h:2")}, "defined twice"},
		{"env clash", []Binding{tcp("STAGE", "h:1")}, "env value"},
		{"secret clash", []Binding{tcp("DB_PASSWORD", "h:1")}, "a secret has the same name"},
		{"unknown type", []Binding{{Name: "A", Type: "kv", Address: "h:1"}}, `unknown type "kv"`},
		{"no port", []Binding{tcp("A", "host")}, "not host:port"},
		{"port zero", []Binding{tcp("A", "host:0")}, "invalid port"},
		{"port name", []Binding{tcp("A", "host:http")}, "invalid port"},
		{"no host", []Binding{tcp("A", ":80")}, "invalid host"},
		{"wildcard", []Binding{tcp("A", "*:80")}, "invalid host"},
		{"unix socket", []Binding{tcp("A", "unix:80")}, "invalid host"},
		{"path as host", []Binding{tcp("A", "/run/x:80")}, "invalid host"},
		{"no database", []Binding{with(func(b *Binding) { b.Database = "" })}, "required"},
		{"no user", []Binding{with(func(b *Binding) { b.User = "" })}, "required"},
		{"missing secret", []Binding{with(func(b *Binding) { b.PasswordSecret = "NOPE" })}, `no secret "NOPE"`},
		{"password that breaks the URL", []Binding{with(func(b *Binding) { b.PasswordSecret = "SLASH" })}, `secret "SLASH" must consist`},
		{"empty password", []Binding{with(func(b *Binding) { b.PasswordSecret = "EMPTY" })}, `secret "EMPTY" must consist`},
		{"user that breaks the URL", []Binding{with(func(b *Binding) { b.User = "a@b" })}, "the user must consist"},
		{"tcp with database fields", []Binding{with(func(b *Binding) { b.Type = TypeTCP })}, "only an address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(tc.in, env, secret)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
			case err != nil && strings.Contains(err.Error(), "leaky"):
				t.Fatalf("the error quotes a secret: %v", err)
			}
		})
	}
}
