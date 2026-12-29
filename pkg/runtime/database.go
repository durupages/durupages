// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package runtime

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// DatabaseSecretPrefix marks a page Secret that holds a PostgreSQL URL.
// HYPERDRIVE_DB=postgres://user:pass@host:5432/name is not exposed as text but
// as env.DB, which has Cloudflare's Hyperdrive interface (connectionString,
// host, port, user, password, database). The page can connect to that server
// and still to nothing else on a private network.
//
// Only Secrets are considered: an Env value is readable through the admin API,
// and the URL carries a password.
const DatabaseSecretPrefix = "HYPERDRIVE_"

// Database is a PostgreSQL server a page may connect to.
type Database struct {
	Binding  string // name on env
	Address  string // host:port
	Name     string
	User     string
	Password string
}

// ParseDatabaseSecret interprets one Secret. ok is false when key does not mark
// a database. Errors never quote the value, because it contains a password.
func ParseDatabaseSecret(key, value string) (db Database, ok bool, err error) {
	binding, ok := strings.CutPrefix(key, DatabaseSecretPrefix)
	if !ok {
		return Database{}, false, nil
	}
	if binding == "" {
		return Database{}, true, fmt.Errorf("secret %q: missing binding name after %q", key, DatabaseSecretPrefix)
	}
	u, perr := url.Parse(value)
	if perr != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return Database{}, true, fmt.Errorf("secret %q: not a postgres:// URL", key)
	}
	name := strings.TrimPrefix(u.Path, "/")
	if u.Hostname() == "" || u.User.Username() == "" || name == "" {
		return Database{}, true, fmt.Errorf("secret %q: host, user and database name are required", key)
	}
	port := u.Port()
	if port == "" {
		port = "5432"
	}
	password, _ := u.User.Password()
	return Database{
		Binding:  binding,
		Address:  net.JoinHostPort(u.Hostname(), port),
		Name:     name,
		User:     u.User.Username(),
		Password: password,
	}, true, nil
}
