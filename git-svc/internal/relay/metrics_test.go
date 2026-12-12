package relay

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

type statsStore struct {
	st  PendingStats
	err error
}

func (s statsStore) PendingStats(context.Context) (PendingStats, error) { return s.st, s.err }

func TestOutboxCollector(t *testing.T) {
	c := NewOutboxCollector(statsStore{st: PendingStats{Count: 3, OldestAgeSeconds: 42.5}}, slog.New(slog.DiscardHandler))
	want := `
# HELP gitsvc_outbox_oldest_pending_age_seconds Age of the oldest event not yet delivered; 0 when none is pending.
# TYPE gitsvc_outbox_oldest_pending_age_seconds gauge
gitsvc_outbox_oldest_pending_age_seconds 42.5
# HELP gitsvc_outbox_pending_events Events in git_svc.outbox not yet delivered to every subscriber of their type.
# TYPE gitsvc_outbox_pending_events gauge
gitsvc_outbox_pending_events 3
# HELP gitsvc_outbox_stats_up 1 if the last scrape could read the outbox, 0 if it could not.
# TYPE gitsvc_outbox_stats_up gauge
gitsvc_outbox_stats_up 1
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(want)); err != nil {
		t.Error(err)
	}

	// A database that does not answer: only stats_up 0, and the scrape works.
	down := NewOutboxCollector(statsStore{err: errors.New("database down")}, slog.New(slog.DiscardHandler))
	wantDown := `
# HELP gitsvc_outbox_stats_up 1 if the last scrape could read the outbox, 0 if it could not.
# TYPE gitsvc_outbox_stats_up gauge
gitsvc_outbox_stats_up 0
`
	if err := testutil.CollectAndCompare(down, strings.NewReader(wantDown)); err != nil {
		t.Error(err)
	}
}
