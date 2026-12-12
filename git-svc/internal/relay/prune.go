package relay

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/git2-project/git2-codeplane/git-svc/internal/telemetry"
)

// Defaults of the Pruner (ADR 0014). The retention comes from the caller:
// config.DefaultOutboxRetention is its default.
const (
	// PruneInterval is the time between the starts of two prunes.
	PruneInterval = time.Hour
	// PruneFirstDelay is the wait before the first prune after startup.
	PruneFirstDelay = time.Minute
	// PruneBatch is the most rows one DELETE removes, so that no long
	// statement runs behind the pooler.
	PruneBatch = 1000
)

// PruneStore deletes delivered rows. PGStore is the real one.
type PruneStore interface {
	// DeletePublished deletes, in ID order, at most limit rows with an ID
	// above afterID that were published before cutoff. It returns how many
	// it deleted and the highest ID it deleted, or afterID if none. Rows
	// that were never published are never deleted.
	DeletePublished(ctx context.Context, cutoff time.Time, afterID int64, limit int) (deleted int, lastID int64, err error)
}

// Pruner deletes the outbox rows that were delivered longer than the
// retention ago. Without it, git_svc.outbox grows with every event, and each
// row holds the event's whole payload.
type Pruner struct {
	store     PruneStore
	retention time.Duration
	log       *slog.Logger
	batch     int

	// firstDelay and interval are PruneFirstDelay and PruneInterval; tests
	// shorten them.
	firstDelay, interval time.Duration

	// now is time.Now; tests replace it.
	now func() time.Time
}

// NewPruner returns a Pruner that keeps delivered rows for retention.
func NewPruner(store PruneStore, retention time.Duration, log *slog.Logger) *Pruner {
	return &Pruner{
		store: store, retention: retention, log: log, batch: PruneBatch,
		firstDelay: PruneFirstDelay, interval: PruneInterval, now: time.Now,
	}
}

// Retention returns how long delivered rows are kept.
func (p *Pruner) Retention() time.Duration {
	return p.retention
}

// Run waits PruneFirstDelay, then prunes every PruneInterval until ctx ends.
// A failed prune is logged and tried again at the next interval: the rows
// only take space meanwhile.
func (p *Pruner) Run(ctx context.Context) {
	timer := time.NewTimer(p.firstDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		start := time.Now()
		deleted, err := p.Prune(ctx)
		telemetry.OutboxPruned.Add(float64(deleted))
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			telemetry.OutboxPruneFailures.Inc()
			p.log.ErrorContext(ctx, "outbox prune failed; trying again later",
				slog.Int("deleted", deleted), slog.String("err", err.Error()))
		case deleted > 0:
			telemetry.OutboxPruneLastSuccess.SetToCurrentTime()
			p.log.InfoContext(ctx, "outbox pruned",
				slog.Int("deleted", deleted), slog.Duration("retention", p.retention), slog.Duration("duration", time.Since(start)))
		}
		timer.Reset(max(p.interval-time.Since(start), 0))
	}
}

// Prune deletes, batch by batch, every row published before now minus the
// retention, and returns how many it deleted. Each batch continues after
// the last ID of the one before, so a prune reads every row at most once.
func (p *Pruner) Prune(ctx context.Context) (int, error) {
	cutoff := p.now().Add(-p.retention)
	total := 0
	var after int64
	for {
		n, last, err := p.store.DeletePublished(ctx, cutoff, after, p.batch)
		total += n
		if err != nil {
			return total, fmt.Errorf("prune outbox: %w", err)
		}
		if n < p.batch {
			return total, nil
		}
		after = last
	}
}
