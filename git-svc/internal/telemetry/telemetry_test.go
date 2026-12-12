package telemetry

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel"
)

func TestTracingEnabled(t *testing.T) {
	tests := []struct {
		env  map[string]string
		want bool
	}{
		{nil, false},
		{map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4318"}, true},
		{map[string]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://collector:4318/v1/traces"}, true},
		{map[string]string{"OTEL_TRACES_EXPORTER": "console"}, true},
		{map[string]string{"OTEL_TRACES_EXPORTER": "none", "OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4318"}, false},
		{map[string]string{"OTEL_SERVICE_NAME": "git-svc"}, false},
	}
	for _, tt := range tests {
		if got := TracingEnabled(func(k string) string { return tt.env[k] }); got != tt.want {
			t.Errorf("TracingEnabled(%v) = %v, want %v", tt.env, got, tt.want)
		}
	}
}

// Without OTEL_* variables, tracing stays off and shutting it down is a
// no-op.
func TestSetupTracingOff(t *testing.T) {
	for _, k := range []string{"OTEL_TRACES_EXPORTER", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"} {
		t.Setenv(k, "")
	}
	enabled, shutdown, err := SetupTracing(t.Context())
	if err != nil || enabled {
		t.Fatalf("SetupTracing() = %v, %v; want off", enabled, err)
	}
	if err := shutdown(t.Context()); err != nil {
		t.Errorf("shutdown() = %v", err)
	}
}

// Every metric follows Prometheus' naming rules and git-svc's prefix.
func TestMetricNames(t *testing.T) {
	// Vectors show up only once they have a child.
	GRPCRequests.WithLabelValues("main", "/x.Y/Z", "OK")
	GRPCDuration.WithLabelValues("main", "/x.Y/Z")
	HTTPRequests.WithLabelValues("GET /healthz", "200")
	HTTPDuration.WithLabelValues("GET /healthz")
	HTTPBytesReceived.WithLabelValues("GET /healthz")
	HTTPBytesSent.WithLabelValues("GET /healthz")
	RelayDeliveries.WithLabelValues("ci-svc:9090", "delivered")
	RelayBackoff.WithLabelValues("ci-svc:9090")
	RelayConsecutiveFailures.WithLabelValues("ci-svc:9090")
	MaintenanceRepositories.WithLabelValues("ok")

	problems, err := testutil.GatherAndLint(Registry)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Errorf("metric %s: %s", p.Metric, p.Text)
	}
	families, err := Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		name := f.GetName()
		if !strings.HasPrefix(name, "gitsvc_") && !strings.HasPrefix(name, "go_") && !strings.HasPrefix(name, "process_") {
			t.Errorf("metric %s has neither the gitsvc_ prefix nor a runtime one", name)
		}
	}
}

// OTEL_TRACES_EXPORTER turns tracing on with the exporter it names; the
// shutdown function flushes and stops it.
func TestSetupTracingWithExporter(t *testing.T) {
	prev := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(prev) })
	t.Setenv("OTEL_TRACES_EXPORTER", "console")
	t.Setenv("OTEL_SERVICE_NAME", "git-svc-test")

	enabled, shutdown, err := SetupTracing(t.Context())
	if err != nil || !enabled {
		t.Fatalf("SetupTracing() = %v, %v; want on", enabled, err)
	}
	_, span := Tracer().Start(t.Context(), "probe")
	if !span.SpanContext().IsValid() || !span.IsRecording() {
		t.Error("spans are not recorded with tracing on")
	}
	span.End()
	if err := shutdown(t.Context()); err != nil {
		t.Errorf("shutdown() = %v", err)
	}
}
