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

package splunkpgx_test

import (
	"context"
	"errors"
	"testing"

	pgx "github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/signalfx/splunk-otel-go/instrumentation/database/sql/splunksql"
	"github.com/signalfx/splunk-otel-go/instrumentation/github.com/jackc/pgx/v5/splunkpgx"
)

func TestDSNParser(t *testing.T) {
	testcases := []struct {
		name    string
		dsn     string
		connCfg splunksql.ConnectionConfig
		errStr  string
	}{
		{
			name:   "invalid dsn",
			dsn:    "invalid dsn",
			errStr: "cannot parse `invalid dsn`: failed to parse as keyword/value (invalid keyword/value)",
		},
		{
			name: "url: tcp address",
			dsn:  "postgres://user:password@localhost:8080/testdb",
			connCfg: splunksql.ConnectionConfig{
				Name:             "testdb",
				ConnectionString: "postgres://user@localhost:8080/testdb",
				User:             "user",
				Host:             "localhost",
				Port:             8080,
				NetTransport:     splunksql.NetTransportTCP,
			},
		},
		{
			name: "params: unix socket",
			dsn:  "user=user password=password host=/tmp/pgdb dbname=testdb",
			connCfg: splunksql.ConnectionConfig{
				Name:             "testdb",
				ConnectionString: "user=user host=/tmp/pgdb dbname=testdb",
				User:             "user",
				Host:             "/tmp/pgdb",
				NetTransport:     splunksql.NetTransportPipe,
				NetSockFamily:    splunksql.NetSockFamilyUnix,
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := splunkpgx.DSNParser(tc.dsn)
			if tc.errStr != "" {
				assert.EqualError(t, err, tc.errStr)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.connCfg, got)
		})
	}
}

func TestOpenDB(t *testing.T) {
	tests := []struct {
		name     string
		prepare  func(*pgx.ConnConfig)
		wantPool string
	}{
		{
			name:     "url",
			wantPool: "postgres://user@localhost:8080/testdb",
		},
		{
			name: "no connection string",
			prepare: func(c *pgx.ConnConfig) {
				// Mimic a configuration that was not created with
				// pgx.ParseConfig.
				*c = pgx.ConnConfig{Config: c.Config}
			},
			wantPool: "user=user host=localhost port=8080 dbname=testdb",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := pgx.ParseConfig("postgres://user:password@localhost:8080/testdb")
			require.NoError(t, err)
			if tc.prepare != nil {
				tc.prepare(cfg)
			}

			ctx := context.Background()
			reader := metric.NewManualReader()
			mp := metric.NewMeterProvider(metric.WithReader(reader))
			defer func() { assert.NoError(t, mp.Shutdown(ctx)) }()

			// Failing before the connection is made keeps the test
			// independent of a running database and shows that the pgx
			// options reach the connector.
			errBeforeConnect := errors.New("before connect")
			db := splunkpgx.OpenDB(
				*cfg,
				[]stdlib.OptionOpenDB{
					stdlib.OptionBeforeConnect(func(context.Context, *pgx.ConnConfig) error {
						return errBeforeConnect
					}),
				},
				splunksql.WithMeterProvider(mp),
			)
			defer func() { assert.NoError(t, db.Close()) }()
			require.ErrorIs(t, db.PingContext(ctx), errBeforeConnect)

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
				// The pool name is the sanitized connection string, so it
				// shows how the connection was described.
				assert.Equal(t, attribute.NewSet(attribute.String("pool.name", tc.wantPool)), sum.DataPoints[0].Attributes)
				checked++
			}
			assert.Equal(t, 1, checked)
		})
	}
}
