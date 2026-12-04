package smarthttp

import (
	"errors"
	"testing"

	"github.com/git2-project/git2-codeplane/git-svc/internal/browse"
	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
)

// The archives of CI jobs (browse.MaxArchives, ADR 0016) and Git clients
// (DefaultMaxGitOperations, ADR 0012) have limits of their own: with every
// archive slot taken, clones and pushes still work.
func TestFullArchivePoolDoesNotBlockGit(t *testing.T) {
	env := newTestEnv(t)
	id := env.createRepo(t)
	work := env.clone(t, id)
	env.commit(t, work, "a.txt", "1\n")
	env.gitOK(t, work, "-c", env.userHeader(), "push", "--quiet", "origin", "HEAD:refs/heads/main")

	git, err := gitcmd.New(env.layout.HomeDir())
	if err != nil {
		t.Fatal(err)
	}
	reader := browse.NewService(env.repos, env.layout, git)
	for range browse.MaxArchives {
		a, err := reader.OpenArchive(t.Context(), id, "main")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(a.Close)
	}
	if _, err := reader.OpenArchive(t.Context(), id, "main"); !errors.Is(err, browse.ErrBusy) {
		t.Fatalf("OpenArchive() with every slot taken = %v, want %v", err, browse.ErrBusy)
	}

	env.clone(t, id)
	env.commit(t, work, "b.txt", "2\n")
	env.gitOK(t, work, "-c", env.userHeader(), "push", "--quiet", "origin", "HEAD:refs/heads/main")
	if n := len(env.pushes.all()); n != 2 {
		t.Errorf("%d pushes recorded, want 2", n)
	}
}
