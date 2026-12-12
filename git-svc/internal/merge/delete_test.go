package merge

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
	"github.com/git2-project/git2-codeplane/git-svc/internal/repo"
)

// deletion deletes branch of s on merger's behalf, as the user saw it at
// sha.
func deletion(s scenario, branch, sha string) Deletion {
	return Deletion{RepositoryID: s.id, Branch: branch, ExpectedSHA: sha, UserID: merger}
}

// branches lists the repository's branches, without "refs/heads/".
func (e *env) branches(t *testing.T, id uuid.UUID) []string {
	t.Helper()
	return strings.Fields(e.bare(t, id, "for-each-ref", "--format=%(refname:lstrip=2)", "refs/heads/"))
}

func TestDeleteBranch(t *testing.T) {
	e := newEnv(t)
	s := newScenario(t, e)

	if err := e.svc.DeleteBranch(t.Context(), deletion(s, "clean", s.clean)); err != nil {
		t.Fatalf("DeleteBranch: %v", err)
	}
	if slices.Contains(e.branches(t, s.id), "clean") {
		t.Error("clean still exists")
	}
	wantEvents(t, e, s, []repo.RefUpdate{
		{Ref: "refs/heads/clean", OldSHA: s.clean, NewSHA: gitcmd.ZeroSHA, Forced: repo.ForcedNo},
	})
	// Only the branch is gone; its commit stays until git gc prunes it.
	e.bare(t, s.id, "cat-file", "-e", s.clean)
}

// A branch in packed-refs, as after git gc, is deleted too.
func TestDeletePackedBranch(t *testing.T) {
	e := newEnv(t)
	s := newScenario(t, e)
	e.bare(t, s.id, "pack-refs", "--all")

	if err := e.svc.DeleteBranch(t.Context(), deletion(s, "clean2", s.clean2)); err != nil {
		t.Fatalf("DeleteBranch: %v", err)
	}
	if slices.Contains(e.branches(t, s.id), "clean2") {
		t.Error("clean2 still exists")
	}
}

// A retry of a deletion that succeeded answers ErrBranchNotFound and writes
// no second event.
func TestDeleteBranchRetry(t *testing.T) {
	e := newEnv(t)
	s := newScenario(t, e)

	if err := e.svc.DeleteBranch(t.Context(), deletion(s, "clean", s.clean)); err != nil {
		t.Fatalf("DeleteBranch: %v", err)
	}
	if err := e.svc.DeleteBranch(t.Context(), deletion(s, "clean", s.clean)); !errors.Is(err, ErrBranchNotFound) {
		t.Errorf("retry: error = %v, want %v", err, ErrBranchNotFound)
	}
	if n := len(e.repos.events()); n != 1 {
		t.Errorf("%d events, want 1", n)
	}
}

func TestDeleteBranchRefusals(t *testing.T) {
	e := newEnv(t)
	s := newScenario(t, e)
	before := e.branches(t, s.id)
	with := func(change func(*Deletion)) Deletion {
		d := deletion(s, "clean", s.clean)
		change(&d)
		return d
	}

	for _, tc := range []struct {
		name  string
		d     Deletion
		field string
		want  error
	}{
		// clean is at s.clean, not at its parent: commits the user has not
		// seen would be lost.
		{"moved", with(func(d *Deletion) { d.ExpectedSHA = s.c1 }), "", ErrBranchMoved},
		{"default branch", deletion(s, "main", s.m1), "", ErrDefaultBranch},
		{"unknown branch", deletion(s, "nope", s.c1), "", ErrBranchNotFound},
		{"unknown repository", with(func(d *Deletion) { d.RepositoryID = uuid.New() }), "", repo.ErrNotFound},
		{"empty name", with(func(d *Deletion) { d.Branch = "" }), "name", nil},
		{"invalid name", with(func(d *Deletion) { d.Branch = "a..b" }), "name", nil},
		{"name like an option", with(func(d *Deletion) { d.Branch = "-d" }), "name", nil},
		{"short SHA", with(func(d *Deletion) { d.ExpectedSHA = s.clean[:7] }), "expected_sha", nil},
		{"upper-case SHA", with(func(d *Deletion) { d.ExpectedSHA = strings.ToUpper(s.clean) }), "expected_sha", nil},
		{"zero SHA", with(func(d *Deletion) { d.ExpectedSHA = gitcmd.ZeroSHA }), "expected_sha", nil},
	} {
		err := e.svc.DeleteBranch(t.Context(), tc.d)
		checkErr(t, tc.name, err, tc.field, tc.want)
	}
	if !slices.Equal(e.branches(t, s.id), before) || len(e.repos.events()) != 0 {
		t.Error("a refused deletion changed a branch or wrote an event")
	}
}

// DeleteBranch reads only the branch it was asked for. rev-parse would
// resolve "refs/heads/gone" to refs/heads/refs/heads/gone, and for-each-ref
// lists refs/heads/dir/sub for "refs/heads/dir".
func TestDeleteBranchReadsTheExactName(t *testing.T) {
	e := newEnv(t)
	s := newScenario(t, e)
	e.bare(t, s.id, "update-ref", "refs/heads/refs/heads/gone", s.c1)
	e.bare(t, s.id, "update-ref", "refs/heads/dir/sub", s.c1)
	before := e.branches(t, s.id)

	for _, name := range []string{"gone", "dir"} {
		err := e.svc.DeleteBranch(t.Context(), deletion(s, name, s.c1))
		checkErr(t, name, err, "", ErrBranchNotFound)
	}
	if !slices.Equal(e.branches(t, s.id), before) {
		t.Error("a branch with a similar name changed")
	}
}

// The branch is gone, so a lost event is logged, not returned.
func TestDeleteBranchWhenTheEventIsLost(t *testing.T) {
	e := newEnv(t)
	s := newScenario(t, e)
	e.repos.recordErr = errors.New("database down")

	if err := e.svc.DeleteBranch(t.Context(), deletion(s, "clean", s.clean)); err != nil {
		t.Fatalf("DeleteBranch: %v", err)
	}
	if slices.Contains(e.branches(t, s.id), "clean") {
		t.Error("clean still exists")
	}
}

// A lock held by a push or by another deletion makes update-ref fail while
// the branch is still at expected_sha: that is ErrBranchBusy, and a retry
// after the lock is gone deletes the branch.
func TestDeleteBranchWhenTheBranchIsLocked(t *testing.T) {
	for _, tc := range []struct {
		name   string
		packed bool
		lock   string
	}{
		{"loose ref", false, "refs/heads/clean.lock"},
		{"packed ref", true, "packed-refs.lock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			s := newScenario(t, e)
			if tc.packed {
				e.bare(t, s.id, "pack-refs", "--all")
			}
			lock := filepath.Join(e.layout.RepoPath(s.id), filepath.FromSlash(tc.lock))
			if err := os.WriteFile(lock, nil, 0o600); err != nil {
				t.Fatal(err)
			}

			err := e.svc.DeleteBranch(t.Context(), deletion(s, "clean", s.clean))
			if !errors.Is(err, ErrBranchBusy) {
				t.Fatalf("DeleteBranch: error = %v, want %v", err, ErrBranchBusy)
			}
			if !slices.Contains(e.branches(t, s.id), "clean") || len(e.repos.events()) != 0 {
				t.Fatal("a refused deletion changed a branch or wrote an event")
			}

			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			if err := e.svc.DeleteBranch(t.Context(), deletion(s, "clean", s.clean)); err != nil {
				t.Fatalf("retry: %v", err)
			}
		})
	}
}

// A protected branch is never deleted, and neither is a branch whose rule
// could not be read (ADR 0018).
func TestDeleteProtectedBranch(t *testing.T) {
	e := newEnv(t)
	s := newScenario(t, e)
	before := e.branches(t, s.id)

	e.repos.protect("clean")
	if err := e.svc.DeleteBranch(t.Context(), deletion(s, "clean", s.clean)); !errors.Is(err, ErrProtectedBranch) {
		t.Errorf("DeleteBranch of a protected branch: error = %v, want %v", err, ErrProtectedBranch)
	}
	e.repos.setRulesErr(errors.New("database down"))
	if err := e.svc.DeleteBranch(t.Context(), deletion(s, "clean2", s.clean2)); !errors.Is(err, ErrRulesUnavailable) {
		t.Errorf("DeleteBranch with unreadable rules: error = %v, want %v", err, ErrRulesUnavailable)
	}
	if !slices.Equal(e.branches(t, s.id), before) || len(e.repos.events()) != 0 {
		t.Error("a refused deletion changed a branch or wrote an event")
	}
}
