package server

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/git2-project/git2-codeplane/gen/go/git/v1"
	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
	"github.com/git2-project/git2-codeplane/git-svc/internal/repo"
)

// The OperationService.DeleteBranch tests use branchFixture from
// diff_test.go, and RefService.ListBranches to see the branches.

const deleterID = "22222222-2222-4222-8222-222222222222"

func (f *branchFixture) deleteBranch(t *testing.T, name, sha string) error {
	t.Helper()
	_, err := f.ops.DeleteBranch(t.Context(), &gitv1.DeleteBranchRequest{
		RepositoryId: f.repo.id.String(), Name: name, ExpectedSha: sha, UserId: deleterID,
	})
	return err
}

func (f *branchFixture) branchNames(t *testing.T) []string {
	t.Helper()
	resp, err := f.refs.ListBranches(t.Context(), &gitv1.ListBranchesRequest{RepositoryId: f.repo.id.String()})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, b := range resp.GetBranches() {
		names = append(names, b.GetName())
	}
	return names
}

func TestDeleteBranchRPC(t *testing.T) {
	f := newBranchFixture(t)

	if err := f.deleteBranch(t, "feature", f.feat); err != nil {
		t.Fatalf("DeleteBranch: %v", err)
	}
	if slices.Contains(f.branchNames(t), "feature") {
		t.Error("ListBranches still lists feature")
	}
	f.repo.mu.Lock()
	pushes := slices.Clone(f.repo.pushes)
	f.repo.mu.Unlock()
	want := repo.RefUpdate{Ref: "refs/heads/feature", OldSHA: f.feat, NewSHA: gitcmd.ZeroSHA, Forced: repo.ForcedNo}
	if len(pushes) != 1 || pushes[0].PusherID.String() != deleterID || !slices.Equal(pushes[0].RefUpdates, []repo.RefUpdate{want}) {
		t.Errorf("events = %+v, want one deletion of feature by %s", pushes, deleterID)
	}

	// A retry of a deletion that succeeded.
	wantCode(t, "DeleteBranch again", f.deleteBranch(t, "feature", f.feat), codes.NotFound)
}

func TestDeleteBranchRPCErrors(t *testing.T) {
	f := newBranchFixture(t)
	before := f.branchNames(t)

	// conflict is at f.confl, not at its parent.
	wantCode(t, "DeleteBranch of a branch that moved", f.deleteBranch(t, "conflict", f.base), codes.Aborted)
	// A push to conflict holds its lock.
	lock := filepath.Join(f.dir, "refs", "heads", "conflict.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "DeleteBranch of a locked branch", f.deleteBranch(t, "conflict", f.confl), codes.Aborted)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "DeleteBranch of the default branch", f.deleteBranch(t, "main", f.main), codes.FailedPrecondition)
	wantCode(t, "DeleteBranch of an unknown branch", f.deleteBranch(t, "nope", f.base), codes.NotFound)
	wantCode(t, "DeleteBranch with a short SHA", f.deleteBranch(t, "conflict", f.confl[:7]), codes.InvalidArgument)
	wantCode(t, "DeleteBranch with an invalid name", f.deleteBranch(t, "a..b", f.confl), codes.InvalidArgument)

	_, err := f.ops.DeleteBranch(t.Context(), &gitv1.DeleteBranchRequest{
		RepositoryId: f.repo.id.String(), Name: "conflict", ExpectedSha: f.confl, UserId: "nobody",
	})
	wantCode(t, "DeleteBranch with a bad user_id", err, codes.InvalidArgument)
	_, err = f.ops.DeleteBranch(t.Context(), &gitv1.DeleteBranchRequest{
		RepositoryId: "11111111-1111-4111-8111-111111111111", Name: "conflict", ExpectedSha: f.confl, UserId: deleterID,
	})
	wantCode(t, "DeleteBranch in an unknown repository", err, codes.NotFound)

	if !slices.Equal(f.branchNames(t), before) || f.repo.events() != 0 {
		t.Error("a refused deletion changed a branch or wrote an event")
	}
}

// DeleteBranch refuses a protected branch with FAILED_PRECONDITION, and
// answers UNAVAILABLE when the rules cannot be read; ListBranches marks the
// protected branch.
func TestDeleteProtectedBranchRPC(t *testing.T) {
	f := newBranchFixture(t)
	before := f.branchNames(t)
	f.repo.protect("feature")

	err := f.deleteBranch(t, "feature", f.feat)
	wantCode(t, "DeleteBranch of a protected branch", err, codes.FailedPrecondition)
	if st, _ := status.FromError(err); st.Message() != "the branch is protected and cannot be deleted" {
		t.Errorf("message = %q, want it to say the branch is protected", st.Message())
	}

	resp, err := f.refs.ListBranches(t.Context(), &gitv1.ListBranchesRequest{RepositoryId: f.repo.id.String()})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range resp.GetBranches() {
		if b.GetProtected() != (b.GetName() == "feature") {
			t.Errorf("branch %s: protected = %v", b.GetName(), b.GetProtected())
		}
	}

	f.repo.setRulesErr(errors.New("database down"))
	wantCode(t, "DeleteBranch with unreadable rules", f.deleteBranch(t, "conflict", f.confl), codes.Unavailable)

	f.repo.setRulesErr(nil)
	if !slices.Equal(f.branchNames(t), before) || f.repo.events() != 0 {
		t.Error("a refused deletion changed a branch or wrote an event")
	}
}
