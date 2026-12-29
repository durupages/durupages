// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package shim

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"slices"
	"testing"

	"github.com/durupages/durupages/pkg/runtime"
	"github.com/durupages/durupages/pkg/usage"
)

func TestRedactStringTable(t *testing.T) {
	secret := "supersecretvalue"
	r := newRedactor(map[string]string{
		"TOKEN": secret,
		"SHORT": "abc", // below minSecretLen, ignored
	})

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"raw", "prefix " + secret + " suffix", "prefix [REDACTED:TOKEN] suffix"},
		{"url-encoded", "x=" + url.QueryEscape(secret), "x=[REDACTED:TOKEN]"},
		{"base64-std", base64.StdEncoding.EncodeToString([]byte(secret)), "[REDACTED:TOKEN]"},
		{"base64-raw", base64.RawStdEncoding.EncodeToString([]byte(secret)), "[REDACTED:TOKEN]"},
		{"no-match", "nothing here", "nothing here"},
		{"short-secret-ignored", "value abc here", "value abc here"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := r.redactString(tc.in); got != tc.want {
				t.Errorf("redactString(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// A page logs the connection string workerd gives it, whose host differs from
// the stored Secret.
func TestRedactDatabasePassword(t *testing.T) {
	r := newRedactor(map[string]string{"HYPERDRIVE_DB": "postgres://app:p%40ss$word@10.0.0.7:5432/site"})
	for _, password := range []string{"p@ss$word", "p%40ss$word", "p%40ss%24word"} {
		got := r.redactString("postgres://app:" + password + "@abc.hyperdrive.local:5432/site")
		want := "postgres://app:[REDACTED:HYPERDRIVE_DB]@abc.hyperdrive.local:5432/site"
		if got != want {
			t.Errorf("password %q: got %q, want %q", password, got, want)
		}
	}
}

// Pages sharing a pod name their Secrets independently, and a superseded
// deployment still finishes the requests it was serving when it was replaced.
func TestRedactorCoversEveryLoadedDeployment(t *testing.T) {
	const db = "postgres://app:%s@10.0.0.7:5432/site"
	s := &Shim{
		active: map[string]string{"a": "a2", "b": "b1"},
		deployments: map[string]*deployment{
			"a1": {pageID: "a", secret: map[string]string{"TOKEN": "token-of-a-before"}},
			"a2": {pageID: "a", secret: map[string]string{"TOKEN": "token-of-a", "HYPERDRIVE_DB": fmt.Sprintf(db, "password-a")}},
			"b1": {pageID: "b", secret: map[string]string{"TOKEN": "token-of-b", "HYPERDRIVE_DB": fmt.Sprintf(db, "password-b")}},
		},
	}
	s.rebuildRedactorLocked()
	for value, want := range map[string]string{
		"token-of-a":        "[REDACTED:TOKEN]",
		"token-of-b":        "[REDACTED:TOKEN]",
		"token-of-a-before": "[REDACTED:TOKEN]",
		"password-a":        "[REDACTED:HYPERDRIVE_DB]",
		"password-b":        "[REDACTED:HYPERDRIVE_DB]",
	} {
		if got := s.redactor.Load().redactString(value); got != want {
			t.Errorf("%s: got %q, want %q", value, got, want)
		}
	}
}

// The engine's own output is redacted as well, from the moment it starts.
func TestEngineOutputIsRedactedDuringLaunch(t *testing.T) {
	h, hub := newHarness(t, harnessOpts{})
	hub.set("acme", "blog", "dep1", buildBundleTar(t, bundleSpec{tenant: "acme", page: "blog", dep: "dep1",
		secret: map[string]string{"TOKEN": "supersecretvalue", "KEY": "-----BEGIN KEY-----\nc2VjcmV0LWtleQ\n-----END KEY-----\n"}}))
	var got []string
	h.rt.onLaunch = func(spec runtime.InstanceSpec) {
		got = append(got, spec.RedactOutput("token supersecretvalue"), spec.RedactOutput("c2VjcmV0LWtleQ"))
	}
	h.proxyRequest("blog", "dep1", "req-1")
	want := []string{"token [REDACTED:TOKEN]", "[REDACTED:KEY]"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRedactHeadersTable(t *testing.T) {
	secret := "supersecretvalue"
	r := newRedactor(map[string]string{"TOKEN": secret})

	headers := map[string]string{
		"Authorization": "Bearer xyz",
		"Cookie":        "session=1",
		"Set-Cookie":    "a=b",
		"X-Api-Key":     "k",
		"User-Agent":    "curl/8 " + secret,
		"Content-Type":  "application/json",
	}
	r.redactHeaders(headers)

	wantRedacted := []string{"Authorization", "Cookie", "Set-Cookie", "X-Api-Key"}
	for _, name := range wantRedacted {
		if headers[name] != "[REDACTED]" {
			t.Errorf("%s = %q, want [REDACTED]", name, headers[name])
		}
	}
	if headers["User-Agent"] != "curl/8 [REDACTED:TOKEN]" {
		t.Errorf("User-Agent = %q, secret not redacted from value", headers["User-Agent"])
	}
	if headers["Content-Type"] != "application/json" {
		t.Errorf("Content-Type unexpectedly modified: %q", headers["Content-Type"])
	}
}

func TestRedactApply(t *testing.T) {
	secret := "supersecretvalue"
	r := newRedactor(map[string]string{"TOKEN": secret})
	u := usage.RequestUsage{
		Event: usage.Event{
			Request: usage.RequestInfo{Headers: map[string]string{"Authorization": "Bearer t"}},
		},
		Logs:       []usage.LogEntry{{Message: "leak " + secret}},
		Exceptions: []usage.Exception{{Message: "boom " + secret, Stack: "at " + secret}},
	}
	r.apply(&u)
	if u.Logs[0].Message != "leak [REDACTED:TOKEN]" {
		t.Errorf("log = %q", u.Logs[0].Message)
	}
	if u.Exceptions[0].Message != "boom [REDACTED:TOKEN]" || u.Exceptions[0].Stack != "at [REDACTED:TOKEN]" {
		t.Errorf("exception = %+v", u.Exceptions[0])
	}
	if u.Event.Request.Headers["Authorization"] != "[REDACTED]" {
		t.Errorf("header not redacted: %q", u.Event.Request.Headers["Authorization"])
	}
}
