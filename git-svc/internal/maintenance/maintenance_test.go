package maintenance

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
	"github.com/git2-project/git2-codeplane/git-svc/internal/storage"
	"github.com/git2-project/git2-codeplane/git-svc/internal/telemetry"
)

// These tests run real git on bare repositories that storage creates, as
// git-svc's own are.

// A repository past gc's threshold is repacked; one under it is left alone.
func TestPassRepacksPastTheThreshold(t *testing.T) {
	e := newEnv(t)
	busy := e.newRepo(t, 3)
	e.git(t, busy, "config", "gc.autoPackLimit", "2")
	quiet := e.newRepo(t, 2) // git's default limit is 50 packs

	ok := testutil.ToFloat64(telemetry.MaintenanceRepositories.WithLabelValues("ok"))
	res := e.job.Pass(t.Context())
	if res != (PassResult{Repositories: 2}) {
		t.Errorf("Pass() = %+v, want 2 repositories and no failure", res)
	}
	if got := testutil.ToFloat64(telemetry.MaintenanceRepositories.WithLabelValues("ok")) - ok; got != 2 {
		t.Errorf("gitsvc_maintenance_repositories_total{result=ok} rose by %v, want 2", got)
	}
	if testutil.ToFloat64(telemetry.MaintenanceLastPass) == 0 {
		t.Error("gitsvc_maintenance_last_pass_timestamp_seconds not set")
	}
	if got := e.packs(t, busy); got != 1 {
		t.Errorf("repository past the threshold has %d packs after a pass, want 1", got)
	}
	if got := e.packs(t, quiet); got != 2 {
		t.Errorf("repository under the threshold has %d packs after a pass, want its 2", got)
	}
	e.git(t, busy, "fsck", "--strict", "--no-dangling")
}

// A repository whose gc takes SlowRepo or longer is logged with its
// duration; a quicker one is not.
func TestPassLogsSlowRepositories(t *testing.T) {
	e := newEnv(t)
	repo := e.newRepo(t, 1)
	e.job.Pass(t.Context())
	if strings.Contains(e.logs.String(), "slow gc") {
		t.Errorf("a gc under %v was logged as slow:\n%s", SlowRepo, e.logs)
	}

	e.job.slowRepo = 0
	e.job.Pass(t.Context())
	if !strings.Contains(e.logs.String(), `msg="maintenance: slow gc" repository=`+filepath.Base(repo)+" duration=") {
		t.Errorf("logs miss the slow gc of %s:\n%s", filepath.Base(repo), e.logs)
	}
}

// The repack is bounded to one thread and a capped delta window, whatever
// the repository's own config says: git-svc shares its host with
// PostgreSQL.
func TestPassBoundsTheRepack(t *testing.T) {
	e := newEnv(t)
	busy := e.newRepo(t, 3)
	e.git(t, busy, "config", "gc.autoPackLimit", "2")
	e.git(t, busy, "config", "pack.threads", "8")
	e.git(t, busy, "config", "pack.windowMemory", "0")

	for key, want := range map[string]string{"pack.threads": "1", "pack.windowMemory": "256m"} {
		// gc's own flags, read back through git: they win over the
		// repository's config.
		if got := e.git(t, busy, append(e.job.gitFlags(busy), "config", key)...); got != want {
			t.Errorf("git config %s with gc's flags = %q, want %q", key, got, want)
		}
	}
	if res := e.job.Pass(t.Context()); res.Failed != 0 {
		t.Fatalf("Pass() = %+v, want no failure", res)
	}
	if got := e.packs(t, busy); got != 1 {
		t.Errorf("repository has %d packs after a bounded repack, want 1", got)
	}
}

// gc keeps git's prune expiry: a tree that CheckMerge's merge-tree just
// stored survives, and an unreachable object older than two weeks goes.
func TestPassKeepsFreshUnreachableObjects(t *testing.T) {
	e := newEnv(t)
	path := e.newRepo(t, 1)
	e.git(t, path, "config", "gc.autoPackLimit", "1")
	e.git(t, path, "branch", "other", "main~0")
	e.commit(t, path, "refs/heads/main", "main.txt", "main\n")
	e.commit(t, path, "refs/heads/other", "other.txt", "other\n")
	e.git(t, path, "repack", "-q", "-d") // a second pack: past the limit of 1

	// What CheckMerge leaves behind: the merged tree, referenced by nothing.
	merged := e.git(t, path, "merge-tree", "--write-tree", "main", "other")
	// An unreachable object from three weeks ago.
	old := e.stdin(t, path, "stale\n", "hash-object", "-w", "--stdin")
	weeksAgo := time.Now().Add(-21 * 24 * time.Hour)
	if err := os.Chtimes(filepath.Join(path, "objects", old[:2], old[2:]), weeksAgo, weeksAgo); err != nil {
		t.Fatal(err)
	}

	if res := e.job.Pass(t.Context()); res.Failed != 0 {
		t.Fatalf("Pass() = %+v, want no failure", res)
	}
	if got := e.packs(t, path); got > 2 { // the repository's pack, and maybe a cruft pack
		t.Errorf("%d packs after a pass, want gc to have repacked", got)
	}
	if !e.exists(t, path, merged) {
		t.Errorf("the tree merge-tree just wrote (%s) was pruned", merged)
	}
	if e.exists(t, path, old) {
		t.Errorf("the unreachable object from three weeks ago (%s) is still there", old)
	}
	e.git(t, path, "fsck", "--strict", "--no-dangling", "--connectivity-only")
}

// A repository that goes away during a pass (deleted, so moved to the trash)
// is skipped, and one where gc fails is logged; neither stops the pass.
func TestPassGoesOnAfterAProblem(t *testing.T) {
	e := newEnv(t)
	first := e.newRepo(t, 3)
	second := e.newRepo(t, 3)
	third := e.newRepo(t, 3)
	repos := []string{first, second, third}
	for _, p := range repos {
		e.git(t, p, "config", "gc.autoPackLimit", "2")
	}
	// Not a repository, although its name says so: gc fails there.
	broken := filepath.Join(e.layout.ReposDir(), "ff", "ffffffff-ffff-4fff-8fff-ffffffffffff.git")
	if err := os.MkdirAll(broken, 0o750); err != nil {
		t.Fatal(err)
	}

	// The pass visits repositories in sorted order. Before the first one,
	// one of the others goes away.
	var gone string
	e.job.beforeRepo = func(path string) {
		if gone != "" {
			return
		}
		for _, p := range repos {
			if p != path {
				gone = p
				break
			}
		}
		if err := os.Rename(gone, filepath.Join(e.layout.TrashDir(), filepath.Base(gone))); err != nil {
			t.Error(err)
		}
	}

	res := e.job.Pass(t.Context())
	if res != (PassResult{Repositories: 4, Failed: 1, Gone: 1}) {
		t.Errorf("Pass() = %+v, want 4 repositories, 1 failed, 1 gone", res)
	}
	for _, p := range repos {
		if p == gone {
			continue
		}
		if got := e.packs(t, p); got != 1 {
			t.Errorf("%s has %d packs after the pass, want 1", filepath.Base(p), got)
		}
	}
	if !strings.Contains(e.logs.String(), "maintenance: gc failed") {
		t.Errorf("the failed gc was not logged:\n%s", e.logs.String())
	}
}

// When its context ends, a pass stops after the current repository, and Run
// returns.
func TestStop(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		e.git(t, e.newRepo(t, 3), "config", "gc.autoPackLimit", "2")
	}
	ctx, cancel := context.WithCancel(t.Context())
	visited := 0
	e.job.beforeRepo = func(string) {
		visited++
		cancel()
	}
	res := e.job.Pass(ctx)
	if visited != 1 || res.Failed != 0 {
		t.Errorf("Pass() visited %d repositories with result %+v after its context ended, want 1 and no failure", visited, res)
	}

	done := make(chan struct{})
	go func() {
		e.job.Run(ctx) // already canceled
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run() did not return after its context ended")
	}
}

// Only <shard>/<id>.git directories are repositories of git-svc.
func TestRepositories(t *testing.T) {
	e := newEnv(t)
	repo := e.newRepo(t, 0)
	for _, dir := range []string{
		filepath.Join("ab", "not-a-uuid.git"),
		filepath.Join("ab", uuid.NewString()), // no .git
		filepath.Join("ab", strings.ToUpper(uuid.NewString())+".git"),
	} {
		if err := os.MkdirAll(filepath.Join(e.layout.ReposDir(), dir), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(e.layout.ReposDir(), "README"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := e.job.repositories()
	if err != nil || len(got) != 1 || got[0] != repo {
		t.Errorf("repositories() = %q, %v; want only %s", got, err, repo)
	}
}

type env struct {
	layout *storage.Layout
	store  *storage.Store
	runner *gitcmd.Runner
	job    *Job
	logs   *bytes.Buffer
}

func newEnv(t *testing.T) *env {
	t.Helper()
	layout := storage.NewLayout(t.TempDir())
	if err := layout.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	git, err := gitcmd.New(layout.HomeDir())
	if err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	return &env{
		layout: layout,
		store:  storage.NewStore(layout, git),
		runner: git,
		job:    New(layout, git, slog.New(slog.NewTextHandler(logs, nil))),
		logs:   logs,
	}
}

// newRepo creates a repository whose main branch has packs commits, each in
// a pack of its own, and returns its path.
func (e *env) newRepo(t *testing.T, packs int) string {
	t.Helper()
	id := uuid.New()
	if err := e.store.Init(t.Context(), id, "main"); err != nil {
		t.Fatal(err)
	}
	path := e.layout.RepoPath(id)
	for i := range packs {
		e.commit(t, path, "refs/heads/main", "f.txt", strings.Repeat("line\n", i+1))
		e.git(t, path, "repack", "-q", "-d")
	}
	if got := e.packs(t, path); got != packs {
		t.Fatalf("new repository has %d packs, want %d", got, packs)
	}
	return path
}

// commit adds a commit with one file on top of ref (or a root commit if ref
// does not exist), using plumbing only.
func (e *env) commit(t *testing.T, path, ref, file, content string) {
	t.Helper()
	blob := e.stdin(t, path, content, "hash-object", "-w", "--stdin")
	tree := e.stdin(t, path, "100644 blob "+blob+"\t"+file+"\n", "mktree")
	args := []string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit-tree", tree, "-m", file}
	if parent, err := e.runner.Run(t.Context(), path, "rev-parse", "--verify", "--quiet", ref); err == nil {
		args = append(args, "-p", strings.TrimSpace(string(parent)))
	}
	e.git(t, path, "update-ref", ref, e.git(t, path, args...))
}

// packs returns how many packs the repository has.
func (e *env) packs(t *testing.T, path string) int {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(path, "objects", "pack", "*.pack"))
	if err != nil {
		t.Fatal(err)
	}
	return len(files)
}

func (e *env) exists(t *testing.T, path, sha string) bool {
	t.Helper()
	_, err := e.runner.Run(t.Context(), path, "cat-file", "-e", sha)
	return err == nil
}

func (e *env) git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := e.runner.Run(t.Context(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func (e *env) stdin(t *testing.T, dir, input string, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	opts := gitcmd.StreamOptions{Dir: dir, Stdin: strings.NewReader(input), Stdout: &out}
	if err := e.runner.Stream(t.Context(), opts, args...); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out.String())
}
