// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

// Package binding defines the connections a page may be given to servers on the
// private network. A page's own fetch() and connect() are refused there, so a
// binding is the only way in, and it leads to exactly one address.
//
// To add a type: a constant, its rules in validate, and how the runtime renders
// it (workerdruntime.bindingValue).
package binding

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
)

// Binding types.
const (
	// TypeHyperdrive is a PostgreSQL server, exposed with the interface of a
	// Cloudflare Hyperdrive binding (env.X.connectionString, host, port, user,
	// password, database). It does not pool connections.
	TypeHyperdrive = "hyperdrive"
	// TypeTCP exposes env.X.connect() to a server speaking any TCP protocol.
	TypeTCP = "tcp"
	// TypeHTTP exposes env.X.fetch() to a plain HTTP server.
	TypeHTTP = "http"
)

// Reserved is the binding every page has for its static files.
const Reserved = "ASSETS"

// Binding is one connection. It never holds a credential, only the name of the
// Secret that does: addresses are readable in the admin API, and being allowed
// to change a Secret must not be enough to change where a page connects.
type Binding struct {
	Name string `json:"name"` // name on env
	Type string `json:"type"`
	// Address is host:port. The host may be a DNS name.
	Address string `json:"address"`

	// The rest is for TypeHyperdrive.
	Database       string `json:"database,omitempty"`
	User           string `json:"user,omitempty"`
	PasswordSecret string `json:"passwordSecret,omitempty"`
}

var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,255}$`)

// Validate checks a page's bindings together with the Env and Secret they share
// names with. Its errors never contain a Secret value.
func Validate(bindings []Binding, env, secret map[string]string) error {
	seen := make(map[string]bool, len(bindings))
	for _, b := range bindings {
		if !identifier.MatchString(b.Name) {
			return fmt.Errorf("invalid binding name %q", b.Name)
		}
		_, inEnv := env[b.Name]
		_, inSecret := secret[b.Name]
		switch {
		case b.Name == Reserved:
			return fmt.Errorf("binding %q: the name is reserved", b.Name)
		case seen[b.Name]:
			return fmt.Errorf("binding %q is defined twice", b.Name)
		case inEnv:
			return fmt.Errorf("binding %q: an env value has the same name", b.Name)
		case inSecret:
			return fmt.Errorf("binding %q: a secret has the same name", b.Name)
		}
		seen[b.Name] = true
		if err := b.validate(secret); err != nil {
			return fmt.Errorf("binding %q: %w", b.Name, err)
		}
	}
	return nil
}

func (b Binding) validate(secret map[string]string) error {
	if err := validateAddress(b.Address); err != nil {
		return err
	}
	switch b.Type {
	case TypeHyperdrive:
		if b.Database == "" || b.User == "" || b.PasswordSecret == "" {
			return errors.New("database, user and passwordSecret are required")
		}
		password, ok := secret[b.PasswordSecret]
		if !ok {
			return fmt.Errorf("the page has no secret %q", b.PasswordSecret)
		}
		for what, value := range map[string]string{
			"the database name": b.Database, "the user": b.User, "secret " + strconv.Quote(b.PasswordSecret): password,
		} {
			if !urlSafe.MatchString(value) {
				return fmt.Errorf("%s must consist of letters, digits and -._~!$&'()*+,;= to fit in a connection string", what)
			}
		}
	case TypeTCP, TypeHTTP:
		if b.Database != "" || b.User != "" || b.PasswordSecret != "" {
			return fmt.Errorf("type %q takes only an address", b.Type)
		}
	default:
		return fmt.Errorf("unknown type %q", b.Type)
	}
	return nil
}

// urlSafe matches what may appear in a URL as it is. workerd builds
// connectionString without escaping, so any other character would break it.
var urlSafe = regexp.MustCompile(`^[A-Za-z0-9._~!$&'()*+,;=-]+$`)

var hostname = regexp.MustCompile(`^[A-Za-z0-9_]([A-Za-z0-9_.-]*[A-Za-z0-9_])?$`)

func validateAddress(address string) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("address %q is not host:port", address)
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return fmt.Errorf("address %q has an invalid port", address)
	}
	if net.ParseIP(host) == nil && !hostname.MatchString(host) {
		return fmt.Errorf("address %q has an invalid host", address)
	}
	switch host {
	case "unix", "unix-abstract", "vsock":
		// workerd reads these as a scheme, not as a host.
		return fmt.Errorf("address %q has an invalid host", address)
	}
	return nil
}
