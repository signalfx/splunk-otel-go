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
	"crypto"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func TestRunOTLPDefaultTLS(t *testing.T) {
	tlsConfig, caPath := localhostCollectorTLS(t)
	for _, tc := range []struct {
		name        string
		protocol    string
		verify      func(*testing.T, *tls.Config)
		signalLevel bool
	}{
		{name: "grpc with shared CA", protocol: testOTLPGRPCProtocol, verify: verifyDefaultTLSGRPCExports},
		{name: "http with shared CA", protocol: testOTLPHTTPProtocol, verify: verifyDefaultTLSHTTPExports},
		{name: "grpc with signal CA and shared insecure", protocol: testOTLPGRPCProtocol, verify: verifyDefaultTLSGRPCExports, signalLevel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearOTLPTransportEnv(t)
			t.Setenv("SPLUNK_REALM", "")
			require.NoError(t, os.Unsetenv("SPLUNK_REALM"))
			t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", tc.protocol)
			t.Setenv("OTEL_TRACES_EXPORTER", "")
			t.Setenv("OTEL_METRICS_EXPORTER", "")
			t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
			if tc.signalLevel {
				t.Setenv("SPLUNK_REALM", "none")
				t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
				t.Setenv("OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE", caPath)
				t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE", caPath)
			} else {
				t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", caPath)
			}
			tc.verify(t, tlsConfig)
		})
	}
}

func TestRunOTLPDefaultLogsTLS(t *testing.T) {
	const (
		logsCAKey   = testOTLPEnvPrefix + "LOGS_CERTIFICATE"
		sharedCAKey = testOTLPEnvPrefix + "CERTIFICATE"
	)
	tlsConfig, caPath := localhostCollectorTLS(t)
	tests := []struct {
		name           string
		caKey          string
		sharedInsecure string
		protocol       string
		emptyEndpoint  bool
	}{
		{name: "unset endpoint with logs CA", caKey: logsCAKey},
		{name: "empty endpoint with logs CA", caKey: logsCAKey, emptyEndpoint: true},
		{name: "unset endpoint with shared TLS settings", caKey: sharedCAKey, sharedInsecure: "false"},
		{name: "empty endpoint with shared TLS settings", caKey: sharedCAKey, sharedInsecure: "false", emptyEndpoint: true},
		{name: "unset endpoint with shared CA only", caKey: sharedCAKey, protocol: testOTLPHTTPProtocol},
		{name: "empty endpoint with shared CA only", caKey: sharedCAKey, protocol: testOTLPHTTPProtocol, emptyEndpoint: true},
	}
	for _, protocol := range []string{testOTLPGRPCProtocol, testOTLPHTTPProtocol} {
		for _, tc := range tests {
			if tc.protocol != "" && tc.protocol != protocol {
				continue
			}
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				clearOTLPTransportEnv(t)
				t.Setenv("OTEL_LOGS_EXPORTER", "")
				t.Setenv("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", protocol)
				t.Setenv(tc.caKey, caPath)
				if tc.sharedInsecure != "" {
					t.Setenv(testOTLPEnvPrefix+"INSECURE", tc.sharedInsecure)
				}
				if tc.emptyEndpoint {
					t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "")
				}

				if protocol == testOTLPHTTPProtocol {
					verifyDefaultHTTPExports(t, tlsConfig, "/v1/logs")
					return
				}

				coll := &collector{Endpoint: defaultTestGRPCEndpoint}
				coll.Start(t, grpc.Creds(credentials.NewTLS(tlsConfig)))
				emitAllOTLPSignals(t)
				assertHasLog(t, coll.ExportedLogs())
			})
		}
	}
}

func TestRunOTLPEmptyLogsEndpointWithSharedCA(t *testing.T) {
	cert, _ := testTLSCredentials(t)
	caPath := writeOTLPCertificate(t, cert.Certificate[0])
	for _, tc := range []struct {
		name         string
		logsInsecure bool
		sharedSecure bool
	}{
		{name: "default plaintext logs"},
		{name: "explicit plaintext logs", logsInsecure: true},
		{name: "explicit plaintext logs with shared TLS", logsInsecure: true, sharedSecure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearOTLPTransportEnv(t)
			traces := &collector{TLS: true}
			traces.Start(t)
			logs := &collector{Endpoint: defaultTestGRPCEndpoint}
			logs.Start(t)

			t.Setenv("SPLUNK_REALM", "us0")
			t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", caPath)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "https://"+traces.Endpoint)
			t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "")
			if tc.sharedSecure {
				t.Setenv(testOTLPEnvPrefix+"INSECURE", "false")
			}
			if tc.logsInsecure {
				t.Setenv("OTEL_EXPORTER_OTLP_LOGS_INSECURE", "true")
			}
			t.Setenv("OTEL_TRACES_EXPORTER", "")
			t.Setenv("OTEL_METRICS_EXPORTER", "none")
			t.Setenv("OTEL_LOGS_EXPORTER", "")
			t.Setenv("OTEL_TRACES_SAMPLER", "always_on")

			emitAllOTLPSignals(t)
			assertHasSpan(t, traces.ExportedSpans())
			assertHasLog(t, logs.ExportedLogs())
		})
	}
}

func verifyDefaultTLSGRPCExports(t *testing.T, tlsConfig *tls.Config) {
	t.Helper()

	coll := &collector{Endpoint: defaultTestGRPCEndpoint}
	coll.Start(t, grpc.Creds(credentials.NewTLS(tlsConfig)))

	emitAllOTLPSignals(t)
	assertHasSpan(t, coll.ExportedSpans())
	assertHasMetric(t, coll.ExportedMetrics(), metricName)
}

func verifyDefaultTLSHTTPExports(t *testing.T, tlsConfig *tls.Config) {
	t.Helper()

	verifyDefaultHTTPExports(t, tlsConfig, "/v1/traces", "/v1/metrics")
}

func localhostCollectorTLS(t *testing.T) (serverConfig *tls.Config, caPath string) {
	t.Helper()

	// The standard httptest certificate covers loopback IP addresses. The
	// default collector endpoint uses the hostname localhost.
	cert, _ := testTLSCredentials(t)
	key, ok := cert.PrivateKey.(crypto.Signer)
	require.True(t, ok)
	template, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)
	template.DNSNames = append(template.DNSNames, "localhost")
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	require.NoError(t, err)

	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion:   tls.VersionTLS13,
	}, writeOTLPCertificate(t, der)
}

func writeOTLPCertificate(t *testing.T, der []byte) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	return path
}
