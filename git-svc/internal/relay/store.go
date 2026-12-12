package relay

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pendingSQL reads the oldest unpublished rows. The partial index
// outbox_unpublished_idx covers it, so delivered rows are never scanned.
// No row is locked: one git-svc runs per storage root (ADR 0005), and if
// two relays ever overlap, an event is delivered twice, which consumers
// handle anyway.
const pendingSQL = `
SELECT id, event_id, event_type, aggregate_type, aggregate_id, payload::text, created_at
FROM git_svc.outbox
WHERE published_at IS NULL
ORDER BY id
LIMIT $1`

const markSQL = `
UPDATE git_svc.outbox
SET published_at = now()
WHERE id = ANY($1) AND published_at IS NULL`

// deletePublishedSQL deletes one batch of delivered rows, in ID order after
// the last ID of the batch before. It walks the primary key, so it needs no
// index on published_at: delivered rows are about as old as their IDs, and
// each batch starts where the one before stopped. Pending rows have a NULL
// published_at and never match.
const deletePublishedSQL = `
WITH doomed AS (
	SELECT id
	FROM git_svc.outbox
	WHERE id > $1 AND published_at < $2
	ORDER BY id
	LIMIT $3
)
DELETE FROM git_svc.outbox AS o
USING doomed
WHERE o.id = doomed.id
RETURNING o.id`

// PGStore is the Store over git_svc.outbox. Each method is one statement,
// so no transaction is held while the relay waits for subscribers.
type PGStore struct {
	pool *pgxpool.Pool
}

// NewPGStore returns a Store that uses pool.
func NewPGStore(pool *pgxpool.Pool) *PGStore {
	return &PGStore{pool: pool}
}

// Pending implements Store.
func (s *PGStore) Pending(ctx context.Context, limit int) ([]Event, error) {
	rows, err := s.pool.Query(ctx, pendingSQL, limit)
	if err != nil {
		return nil, fmt.Errorf("query outbox: %w", err)
	}
	events, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Event, error) {
		var e Event
		err := row.Scan(&e.ID, &e.EventID, &e.EventType, &e.AggregateType, &e.AggregateID, &e.Payload, &e.OccurredAt)
		return e, err
	})
	if err != nil {
		return nil, fmt.Errorf("read outbox: %w", err)
	}
	return events, nil
}

// MarkPublished implements Store.
func (s *PGStore) MarkPublished(ctx context.Context, ids []int64) error {
	if _, err := s.pool.Exec(ctx, markSQL, ids); err != nil {
		return fmt.Errorf("update outbox: %w", err)
	}
	return nil
}

// DeletePublished implements PruneStore.
func (s *PGStore) DeletePublished(ctx context.Context, cutoff time.Time, afterID int64, limit int) (int, int64, error) {
	rows, err := s.pool.Query(ctx, deletePublishedSQL, afterID, cutoff, limit)
	if err != nil {
		return 0, afterID, fmt.Errorf("delete from outbox: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, afterID, fmt.Errorf("delete from outbox: %w", err)
	}
	last := afterID
	for _, id := range ids {
		last = max(last, id)
	}
	return len(ids), last, nil
}

// pendingStatsSQL counts the unpublished rows and finds the oldest one's
// age, on the database's clock. The partial index outbox_unpublished_idx
// keeps it to the pending rows.
const pendingStatsSQL = `
SELECT count(*), coalesce(extract(epoch FROM now() - min(created_at)), 0)::float8
FROM git_svc.outbox
WHERE published_at IS NULL`

// PendingStats implements StatsStore.
func (s *PGStore) PendingStats(ctx context.Context) (PendingStats, error) {
	var st PendingStats
	if err := s.pool.QueryRow(ctx, pendingStatsSQL).Scan(&st.Count, &st.OldestAgeSeconds); err != nil {
		return PendingStats{}, fmt.Errorf("count pending events: %w", err)
	}
	return st, nil
}
