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

package distro

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/tonglil/buflogr"
)

const (
	noneRealm       = "none"
	invalidRealm    = "not-a-valid-realm"
	fakeEndpoint    = "some non-zero value"
	invalidProtocol = "invalid-protocol"
)

func TestOTLPRealmEndpoint(t *testing.T) {
	const (
		realm          = "us0"
		realmEndpoint  = "ingest.us0.observability.splunkcloud.com"
		customEndpoint = "https://collector.example.com:4318"
	)
	tests := []struct {
		name           string
		realm          string
		commonEndpoint string
		signalEndpoint string
		otherEndpoint  string
		wantEndpoint   string
		wantLocal      bool
	}{
		{name: "empty realm", wantLocal: true},
		{name: "none realm", realm: noneRealm, wantLocal: true},
		{name: "realm with empty endpoint variables", realm: realm, wantEndpoint: realmEndpoint},
		{name: "common overrides realm with empty signal endpoint", realm: realm, commonEndpoint: customEndpoint},
		{name: "signal overrides realm with empty common endpoint", realm: realm, signalEndpoint: customEndpoint},
		{name: "endpoint for another signal leaves realm in effect", realm: realm, otherEndpoint: customEndpoint, wantEndpoint: realmEndpoint},
	}
	for _, signal := range []struct {
		name             string
		endpointKey      string
		otherEndpointKey string
	}{
		{"traces", otelExporterOTLPTracesEndpointKey, otelExporterOTLPMetricsEndpointKey},
		{"metrics", otelExporterOTLPMetricsEndpointKey, otelExporterOTLPTracesEndpointKey},
	} {
		for _, tt := range tests {
			t.Run(signal.name+"/"+tt.name, func(t *testing.T) {
				t.Setenv(splunkRealmKey, tt.realm)
				t.Setenv(otelExporterOTLPEndpointKey, tt.commonEndpoint)
				t.Setenv(signal.endpointKey, tt.signalEndpoint)
				t.Setenv(signal.otherEndpointKey, tt.otherEndpoint)

				endpoint, local := otlpRealmEndpoint(signal.endpointKey)
				assert.Equal(t, tt.wantEndpoint, endpoint)
				assert.Equal(t, tt.wantLocal, local)
			})
		}
	}
}

func TestOTLPTransportConfiguredClientPair(t *testing.T) {
	const prefix = "OTEL_EXPORTER_OTLP_TRACES_"
	t.Setenv(prefix+"INSECURE", "")
	t.Setenv(prefix+"CERTIFICATE", "")
	t.Setenv(prefix+"CLIENT_CERTIFICATE", "client-cert.pem")
	t.Setenv(prefix+"CLIENT_KEY", "client-key.pem")

	assert.True(t, otlpTransportConfiguredForPrefix(prefix))
}

func TestOTLPProtocol(t *testing.T) {
	newTestLogger := func() (*bytes.Buffer, logr.Logger) {
		var buf bytes.Buffer
		return &buf, buflogr.NewWithBuffer(&buf)
	}

	t.Run("default", func(t *testing.T) {
		buf, logger := newTestLogger()

		got := otlpProtocol(logger, otelTracesExporterOTLPProtocolKey)

		assert.Equal(t, defaultOTLPProtocol, got)
		assert.Empty(t, buf.String())
	})

	t.Run("only general protocol", func(t *testing.T) {
		t.Setenv(otelExporterOTLPProtocolKey, otlpProtocolHTTPProtobuf)
		buf, logger := newTestLogger()

		got := otlpProtocol(logger, otelTracesExporterOTLPProtocolKey)

		assert.Equal(t, otlpProtocolHTTPProtobuf, got)
		assert.Empty(t, buf.String())
	})

	t.Run("only specific protocol", func(t *testing.T) {
		t.Setenv(otelTracesExporterOTLPProtocolKey, otlpProtocolHTTPProtobuf)
		buf, logger := newTestLogger()

		got := otlpProtocol(logger, otelTracesExporterOTLPProtocolKey)

		assert.Equal(t, otlpProtocolHTTPProtobuf, got)
		assert.Empty(t, buf.String())
	})

	t.Run("specific overrides general", func(t *testing.T) {
		t.Setenv(otelExporterOTLPProtocolKey, defaultOTLPProtocol)
		t.Setenv(otelTracesExporterOTLPProtocolKey, otlpProtocolHTTPProtobuf)
		buf, logger := newTestLogger()

		got := otlpProtocol(logger, otelTracesExporterOTLPProtocolKey)

		assert.Equal(t, otlpProtocolHTTPProtobuf, got)
		assert.Empty(t, buf.String())
	})

	t.Run("invalid specific value", func(t *testing.T) {
		t.Setenv(otelTracesExporterOTLPProtocolKey, invalidProtocol)
		buf, logger := newTestLogger()

		got := otlpProtocol(logger, otelTracesExporterOTLPProtocolKey)

		assert.Equal(t, defaultOTLPProtocol, got)
		assert.Contains(t, buf.String(), fmt.Sprintf("invalid %s: %q", otelTracesExporterOTLPProtocolKey, invalidProtocol))
		assert.Contains(t, buf.String(), "falling back to")
		assert.Contains(t, buf.String(), otelExporterOTLPProtocolKey)
	})

	t.Run("invalid general value", func(t *testing.T) {
		t.Setenv(otelExporterOTLPProtocolKey, invalidProtocol)
		buf, logger := newTestLogger()

		got := otlpProtocol(logger, otelTracesExporterOTLPProtocolKey)

		assert.Equal(t, defaultOTLPProtocol, got)
		assert.Contains(t, buf.String(), fmt.Sprintf("invalid %s: %q", otelExporterOTLPProtocolKey, invalidProtocol))
		assert.Contains(t, buf.String(), "using default")
	})

	t.Run("invalid specific, valid general", func(t *testing.T) {
		t.Setenv(otelTracesExporterOTLPProtocolKey, invalidProtocol)
		t.Setenv(otelExporterOTLPProtocolKey, otlpProtocolHTTPProtobuf)
		buf, logger := newTestLogger()

		got := otlpProtocol(logger, otelTracesExporterOTLPProtocolKey)

		assert.Equal(t, otlpProtocolHTTPProtobuf, got)
		assert.Contains(t, buf.String(), fmt.Sprintf("invalid %s: %q", otelTracesExporterOTLPProtocolKey, invalidProtocol))
		assert.Contains(t, buf.String(), "falling back to")
	})

	t.Run("specific uppercase value", func(t *testing.T) {
		t.Setenv(otelTracesExporterOTLPProtocolKey, "GRPC")
		buf, logger := newTestLogger()

		got := otlpProtocol(logger, otelTracesExporterOTLPProtocolKey)

		assert.Equal(t, otlpProtocolGRPC, got)
		assert.Empty(t, buf.String())
	})

	t.Run("specific overrides general (case-insensitive)", func(t *testing.T) {
		t.Setenv(otelExporterOTLPProtocolKey, "HTTP/PROTOBUF")
		t.Setenv(otelTracesExporterOTLPProtocolKey, "GrPc")
		buf, logger := newTestLogger()

		got := otlpProtocol(logger, otelTracesExporterOTLPProtocolKey)

		assert.Equal(t, otlpProtocolGRPC, got)
		assert.Empty(t, buf.String())
	})
}

func TestJaegerEndpoint(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		assert.Equal(t, jaegerDefaultEndpoint, jaegerEndpoint())
	})

	t.Run("none realm", func(t *testing.T) {
		t.Setenv(splunkRealmKey, noneRealm)

		assert.Equal(t, jaegerDefaultEndpoint, jaegerEndpoint())
	})

	t.Run("realm", func(t *testing.T) {
		t.Setenv(splunkRealmKey, invalidRealm)

		want := fmt.Sprintf(jaegerRealmEndpointFormat, invalidRealm)
		assert.Equal(t, want, jaegerEndpoint())
	})

	t.Run(otelExporterJaegerEndpointKey, func(t *testing.T) {
		t.Setenv(splunkRealmKey, invalidRealm)
		t.Setenv(otelExporterJaegerEndpointKey, fakeEndpoint)

		// SPLUNK_REALM is still set, make sure it does not take precedence.
		assert.Equal(t, "", jaegerEndpoint())
	})
}
