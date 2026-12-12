package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	gitv1 "github.com/git2-project/git2-codeplane/gen/go/git/v1"
)

var discard = slog.New(slog.DiscardHandler)

// These tests never call RepositoryService, so it needs no repo.Service.
// The RPCs are covered by the integration tests.

func TestHealthLifecycle(t *testing.T) {
	for _, tt := range []struct {
		name     string
		srv      *Server
		services []string
	}{
		{"main", New(discard, nil, nil, nil, Options{}), mainServices},
		{"backup", NewBackup(discard, nil, Options{}), backupServices},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := healthpb.NewHealthClient(serve(t, tt.srv))
			for _, service := range append([]string{""}, tt.services...) {
				resp, err := client.Check(t.Context(), &healthpb.HealthCheckRequest{Service: service})
				if err != nil {
					t.Fatalf("Check(%q) error = %v", service, err)
				}
				if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
					t.Errorf("Check(%q) status = %v, want SERVING", service, resp.GetStatus())
				}
			}
			// The other port's services are not reported.
			other := backupServices[0]
			if tt.name == "backup" {
				other = mainServices[0]
			}
			if _, err := client.Check(t.Context(), &healthpb.HealthCheckRequest{Service: other}); status.Code(err) != codes.NotFound {
				t.Errorf("Check(%q) error = %v, want NOT_FOUND", other, err)
			}
		})
	}
}

func TestRegisteredServices(t *testing.T) {
	const reflectionService = "grpc.reflection.v1.ServerReflection"
	health := healthpb.Health_ServiceDesc.ServiceName
	for _, dev := range []bool{false, true} {
		for _, tt := range []struct {
			name string
			srv  *Server
			want []string
		}{
			{"main", New(discard, nil, nil, nil, Options{Reflection: dev}), append([]string{health}, mainServices...)},
			{"backup", NewBackup(discard, nil, Options{Reflection: dev}), append([]string{health}, backupServices...)},
		} {
			services := tt.srv.grpc.GetServiceInfo()
			if _, ok := services[reflectionService]; ok != dev {
				t.Errorf("%s, Reflection=%v: reflection registered = %v", tt.name, dev, ok)
			}
			for name := range services {
				if strings.HasPrefix(name, "grpc.reflection.") { // v1 and v1alpha
					delete(services, name)
				}
			}
			if len(services) != len(tt.want) {
				t.Errorf("%s, Reflection=%v: %d services registered, want %v", tt.name, dev, len(services), tt.want)
			}
			for _, name := range tt.want {
				if _, ok := services[name]; !ok {
					t.Errorf("%s, Reflection=%v: %s not registered", tt.name, dev, name)
				}
			}
		}
	}
}

// BundleService answers only on the backup port, and the other services
// only on the main port (ADR 0015).
func TestBundleServiceOnlyOnBackupPort(t *testing.T) {
	main := serve(t, New(discard, nil, nil, nil, Options{}))
	backup := serve(t, NewBackup(discard, nil, Options{}))

	stream, err := gitv1.NewBundleServiceClient(main).CreateBundle(t.Context(), &gitv1.CreateBundleRequest{RepositoryId: "x"})
	if err == nil {
		_, err = stream.Recv()
	}
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("CreateBundle on the main port: error = %v, want UNIMPLEMENTED", err)
	}
	_, err = gitv1.NewRepositoryServiceClient(backup).GetRepository(t.Context(), &gitv1.GetRepositoryRequest{Id: "x"})
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("GetRepository on the backup port: error = %v, want UNIMPLEMENTED", err)
	}
	// On its own port, BundleService runs: a bad ID is the handler's
	// INVALID_ARGUMENT, before repos is needed.
	stream, err = gitv1.NewBundleServiceClient(backup).CreateBundle(t.Context(), &gitv1.CreateBundleRequest{RepositoryId: "x"})
	if err == nil {
		_, err = stream.Recv()
	}
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("CreateBundle on the backup port: error = %v, want INVALID_ARGUMENT from the handler", err)
	}
}

// serve serves srv on a local port until the test ends, then checks that
// Serve returned nil after Shutdown. It returns a client connection.
func serve(t *testing.T, srv *Server) *grpc.ClientConn {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(lis) }()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
		if err := <-served; err != nil {
			t.Errorf("Serve() error = %v, want nil after Shutdown", err)
		}
	})
	return conn
}

func TestLogStream(t *testing.T) {
	var logs bytes.Buffer
	interceptor := logStream(slog.New(slog.NewJSONHandler(&logs, nil)), "main")
	info := &grpc.StreamServerInfo{FullMethod: "/git.v1.BundleService/RestoreBundle", IsClientStream: true}

	err := interceptor(nil, &fakeStream{ctx: t.Context()}, info, func(any, grpc.ServerStream) error {
		return status.Error(codes.AlreadyExists, "the repository already has its files")
	})
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("error = %v, want the handler's", err)
	}
	var line struct {
		Level, Msg, Method, Code string
	}
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatalf("log %q: %v", logs.String(), err)
	}
	if line.Level != "INFO" || line.Msg != "rpc" || line.Method != info.FullMethod || line.Code != "AlreadyExists" {
		t.Errorf("log line = %+v, want INFO rpc %s AlreadyExists", line, info.FullMethod)
	}
}

// fakeStream is a grpc.ServerStream that only has a context.
type fakeStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (f *fakeStream) Context() context.Context { return f.ctx }

func TestRecoverUnary(t *testing.T) {
	interceptor := recoverUnary(discard)
	info := &grpc.UnaryServerInfo{FullMethod: "/test.v1.Test/Panic"}

	_, err := interceptor(t.Context(), nil, info, func(context.Context, any) (any, error) {
		panic("boom")
	})

	st, _ := status.FromError(err)
	if st.Code() != codes.Internal || st.Message() != "internal error" {
		t.Errorf("error = %v, want Internal 'internal error'", err)
	}
}
