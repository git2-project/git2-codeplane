// Package server wires git-svc's gRPC services, interceptors and the
// mapping from domain errors to gRPC status codes.
package server

import (
	"context"
	"log/slog"
	"net"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	gitv1 "github.com/git2-project/git2-codeplane/gen/go/git/v1"
	"github.com/git2-project/git2-codeplane/git-svc/internal/browse"
	"github.com/git2-project/git2-codeplane/git-svc/internal/merge"
	"github.com/git2-project/git2-codeplane/git-svc/internal/repo"
)

// mainServices are the gRPC services of git-svc's main port, which the
// gateway, dash-api and ci-svc call.
var mainServices = []string{
	gitv1.RepositoryService_ServiceDesc.ServiceName,
	gitv1.RefService_ServiceDesc.ServiceName,
	gitv1.CommitService_ServiceDesc.ServiceName,
	gitv1.DiffService_ServiceDesc.ServiceName,
	gitv1.OperationService_ServiceDesc.ServiceName,
}

// backupServices are the gRPC services of the backup port, which only
// backup-svc and git2ctl restore may reach (ADR 0015).
var backupServices = []string{
	gitv1.BundleService_ServiceDesc.ServiceName,
}

// Options configure New and NewBackup.
type Options struct {
	// Reflection registers the gRPC server reflection service. Dev only.
	Reflection bool
}

// Server is one of git-svc's gRPC servers.
type Server struct {
	grpc   *grpc.Server
	health *health.Server
	names  []string // what health reports on: "" and every service
}

// New builds the main gRPC server with its interceptors: RepositoryService
// backed by repos, RefService, CommitService and DiffService backed by
// reader, OperationService backed by merger, and the health service.
// BundleService is not on it: see NewBackup. Health reports NOT_SERVING
// until Serve is called.
func New(log *slog.Logger, repos *repo.Service, reader *browse.Service, merger *merge.Service, opts Options) *Server {
	s := newServer(log, opts, "main", mainServices)
	gitv1.RegisterRepositoryServiceServer(s.grpc, &repositoryServer{repos: repos, log: log})
	gitv1.RegisterRefServiceServer(s.grpc, &refServer{reader: reader, log: log})
	gitv1.RegisterCommitServiceServer(s.grpc, &commitServer{reader: reader, log: log})
	gitv1.RegisterDiffServiceServer(s.grpc, &diffServer{reader: reader, log: log})
	gitv1.RegisterOperationServiceServer(s.grpc, &operationServer{merger: merger, log: log})
	return s
}

// NewBackup builds the gRPC server of the backup port: BundleService backed
// by repos, and the health service, with the same interceptors as New. It
// reads and writes repositories whatever their owner, so it has a port of
// its own that Deploy opens only to backup-svc and git2ctl restore (ADR
// 0015).
func NewBackup(log *slog.Logger, repos *repo.Service, opts Options) *Server {
	s := newServer(log, opts, "backup", backupServices)
	gitv1.RegisterBundleServiceServer(s.grpc, &bundleServer{repos: repos, log: log})
	return s
}

// newServer builds a gRPC server with git-svc's interceptors and a health
// service that reports on services. name ("main" or "backup") labels its
// metrics. Each call gets an OpenTelemetry server span, a child of the
// caller's traceparent; spans go nowhere while tracing is off.
func newServer(log *slog.Logger, opts Options, name string, services []string) *Server {
	gs := grpc.NewServer(
		grpc.StatsHandler(otelgrpc.NewServerHandler()),
		grpc.ChainUnaryInterceptor(logUnary(log, name), recoverUnary(log)),
		grpc.ChainStreamInterceptor(logStream(log, name), recoverStream(log)),
	)
	names := append([]string{""}, services...)
	hs := health.NewServer()
	for _, name := range names {
		hs.SetServingStatus(name, healthpb.HealthCheckResponse_NOT_SERVING)
	}
	healthpb.RegisterHealthServer(gs, hs)
	if opts.Reflection {
		reflection.Register(gs)
	}
	return &Server{grpc: gs, health: hs, names: names}
}

// Serve marks the server healthy and serves on lis until Shutdown is called.
func (s *Server) Serve(lis net.Listener) error {
	for _, name := range s.names {
		s.health.SetServingStatus(name, healthpb.HealthCheckResponse_SERVING)
	}
	return s.grpc.Serve(lis)
}

// Shutdown marks the server unhealthy, then waits for in-flight RPCs to
// finish. If ctx ends first, the remaining RPCs are canceled.
func (s *Server) Shutdown(ctx context.Context) {
	s.health.Shutdown()

	done := make(chan struct{})
	go func() {
		s.grpc.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		s.grpc.Stop()
		<-done
	}
}
