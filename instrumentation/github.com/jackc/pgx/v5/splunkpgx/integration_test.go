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
	"database/sql"
	"flag"
	"fmt"
	"log"
	"net/netip"
	"os"
	"testing"
	"time"

	pgx "github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/moby/moby/api/types/network"
	"github.com/ory/dockertest/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"

	"github.com/signalfx/splunk-otel-go/instrumentation/database/sql/splunksql"
	"github.com/signalfx/splunk-otel-go/instrumentation/github.com/jackc/pgx/v5/splunkpgx"
)

const (
	user   = "testuser"
	pass   = "testuser-password"
	host   = "localhost"
	port   = 5432
	dbName = "testdb"

	createStmt = "CREATE TABLE IF NOT EXISTS squareNum (number integer, squareNumber integer);"
	queryStmt  = "SELECT squareNumber FROM squareNum WHERE number=$1;"
	insertStmt = "INSERT INTO squareNum(number, squareNumber) VALUES($1, $2);"
)

var (
	dsn          = fmt.Sprintf("postgresql://%s:%s@%s:%d/%s", user, pass, host, port, dbName)
	dsnSanitized = fmt.Sprintf("postgresql://%s@%s:%d/%s", user, host, port, dbName)
)

func newFixtures(t *testing.T) (*tracetest.SpanRecorder, *trace.TracerProvider, *sql.DB) {
	sr := tracetest.NewSpanRecorder()
	tp := trace.NewTracerProvider(trace.WithSpanProcessor(sr))
	db, err := splunksql.Open("pgx", dsn, splunksql.WithTracerProvider(tp))
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, db.Close())
		assert.NoError(t, tp.Shutdown(context.Background()))
	})
	return sr, tp, db
}

func TestNoContextSpans(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping running heavy integration test in short mode.")
	}

	sr, _, db := newFixtures(t)

	require.NoError(t, db.Ping())

	_, err := db.Exec(createStmt)
	require.NoError(t, err)

	tx, err := db.Begin()
	require.NoError(t, err)
	stmtIns, err := tx.Prepare(insertStmt)
	t.Cleanup(func() { assert.NoError(t, stmtIns.Close()) })
	require.NoError(t, err)
	for i := 0; i < 25; i++ {
		_, err = stmtIns.Exec(i, (i * i))
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())

	var sqNum int
	stmtOut, err := db.Prepare(queryStmt)
	t.Cleanup(func() { assert.NoError(t, stmtOut.Close()) })
	require.NoError(t, err)
	require.NoError(t, stmtOut.QueryRow(13).Scan(&sqNum))
	assert.Equal(t, 13*13, sqNum, "failed to query square of 13")

	// Directly do the query.
	require.NoError(t, db.QueryRow(queryStmt, 1).Scan(&sqNum))
	assert.Equal(t, 1, sqNum, "failed to query square of 1")

	// How the DB ensures connections means the number of spans cannot be
	// tested for equality, but we can ensure that each of the operations
	// performed above is represented with at least one span.
	assert.GreaterOrEqual(t, len(sr.Ended()), 33)
	for _, span := range sr.Ended() {
		assertSpanBaseAttrs(t, span)
	}
}

func TestContextSpans(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping running heavy integration test in short mode.")
	}

	sr, tp, db := newFixtures(t)
	// The TracerProvider that created the span in the passed context will be
	// used to create all the other spans. Make sure to use the TracerProvider
	// with the registered SpanRecorder.
	ctx, parent := tp.Tracer("").Start(context.Background(), "parent")

	require.NoError(t, db.PingContext(ctx))

	_, err := db.ExecContext(ctx, createStmt)
	require.NoError(t, err)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	stmtIns, err := tx.PrepareContext(ctx, insertStmt)
	t.Cleanup(func() { assert.NoError(t, stmtIns.Close()) })
	require.NoError(t, err)
	for i := 0; i < 25; i++ {
		_, err = stmtIns.ExecContext(ctx, i, (i * i))
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())

	var sqNum int
	stmtOut, err := db.PrepareContext(ctx, queryStmt)
	t.Cleanup(func() { assert.NoError(t, stmtOut.Close()) })
	require.NoError(t, err)
	require.NoError(t, stmtOut.QueryRowContext(ctx, 13).Scan(&sqNum))
	assert.Equal(t, 13*13, sqNum, "failed to query square of 13")

	// Directly do the query.
	require.NoError(t, db.QueryRowContext(ctx, queryStmt, 1).Scan(&sqNum))
	assert.Equal(t, 1, sqNum, "failed to query square of 1")

	// How the DB ensures connections means the number of spans cannot be
	// tested for equality, but we can ensure that each of the operations
	// performed above is represented with at least one span.
	assert.GreaterOrEqual(t, len(sr.Ended()), 33)
	for _, span := range sr.Ended() {
		// Each span should to be a child of the parent span.
		assert.Equal(t, parent.SpanContext().TraceID(), span.SpanContext().TraceID())
		assertSpanBaseAttrs(t, span)
	}
}

func TestOpenDBSpans(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping running heavy integration test in short mode.")
	}

	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)

	sr := tracetest.NewSpanRecorder()
	tp := trace.NewTracerProvider(trace.WithSpanProcessor(sr))
	defer func() { assert.NoError(t, tp.Shutdown(context.Background())) }()

	// The reason to use OpenDB: driver options that cannot be set with a
	// data source name.
	db := splunkpgx.OpenDB(
		*cfg,
		[]stdlib.OptionOpenDB{
			stdlib.OptionAfterConnect(func(ctx context.Context, conn *pgx.Conn) error {
				_, err := conn.Exec(ctx, "SET application_name = 'opendb-test'")
				return err
			}),
		},
		splunksql.WithTracerProvider(tp),
	)
	defer func() { assert.NoError(t, db.Close()) }()

	var name string
	require.NoError(t, db.QueryRow("SHOW application_name").Scan(&name))
	assert.Equal(t, "opendb-test", name)

	spans := sr.Ended()
	require.NotEmpty(t, spans)
	for _, span := range spans {
		assertSpanBaseAttrs(t, span)
	}
}

func assertSpanBaseAttrs(t *testing.T, span trace.ReadOnlySpan) {
	a := span.Attributes()
	assert.Contains(t, a, semconv.DBSystemPostgreSQL)
	assert.Contains(t, a, semconv.DBNameKey.String(dbName))
	assert.Contains(t, a, semconv.DBConnectionStringKey.String(dsnSanitized))
	assert.Contains(t, a, semconv.DBUserKey.String(user))
	assert.Contains(t, a, semconv.NetPeerNameKey.String(host))
	assert.Contains(t, a, semconv.NetPeerPortKey.Int(port))
	assert.Contains(t, a, semconv.NetTransportTCP)
}

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		os.Exit(m.Run())
	}

	ctx := context.Background()
	pool, err := dockertest.NewPool(ctx, "")
	if err != nil {
		log.Fatalf("Could not connect to docker: %s", err)
	}

	_, err = pool.Run(
		ctx, "postgres",
		dockertest.WithTag("13"),
		dockertest.WithPortBindings(network.PortMap{
			network.MustParsePort("5432/tcp"): {
				{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: "5432"},
			},
		}),
		dockertest.WithEnv([]string{
			fmt.Sprintf("POSTGRES_USER=%s", user),
			fmt.Sprintf("POSTGRES_PASSWORD=%s", pass),
			fmt.Sprintf("POSTGRES_DB=%s", dbName),
		}),
		dockertest.WithoutReuse(),
	)
	if err != nil {
		log.Fatalf("Could not start resource: %s", err)
	}

	// Wait for the database to come up using dockertest retry.
	if err := pool.Retry(ctx, 10*time.Minute, func() error {
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			return err
		}
		return db.Ping()
	}); err != nil {
		log.Fatalf("Could not connect to docker: %s", err)
	}

	code := m.Run()

	// You can't defer this because os.Exit doesn't care for defer
	if err := pool.Close(ctx); err != nil {
		log.Fatalf("Could not close pool: %s", err)
	}

	os.Exit(code)
}
