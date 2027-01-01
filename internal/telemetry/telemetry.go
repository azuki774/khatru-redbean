package telemetry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"

	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace"
)

const (
	defaultEndpoint = "http://localhost:4318"
	serviceName     = "khatru-redbean"
	tracesPath      = "/v1/traces"
	metricsPath     = "/v1/metrics"
)

var runtimeMetricsStarted sync.Once

func endpoint() string {
	if value := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")); value != "" {
		return value
	}

	return defaultEndpoint
}

// endpointURL parses an OTLP/HTTP endpoint. OTEL_EXPORTER_OTLP_ENDPOINT is a
// URL per the OpenTelemetry specification; scheme-less host:port values are
// accepted as plain HTTP for backward compatibility.
func endpointURL(value string) (*url.URL, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		value = defaultEndpoint
	}

	hasScheme, malformed := endpointScheme(value)
	if malformed || (!hasScheme && malformedScheme(value)) {
		return nil, fmt.Errorf("invalid OTLP endpoint %q: malformed scheme", value)
	}
	if !hasScheme {
		value = "http://" + value
	}

	u, err := url.Parse(value)
	if err != nil {
		return nil, fmt.Errorf("parse OTLP endpoint %q: %w", value, err)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported OTLP endpoint scheme %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("OTLP endpoint %q has no host", value)
	}
	return u, nil
}

// endpointScheme reports whether value begins with a URL scheme followed by
// "://", and rejects scheme-like prefixes that are not valid scheme names.
func endpointScheme(value string) (hasScheme, malformed bool) {
	sep := strings.Index(value, "://")
	if sep < 0 {
		return false, false
	}
	if slash := strings.IndexByte(value, '/'); slash >= 0 && slash < sep {
		return false, false
	}
	if sep == 0 || !isScheme(value[:sep]) {
		return false, true
	}
	return true, false
}

// malformedScheme reports whether value starts with a scheme-like prefix and a
// colon that is not followed by a port number. Values such as "http:/host:4318"
// are malformed URLs rather than scheme-less host:port values and must not be
// rewritten as "http://http:/host:4318".
func malformedScheme(value string) bool {
	colon := strings.IndexByte(value, ':')
	if colon <= 0 {
		return false
	}
	if slash := strings.IndexByte(value, '/'); slash >= 0 && slash < colon {
		return false
	}
	if !isScheme(value[:colon]) {
		return false
	}
	if colon+1 >= len(value) {
		return true
	}
	c := value[colon+1]
	return c < '0' || c > '9'
}

func isScheme(value string) bool {
	if value == "" || !isSchemeStart(value[0]) {
		return false
	}
	for i := 1; i < len(value); i++ {
		c := value[i]
		if !isSchemeStart(c) && (c < '0' || c > '9') && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func isSchemeStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// signalURL returns the endpoint URL for one OTLP/HTTP signal. As with the
// OpenTelemetry SDK, a path on the configured endpoint is a base path and the
// signal path is appended to it, preserving an encoded base path.
func signalURL(u *url.URL, signalPath string) string {
	suffix := signalPath
	if strings.HasSuffix(u.EscapedPath(), "/") {
		suffix = strings.TrimPrefix(signalPath, "/")
	}

	out := &url.URL{
		Scheme: u.Scheme,
		Host:   u.Host,
		Path:   u.Path + suffix,
	}
	if u.RawPath != "" {
		out.RawPath = u.RawPath + suffix
	}
	return out.String()
}

var endpointEnvMu sync.Mutex

// withNormalizedEndpointEnv runs fn while OTEL_EXPORTER_OTLP_ENDPOINT is set to
// the parsed canonical URL for u. The OTel Go exporters parse that environment
// variable as a URL before applying explicit options, so a legacy scheme-less
// value would otherwise emit an "invalid URL" warning even though
// WithEndpointURL overrides it. The environment is process-global, so calls are
// serialized and the original value is restored only if no newer external write
// replaced the normalized value.
func withNormalizedEndpointEnv(u *url.URL, fn func() error) error {
	endpointEnvMu.Lock()
	defer endpointEnvMu.Unlock()

	raw, ok := os.LookupEnv("OTEL_EXPORTER_OTLP_ENDPOINT")
	normalized := u.String()
	if ok && strings.TrimSpace(raw) != "" && raw != normalized {
		if err := os.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", normalized); err == nil {
			defer func() {
				if current, ok := os.LookupEnv("OTEL_EXPORTER_OTLP_ENDPOINT"); ok && current == normalized {
					_ = os.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", raw)
				}
			}()
		}
	}
	return fn()
}

type Provider struct {
	TracerProvider *trace.TracerProvider
	MeterProvider  *metric.MeterProvider
}

func NewProvider(ctx context.Context, version string) (*Provider, error) {
	return newProvider(ctx, endpoint(), version)
}

// newResource builds the Resource shared by the trace and metric providers.
// OTEL_RESOURCE_ATTRIBUTES supplies deployment attributes such as
// deployment.environment.name and an optional service.instance.id. The relay
// identity (service.name and service.version) is always explicit so an
// environment file cannot rename the service.
func newResource(ctx context.Context, version string) (*resource.Resource, error) {
	res, err := resource.New(ctx,
		resource.WithFromEnv(),
		resource.WithAttributes(
			attribute.String("service.name", serviceName),
			attribute.String("service.version", version),
		),
	)
	if err != nil {
		// invalid OTEL_RESOURCE_ATTRIBUTES entries are dropped by the SDK; a
		// partial-resource error must not stop the relay from starting.
		if res == nil || errors.Is(err, resource.ErrSchemaURLConflict) || !errors.Is(err, resource.ErrPartialResource) {
			return nil, err
		}
	}

	instanceKey := attribute.Key("service.instance.id")
	if value, ok := res.Set().Value(instanceKey); ok && value.AsString() != "" {
		return res, nil
	}

	instanceID, err := generateInstanceID()
	if err != nil {
		return nil, err
	}
	return resource.Merge(res, resource.NewSchemaless(attribute.String(string(instanceKey), instanceID)))
}

// generateInstanceID creates a random 128-bit identifier so separate provider
// instances (and therefore processes) are distinguishable by default.
func generateInstanceID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}

func newProvider(ctx context.Context, endpoint, version string) (*Provider, error) {
	u, err := endpointURL(endpoint)
	if err != nil {
		return nil, err
	}

	var provider *Provider
	err = withNormalizedEndpointEnv(u, func() error {
		traceExporter, err := otlptracehttp.New(ctx,
			otlptracehttp.WithEndpointURL(signalURL(u, tracesPath)),
		)
		if err != nil {
			return err
		}

		metricExporter, err := otlpmetrichttp.New(ctx,
			otlpmetrichttp.WithEndpointURL(signalURL(u, metricsPath)),
		)
		if err != nil {
			return err
		}

		res, err := newResource(ctx, version)
		if err != nil {
			return err
		}

		provider = &Provider{
			TracerProvider: trace.NewTracerProvider(
				trace.WithBatcher(traceExporter),
				trace.WithResource(res),
				trace.WithSampler(trace.AlwaysSample()),
			),
			MeterProvider: metric.NewMeterProvider(
				metric.WithReader(metric.NewPeriodicReader(metricExporter)),
				metric.WithResource(res),
			),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return provider, nil
}

func (p *Provider) RegisterGlobal() {
	otel.SetTracerProvider(p.TracerProvider)
	otel.SetMeterProvider(p.MeterProvider)

	runtimeMetricsStarted.Do(func() {
		_ = runtime.Start(runtime.WithMeterProvider(p.MeterProvider))
	})
}

func (p *Provider) Shutdown(ctx context.Context) error {
	err := p.TracerProvider.Shutdown(ctx)
	if mErr := p.MeterProvider.Shutdown(ctx); mErr != nil {
		return errors.Join(err, mErr)
	}
	return err
}
