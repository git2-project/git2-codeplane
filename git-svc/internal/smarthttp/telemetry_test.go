package smarthttp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/git2-project/git2-codeplane/git-svc/internal/telemetry"
)

// /metrics serves Prometheus text with the HTTP request counter labelled by
// route, and never with a repository ID.
func TestMetricsEndpoint(t *testing.T) {
	env := newTestEnv(t)
	id := env.createRepo(t)
	refs := telemetry.HTTPRequests.WithLabelValues("GET /{repo}/info/refs", "200")
	before := testutil.ToFloat64(refs)
	env.clone(t, id)
	if got := testutil.ToFloat64(refs) - before; got != 1 {
		t.Errorf("ref advertisements counted: %v, want 1", got)
	}

	resp := env.do(t, http.MethodGet, "/metrics", nil, nil)
	if resp.status != http.StatusOK || !strings.HasPrefix(resp.header.Get("Content-Type"), "text/plain") {
		t.Fatalf("/metrics = %d %s, want 200 text/plain", resp.status, resp.header.Get("Content-Type"))
	}
	for _, want := range []string{
		`gitsvc_http_requests_total{code="200",route="POST /{repo}/git-upload-pack"}`,
		`gitsvc_git_operations_limit 32`,
		"go_goroutines",
	} {
		if !strings.Contains(resp.body, want) {
			t.Errorf("/metrics lacks %s", want)
		}
	}
	if strings.Contains(resp.body, id.String()) {
		t.Errorf("/metrics names repository %s", id)
	}

	// A path no route matches is counted under route "none", not under the
	// path itself.
	if st := env.do(t, http.MethodGet, "/no/such/path", nil, nil).status; st != http.StatusNotFound {
		t.Fatalf("unknown path = %d, want 404", st)
	}
	resp = env.do(t, http.MethodGet, "/metrics", nil, nil)
	if !strings.Contains(resp.body, `gitsvc_http_requests_total{code="404",route="none"}`) || strings.Contains(resp.body, "/no/such/path") {
		t.Error(`an unknown path is not counted under route="none"`)
	}
}

// A full pool of Git operations is counted, and the in-flight gauge follows
// the slots.
func TestGitOperationMetrics(t *testing.T) {
	env := newTestEnv(t, func(o *Options) { o.MaxGitOperations = 1 })
	inFlight := testutil.ToFloat64(telemetry.GitOperationsInFlight)
	refused := testutil.ToFloat64(telemetry.GitOperationsRefused)

	release, ok := env.srv.acquireGitSlot(httptest.NewRecorder())
	if !ok {
		t.Fatal("first slot refused")
	}
	if got := testutil.ToFloat64(telemetry.GitOperationsInFlight) - inFlight; got != 1 {
		t.Errorf("in flight rose by %v, want 1", got)
	}
	w := httptest.NewRecorder()
	if _, ok := env.srv.acquireGitSlot(w); ok || w.Code != http.StatusServiceUnavailable {
		t.Fatalf("second slot: ok = %v, status %d; want 503", ok, w.Code)
	}
	if got := testutil.ToFloat64(telemetry.GitOperationsRefused) - refused; got != 1 {
		t.Errorf("refused rose by %v, want 1", got)
	}
	release()
	if got := testutil.ToFloat64(telemetry.GitOperationsInFlight) - inFlight; got != 0 {
		t.Errorf("in flight after release: %v above the start, want 0", got)
	}
}

// With tracing on, a request becomes a server span under the gateway's
// traceparent, named after its route and carrying the repository ID, and
// each git process is a child span of it.
func TestRequestSpans(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		_ = tp.Shutdown(context.Background())
	})

	env := newTestEnv(t)
	id := env.createRepo(t)
	const traceID, parentID = "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"
	resp := env.do(t, http.MethodGet, "/"+id.String()+".git/info/refs?service="+serviceUploadPack,
		map[string]string{"traceparent": "00-" + traceID + "-" + parentID + "-01"}, nil)
	if resp.status != http.StatusOK {
		t.Fatalf("info/refs = %d", resp.status)
	}

	var server, git sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		switch s.Name() {
		case "GET /{repo}/info/refs":
			server = s
		case "git upload-pack":
			git = s
		}
	}
	if server == nil || git == nil {
		t.Fatalf("spans %v, want the request and git upload-pack", names(rec.Ended()))
	}
	if server.SpanContext().TraceID().String() != traceID || server.Parent().SpanID().String() != parentID {
		t.Errorf("request span in trace %s under %s, want %s under %s",
			server.SpanContext().TraceID(), server.Parent().SpanID(), traceID, parentID)
	}
	if git.Parent().SpanID() != server.SpanContext().SpanID() {
		t.Error("the git span is not a child of the request span")
	}
	attrs := map[string]string{}
	for _, a := range server.Attributes() {
		attrs[string(a.Key)] = a.Value.String()
	}
	if attrs["git2.repository_id"] != id.String() || attrs["http.response.status_code"] != "200" || attrs["http.route"] != "GET /{repo}/info/refs" {
		t.Errorf("request span attributes = %v", attrs)
	}
}

func names(spans []sdktrace.ReadOnlySpan) []string {
	out := make([]string, 0, len(spans))
	for _, s := range spans {
		out = append(out, s.Name())
	}
	return out
}
