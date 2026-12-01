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

package splunksql

import (
	"context"
	"database/sql/driver"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/signalfx/splunk-otel-go/instrumentation/database/sql/splunksql/internal/moniker"
	"github.com/signalfx/splunk-otel-go/instrumentation/internal"
)

// instrumentationName is the instrumentation library identifier for a Tracer.
const instrumentationName = "github.com/signalfx/splunk-otel-go/instrumentation/database/sql/splunksql"

// config contains configuration options.
type config struct {
	*internal.Config

	DBSystemName     string
	DBName           string
	ConnectionString string
}

func newConfig(options ...Option) config {
	c := config{
		Config: internal.NewConfig(
			instrumentationName,
			internal.OptionFunc(
				func(c *internal.Config) {
					c.Version = Version()
					c.DefaultStartOpts = []trace.SpanStartOption{
						// From the specification: span kind MUST always be CLIENT.
						trace.WithSpanKind(trace.SpanKindClient),
					}
				},
			),
		),
	}

	for _, o := range options {
		if o != nil {
			o.apply(&c)
		}
	}

	return c
}

// withSpan wraps the function f with a span.
func (c config) withSpan(ctx context.Context, m moniker.Span, f func(context.Context) error, opts ...trace.SpanStartOption) error {
	return c.WithSpan(ctx, c.spanName(m), f, opts...)
}

// withFastPathSpan preserves ErrSkip for database/sql without reporting its
// expected fallback as an error. Only connection Exec and Query support it.
func (c config) withFastPathSpan(ctx context.Context, m moniker.Span, f func(context.Context) error, opts ...trace.SpanStartOption) error {
	var callErr error
	err := c.withSpan(ctx, m, func(ctx context.Context) error {
		callErr = f(ctx)
		if callErr == driver.ErrSkip {
			return nil
		}
		return callErr
	}, opts...)
	if err != nil {
		return err
	}
	return callErr
}

// spanName returns the OpenTelemetry compliant span name.
func (c config) spanName(m moniker.Span) string {
	// From the OpenTelemetry semantic conventions
	// (https://github.com/open-telemetry/opentelemetry-specification/blob/v1.6.1/specification/trace/semantic_conventions/database.md):
	//
	// > The **span name** SHOULD be set to a low cardinality value representing the statement executed on the database.
	// > It MAY be a stored procedure name (without arguments), DB statement without variable arguments, operation name, etc.
	// > Since SQL statements may have very high cardinality even without arguments, SQL spans SHOULD be named the
	// > following way, unless the statement is known to be of low cardinality:
	// > `<db.operation> <db.name>.<db.sql.table>`, provided that `db.operation` and `db.sql.table` are available.
	// > If `db.sql.table` is not available due to its semantics, the span SHOULD be named `<db.operation> <db.name>`.
	// > It is not recommended to attempt any client-side parsing of `db.statement` just to get these properties,
	// > they should only be used if the library being instrumented already provides them.
	// > When it's otherwise impossible to get any meaningful span name, `db.name` or the tech-specific database name MAY be used.
	//
	// The database/sql package does not provide the database operation nor
	// the SQL table the operation is being performed on during a call. It
	// would require client-side parsing of the statement to determine these
	// properties. Therefore, the database name is used if it is known.
	if c.DBName != "" {
		return c.DBName
	}

	// The database name is not known. Fallback to the known client-side
	// operation being performed. This will comply with the low cardinality
	// recommendation of the specification.
	return m.String()
}

// Option applies options to a tracing configuration.
type Option interface {
	apply(*config)
}

type optionConv struct {
	iOpt internal.Option
}

func (o optionConv) apply(c *config) {
	o.iOpt.Apply(c.Config)
}

type optionFunc func(*config)

func (o optionFunc) apply(c *config) {
	o(c)
}

// WithTracerProvider returns an Option that sets the TracerProvider used with
// this instrumentation library.
func WithTracerProvider(tp trace.TracerProvider) Option {
	return optionConv{iOpt: internal.WithTracerProvider(tp)}
}

// WithMeterProvider returns an Option that sets the MeterProvider used with
// this instrumentation library.
func WithMeterProvider(mp metric.MeterProvider) Option {
	return optionConv{iOpt: internal.WithMeterProvider(mp)}
}

// WithAttributes returns an Option that appends attr to the attributes set
// for every span created with this instrumentation library.
func WithAttributes(attr []attribute.KeyValue) Option {
	return optionConv{iOpt: internal.WithAttributes(attr)}
}

// withRegistrationConfig returns an Option that sets database attributes
// required and recommended by the OpenTelemetry semantic conventions based on
// the information instrumentation registered.
func withRegistrationConfig(driverName, dataSourceName string) Option {
	regCfg := retrieve(driverName)

	var (
		connCfg ConnectionConfig
		err     error
	)
	if regCfg.DSNParser != nil {
		connCfg, err = regCfg.DSNParser(dataSourceName)
		if err != nil {
			otel.Handle(err)
		}
	} else {
		// Fallback. This is a best effort attempt if we do not know how to
		// explicitly parse the DSN.
		connCfg, _ = urlDSNParse(dataSourceName)
	}

	return WithConnectionConfig(regCfg.DBSystem, connCfg)
}

// WithConnectionConfig returns an Option that describes the database that is
// being accessed. The database system and the connection settings are used to
// set the attributes required and recommended by the OpenTelemetry semantic
// conventions on every span.
//
// This is mostly useful with [OpenDB], because a [driver.Connector] does not
// carry a data source name that could be parsed. The connection string of cfg
// must not contain any credentials.
func WithConnectionConfig(system DBSystem, cfg ConnectionConfig) Option { //nolint: gocritic // Mirrors the type used by DSNParser, pass it by value.
	attrs, err := cfg.Attributes()
	if err != nil {
		otel.Handle(err)
	}
	attrs = append(attrs, system.Attribute())

	return optionFunc(func(c *config) {
		c.DBSystemName = system.Attribute().Value.AsString()
		c.DBName = cfg.Name
		c.ConnectionString = cfg.ConnectionString
		c.DefaultStartOpts = append(c.DefaultStartOpts, trace.WithAttributes(attrs...))
	})
}

// ConnectionConfig are the relevant settings parsed from a database
// connection.
type ConnectionConfig struct {
	// Name of the database being accessed.
	Name string
	// ConnectionString is the sanitized connection string (all credentials
	// have been redacted) used to connect to the database.
	ConnectionString string
	// User is the username used to access the database.
	User string
	// Host is the IP or hostname of the database.
	Host string
	// Port is the port the database is lisening on.
	Port int
	// NetTransport is the transport protocol used to connect to the database.
	NetTransport NetTransport
	// NetSockFamily is the protocol address family used for communication to
	// the database.
	NetSockFamily NetSockFamily
}

// Attributes returns the connection settings as attributes compliant with
// OpenTelemetry semantic coventions. If the settings do not conform to
// OpenTelemetry requirements an error is returned with a partial list of
// attributes that do conform.
func (c ConnectionConfig) Attributes() ([]attribute.KeyValue, error) { //nolint: gocritic // This is short lived, pass the type.
	var attrs []attribute.KeyValue
	var errs []string
	if c.Name != "" {
		attrs = append(attrs, semconv.DBNameKey.String(c.Name))
	}
	if c.ConnectionString != "" {
		attrs = append(attrs, semconv.DBConnectionStringKey.String(c.ConnectionString))
	}
	if c.User != "" {
		attrs = append(attrs, semconv.DBUserKey.String(c.User))
	}
	if c.Host != "" {
		if ip := net.ParseIP(c.Host); ip != nil {
			attrs = append(attrs, semconv.NetSockPeerAddrKey.String(ip.String()))
			if c.Port > 0 {
				attrs = append(attrs, semconv.NetSockPeerPortKey.Int(c.Port))
			}
		} else {
			attrs = append(attrs, semconv.NetPeerNameKey.String(c.Host))
			if c.Port > 0 {
				attrs = append(attrs, semconv.NetPeerPortKey.Int(c.Port))
			}
		}
	} else {
		errs = append(errs, "missing required peer IP or hostname")
	}
	attrs = append(attrs, c.NetTransport.Attribute())
	if a := c.NetSockFamily.Attribute(); a.Key.Defined() {
		attrs = append(attrs, a)
	}

	var err error
	if len(errs) > 0 {
		err = fmt.Errorf("invalid connection config: %s", strings.Join(errs, ", "))
	}
	return attrs, err
}

func urlDSNParse(dataSourceName string) (ConnectionConfig, error) {
	var connCfg ConnectionConfig
	u, err := url.Parse(dataSourceName)
	if err != nil {
		return connCfg, err
	}

	connCfg.Host = u.Hostname()
	if p, err := strconv.Atoi(u.Port()); err == nil {
		connCfg.Port = p
	}

	if u.User != nil {
		connCfg.User = u.User.Username()
		if _, ok := u.User.Password(); ok {
			// Redact password.
			u.User = url.User(u.User.Username())
		}
	}

	connCfg.ConnectionString = u.String()

	return connCfg, nil
}

// DSNParser processes a driver-specific data source name into
// connection-level attributes conforming with the OpenTelemetry semantic
// conventions.
type DSNParser func(dataSourceName string) (ConnectionConfig, error)

// InstrumentationConfig is the setup configuration for the instrumentation of
// a database driver.
type InstrumentationConfig struct {
	// DBSystem is the database system being registered.
	DBSystem  DBSystem
	DSNParser DSNParser
}
