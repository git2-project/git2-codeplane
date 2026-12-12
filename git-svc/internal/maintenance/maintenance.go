// Package maintenance repacks git-svc's repositories outside requests, so
// that pushes and merges do not leave them slower and larger over time
// (ADR 0012).
//
// Pushes never start git gc (receive.autogc is off), and CheckMerge stores
// trees that nothing references (ADR 0017). Every hour, Job walks the
// repositories on disk and runs `git gc --auto` in each, one at a time. gc
// does real work only past git's own thresholds, so a quiet repository costs
// almost nothing. git's prune expiry (two weeks by default) is kept: a
// merge commits a tree that merge-tree stored moments before, and a push's
// objects are unreferenced until its refs move, so --prune=now would be
// unsafe.
package maintenance

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
	"github.com/git2-project/git2-codeplane/git-svc/internal/storage"
	"github.com/git2-project/git2-codeplane/git-svc/internal/telemetry"
)

// Defaults of the job. They are constants, like the other limits of git-svc,
// until someone needs to change them.
const (
	// Interval is the time between the starts of two passes.
	Interval = time.Hour
	// FirstDelay is the wait before the first pass, so that a restart does
	// not add a pass to git-svc's startup, and frequent restarts do not skip
	// maintenance altogether.
	FirstDelay = time.Minute
	// RepoTimeout bounds gc in one repository; the pass then goes on with the
	// next one.
	RepoTimeout = 30 * time.Minute
	// SlowRepo is the gc duration from which a repository is logged with its
	// duration, so that the repositories that cost IO show up in the logs
	// (git-svc has no metrics yet).
	SlowRepo = 5 * time.Second
	// PackThreads and PackWindowMemory bound a repack: by default git uses
	// every CPU and does not cap the memory of its delta window, and git-svc
	// shares its host with PostgreSQL. With one thread, the window takes at
	// most PackWindowMemory.
	PackThreads      = 1
	PackWindowMemory = "256m"
)

// Job runs gc in every repository, pass after pass.
type Job struct {
	layout *storage.Layout
	git    *gitcmd.Runner
	log    *slog.Logger

	repoTimeout time.Duration
	slowRepo    time.Duration
	// beforeRepo, when set, is called before each repository's gc. Tests use
	// it to change the disk in the middle of a pass.
	beforeRepo func(path string)
}

// New returns a Job for the repositories in layout, run with git.
func New(layout *storage.Layout, git *gitcmd.Runner, log *slog.Logger) *Job {
	return &Job{layout: layout, git: git, log: log, repoTimeout: RepoTimeout, slowRepo: SlowRepo}
}

// Run waits FirstDelay, then runs a pass every Interval until ctx ends. A
// pass that is still running when ctx ends stops: git gets SIGTERM, which
// lets it remove its temporary files. Run returns once git has exited.
func (j *Job) Run(ctx context.Context) {
	timer := time.NewTimer(FirstDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		start := time.Now()
		j.Pass(ctx)
		timer.Reset(max(Interval-time.Since(start), 0))
	}
}

// PassResult counts what one pass did.
type PassResult struct {
	Repositories int // found on disk at the start of the pass
	Failed       int // gc failed, or took longer than RepoTimeout
	Gone         int // removed or moved to the trash during the pass
}

// Pass runs gc in every repository once, in a fixed order, and logs a
// summary. A repository that fails is logged at ERROR, and the pass goes on.
// When ctx ends, the pass stops after the current repository.
func (j *Job) Pass(ctx context.Context) PassResult {
	start := time.Now()
	var res PassResult
	repos, err := j.repositories()
	if err != nil {
		j.log.ErrorContext(ctx, "maintenance: list repositories", slog.String("err", err.Error()))
		return res
	}
	res.Repositories = len(repos)
	for _, path := range repos {
		if ctx.Err() != nil {
			break
		}
		if j.beforeRepo != nil {
			j.beforeRepo(path)
		}
		repoStart := time.Now()
		err := j.gc(ctx, path)
		took := time.Since(repoStart)
		switch {
		case err == nil:
			telemetry.MaintenanceRepositories.WithLabelValues("ok").Inc()
			if took >= j.slowRepo {
				j.log.InfoContext(ctx, "maintenance: slow gc", slog.String("repository", filepath.Base(path)), slog.Duration("duration", took))
			}
		case ctx.Err() != nil:
			// Stopping: not a failure of the repository.
		case isGone(path):
			res.Gone++
			telemetry.MaintenanceRepositories.WithLabelValues("gone").Inc()
			j.log.InfoContext(ctx, "maintenance: repository gone during gc", slog.String("repository", filepath.Base(path)))
		default:
			res.Failed++
			telemetry.MaintenanceRepositories.WithLabelValues("failed").Inc()
			j.log.ErrorContext(ctx, "maintenance: gc failed", slog.String("repository", filepath.Base(path)), slog.Duration("duration", took), slog.String("err", err.Error()))
		}
	}
	telemetry.MaintenanceLastPass.SetToCurrentTime()
	telemetry.MaintenanceLastPassDuration.Set(time.Since(start).Seconds())
	j.log.InfoContext(ctx, "maintenance pass",
		slog.Int("repositories", res.Repositories),
		slog.Int("failed", res.Failed),
		slog.Int("gone", res.Gone),
		slog.Bool("stopped", ctx.Err() != nil),
		slog.Duration("duration", time.Since(start)))
	return res
}

// gc runs `git gc --auto` in the repository at path, in the foreground, so
// that git-svc's timeout and shutdown reach it. A detached gc that hit a
// warning would leave a gc.log, which makes later --auto runs skip the
// repository for a day.
func (j *Job) gc(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, j.repoTimeout)
	defer cancel()
	args := append(j.gitFlags(path), "gc", "--auto", "--quiet")
	if err := j.git.Stream(ctx, gitcmd.StreamOptions{Dir: path}, args...); err != nil {
		return fmt.Errorf("git gc: %w", err)
	}
	return nil
}

// gitFlags returns git's options for gc in the repository at path. --git-dir
// keeps git from looking for a repository in the parent directories when
// path is not one. Only git-svc's hooks directory is used, as for pushes
// (ADR 0012), so a hook inside a repository never runs. The -c flags win
// over the repository's own config, so the repack stays bounded.
func (j *Job) gitFlags(path string) []string {
	return []string{
		"--git-dir=" + path,
		"-c", "core.hooksPath=" + j.layout.HooksDir(),
		"-c", "gc.autoDetach=false",
		"-c", fmt.Sprintf("pack.threads=%d", PackThreads),
		"-c", "pack.windowMemory=" + PackWindowMemory,
	}
}

// repositories returns the paths of the repositories on disk,
// <root>/repositories/<shard>/<id>.git, sorted. Entries with other names are
// not repositories of git-svc and are left alone. Repositories being built
// or restored live under tmp/ until they are complete, so they never appear.
func (j *Job) repositories() ([]string, error) {
	var repos []string
	shards, err := os.ReadDir(j.layout.ReposDir())
	if err != nil {
		return nil, fmt.Errorf("list shards: %w", err)
	}
	for _, shard := range shards {
		if !shard.IsDir() {
			continue
		}
		dir := filepath.Join(j.layout.ReposDir(), shard.Name())
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue // removed since the shard list was read
		}
		if err != nil {
			return nil, fmt.Errorf("list shard %s: %w", shard.Name(), err)
		}
		for _, e := range entries {
			name, ok := strings.CutSuffix(e.Name(), ".git")
			if !e.IsDir() || !ok {
				continue
			}
			if id, err := uuid.Parse(name); err != nil || id.String() != name {
				continue
			}
			repos = append(repos, filepath.Join(dir, e.Name()))
		}
	}
	slices.Sort(repos)
	return repos, nil
}

// isGone reports whether the repository at path is no longer there: deleted
// (moved to the trash) or removed by hand.
func isGone(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}
