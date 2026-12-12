package telemetry

import (
	"context"
	"fmt"
	"os"
	"runtime/debug"

	"go.opentelemetry.io/contrib/exporters/autoexport"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
)

// ServiceName is the service.name of git-svc's spans, unless
// OTEL_SERVICE_NAME says otherwise.
const ServiceName = "git-svc"

// instrumentation names the tracer of git-svc's own spans.
const instrumentation = "github.com/git2-project/git2-codeplane/git-svc"

// Tracer returns the tracer for git-svc's own spans (HTTP requests, git
// processes). It is a no-op until SetupTracing turns tracing on.
func Tracer() trace.Tracer {
	return otel.Tracer(instrumentation)
}

// TracingEnabled reports whether the environment asks for traces: an OTLP
// endpoint is set (OTEL_EXPORTER_OTLP_ENDPOINT or
// OTEL_EXPORTER_OTLP_TRACES_ENDPOINT), or OTEL_TRACES_EXPORTER names an
// exporter, and OTEL_TRACES_EXPORTER is not "none". Unlike the OpenTelemetry
// default, nothing set means off, so an instance without a collector does
// not try to reach localhost:4317.
func TracingEnabled(getenv func(string) string) bool {
	switch getenv("OTEL_TRACES_EXPORTER") {
	case "none":
		return false
	case "":
		return getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != ""
	default:
		return true
	}
}

// SetupTracing turns tracing on when the environment asks for it
// (TracingEnabled): the exporter, protocol, endpoint, sampler and resource
// come from the standard OTEL_* variables. It always installs the W3C trace
// context and baggage propagators, so that a traceparent from the gateway is
// passed on even without an exporter. The returned function flushes and
// stops the exporter; call it on shutdown.
func SetupTracing(ctx context.Context) (enabled bool, shutdown func(context.Context) error, err error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	noop := func(context.Context) error { return nil }
	if !TracingEnabled(os.Getenv) {
		return false, noop, nil
	}

	exporter, err := autoexport.NewSpanExporter(ctx)
	if err != nil {
		return false, noop, fmt.Errorf("create the trace exporter from OTEL_* variables: %w", err)
	}
	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(
		semconv.ServiceName(ServiceName),
		semconv.ServiceVersion(version()),
	))
	if err != nil {
		return false, noop, fmt.Errorf("trace resource: %w", err)
	}
	// OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES win over the defaults
	// above.
	if env, err := resource.New(ctx, resource.WithFromEnv()); err == nil {
		if merged, err := resource.Merge(res, env); err == nil {
			res = merged
		}
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter), sdktrace.WithResource(res))
	otel.SetTracerProvider(tp)
	return true, func(ctx context.Context) error {
		return tp.Shutdown(ctx)
	}, nil
}

// version is git-svc's module version from the build, "(devel)" in a local
// build.
func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "(devel)"
}
