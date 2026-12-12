// Command git-svc is git2's Git service: it stores bare repositories on disk
// and exposes them to other git2 services over gRPC, and to git clients
// over Git's smart HTTP protocol (behind the gateway).
//
// Usage:
//
//	git-svc [serve]
//
// Configuration comes from environment variables; see package config. The
// database schema comes from the git2 repo's migrations: git-svc checks
// that it is there but never changes it.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	eventsv1 "github.com/git2-project/git2-codeplane/gen/go/events/v1"
	"github.com/git2-project/git2-codeplane/git-svc/internal/browse"
	"github.com/git2-project/git2-codeplane/git-svc/internal/config"
	"github.com/git2-project/git2-codeplane/git-svc/internal/db"
	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
	"github.com/git2-project/git2-codeplane/git-svc/internal/maintenance"
	"github.com/git2-project/git2-codeplane/git-svc/internal/merge"
	"github.com/git2-project/git2-codeplane/git-svc/internal/relay"
	"github.com/git2-project/git2-codeplane/git-svc/internal/repo"
	"github.com/git2-project/git2-codeplane/git-svc/internal/server"
	"github.com/git2-project/git2-codeplane/git-svc/internal/smarthttp"
	"github.com/git2-project/git2-codeplane/git-svc/internal/storage"
	"github.com/git2-project/git2-codeplane/git-svc/internal/telemetry"
)

// shutdownTimeout is how long in-flight RPCs, clones and pushes get to
// finish on SIGTERM.
const shutdownTimeout = 20 * time.Second

// traceFlushTimeout bounds sending the last spans on shutdown.
const traceFlushTimeout = 5 * time.Second

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	if len(args) > 0 && args[0] != "serve" {
		log.Error("unknown command", slog.String("command", args[0]), slog.String("usage", "git-svc [serve]"))
		return 2
	}

	cfg, err := config.Load()
	if err != nil {
		log.Error("invalid configuration", slog.String("err", err.Error()))
		return 1
	}
	log = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := serve(ctx, log, cfg); err != nil {
		log.Error("git-svc failed", slog.String("err", err.Error()))
		return 1
	}
	return 0
}

// serve runs the startup checks, then serves gRPC and HTTP until ctx is
// canceled.
func serve(ctx context.Context, log *slog.Logger, cfg config.Config) error {
	layout := storage.NewLayout(cfg.StorageRoot)
	if err := layout.EnsureDirs(); err != nil {
		return err
	}

	git, err := gitcmd.New(layout.HomeDir())
	if err != nil {
		return err
	}
	version, err := git.CheckVersion(ctx, gitcmd.MinVersion)
	if err != nil {
		return err
	}
	log.Info("git found", slog.String("path", git.Path()), slog.String("version", version.String()))

	tracing, stopTracing, err := telemetry.SetupTracing(ctx)
	if err != nil {
		return err
	}
	defer func() {
		// Flush the spans of the last requests; the servers have stopped.
		flushCtx, cancel := context.WithTimeout(context.Background(), traceFlushTimeout)
		defer cancel()
		if err := stopTracing(flushCtx); err != nil {
			log.Warn("flush traces", slog.String("err", err.Error()))
		}
	}()
	log.Info("telemetry", slog.Bool("tracing", tracing), slog.String("metrics", "GET /metrics on the HTTP port"))

	store := storage.NewStore(layout, git)
	store.SetMaxRestoreSize(cfg.MaxRestoreSize)
	// Nothing is served yet, so no restore is running (ADR 0015). Leftovers
	// only take disk space, so failing to remove them does not stop git-svc.
	switch n, err := store.RemoveRestoreLeftovers(); {
	case err != nil:
		log.Warn("remove unfinished restores", slog.String("err", err.Error()))
	case n > 0:
		log.Info("removed unfinished restores", slog.Int("count", n))
	}

	pool, err := db.Open(ctx, cfg.PostgresDSN, cfg.PostgresMaxConns)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.CheckSchema(ctx, pool); err != nil {
		return err
	}
	log.Info("database ready")
	registerOutboxMetrics(log, relay.NewPGStore(pool))

	repos := repo.NewService(pool, store, log)
	reader := browse.NewService(repos, layout, git)
	merger := merge.NewService(repos, layout, git, log)
	grpcSrv := server.New(log, repos, reader, merger, server.Options{Reflection: cfg.Dev})
	httpSrv, err := smarthttp.New(smarthttp.Options{
		Log:    log,
		Layout: layout,
		Git:    git,
		Repos:  repos,
		Pushes: repos,
		Ready:  pool.Ping,
	})
	if err != nil {
		return err
	}

	stopRelay, err := startRelay(ctx, log, cfg.EventSinks, relay.NewPGStore(pool))
	if err != nil {
		return err
	}
	defer stopRelay()
	defer startMaintenance(ctx, log, maintenance.New(layout, git, log))()
	defer startPruner(ctx, log, relay.NewPruner(relay.NewPGStore(pool), cfg.OutboxRetention, log))()

	listen := (&net.ListenConfig{}).Listen
	grpcLis, err := listen(ctx, "tcp", cfg.GRPCAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.GRPCAddr, err)
	}
	httpLis, err := listen(ctx, "tcp", cfg.HTTPAddr)
	if err != nil {
		_ = grpcLis.Close()
		return fmt.Errorf("listen on %s: %w", cfg.HTTPAddr, err)
	}
	listeners := []listener{
		{name: "gRPC", srv: grpcSrv, lis: grpcLis},
		{name: "HTTP", srv: httpSrv, lis: httpLis},
	}
	attrs := []any{
		slog.String("grpc_addr", grpcLis.Addr().String()),
		slog.String("http_addr", httpLis.Addr().String()),
	}
	// BundleService has a port of its own, which Deploy opens only to
	// backup-svc and git2ctl restore (ADR 0015).
	if cfg.BackupAddr == "" {
		log.Info("backup port off: BundleService is not served", slog.String("variable", config.EnvBackupAddr))
	} else {
		backupLis, err := listen(ctx, "tcp", cfg.BackupAddr)
		if err != nil {
			_ = grpcLis.Close()
			_ = httpLis.Close()
			return fmt.Errorf("listen on %s: %w", cfg.BackupAddr, err)
		}
		listeners = append(listeners, listener{name: "backup gRPC", srv: server.NewBackup(log, repos, server.Options{Reflection: cfg.Dev}), lis: backupLis})
		attrs = append(attrs, slog.String("backup_addr", backupLis.Addr().String()))
	}
	log.Info("serving", append(attrs, slog.Bool("dev", cfg.Dev))...)
	return serveUntilDone(ctx, log, listeners...)
}

// registerOutboxMetrics adds the outbox backlog to the metrics. A second
// registration (tests call serve more than once) keeps the first.
func registerOutboxMetrics(log *slog.Logger, store relay.StatsStore) {
	err := telemetry.Registry.Register(relay.NewOutboxCollector(store, log))
	var already prometheus.AlreadyRegisteredError
	if err != nil && !errors.As(err, &already) {
		log.Warn("metrics: outbox backlog not registered", slog.String("err", err.Error()))
	}
}

// startRelay starts the event relay when sinks are configured (ADR 0014).
// The returned stop function cancels it, waits until it has marked what it
// delivered, and closes its connections; serve calls it before the
// database pool closes. Without sinks the relay does not run and events
// wait in the outbox.
func startRelay(ctx context.Context, log *slog.Logger, sinks []config.EventSink, store relay.Store) (stop func(), err error) {
	if len(sinks) == 0 {
		log.Info("event relay off: no subscribers configured; events wait in the outbox",
			slog.String("variable", config.EnvEventSinks))
		return func() {}, nil
	}

	var conns []*grpc.ClientConn
	closeAll := func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}
	subs := make([]relay.Subscriber, 0, len(sinks))
	names := make([]string, 0, len(sinks))
	for _, s := range sinks {
		// Plain gRPC: subscribers are reachable only on the instance
		// network, like git-svc itself. NewClient connects on first use.
		conn, err := grpc.NewClient(s.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("event subscriber %s: %w", s.Addr, err)
		}
		conns = append(conns, conn)
		subs = append(subs, relay.Subscriber{Name: s.Addr, Types: s.Types, Client: eventsv1.NewEventSinkClient(conn)})
		names = append(names, s.Addr)
	}
	r, err := relay.New(relay.Options{Store: store, Subscribers: subs, Log: log})
	if err != nil {
		closeAll()
		return nil, err
	}

	relayCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(relayCtx)
	}()
	log.Info("event relay started", slog.Any("subscribers", names))
	return func() {
		cancel()
		<-done
		closeAll()
		log.Info("event relay stopped")
	}, nil
}

// startMaintenance runs job, which repacks the repositories every hour
// outside requests (ADR 0012). The returned stop function stops it and
// waits until git has exited; serve calls it before it returns.
func startMaintenance(ctx context.Context, log *slog.Logger, job *maintenance.Job) (stop func()) {
	jobCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		job.Run(jobCtx)
	}()
	log.Info("maintenance started",
		slog.Duration("first_pass_in", maintenance.FirstDelay),
		slog.Duration("interval", maintenance.Interval))
	return func() {
		cancel()
		<-done
		log.Info("maintenance stopped")
	}
}

// startPruner runs pruner, which deletes delivered outbox rows older than
// the retention (ADR 0014). It runs whether or not the relay does: rows
// delivered before a restart without subscribers still go. The returned
// stop function stops it; serve calls it before the database pool closes.
func startPruner(ctx context.Context, log *slog.Logger, pruner *relay.Pruner) (stop func()) {
	pruneCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		pruner.Run(pruneCtx)
	}()
	log.Info("outbox pruner started", slog.Duration("retention", pruner.Retention()),
		slog.Duration("interval", relay.PruneInterval))
	return func() {
		cancel()
		<-done
	}
}

// servable is what serveUntilDone runs: server.Server and smarthttp.Server.
type servable interface {
	// Serve serves on lis until Shutdown; then it returns nil.
	Serve(lis net.Listener) error
	// Shutdown waits for in-flight requests until ctx ends.
	Shutdown(ctx context.Context)
}

// listener is a server and the listener it serves on.
type listener struct {
	name string
	srv  servable
	lis  net.Listener
}

// serveUntilDone runs every server until ctx is canceled or one of them
// fails, then shuts them all down gracefully.
func serveUntilDone(ctx context.Context, log *slog.Logger, listeners ...listener) error {
	served := make(chan error, len(listeners))
	for _, l := range listeners {
		go func() {
			if err := l.srv.Serve(l.lis); err != nil {
				served <- fmt.Errorf("%s server stopped: %w", l.name, err)
				return
			}
			served <- nil
		}()
	}

	var failed error
	select {
	case failed = <-served:
		if failed == nil {
			failed = errors.New("a server stopped unexpectedly")
		}
	case <-ctx.Done():
	}

	log.Info("shutting down", slog.String("timeout", shutdownTimeout.String()))
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, l := range listeners {
		wg.Go(func() { l.srv.Shutdown(shutdownCtx) })
	}
	wg.Wait()
	log.Info("stopped")
	return failed
}
