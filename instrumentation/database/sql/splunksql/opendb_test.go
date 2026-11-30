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

package splunksql_test

import (
	"context"
	"database/sql/driver"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/signalfx/splunk-otel-go/instrumentation/database/sql/splunksql"
)

const mockDBName = "testDB"

// closableConnector records how often it was closed.
type closableConnector struct {
	driver.Connector

	closed int
}

func (c *closableConnector) Close() error {
	c.closed++
	return nil
}

func newConnectorFixture(t *testing.T) driver.Connector {
	t.Helper()
	d, ok := newFullMockDriver().(driver.DriverContext)
	require.True(t, ok)
	c, err := d.OpenConnector("")
	require.NoError(t, err)
	return c
}

func TestOpenDBTraces(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	defer func() { assert.NoError(t, tp.Shutdown(context.Background())) }()

	db := splunksql.OpenDB(
		newConnectorFixture(t),
		splunksql.WithTracerProvider(tp),
		splunksql.WithConnectionConfig(splunksql.DBSystemPostgreSQL, splunksql.ConnectionConfig{
			Name:             "orders",
			ConnectionString: "postgres://frank@localhost:5432/orders",
			User:             "frank",
			Host:             "localhost",
			Port:             5432,
			NetTransport:     splunksql.NetTransportTCP,
		}),
	)
	defer func() { assert.NoError(t, db.Close()) }()

	_, err := db.ExecContext(context.Background(), "SELECT 1")
	require.NoError(t, err)

	var found bool
	for _, s := range sr.Ended() {
		if s.SpanKind() != trace.SpanKindClient {
			continue
		}
		if s.Name() != "orders" {
			continue
		}
		found = true
		attrs := s.Attributes()
		assert.Contains(t, attrs, semconv.DBSystemPostgreSQL)
		assert.Contains(t, attrs, semconv.DBNameKey.String("orders"))
		assert.Contains(t, attrs, semconv.DBConnectionStringKey.String("postgres://frank@localhost:5432/orders"))
		assert.Contains(t, attrs, semconv.DBUserKey.String("frank"))
		assert.Contains(t, attrs, semconv.NetPeerNameKey.String("localhost"))
		assert.Contains(t, attrs, semconv.NetPeerPortKey.Int(5432))
	}
	assert.True(t, found, "no span for the executed statement")
}

func TestOpenDBWithoutConnectionConfig(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	defer func() { assert.NoError(t, tp.Shutdown(context.Background())) }()

	db := splunksql.OpenDB(newConnectorFixture(t), splunksql.WithTracerProvider(tp))
	defer func() { assert.NoError(t, db.Close()) }()

	require.NoError(t, db.PingContext(context.Background()))
	spans := sr.Ended()
	require.NotEmpty(t, spans)
	for _, s := range spans {
		assert.Equal(t, trace.SpanKindClient, s.SpanKind())
	}
}

func TestOpenDBClosesConnector(t *testing.T) {
	c := &closableConnector{Connector: newConnectorFixture(t)}
	db := splunksql.OpenDB(c)
	require.NoError(t, db.PingContext(context.Background()))
	require.NoError(t, db.Close())
	assert.Equal(t, 1, c.closed)
}

func TestOpenDBMetrics(t *testing.T) {
	tests := []struct {
		name     string
		opts     []splunksql.Option
		wantPool string
	}{
		{
			name: "connection string",
			opts: []splunksql.Option{splunksql.WithConnectionConfig(
				splunksql.DBSystemPostgreSQL,
				splunksql.ConnectionConfig{Host: mockDBHost, ConnectionString: mockDBConnectionString, Name: mockDBName},
			)},
			wantPool: mockDBConnectionString,
		},
		{
			name: "database name",
			opts: []splunksql.Option{splunksql.WithConnectionConfig(
				splunksql.DBSystemMySQL,
				splunksql.ConnectionConfig{Host: mockDBHost, Name: mockDBName},
			)},
			wantPool: mockDBName,
		},
		{
			name:     "database system",
			wantPool: "other_sql",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			reader := metric.NewManualReader()
			mp := metric.NewMeterProvider(metric.WithReader(reader))
			defer func() { assert.NoError(t, mp.Shutdown(ctx)) }()

			opts := append([]splunksql.Option{splunksql.WithMeterProvider(mp)}, tc.opts...)
			db := splunksql.OpenDB(newConnectorFixture(t), opts...)
			defer func() { assert.NoError(t, db.Close()) }()
			require.NoError(t, db.PingContext(ctx))

			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(ctx, &rm))
			require.Len(t, rm.ScopeMetrics, 1)
			var checked int
			for _, m := range rm.ScopeMetrics[0].Metrics {
				if m.Name != "db.client.connections.max" {
					continue
				}
				sum, ok := m.Data.(metricdata.Sum[int64])
				require.True(t, ok)
				require.Len(t, sum.DataPoints, 1)
				assert.Equal(t, attribute.NewSet(attribute.String("pool.name", tc.wantPool)), sum.DataPoints[0].Attributes)
				checked++
			}
			assert.Equal(t, 1, checked)
		})
	}
}

func TestOpenDBStopsMetricsOnClose(t *testing.T) {
	ctx := context.Background()
	reader := metric.NewManualReader()
	mp := metric.NewMeterProvider(metric.WithReader(reader))
	defer func() { assert.NoError(t, mp.Shutdown(ctx)) }()

	db := splunksql.OpenDB(newConnectorFixture(t), splunksql.WithMeterProvider(mp))
	require.NoError(t, db.Close())

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
				assert.Empty(t, sum.DataPoints, m.Name)
			}
		}
	}
}
