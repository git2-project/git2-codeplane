package smarthttp

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/git2-project/git2-codeplane/git-svc/internal/repo"
)

// These tests push with real git through the real pre-receive hook: the
// test binary is the hook (main_test.go). The rules come from fakeRules.

// protectedRepo is a repository whose main has one commit, pushed before
// any rule existed, and a work tree cloned from it.
type protectedRepo struct {
	env  *testEnv
	id   uuid.UUID
	work string
	main string // the commit main points to
}

func newProtectedRepo(t *testing.T) *protectedRepo {
	t.Helper()
	env := newTestEnv(t)
	p := &protectedRepo{env: env, id: env.createRepo(t)}
	p.work = env.clone(t, p.id)
	p.main = env.commit(t, p.work, "a.txt", "1\n")
	p.push(t, "", "HEAD:refs/heads/main")
	env.pushes.reset()
	return p
}

// protect gives the repository one rule per branch, with the same push
// access.
func (p *protectedRepo) protect(access repo.PushAccess, branches ...string) {
	var rules []repo.BranchProtection
	for _, b := range branches {
		rules = append(rules, repo.BranchProtection{Branch: b, PushAccess: access, MergeAccess: repo.MergeMaintain})
	}
	p.env.rules.set(p.id, rules...)
}

// args returns git's arguments for a push as a user with role ("" sends no
// role header).
func (p *protectedRepo) args(role string, refspecs ...string) []string {
	args := []string{"-c", p.env.userHeader()}
	if role != "" {
		// A second http.extraHeader adds a header; it does not replace the first.
		args = append(args, "-c", "http.extraHeader="+HeaderRepoRole+": "+role)
	}
	return append(append(args, "push", "--quiet", "origin"), refspecs...)
}

func (p *protectedRepo) push(t *testing.T, role string, refspecs ...string) {
	t.Helper()
	p.env.gitOK(t, p.work, p.args(role, refspecs...)...)
}

// pushRefused pushes, wants git to fail with every line of want in its
// output, and wants the repository's refs and the events unchanged.
func (p *protectedRepo) pushRefused(t *testing.T, role string, refspecs []string, want ...string) {
	t.Helper()
	before := p.refs(t)
	err := p.env.gitFails(t, p.work, p.args(role, refspecs...)...)
	for _, w := range want {
		if !strings.Contains(err.Stderr, w) {
			t.Errorf("push %v as %q: stderr = %q, want %q", refspecs, role, err.Stderr, w)
		}
	}
	if after := p.refs(t); after != before {
		t.Errorf("push %v as %q changed refs:\n%s\nwant:\n%s", refspecs, role, after, before)
	}
	p.env.wantPushes(t)
}

// refs lists the repository's refs on the server.
func (p *protectedRepo) refs(t *testing.T) string {
	t.Helper()
	return p.env.gitOK(t, p.env.layout.RepoPath(p.id), "for-each-ref", "--format=%(refname) %(objectname)")
}

func TestPushToProtectedBranch(t *testing.T) {
	tests := []struct {
		access repo.PushAccess
		role   string // "" sends no header: write
		allow  bool
	}{
		{repo.PushWrite, "", true},
		{repo.PushWrite, "write", true},
		{repo.PushWrite, "maintain", true},
		{repo.PushMaintain, "", false},
		{repo.PushMaintain, "write", false},
		{repo.PushMaintain, "maintain", true},
		{repo.PushNobody, "write", false},
		{repo.PushNobody, "maintain", false},
	}
	for _, tt := range tests {
		t.Run(string(tt.access)+"/"+tt.role, func(t *testing.T) {
			p := newProtectedRepo(t)
			p.protect(tt.access, "main")
			next := p.env.commit(t, p.work, "a.txt", "2\n")

			if !tt.allow {
				p.pushRefused(t, tt.role, []string{"HEAD:refs/heads/main"},
					"git2: main is protected: you may not push to it directly",
					"[remote rejected] HEAD -> main (pre-receive hook declined)")
				return
			}
			p.push(t, tt.role, "HEAD:refs/heads/main")
			p.env.wantPushes(t, repo.Push{RepositoryID: p.id, PusherID: p.env.user, RefUpdates: []repo.RefUpdate{
				{Ref: "refs/heads/main", OldSHA: p.main, NewSHA: next, Forced: repo.ForcedNo},
			}})
		})
	}
}

// Force-pushes and deletions of a protected branch are refused whatever
// the level, also for "maintain" with push access "write".
func TestProtectedBranchRewriteAndDelete(t *testing.T) {
	p := newProtectedRepo(t)
	p.protect(repo.PushWrite, "main")

	p.pushRefused(t, "maintain", []string{":refs/heads/main"}, "git2: main is protected: it cannot be deleted")

	p.env.gitOK(t, p.work, "reset", "--quiet", "--hard", "HEAD")
	p.env.gitOK(t, p.work, "-c", "user.name=Test", "-c", "user.email=test@example.com",
		"commit", "--quiet", "--amend", "-m", "rewritten")
	p.pushRefused(t, "maintain", []string{"--force", "HEAD:refs/heads/main"},
		"git2: main is protected: force-pushes are not allowed")
}

// Creating a protected branch by push is a direct push: push access alone
// decides.
func TestCreateProtectedBranchByPush(t *testing.T) {
	p := newProtectedRepo(t)
	p.protect(repo.PushNobody, "release")
	p.pushRefused(t, "maintain", []string{"HEAD:refs/heads/release"},
		"git2: release is protected: you may not push to it directly")

	p.protect(repo.PushWrite, "release")
	p.push(t, "write", "HEAD:refs/heads/release")
	p.env.wantPushes(t, repo.Push{RepositoryID: p.id, PusherID: p.env.user, RefUpdates: []repo.RefUpdate{
		{Ref: "refs/heads/release", OldSHA: zeroID, NewSHA: p.main, Forced: repo.ForcedNo},
	}})
}

// A rule matches refs/heads/<branch> exactly: a tag named like the branch
// and other branches are not affected, even by force-pushes and deletions.
// (Names in another case are covered by package hook's tests: on Windows
// and macOS, Main and main would be one file.)
func TestRulesMatchExactBranches(t *testing.T) {
	p := newProtectedRepo(t)
	p.protect(repo.PushNobody, "main")

	p.push(t, "write", "HEAD:refs/tags/main", "HEAD:refs/heads/main2", "HEAD:refs/heads/feature")
	p.push(t, "write", ":refs/tags/main", ":refs/heads/main2")

	p.env.gitOK(t, p.work, "-c", "user.name=Test", "-c", "user.email=test@example.com",
		"commit", "--quiet", "--amend", "-m", "rewritten")
	p.push(t, "write", "--force", "HEAD:refs/heads/feature")
	if n := len(p.env.pushes.all()); n != 3 {
		t.Errorf("%d pushes recorded, want 3", n)
	}
}

// One refused ref refuses the whole push, with one line per refused ref.
func TestRefusedPushChangesNothing(t *testing.T) {
	p := newProtectedRepo(t)
	p.push(t, "", "HEAD:refs/heads/old")
	p.env.pushes.reset()
	p.protect(repo.PushNobody, "main", "old")

	p.env.commit(t, p.work, "a.txt", "2\n")
	p.pushRefused(t, "maintain", []string{"HEAD:refs/heads/main", ":refs/heads/old", "HEAD:refs/heads/feature", "HEAD:refs/tags/v1"},
		"git2: main is protected: you may not push to it directly",
		"git2: old is protected: it cannot be deleted")
}

func TestPushRoleHeader(t *testing.T) {
	p := newProtectedRepo(t)
	p.env.commit(t, p.work, "a.txt", "2\n")
	for _, role := range []string{"read", "admin", "Write"} {
		p.pushRefused(t, role, []string{"HEAD:refs/heads/main"}, "pushing needs write access to the repository")
	}

	// The ref advertisement of a push is refused as well, before git runs.
	resp := p.env.do(t, http.MethodGet, "/"+p.id.String()+".git/info/refs?service="+serviceReceivePack,
		map[string]string{HeaderUserID: p.env.user.String(), HeaderRepoRole: "read"}, nil)
	if resp.status != http.StatusForbidden {
		t.Errorf("push advertisement with role read = %d, want 403", resp.status)
	}
	// Fetches ignore the header.
	p.env.gitOK(t, p.work, "-c", "http.extraHeader="+HeaderRepoRole+": read", "fetch", "--quiet", "origin")
}

// When the rules cannot be read, the push is refused before git starts: a
// repository is never treated as unprotected.
func TestPushWhenRulesCannotBeRead(t *testing.T) {
	p := newProtectedRepo(t)
	p.env.rules.setErr(errors.New("database down"))
	p.env.commit(t, p.work, "a.txt", "2\n")
	p.pushRefused(t, "", []string{"HEAD:refs/heads/feature"}, "503")

	resp := p.env.do(t, http.MethodPost, "/"+p.id.String()+".git/"+serviceReceivePack,
		map[string]string{HeaderUserID: p.env.user.String(), "Content-Type": "application/x-git-receive-pack-request"},
		strings.NewReader("0000"))
	if resp.status != http.StatusServiceUnavailable || !strings.Contains(resp.body, "branch rules could not be read") {
		t.Errorf("push with unreadable rules = %d %q, want 503 and why", resp.status, resp.body)
	}
	if strings.Contains(resp.body, "database down") {
		t.Errorf("the answer %q repeats the internal error", resp.body)
	}
	p.env.rules.setErr(repo.ErrNotFound)
	resp = p.env.do(t, http.MethodPost, "/"+p.id.String()+".git/"+serviceReceivePack,
		map[string]string{HeaderUserID: p.env.user.String(), "Content-Type": "application/x-git-receive-pack-request"},
		strings.NewReader("0000"))
	if resp.status != http.StatusNotFound {
		t.Errorf("push to a repository deleted before its rules were read = %d, want 404", resp.status)
	}
	p.wantNoRulesFiles(t)
}

// A pre-receive hook whose git-svc binary is gone refuses every push: the
// script's exec fails.
func TestPushWhenHookBinaryIsMissing(t *testing.T) {
	p := newProtectedRepo(t)
	if err := installHooks(p.env.layout.HooksDir(), filepath.Join(t.TempDir(), "gone")); err != nil {
		t.Fatal(err)
	}
	p.env.commit(t, p.work, "a.txt", "2\n")
	p.pushRefused(t, "", []string{"HEAD:refs/heads/feature"}, "pre-receive hook declined")
}

// The rules files of finished pushes are removed.
func TestRulesFilesAreRemoved(t *testing.T) {
	p := newProtectedRepo(t)
	p.protect(repo.PushNobody, "main")
	p.env.commit(t, p.work, "a.txt", "2\n")
	p.push(t, "", "HEAD:refs/heads/feature")
	p.env.pushes.reset()
	p.pushRefused(t, "", []string{"HEAD:refs/heads/main"}, "is protected")
	p.wantNoRulesFiles(t)
}

func (p *protectedRepo) wantNoRulesFiles(t *testing.T) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(p.env.layout.TmpDir(), "push-*.rules"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) > 0 {
		t.Errorf("rules files left behind: %v", left)
	}
}

func TestPushLevel(t *testing.T) {
	tests := []struct {
		header string
		want   repo.Level
		ok     bool
	}{
		{"", repo.LevelWrite, true},
		{"write", repo.LevelWrite, true},
		{"maintain", repo.LevelMaintain, true},
		{"read", 0, false},
		{"Maintain", 0, false},
		{"owner", 0, false},
		{" write", 0, false},
	}
	for _, tt := range tests {
		got, ok := pushLevel(tt.header)
		if got != tt.want || ok != tt.ok {
			t.Errorf("pushLevel(%q) = %v, %v; want %v, %v", tt.header, got, ok, tt.want, tt.ok)
		}
	}
}

// The rules file a push gets says, per protected branch, whether this
// pusher may push to it.
func TestNewRulesFile(t *testing.T) {
	env := newTestEnv(t)
	id := env.createRepo(t)
	env.rules.set(id,
		repo.BranchProtection{Branch: "main", PushAccess: repo.PushMaintain},
		repo.BranchProtection{Branch: "release/1.x", PushAccess: repo.PushWrite},
		repo.BranchProtection{Branch: "frozen", PushAccess: repo.PushNobody},
	)
	for level, want := range map[repo.Level]string{
		repo.LevelWrite:    "deny refs/heads/main\nallow refs/heads/release/1.x\ndeny refs/heads/frozen\n",
		repo.LevelMaintain: "allow refs/heads/main\nallow refs/heads/release/1.x\ndeny refs/heads/frozen\n",
	} {
		path, err := env.srv.newRulesFile(t.Context(), id, level)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path) //nolint:gosec // G304: a file the test made the server write.
		if err != nil || string(got) != want {
			t.Errorf("rules file for level %v = %q (error %v), want %q", level, got, err, want)
		}
	}

	// No rules: an empty file, which the hook accepts.
	path, err := env.srv.newRulesFile(t.Context(), env.createRepo(t), repo.LevelWrite)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Size() != 0 {
		t.Errorf("rules file without rules: %v (error %v), want an empty file", fi, err)
	}
	if !strings.HasPrefix(filepath.Base(path), "push-") || filepath.Ext(path) != ".rules" {
		t.Errorf("rules file %s, want push-*.rules", path)
	}
}
