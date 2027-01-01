package telemetry

import (
	"compress/gzip"
	"context"
	"encoding/pem"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/stdr"
	"go.opentelemetry.io/otel"
	collectormetric "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"
)

func TestResourceExportedToTraceAndMetricSignals(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES",
		"deployment.environment.name=staging,service.instance.id=instance-123,service.name=renamed,service.version=wrong")
	t.Setenv("OTEL_SERVICE_NAME", "")

	server, capture := newOTLPCapture(t)
	provider := mustProvider(t, server)

	_, span := provider.TracerProvider.Tracer("test").Start(context.Background(), "test.span")
	span.End()

	counter, err := provider.MeterProvider.Meter("test").Int64Counter("test.counter")
	if err != nil {
		t.Fatalf("Int64Counter() error = %v", err)
	}
	counter.Add(context.Background(), 1)

	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	traceResource := traceResource(t, capture)
	metricResource := metricResource(t, capture)

	for name, attrs := range map[string]map[string]string{
		"trace":  traceResource,
		"metric": metricResource,
	} {
		if got := attrs["service.name"]; got != serviceName {
			t.Errorf("%s resource service.name = %q, want %q", name, got, serviceName)
		}
		if got := attrs["service.version"]; got != "test-only" {
			t.Errorf("%s resource service.version = %q, want test-only", name, got)
		}
		if got := attrs["service.instance.id"]; got != "instance-123" {
			t.Errorf("%s resource service.instance.id = %q, want instance-123", name, got)
		}
		if got := attrs["deployment.environment.name"]; got != "staging" {
			t.Errorf("%s resource deployment.environment.name = %q, want staging", name, got)
		}
	}
}

func TestGeneratedInstanceIDIsSharedAndDistinctPerProvider(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	t.Setenv("OTEL_SERVICE_NAME", "")

	instanceIDs := make([]string, 0, 2)
	for range 2 {
		server, capture := newOTLPCapture(t)
		provider := mustProvider(t, server)

		_, span := provider.TracerProvider.Tracer("test").Start(context.Background(), "test.span")
		span.End()
		counter, err := provider.MeterProvider.Meter("test").Int64Counter("test.counter")
		if err != nil {
			t.Fatalf("Int64Counter() error = %v", err)
		}
		counter.Add(context.Background(), 1)

		if err := provider.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown() error = %v", err)
		}

		traceID := traceResource(t, capture)["service.instance.id"]
		metricID := metricResource(t, capture)["service.instance.id"]
		if traceID == "" {
			t.Fatal("trace resource has no generated service.instance.id")
		}
		if metricID != traceID {
			t.Errorf("metric instance id = %q, trace instance id = %q; want the same resource", metricID, traceID)
		}
		instanceIDs = append(instanceIDs, traceID)
	}

	if instanceIDs[0] == instanceIDs[1] {
		t.Errorf("two providers share generated service.instance.id %q", instanceIDs[0])
	}
}

func TestEndpointURL(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "default", raw: "", want: defaultEndpoint},
		{name: "scheme-less host:port", raw: "localhost:4318", want: "http://localhost:4318"},
		{name: "explicit http", raw: "http://localhost:4318", want: "http://localhost:4318"},
		{name: "explicit https", raw: "https://collector.example.com:4318", want: "https://collector.example.com:4318"},
		{name: "base path", raw: "https://collector.example.com:4318/base", want: "https://collector.example.com:4318/base"},
		{name: "encoded base path", raw: "https://collector.example.com:4318/a%2Fb", want: "https://collector.example.com:4318/a%2Fb"},
		{name: "hostname scheme-less", raw: "collector.example.com:4318", want: "http://collector.example.com:4318"},
		{name: "trimmed", raw: "  http://collector.example.com:4318  ", want: "http://collector.example.com:4318"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := endpointURL(tt.raw)
			if err != nil {
				t.Fatalf("endpointURL(%q) error = %v", tt.raw, err)
			}
			if got := u.String(); got != tt.want {
				t.Errorf("endpointURL(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

func TestEndpointURLRejectsInvalid(t *testing.T) {
	for _, raw := range []string{
		"ftp://collector.example.com:4318",
		"http://",
		"://bad",
		"http:/host:4318",
		"https:/collector:4318",
	} {
		if _, err := endpointURL(raw); err == nil {
			t.Errorf("endpointURL(%q) error = nil, want error", raw)
		}
	}
}

func TestSignalURL(t *testing.T) {
	tests := []struct {
		name   string
		base   string
		signal string
		want   string
	}{
		{name: "root", base: "http://localhost:4318", signal: tracesPath, want: "http://localhost:4318/v1/traces"},
		{name: "trailing slash", base: "http://localhost:4318/", signal: tracesPath, want: "http://localhost:4318/v1/traces"},
		{name: "base path", base: "https://collector.example.com:4318/base", signal: metricsPath, want: "https://collector.example.com:4318/base/v1/metrics"},
		{name: "base path trailing slash", base: "https://collector.example.com:4318/base/", signal: metricsPath, want: "https://collector.example.com:4318/base/v1/metrics"},
		{name: "encoded base path traces", base: "https://collector.example.com:4318/a%2Fb", signal: tracesPath, want: "https://collector.example.com:4318/a%2Fb/v1/traces"},
		{name: "encoded base path metrics", base: "https://collector.example.com:4318/a%2Fb", signal: metricsPath, want: "https://collector.example.com:4318/a%2Fb/v1/metrics"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := endpointURL(tt.base)
			if err != nil {
				t.Fatalf("endpointURL(%q) error = %v", tt.base, err)
			}
			if got := signalURL(u, tt.signal); got != tt.want {
				t.Errorf("signalURL(%q, %q) = %q, want %q", tt.base, tt.signal, got, tt.want)
			}
		})
	}
}

func TestProviderExportEndpointSchemes(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")

	tests := []struct {
		name     string
		useTLS   bool
		endpoint func(*httptest.Server) string
	}{
		{
			name:     "scheme-less host:port",
			endpoint: func(s *httptest.Server) string { return s.Listener.Addr().String() },
		},
		{
			name:     "explicit http URL",
			endpoint: func(s *httptest.Server) string { return "http://" + s.Listener.Addr().String() },
		},
		{
			name:     "explicit https URL",
			useTLS:   true,
			endpoint: func(s *httptest.Server) string { return s.URL },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, capture := newOTLPCaptureServer(t, tt.useTLS)
			if tt.useTLS {
				t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", writeServerCertificate(t, server))
			} else {
				t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", "")
			}

			provider, err := newProvider(context.Background(), tt.endpoint(server), "test-only")
			if err != nil {
				t.Fatalf("newProvider() error = %v", err)
			}
			exportSpanAndMetric(t, provider)

			if got := traceResource(t, capture)["service.name"]; got != serviceName {
				t.Errorf("trace resource service.name = %q, want %q", got, serviceName)
			}
			if got := metricResource(t, capture)["service.name"]; got != serviceName {
				t.Errorf("metric resource service.name = %q, want %q", got, serviceName)
			}
		})
	}
}

func TestNewProviderReadsEndpointEnv(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", "")

	tests := []struct {
		name string
		env  func(*httptest.Server) string
	}{
		{
			name: "scheme-less host:port",
			env:  func(s *httptest.Server) string { return s.Listener.Addr().String() },
		},
		{
			name: "explicit http URL",
			env:  func(s *httptest.Server) string { return "http://" + s.Listener.Addr().String() },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, capture := newOTLPCapture(t)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", tt.env(server))

			provider, err := NewProvider(context.Background(), "test-only")
			if err != nil {
				t.Fatalf("NewProvider() error = %v", err)
			}
			exportSpanAndMetric(t, provider)

			if got := traceResource(t, capture)["service.name"]; got != serviceName {
				t.Errorf("trace resource service.name = %q, want %q", got, serviceName)
			}
			if got := metricResource(t, capture)["service.name"]; got != serviceName {
				t.Errorf("metric resource service.name = %q, want %q", got, serviceName)
			}
		})
	}
}

func TestWithNormalizedEndpointEnv(t *testing.T) {
	u, err := endpointURL("http://collector.example.com:4318")
	if err != nil {
		t.Fatalf("endpointURL() error = %v", err)
	}

	t.Run("serializes and restores", func(t *testing.T) {
		const raw = "localhost:4318"
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", raw)

		var during string
		err := withNormalizedEndpointEnv(u, func() error {
			during = os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
			if endpointEnvMu.TryLock() {
				endpointEnvMu.Unlock()
				t.Error("endpoint environment mutex was not held during callback")
			}
			return nil
		})
		if err != nil {
			t.Fatalf("withNormalizedEndpointEnv() error = %v", err)
		}
		if during != u.String() {
			t.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT during callback = %q, want %q", during, u.String())
		}
		if got := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); got != raw {
			t.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT after callback = %q, want %q", got, raw)
		}
	})

	t.Run("keeps newer external write", func(t *testing.T) {
		const (
			raw   = "localhost:4318"
			newer = "http://newer.example:4318"
		)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", raw)

		err := withNormalizedEndpointEnv(u, func() error {
			return os.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", newer)
		})
		if err != nil {
			t.Fatalf("withNormalizedEndpointEnv() error = %v", err)
		}
		if got := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); got != newer {
			t.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT after external write = %q, want %q", got, newer)
		}
	})
}

func TestSchemeLessEndpointDoesNotLogWarning(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", "")

	server, capture := newOTLPCapture(t)
	raw := server.Listener.Addr().String()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", raw)

	logs := captureOTelLogger(t)

	provider, err := NewProvider(context.Background(), "test-only")
	if err != nil {
		t.Fatalf("NewProvider() error = %v", err)
	}
	if got := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); got != raw {
		t.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT = %q after NewProvider, want %q", got, raw)
	}
	exportSpanAndMetric(t, provider)

	if got := traceResource(t, capture)["service.name"]; got != serviceName {
		t.Errorf("trace resource service.name = %q, want %q", got, serviceName)
	}
	if got := metricResource(t, capture)["service.name"]; got != serviceName {
		t.Errorf("metric resource service.name = %q, want %q", got, serviceName)
	}
	if output := logs.String(); output != "" {
		t.Errorf("OpenTelemetry logger output for scheme-less endpoint = %q, want none", output)
	}
}

var otelLoggerMu sync.Mutex

type logCapture struct {
	mu    sync.Mutex
	lines []string
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, string(p))
	return len(p), nil
}

func (c *logCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.lines, "")
}

func captureOTelLogger(t *testing.T) *logCapture {
	t.Helper()

	otelLoggerMu.Lock()
	capture := &logCapture{}
	otel.SetLogger(stdr.New(log.New(capture, "", 0)))
	t.Cleanup(func() {
		otel.SetLogger(stdr.New(log.New(os.Stderr, "", log.LstdFlags|log.Lshortfile)))
		otelLoggerMu.Unlock()
	})
	return capture
}

func mustProvider(t *testing.T, server *httptest.Server) *Provider {
	t.Helper()

	provider, err := newProvider(context.Background(), strings.TrimPrefix(server.URL, "http://"), "test-only")
	if err != nil {
		t.Fatalf("newProvider() error = %v", err)
	}
	return provider
}

func exportSpanAndMetric(t *testing.T, provider *Provider) {
	t.Helper()

	_, span := provider.TracerProvider.Tracer("test").Start(context.Background(), "test.span")
	span.End()

	counter, err := provider.MeterProvider.Meter("test").Int64Counter("test.counter")
	if err != nil {
		t.Fatalf("Int64Counter() error = %v", err)
	}
	counter.Add(context.Background(), 1)

	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
}

func writeServerCertificate(t *testing.T, server *httptest.Server) string {
	t.Helper()

	cert := server.Certificate()
	if cert == nil {
		t.Fatal("TLS server has no certificate")
	}
	path := filepath.Join(t.TempDir(), "server.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	return path
}

type otlpCapture struct {
	traces  chan []byte
	metrics chan []byte
}

func newOTLPCapture(t *testing.T) (*httptest.Server, *otlpCapture) {
	t.Helper()
	return newOTLPCaptureServer(t, false)
}

func newOTLPCaptureServer(t *testing.T, useTLS bool) (*httptest.Server, *otlpCapture) {
	t.Helper()

	capture := &otlpCapture{
		traces:  make(chan []byte, 1),
		metrics: make(chan []byte, 1),
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var body io.Reader = r.Body
		if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
			reader, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Errorf("gzip.NewReader() error = %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer reader.Close()
			body = reader
		}
		payload, err := io.ReadAll(body)
		if err != nil {
			t.Errorf("ReadAll() error = %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		switch r.URL.Path {
		case "/v1/traces":
			select {
			case capture.traces <- payload:
			default:
			}
		case "/v1/metrics":
			select {
			case capture.metrics <- payload:
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	})
	var server *httptest.Server
	if useTLS {
		server = httptest.NewTLSServer(handler)
	} else {
		server = httptest.NewServer(handler)
	}
	t.Cleanup(server.Close)
	return server, capture
}

func traceResource(t *testing.T, capture *otlpCapture) map[string]string {
	t.Helper()

	payload := waitPayload(t, capture.traces, "trace")
	var request collectortrace.ExportTraceServiceRequest
	if err := proto.Unmarshal(payload, &request); err != nil {
		t.Fatalf("Unmarshal(traces) error = %v", err)
	}
	if len(request.ResourceSpans) == 0 {
		t.Fatal("trace request has no resource spans")
	}
	return resourceAttributes(t, request.ResourceSpans[0].Resource)
}

func metricResource(t *testing.T, capture *otlpCapture) map[string]string {
	t.Helper()

	payload := waitPayload(t, capture.metrics, "metric")
	var request collectormetric.ExportMetricsServiceRequest
	if err := proto.Unmarshal(payload, &request); err != nil {
		t.Fatalf("Unmarshal(metrics) error = %v", err)
	}
	if len(request.ResourceMetrics) == 0 {
		t.Fatal("metric request has no resource metrics")
	}
	return resourceAttributes(t, request.ResourceMetrics[0].Resource)
}

func waitPayload(t *testing.T, payloads <-chan []byte, signal string) []byte {
	t.Helper()

	select {
	case payload := <-payloads:
		return payload
	case <-time.After(2 * time.Second):
		t.Fatalf("%s payload was not exported", signal)
		return nil
	}
}

func resourceAttributes(t *testing.T, res *resourcepb.Resource) map[string]string {
	t.Helper()

	attributes := make(map[string]string, len(res.GetAttributes()))
	for _, attr := range res.GetAttributes() {
		attributes[attr.GetKey()] = attr.GetValue().GetStringValue()
	}
	return attributes
}
