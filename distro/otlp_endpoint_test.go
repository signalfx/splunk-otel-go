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

package distro_test

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
)

const (
	defaultTestGRPCEndpoint = "localhost:4317"
	testOTLPEnvPrefix       = "OTEL_EXPORTER_OTLP_"
	testOTLPGRPCProtocol    = "grpc"
	testOTLPHTTPProtocol    = "http/protobuf"
)

func TestRunOTLPDefaultPlaintext(t *testing.T) {
	unusedCredential := filepath.Join(t.TempDir(), "unused.pem")
	tests := []struct {
		name              string
		realm             string
		setRealm          bool
		emptyEndpoints    []string
		clientTLSSettings []string
	}{
		{name: "unset realm and endpoints"},
		{name: "none realm", realm: "none", setRealm: true},
		{name: "empty realm", setRealm: true},
		{name: "empty general endpoint", emptyEndpoints: []string{testOTLPEnvPrefix + "ENDPOINT"}},
		{
			name: "empty signal-specific endpoints",
			emptyEndpoints: []string{
				"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
				"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
				"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
			},
		},
		{
			name:              "lone shared client key",
			clientTLSSettings: []string{testOTLPEnvPrefix + "CLIENT_KEY"},
		},
		{
			name: "lone signal client certificates",
			clientTLSSettings: []string{
				testOTLPEnvPrefix + "TRACES_CLIENT_CERTIFICATE",
				testOTLPEnvPrefix + "METRICS_CLIENT_CERTIFICATE",
			},
		},
		{
			name: "client certificate and keys in different scopes",
			clientTLSSettings: []string{
				testOTLPEnvPrefix + "CLIENT_CERTIFICATE",
				testOTLPEnvPrefix + "TRACES_CLIENT_KEY",
				testOTLPEnvPrefix + "METRICS_CLIENT_KEY",
			},
		},
	}
	protocols := []struct {
		name   string
		verify func(*testing.T)
	}{
		{name: testOTLPGRPCProtocol, verify: verifyDefaultGRPCExports},
		{name: testOTLPHTTPProtocol, verify: func(t *testing.T) {
			verifyDefaultHTTPExports(t, nil, "/v1/traces", "/v1/metrics", "/v1/logs")
		}},
	}

	for _, protocol := range protocols {
		for _, tt := range tests {
			t.Run(protocol.name+"/"+tt.name, func(t *testing.T) {
				clearOTLPTransportEnv(t)
				t.Setenv("SPLUNK_REALM", tt.realm)
				if !tt.setRealm {
					require.NoError(t, os.Unsetenv("SPLUNK_REALM"))
				}
				for _, key := range tt.emptyEndpoints {
					t.Setenv(key, "")
				}
				// The exporter ignores incomplete pairs without reading their files.
				for _, key := range tt.clientTLSSettings {
					t.Setenv(key, unusedCredential)
				}
				t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", protocol.name)
				t.Setenv("OTEL_TRACES_EXPORTER", "")
				t.Setenv("OTEL_METRICS_EXPORTER", "")
				t.Setenv("OTEL_LOGS_EXPORTER", "")
				t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
				protocol.verify(t)
			})
		}
	}
}

func verifyDefaultGRPCExports(t *testing.T) {
	t.Helper()

	coll := &collector{Endpoint: defaultTestGRPCEndpoint}
	coll.Start(t)
	emitAllOTLPSignals(t)
	assertHasSpan(t, coll.ExportedSpans())
	assertHasMetric(t, coll.ExportedMetrics(), metricName)
	assertHasLog(t, coll.ExportedLogs())
}

func verifyDefaultHTTPExports(t *testing.T, tlsConfig *tls.Config, wantPaths ...string) {
	t.Helper()

	listener, err := net.Listen("tcp", "localhost:4318")
	require.NoError(t, err)

	var mu sync.Mutex
	receivedPaths := map[string]bool{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		receivedPaths[r.URL.Path] = true
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
	})
	srv := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}, TLS: tlsConfig}
	t.Cleanup(srv.Close)
	if tlsConfig == nil {
		srv.Start()
	} else {
		srv.StartTLS()
	}

	emitAllOTLPSignals(t)
	mu.Lock()
	defer mu.Unlock()
	for _, path := range wantPaths {
		assert.Contains(t, receivedPaths, path)
	}
}

func emitAllOTLPSignals(t *testing.T) {
	t.Helper()

	sdk, err := distroRun(t)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	_, span := otel.Tracer(t.Name()).Start(ctx, spanName)
	span.End()
	counter, err := otel.GetMeterProvider().Meter(t.Name()).Int64Counter(metricName)
	require.NoError(t, err)
	counter.Add(ctx, 1)
	var record log.Record
	record.SetBody(attribute.StringValue(logBody))
	otel.GetLoggerProvider().Logger(t.Name()).Emit(ctx, record)

	require.NoError(t, sdk.Shutdown(ctx))
}

func clearOTLPTransportEnv(t *testing.T) {
	t.Helper()

	for _, prefix := range []string{"", "TRACES_", "METRICS_", "LOGS_"} {
		for _, setting := range []string{"ENDPOINT", "INSECURE", "CERTIFICATE", "CLIENT_CERTIFICATE", "CLIENT_KEY", "PROTOCOL"} {
			key := testOTLPEnvPrefix + prefix + setting
			t.Setenv(key, "")
			require.NoError(t, os.Unsetenv(key))
		}
	}
}
