package storage

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

// emptyTree is git's empty tree, which every repository has.
const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

func TestCheckBranchAndSetHead(t *testing.T) {
	s, l, git := newStore(t)
	id := uuid.New()
	if err := s.Init(t.Context(), id, "main"); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := git.Run(t.Context(), l.RepoPath(id), args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}

	// No branches yet.
	if b, err := s.CheckBranch(t.Context(), id, "main"); err != nil || b != (Branches{}) {
		t.Errorf("CheckBranch(main) in an empty repository = %+v, %v; want no branches", b, err)
	}

	commit := run("-c", "user.name=T", "-c", "user.email=t@example.com", "commit-tree", emptyTree, "-m", "first")
	run("update-ref", "refs/heads/main", commit)
	run("update-ref", "refs/heads/release/1.x", commit)
	run("update-ref", "refs/tags/dev", commit)
	run("update-ref", "refs/heads/refs/heads/odd", commit)

	for branch, want := range map[string]Branches{
		"main":           {Any: true, Exists: true},
		"release/1.x":    {Any: true, Exists: true},
		"release":        {Any: true}, // a directory of branches, not a branch
		"dev":            {Any: true}, // a tag
		"odd":            {Any: true}, // only refs/heads/refs/heads/odd exists
		"refs/heads/odd": {Any: true, Exists: true},
	} {
		if b, err := s.CheckBranch(t.Context(), id, branch); err != nil || b != want {
			t.Errorf("CheckBranch(%s) = %+v, %v; want %+v", branch, b, err, want)
		}
	}

	if err := s.SetHead(t.Context(), id, "release/1.x"); err != nil {
		t.Fatal(err)
	}
	if got := run("symbolic-ref", "HEAD"); got != "refs/heads/release/1.x" {
		t.Errorf("HEAD = %s, want refs/heads/release/1.x", got)
	}
	// HEAD may name a branch that does not exist yet, as after Init.
	if err := s.SetHead(t.Context(), id, "later"); err != nil {
		t.Fatal(err)
	}
	if got := run("symbolic-ref", "HEAD"); got != "refs/heads/later" {
		t.Errorf("HEAD = %s, want refs/heads/later", got)
	}

	// A repository without files fails.
	if _, err := s.CheckBranch(t.Context(), uuid.New(), "main"); err == nil {
		t.Error("CheckBranch() of a missing repository: error = nil")
	}
	if err := s.SetHead(t.Context(), uuid.New(), "main"); err == nil {
		t.Error("SetHead() of a missing repository: error = nil")
	}
}
