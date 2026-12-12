# 0020. Metrics and traces

- Status: Proposed. Needs Ceyda (Deploy), who scrapes and collects them.
- Date: 2026-12-12
- Issue: #48 (NFR-32)

## Context

NFR-32 asks every service to export OpenTelemetry traces and Prometheus metrics, with Grafana dashboards, checked on the integration instance. git-svc exported nothing: a stuck event subscriber, a full archive pool or a failing `gc` showed only in the logs (ADR 0014 listed "no metrics yet").

No other git2 service exports metrics or traces yet, so there is no team convention to follow.

## Decision

### Metrics: Prometheus, on the HTTP port

- **`GET /metrics` on git-svc's HTTP port** (`GIT2_GITSVC_HTTP_ADDR`, `:9080`), next to `/healthz` and `/readyz`. No new port and no new variable. The gateway routes only Git paths to git-svc, so `/metrics` is not reachable from outside the instance.
- **`prometheus/client_golang`**, with a registry of git-svc's own (not the global one), so that a library cannot add metrics behind git-svc's back. It also holds the Go runtime and process collectors.
- **Every metric is `gitsvc_*`.** The names follow Prometheus' rules (`_total` for counters, base units, `_seconds`, `_bytes`); a test lints them.
- **Bounded labels only:** the gRPC server (`main`, `backup`), full method and code; the HTTP route, which is the mux pattern that matched (such as `POST /{repo}/git-receive-pack`, or `none`), and status code; the subscriber's address from `GIT2_GITSVC_EVENT_SINKS`; and fixed result values. Never user IDs, repository IDs, names or paths, for cardinality and privacy.

| Area | Metrics |
|---|---|
| gRPC (both ports) | `gitsvc_grpc_requests_total{server,method,code}`, `gitsvc_grpc_request_duration_seconds{server,method}` |
| HTTP port | `gitsvc_http_requests_total{route,code}`, `gitsvc_http_request_duration_seconds{route}`, `gitsvc_http_received_bytes_total{route}`, `gitsvc_http_sent_bytes_total{route}` |
| Git operations (32 at once) | `gitsvc_git_operations_in_flight`, `gitsvc_git_operations_limit`, `gitsvc_git_operations_refused_total` |
| Push events | `gitsvc_push_events_lost_total`: refs changed, `RepositoryPushed` not written |
| Archives (8 at once) | `gitsvc_archives_in_flight`, `gitsvc_archives_limit`, `gitsvc_archives_refused_total` |
| Relay | `gitsvc_relay_deliveries_total{subscriber,result}` (`delivered`, `refused`, `retry`), `gitsvc_relay_backoff_seconds{subscriber}`, `gitsvc_relay_consecutive_failures{subscriber}` |
| Outbox | `gitsvc_outbox_pending_events`, `gitsvc_outbox_oldest_pending_age_seconds`, `gitsvc_outbox_stats_up`, read at each scrape; `gitsvc_outbox_pruned_rows_total`, `gitsvc_outbox_prune_failures_total`, `gitsvc_outbox_prune_last_success_timestamp_seconds` |
| Maintenance | `gitsvc_maintenance_repositories_total{result}` (`ok`, `failed`, `gone`), `gitsvc_maintenance_last_pass_timestamp_seconds`, `gitsvc_maintenance_last_pass_duration_seconds` |

- **The outbox backlog is read at scrape time**, with one query on the partial index of pending rows, bounded to 2 seconds. It works when the relay is off, which is when events pile up. If the database does not answer, the scrape still succeeds with `gitsvc_outbox_stats_up 0`.
- **Histograms** use one set of buckets from 5 ms to 10 min. Longer clones land in `+Inf`; their count and sum still give the rate and the mean.
- gRPC metrics come from git-svc's own interceptors, which already log every call, not from a separate middleware library.

### Traces: OpenTelemetry, off unless configured

- **The standard `OTEL_*` variables** configure everything: exporter, protocol (`grpc` or `http/protobuf`), endpoint, headers, sampler, resource (`go.opentelemetry.io/contrib/exporters/autoexport`).
- **Off unless asked for.** Tracing turns on when `OTEL_EXPORTER_OTLP_ENDPOINT` or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` is set, or `OTEL_TRACES_EXPORTER` names an exporter; `OTEL_TRACES_EXPORTER=none` turns it off. That differs from OpenTelemetry's own default (OTLP to `localhost:4317`), so an instance without a collector does not try to reach one.
- **The W3C trace context propagator is always installed,** so a `traceparent` from the gateway or a gRPC caller is continued.
- **Spans:**
  - every gRPC call (`otelgrpc` stats handler, both ports);
  - every request on the HTTP port, named after its route, with `http.route`, `http.response.status_code` and `git2.repository_id` (repository IDs are allowed in spans, never in metric labels);
  - every git process inside a traced request, named `git <subcommand>`, without its arguments (they hold paths and object IDs). A git call outside a request (the maintenance job, startup checks) gets no trace of its own.
- **`service.name` is `git-svc`** and `service.version` the module version, unless `OTEL_SERVICE_NAME` or `OTEL_RESOURCE_ATTRIBUTES` say otherwise.
- On shutdown git-svc flushes the last spans, for at most 5 seconds.
- The HTTP spans are made in git-svc's own `ServeHTTP`, not with `otelhttp`, whose response writer wrapper would hide the `http.ResponseController` features that smart HTTP needs (write deadlines, full duplex).

### Dependencies

`otelgrpc` needs gRPC 1.85, so `go.mod` moves from 1.84. Services that import git-svc's generated code (git2, git2-runner) get 1.85 as their minimum when they pin the next tag.

### Dashboard and alerts

`docs/monitoring/` holds a Grafana dashboard (`grafana-git-svc.json`, data source and `job` chosen on import) and Prometheus alerting rules (`git-svc-alerts.yml`). Deploy imports them; they are checked with `promtool check rules` and a Grafana import, and change with the metrics.

## Consequences

- **Deploy (Ceyda):** scrape `git-svc:9080/metrics`; set `OTEL_EXPORTER_OTLP_ENDPOINT` (and `OTEL_EXPORTER_OTLP_PROTOCOL` if the collector speaks only one) once a collector exists; import the dashboard and the alerting rules from `docs/monitoring/`. The alerts: `gitsvc_push_events_lost_total` rising, `gitsvc_outbox_oldest_pending_age_seconds` over a few minutes while subscribers are configured, `gitsvc_relay_consecutive_failures` above 0 for 10 minutes, `gitsvc_maintenance_repositories_total{result="failed"}` rising, `gitsvc_outbox_stats_up` 0.
- **Other services:** nothing to change. If they choose another prefix or label scheme, git-svc's names can follow while no dashboard depends on them yet.
- **git-svc:** each request costs one histogram observation and a few counter increments; spans cost nothing while tracing is off.

## Not in v0

- OpenTelemetry metrics (OTLP) instead of a Prometheus endpoint.
- Exemplars that link a histogram bucket to a trace.
- Spans for SQL queries.
- The pre-receive hook's own spans: it runs as a separate process.
