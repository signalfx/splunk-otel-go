// Copyright Splunk Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package splunkpgx provides instrumentation for the [github.com/jackc/pgx]
// package when using [database/sql].
//
// To use this package, replace any blank identified imports of the
// github.com/jackc/pgx package with an import of this package and
// use the splunksql.Open function as a replacement for any sql.Open function
// use. For example, if your code looks like this to start.
//
//	import (
//		"database/sql"
//		_ "github.com/jackc/pgx/v5/stdlib"
//	)
//	// ...
//	db, err := sql.Open("pgx", "postgres://localhost:5432/dbname")
//	// ...
//
// Update to this.
//
//	import (
//		_ "github.com/signalfx/splunk-otel-go/instrumentation/github.com/jackc/pgx/v5/splunkpgx"
//		"github.com/signalfx/splunk-otel-go/instrumentation/database/sql/splunksql"
//	)
//	// ...
//	db, err := splunksql.Open("pgx", "postgres://localhost:5432/dbname")
//	// ...
//
// Use [OpenDB] instead of splunksql.Open to configure the driver with
// options, for example [stdlib.OptionAfterConnect].
package splunkpgx

import (
	"database/sql"
	"net"
	"net/url"
	"strconv"
	"strings"

	pgx "github.com/jackc/pgx/v5"
	// Make sure to import this so the instrumented driver is registered.
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/signalfx/splunk-otel-go/instrumentation/database/sql/splunksql"
)

func init() { //nolint:gochecknoinits // register db driver
	splunksql.Register("pgx", splunksql.InstrumentationConfig{
		DBSystem:  splunksql.DBSystemPostgreSQL,
		DSNParser: DSNParser,
	})
}

// DSNParser parses the data source connection name for a connection to a
// Postgres database using the github.com/jackc/pgx client package.
func DSNParser(dataSourceName string) (splunksql.ConnectionConfig, error) {
	var connCfg splunksql.ConnectionConfig
	// ParseConfig defaults:
	//   host: OS specific unix path, `localhost` otherwise
	//   port: 5432
	//   user: OS user name
	c, err := pgx.ParseConfig(dataSourceName)
	if err != nil {
		return connCfg, err
	}

	return connectionConfig(c, dataSourceName), nil
}

// OpenDB opens a database for the provided configuration. It is the
// instrumented equivalent of [stdlib.OpenDB]: pgxOpts are passed on to
// [stdlib.GetConnector], so driver specific options like
// [stdlib.OptionAfterConnect] can be used, and opts configure the
// instrumentation.
//
// The attributes that describe the database are taken from config. The
// password is never added to them.
func OpenDB(config pgx.ConnConfig, pgxOpts []stdlib.OptionOpenDB, opts ...splunksql.Option) *sql.DB { //nolint: gocritic // Same signature as stdlib.OpenDB.
	connCfg := connectionConfig(&config, config.ConnString())
	// The caller options are applied last so they can override the settings
	// derived from config.
	opts = append([]splunksql.Option{
		splunksql.WithConnectionConfig(splunksql.DBSystemPostgreSQL, connCfg),
	}, opts...)
	return splunksql.OpenDB(stdlib.GetConnector(config, pgxOpts...), opts...)
}

// connectionConfig returns the connection settings of c. The dsn is the
// connection string c was parsed from, it may be empty.
func connectionConfig(c *pgx.ConnConfig, dsn string) splunksql.ConnectionConfig {
	var connCfg splunksql.ConnectionConfig
	connCfg.Name = c.Database
	connCfg.User = c.User
	if c.Host != "" {
		connCfg.Host = c.Host
	} else {
		connCfg.Host = "localhost"
	}
	if strings.HasPrefix(connCfg.Host, "/") {
		connCfg.NetTransport = splunksql.NetTransportPipe
		connCfg.NetSockFamily = splunksql.NetSockFamilyUnix
	} else {
		connCfg.NetTransport = splunksql.NetTransportTCP
		if ip := net.ParseIP(connCfg.Host); ip != nil {
			if ip.To4() != nil {
				connCfg.NetSockFamily = splunksql.NetSockFamilyInet
			} else {
				connCfg.NetSockFamily = splunksql.NetSockFamilyInet6
			}
		}
		if c.Port > 0 {
			connCfg.Port = int(c.Port)
		} else {
			connCfg.Port = 5432
		}
	}

	switch {
	case dsn == "":
		connCfg.ConnectionString = describe(&connCfg)
	case c.Password == "":
		connCfg.ConnectionString = dsn
	default:
		connCfg.ConnectionString = redactPassword(dsn)
	}

	return connCfg
}

// describe returns a keyword/value connection string for cfg. It is used when
// there is no data source name, for example if the configuration was not
// created with pgx.ParseConfig.
func describe(cfg *splunksql.ConnectionConfig) string {
	var parts []string
	add := func(key, val string) {
		if val != "" {
			parts = append(parts, key+"="+val)
		}
	}
	add("user", cfg.User)
	add("host", cfg.Host)
	if cfg.Port > 0 {
		add("port", strconv.Itoa(cfg.Port))
	}
	add("dbname", cfg.Name)
	return strings.Join(parts, " ")
}

// redactPassword returns the dsn with the password field removed.
func redactPassword(dsn string) string {
	if u, err := url.Parse(dsn); err == nil && u.Scheme != "" {
		if u.User != nil {
			u.User = url.User(u.User.Username())
		}
		return u.String()
	}

	parts := strings.Split(dsn, " ")
	width := 2
	for i := len(parts) - 1; i >= 0; i-- {
		vals := strings.SplitN(parts[i], "=", width)
		if len(vals) < width {
			continue
		}
		key := strings.Trim(vals[0], " \t\n\r\v\f")
		if key == "password" {
			parts = append(parts[:i], parts[i+1:]...)
		}
	}

	return strings.Join(parts, " ")
}
