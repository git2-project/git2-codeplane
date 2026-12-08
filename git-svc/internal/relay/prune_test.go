package relay

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRows is a PruneStore over published times by ID; a zero time is a
// row that was never published.
type fakeRows struct {
	published map[int64]time.Time
	calls     []int64 // afterID of each call
	err       error
}

func (f *fakeRows) DeletePublished(_ context.Context, cutoff time.Time, afterID int64, limit int) (int, int64, error) {
	f.calls = append(f.calls, afterID)
	if f.err != nil {
		return 0, afterID, f.err
	}
	var ids []int64
	for id, at := range f.published {
		if id > afterID && !at.IsZero() && at.Before(cutoff) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	ids = ids[:min(limit, len(ids))]
	last := afterID
	for _, id := range ids {
		delete(f.published, id)
		last = id
	}
	return len(ids), last, nil
}

func TestPrune(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	old := now.Add(-8 * 24 * time.Hour)
	rows := &fakeRows{published: map[int64]time.Time{
		1: old, 2: old, 3: {}, // 3 is pending
		4: old, 5: now.Add(-time.Hour), // 5 is inside the retention
		6: old, 7: old,
	}}
	p := NewPruner(rows, retention, slog.New(slog.DiscardHandler))
	p.now = func() time.Time { return now }
	p.batch = 2

	deleted, err := p.Prune(t.Context())
	if err != nil || deleted != 5 {
		t.Fatalf("Prune() = %d, %v; want 5 deleted", deleted, err)
	}
	// Batches continue after the last ID: 1-2, 4-6, then 7 alone.
	if want := []int64{0, 2, 6}; !slices.Equal(rows.calls, want) {
		t.Errorf("batches started after IDs %v, want %v", rows.calls, want)
	}
	left := slices.Sorted(func(yield func(int64) bool) {
		for id := range rows.published {
			if !yield(id) {
				return
			}
		}
	})
	if !slices.Equal(left, []int64{3, 5}) {
		t.Errorf("rows left = %v, want the pending one and the recent one", left)
	}

	rows.err = errors.New("connection refused")
	if _, err := p.Prune(t.Context()); err == nil {
		t.Error("Prune() with a failing store = nil error")
	}
}

// Run logs a failed prune, tries again after the interval, and stops when
// its context ends.
func TestPrunerRunLogsFailuresAndStops(t *testing.T) {
	logs := &syncBuffer{}
	rows := &fakeRows{err: errors.New("connection refused")}
	p := NewPruner(rows, retention, slog.New(slog.NewTextHandler(logs, nil)))
	p.firstDelay, p.interval = 0, time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		p.Run(ctx)
		close(done)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(logs.String(), `msg="outbox prune failed; trying again later"`) < 2 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("Run() did not log two failed prunes; logs:\n%s", logs)
		}
		time.Sleep(time.Millisecond)
	}
	if !strings.Contains(logs.String(), `err="prune outbox: connection refused"`) {
		t.Errorf("failed prune logged without its error:\n%s", logs)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run() did not return after its context ended")
	}
}

// retention is the tests' retention, as config's default.
const retention = 7 * 24 * time.Hour

// syncBuffer is a bytes.Buffer that Run's goroutine can write while the
// test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
