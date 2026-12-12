package server

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/git2-project/git2-codeplane/git-svc/internal/telemetry"
)

// Every finished RPC is counted per server, method and code, and timed.
func TestRPCMetrics(t *testing.T) {
	const method = "/grpc.health.v1.Health/Check"
	ok := telemetry.GRPCRequests.WithLabelValues("backup", method, "OK")
	notFound := telemetry.GRPCRequests.WithLabelValues("backup", method, "NotFound")
	okBefore, notFoundBefore := testutil.ToFloat64(ok), testutil.ToFloat64(notFound)

	client := healthpb.NewHealthClient(serve(t, NewBackup(discard, nil, Options{})))
	if _, err := client.Check(t.Context(), &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Check(t.Context(), &healthpb.HealthCheckRequest{Service: "nope"}); status.Code(err) != codes.NotFound {
		t.Fatalf("Check(nope) error = %v, want NOT_FOUND", err)
	}

	if got := testutil.ToFloat64(ok) - okBefore; got != 1 {
		t.Errorf("OK calls rose by %v, want 1", got)
	}
	if got := testutil.ToFloat64(notFound) - notFoundBefore; got != 1 {
		t.Errorf("NotFound calls rose by %v, want 1", got)
	}
	if n := testutil.CollectAndCount(telemetry.GRPCDuration, "gitsvc_grpc_request_duration_seconds"); n == 0 {
		t.Error("no duration recorded")
	}
}
