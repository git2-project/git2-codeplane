// Package telemetry holds git-svc's Prometheus metrics and sets up its
// OpenTelemetry traces (ADR 0020).
//
// Metrics are served on GET /metrics of the HTTP port. Every metric is
// named gitsvc_*. Labels are bounded: gRPC methods, HTTP routes, status
// codes, subscriber addresses and results, never user IDs, repository IDs,
// names or paths.
package telemetry

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Registry holds every git-svc metric, with the Go runtime and process
// collectors. It is not the global default registry, so that libraries
// cannot add metrics to git-svc's endpoint behind its back.
var Registry = prometheus.NewRegistry()

// durationBuckets fit calls from a millisecond (a ref listing) to ten
// minutes (a large clone or archive); longer ones land in +Inf.
var durationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600}

// gRPC, both ports.
var (
	// GRPCRequests counts finished RPCs. server is "main" or "backup".
	GRPCRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gitsvc_grpc_requests_total",
		Help: "Finished gRPC calls, by server (main, backup), full method and status code.",
	}, []string{"server", "method", "code"})
	// GRPCDuration is the time from the call's start to its status.
	GRPCDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "gitsvc_grpc_request_duration_seconds",
		Help:    "Duration of gRPC calls until their status, by server and full method.",
		Buckets: durationBuckets,
	}, []string{"server", "method"})
)

// Smart HTTP and the other routes of the HTTP port.
var (
	// HTTPRequests counts finished requests. route is the matched pattern,
	// such as "POST /{repo}/git-receive-pack", or "none".
	HTTPRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gitsvc_http_requests_total",
		Help: "Finished HTTP requests, by matched route and status code.",
	}, []string{"route", "code"})
	// HTTPDuration is the time a request took, body and response included.
	HTTPDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "gitsvc_http_request_duration_seconds",
		Help:    "Duration of HTTP requests, by matched route.",
		Buckets: durationBuckets,
	}, []string{"route"})
	// HTTPBytesReceived and HTTPBytesSent count request and response bodies.
	HTTPBytesReceived = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gitsvc_http_received_bytes_total",
		Help: "Bytes of HTTP request bodies, by matched route.",
	}, []string{"route"})
	HTTPBytesSent = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gitsvc_http_sent_bytes_total",
		Help: "Bytes of HTTP response bodies, by matched route.",
	}, []string{"route"})

	// GitOperationsInFlight and GitOperationsLimit show how full the pool of
	// clones, fetches, pushes and ref advertisements is.
	GitOperationsInFlight = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "gitsvc_git_operations_in_flight",
		Help: "Git operations (clone, fetch, push, ref advertisement) running now.",
	})
	GitOperationsLimit = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "gitsvc_git_operations_limit",
		Help: "Git operations that may run at once; more get 503.",
	})
	// GitOperationsRefused counts requests answered 503 because the pool was
	// full.
	GitOperationsRefused = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "gitsvc_git_operations_refused_total",
		Help: "Git requests refused with 503 because the limit of Git operations was reached.",
	})

	// PushEventsLost counts pushes that changed refs but whose
	// RepositoryPushed event could not be written.
	PushEventsLost = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "gitsvc_push_events_lost_total",
		Help: "Pushes that changed refs but whose RepositoryPushed event could not be written.",
	})
)

// Archives (CommitService.GetArchive).
var (
	ArchivesInFlight = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "gitsvc_archives_in_flight",
		Help: "Archives being written now.",
	})
	ArchivesLimit = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "gitsvc_archives_limit",
		Help: "Archives that may be written at once; more get UNAVAILABLE.",
	})
	ArchivesRefused = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "gitsvc_archives_refused_total",
		Help: "GetArchive calls refused with UNAVAILABLE because the limit was reached.",
	})
)

// Event relay and outbox.
var (
	// RelayDeliveries counts Deliver calls by their outcome: "delivered",
	// "refused" (dropped for this subscriber) or "retry".
	RelayDeliveries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gitsvc_relay_deliveries_total",
		Help: "Deliver calls to event subscribers, by subscriber and result (delivered, refused, retry).",
	}, []string{"subscriber", "result"})
	// RelayBackoff is how long a subscriber's events wait before the next
	// try; 0 while it answers.
	RelayBackoff = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gitsvc_relay_backoff_seconds",
		Help: "Pause before the next delivery to a subscriber after failures in a row; 0 while it answers.",
	}, []string{"subscriber"})
	// RelayConsecutiveFailures is the failures in a row of a subscriber.
	RelayConsecutiveFailures = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gitsvc_relay_consecutive_failures",
		Help: "Retryable delivery failures in a row, by subscriber.",
	}, []string{"subscriber"})

	// OutboxPruned counts delivered rows deleted after the retention.
	OutboxPruned = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "gitsvc_outbox_pruned_rows_total",
		Help: "Delivered outbox rows deleted after the retention.",
	})
	// OutboxPruneLastSuccess is when a prune last finished without error.
	OutboxPruneLastSuccess = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "gitsvc_outbox_prune_last_success_timestamp_seconds",
		Help: "Unix time of the last outbox prune that finished without error.",
	})
	// OutboxPruneFailures counts prunes that failed.
	OutboxPruneFailures = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "gitsvc_outbox_prune_failures_total",
		Help: "Outbox prunes that failed.",
	})
)

// Maintenance (git gc --auto in each repository).
var (
	// MaintenanceRepositories counts repositories per pass result: "ok",
	// "failed" or "gone".
	MaintenanceRepositories = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gitsvc_maintenance_repositories_total",
		Help: "Repositories handled by maintenance passes, by result (ok, failed, gone).",
	}, []string{"result"})
	// MaintenanceLastPass is when the last pass ended.
	MaintenanceLastPass = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "gitsvc_maintenance_last_pass_timestamp_seconds",
		Help: "Unix time when the last maintenance pass ended.",
	})
	// MaintenanceLastPassDuration is how long the last pass took.
	MaintenanceLastPassDuration = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "gitsvc_maintenance_last_pass_duration_seconds",
		Help: "Duration of the last maintenance pass.",
	})
)

func init() {
	Registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		GRPCRequests, GRPCDuration,
		HTTPRequests, HTTPDuration, HTTPBytesReceived, HTTPBytesSent,
		GitOperationsInFlight, GitOperationsLimit, GitOperationsRefused, PushEventsLost,
		ArchivesInFlight, ArchivesLimit, ArchivesRefused,
		RelayDeliveries, RelayBackoff, RelayConsecutiveFailures,
		OutboxPruned, OutboxPruneLastSuccess, OutboxPruneFailures,
		MaintenanceRepositories, MaintenanceLastPass, MaintenanceLastPassDuration,
	)
}
