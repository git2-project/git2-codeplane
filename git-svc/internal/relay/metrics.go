package relay

import (
	"context"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// statsTimeout bounds the query of one scrape.
const statsTimeout = 2 * time.Second

// PendingStats describes the events still waiting in the outbox.
type PendingStats struct {
	Count            int64   // unpublished rows
	OldestAgeSeconds float64 // age of the oldest one; 0 when there is none
}

// StatsStore reads the outbox for the metrics.
type StatsStore interface {
	PendingStats(ctx context.Context) (PendingStats, error)
}

var (
	pendingDesc = prometheus.NewDesc("gitsvc_outbox_pending_events",
		"Events in git_svc.outbox not yet delivered to every subscriber of their type.", nil, nil)
	oldestDesc = prometheus.NewDesc("gitsvc_outbox_oldest_pending_age_seconds",
		"Age of the oldest event not yet delivered; 0 when none is pending.", nil, nil)
	upDesc = prometheus.NewDesc("gitsvc_outbox_stats_up",
		"1 if the last scrape could read the outbox, 0 if it could not.", nil, nil)
)

// OutboxCollector reports the outbox's backlog at each scrape, also while
// the relay is off (no subscribers configured), when events only pile up.
type OutboxCollector struct {
	store StatsStore
	log   *slog.Logger
}

// NewOutboxCollector returns a collector that reads store at each scrape.
func NewOutboxCollector(store StatsStore, log *slog.Logger) *OutboxCollector {
	return &OutboxCollector{store: store, log: log}
}

// Describe implements prometheus.Collector.
func (c *OutboxCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- pendingDesc
	ch <- oldestDesc
	ch <- upDesc
}

// Collect implements prometheus.Collector. When the database does not
// answer in time, it reports gitsvc_outbox_stats_up 0 and leaves the rest
// out, so a scrape never fails because of the database.
func (c *OutboxCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), statsTimeout)
	defer cancel()
	st, err := c.store.PendingStats(ctx)
	if err != nil {
		c.log.Warn("metrics: read the outbox backlog", slog.String("err", err.Error()))
		ch <- prometheus.MustNewConstMetric(upDesc, prometheus.GaugeValue, 0)
		return
	}
	ch <- prometheus.MustNewConstMetric(upDesc, prometheus.GaugeValue, 1)
	ch <- prometheus.MustNewConstMetric(pendingDesc, prometheus.GaugeValue, float64(st.Count))
	ch <- prometheus.MustNewConstMetric(oldestDesc, prometheus.GaugeValue, st.OldestAgeSeconds)
}
