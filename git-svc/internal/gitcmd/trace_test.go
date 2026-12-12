package gitcmd

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestSubcommand(t *testing.T) {
	for args, want := range map[string][]string{
		"version":      {"version"},
		"receive-pack": {"-c", "core.hooksPath=/h", "-c", "receive.autogc=false", "receive-pack", "--stateless-rpc", "/r"},
		"archive":      {"-C", "/r", "--no-pager", "archive", "HEAD"},
		"unknown":      {"-c", "x=y"},
	} {
		if got := subcommand(want); got != args {
			t.Errorf("subcommand(%q) = %q, want %q", want, got, args)
		}
	}
}

// A git process gets a span only inside a traced request, as a child of it,
// named after the subcommand and without the arguments.
func TestGitSpans(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	r, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(context.Background(), "", "version"); err != nil {
		t.Fatal(err)
	}
	if n := len(rec.Ended()); n != 0 {
		t.Fatalf("%d spans for a git call outside a request, want 0", n)
	}

	ctx, parent := tp.Tracer("test").Start(context.Background(), "request")
	if _, err := r.Run(ctx, "", "version"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(ctx, "", "rev-parse", "--verify", "no-such-ref"); err == nil {
		t.Fatal("rev-parse of a missing ref succeeded")
	}
	parent.End()

	spans := rec.Ended()
	if len(spans) != 3 {
		t.Fatalf("%d spans, want 2 git spans and the request", len(spans))
	}
	for i, want := range []string{"git version", "git rev-parse"} {
		s := spans[i]
		if s.Name() != want || s.Parent().SpanID() != parent.SpanContext().SpanID() {
			t.Errorf("span %d = %q (parent %s), want %q under the request", i, s.Name(), s.Parent().SpanID(), want)
		}
		for _, a := range s.Attributes() {
			if v := a.Value.String(); v == "no-such-ref" || v == "--verify" {
				t.Errorf("span %q records an argument: %s=%s", s.Name(), a.Key, v)
			}
		}
	}
	if spans[0].Status().Code.String() != "Unset" || spans[1].Status().Code.String() != "Error" {
		t.Errorf("statuses = %v, %v; want Unset for success and Error for failure", spans[0].Status().Code, spans[1].Status().Code)
	}
}
