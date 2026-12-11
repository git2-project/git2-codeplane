package server

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/git2-project/git2-codeplane/gen/go/git/v1"
)

// BranchProtectionService against PostgreSQL (ADR 0018). Pushes through the
// hook are tested in package smarthttp.

func (e *testEnv) setRule(t *testing.T, repoID, branch string, push gitv1.PushAccess) *gitv1.SetBranchProtectionResponse {
	t.Helper()
	resp, err := e.rules.SetBranchProtection(t.Context(), &gitv1.SetBranchProtectionRequest{
		RepositoryId: repoID, Branch: branch, PushAccess: push,
		MergeAccess: gitv1.MergeAccess_MERGE_ACCESS_MAINTAIN, RequiredApprovals: 1,
	})
	if err != nil {
		t.Fatalf("SetBranchProtection(%s) error = %v", branch, err)
	}
	return resp
}

func TestBranchProtectionService(t *testing.T) {
	forEachMode(t, func(t *testing.T, env *testEnv) {
		r := env.create(t, &gitv1.CreateRepositoryRequest{OwnerId: env.newOwner(t), Name: "payments"})
		id := r.GetId()

		// A rule may name a branch that does not exist yet.
		created := env.setRule(t, id, "main", gitv1.PushAccess_PUSH_ACCESS_NOBODY)
		p := created.GetProtection()
		if !created.GetCreated() || p.GetBranch() != "main" || p.GetPushAccess() != gitv1.PushAccess_PUSH_ACCESS_NOBODY ||
			p.GetMergeAccess() != gitv1.MergeAccess_MERGE_ACCESS_MAINTAIN || p.GetRequiredApprovals() != 1 ||
			p.GetCreatedAt() == nil || !p.GetCreatedAt().AsTime().Equal(p.GetUpdatedAt().AsTime()) {
			t.Errorf("SetBranchProtection(main) = %v, want a new rule", created)
		}

		replaced, err := env.rules.SetBranchProtection(t.Context(), &gitv1.SetBranchProtectionRequest{
			RepositoryId: id, Branch: "main", PushAccess: gitv1.PushAccess_PUSH_ACCESS_MAINTAIN,
			MergeAccess: gitv1.MergeAccess_MERGE_ACCESS_WRITE, RequiredApprovals: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		q := replaced.GetProtection()
		if replaced.GetCreated() || q.GetPushAccess() != gitv1.PushAccess_PUSH_ACCESS_MAINTAIN ||
			q.GetMergeAccess() != gitv1.MergeAccess_MERGE_ACCESS_WRITE || q.GetRequiredApprovals() != 10 ||
			!q.GetCreatedAt().AsTime().Equal(p.GetCreatedAt().AsTime()) || q.GetUpdatedAt().AsTime().Before(p.GetUpdatedAt().AsTime()) {
			t.Errorf("replacing main's rule = %v, want the new values and the old created_at", replaced)
		}

		got, err := env.rules.GetBranchProtection(t.Context(), &gitv1.GetBranchProtectionRequest{RepositoryId: id, Branch: "main"})
		if err != nil || got.GetProtection().GetPushAccess() != gitv1.PushAccess_PUSH_ACCESS_MAINTAIN {
			t.Errorf("GetBranchProtection(main) = %v, %v", got, err)
		}
		_, err = env.rules.GetBranchProtection(t.Context(), &gitv1.GetBranchProtectionRequest{RepositoryId: id, Branch: "Main"})
		wantStatus(t, "GetBranchProtection(Main)", err, codes.NotFound, "branch protection not found")

		// Byte order: upper case before lower case.
		env.setRule(t, id, "release/1.x", gitv1.PushAccess_PUSH_ACCESS_WRITE)
		env.setRule(t, id, "Zeta", gitv1.PushAccess_PUSH_ACCESS_WRITE)
		list, err := env.rules.ListBranchProtections(t.Context(), &gitv1.ListBranchProtectionsRequest{RepositoryId: id})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, p := range list.GetProtections() {
			names = append(names, p.GetBranch())
		}
		if fmt.Sprint(names) != "[Zeta main release/1.x]" {
			t.Errorf("ListBranchProtections = %v, want [Zeta main release/1.x]", names)
		}

		if _, err := env.rules.DeleteBranchProtection(t.Context(), &gitv1.DeleteBranchProtectionRequest{RepositoryId: id, Branch: "Zeta"}); err != nil {
			t.Errorf("DeleteBranchProtection(Zeta) error = %v", err)
		}
		_, err = env.rules.DeleteBranchProtection(t.Context(), &gitv1.DeleteBranchProtectionRequest{RepositoryId: id, Branch: "Zeta"})
		wantStatus(t, "DeleteBranchProtection(Zeta) again", err, codes.NotFound, "branch protection not found")

		// A repository without rules lists none.
		other := env.create(t, &gitv1.CreateRepositoryRequest{OwnerId: env.newOwner(t), Name: "other"})
		list, err = env.rules.ListBranchProtections(t.Context(), &gitv1.ListBranchProtectionsRequest{RepositoryId: other.GetId()})
		if err != nil || len(list.GetProtections()) != 0 {
			t.Errorf("ListBranchProtections of a repository without rules = %v, %v; want none", list, err)
		}
	})
}

func TestBranchProtectionErrors(t *testing.T) {
	forEachMode(t, func(t *testing.T, env *testEnv) {
		r := env.create(t, &gitv1.CreateRepositoryRequest{OwnerId: env.newOwner(t), Name: "payments"})
		id := r.GetId()
		set := func(req *gitv1.SetBranchProtectionRequest) error {
			_, err := env.rules.SetBranchProtection(t.Context(), req)
			return err
		}
		valid := func() *gitv1.SetBranchProtectionRequest {
			return &gitv1.SetBranchProtectionRequest{
				RepositoryId: id, Branch: "main",
				PushAccess: gitv1.PushAccess_PUSH_ACCESS_WRITE, MergeAccess: gitv1.MergeAccess_MERGE_ACCESS_WRITE,
			}
		}
		for _, tc := range []struct {
			name   string
			change func(*gitv1.SetBranchProtectionRequest)
		}{
			{"bad repository_id", func(r *gitv1.SetBranchProtectionRequest) { r.RepositoryId = "x" }},
			{"empty branch", func(r *gitv1.SetBranchProtectionRequest) { r.Branch = "" }},
			{"invalid branch", func(r *gitv1.SetBranchProtectionRequest) { r.Branch = "a..b" }},
			{"branch like an option", func(r *gitv1.SetBranchProtectionRequest) { r.Branch = "-x" }},
			{"push_access unset", func(r *gitv1.SetBranchProtectionRequest) { r.PushAccess = 0 }},
			{"push_access unknown", func(r *gitv1.SetBranchProtectionRequest) { r.PushAccess = 9 }},
			{"merge_access unset", func(r *gitv1.SetBranchProtectionRequest) { r.MergeAccess = 0 }},
			{"approvals negative", func(r *gitv1.SetBranchProtectionRequest) { r.RequiredApprovals = -1 }},
			{"approvals over 10", func(r *gitv1.SetBranchProtectionRequest) { r.RequiredApprovals = 11 }},
		} {
			req := valid()
			tc.change(req)
			wantCode(t, "SetBranchProtection with "+tc.name, set(req), codes.InvalidArgument)
		}
		_, err := env.rules.GetBranchProtection(t.Context(), &gitv1.GetBranchProtectionRequest{RepositoryId: id, Branch: "a..b"})
		wantCode(t, "GetBranchProtection with an invalid branch", err, codes.InvalidArgument)
		if n := env.count(t, `SELECT count(*) FROM git_svc.protected_branches WHERE repository_id = $1`, id); n != 0 {
			t.Errorf("%d rules after refused calls, want 0", n)
		}

		// A deleted repository: every call is NOT_FOUND, naming the repository.
		if _, err := env.client.DeleteRepository(t.Context(), &gitv1.DeleteRepositoryRequest{Id: id}); err != nil {
			t.Fatal(err)
		}
		wantStatus(t, "SetBranchProtection in a deleted repository", set(valid()), codes.NotFound, "repository not found")
		_, err = env.rules.GetBranchProtection(t.Context(), &gitv1.GetBranchProtectionRequest{RepositoryId: id, Branch: "main"})
		wantStatus(t, "GetBranchProtection in a deleted repository", err, codes.NotFound, "repository not found")
		_, err = env.rules.ListBranchProtections(t.Context(), &gitv1.ListBranchProtectionsRequest{RepositoryId: id})
		wantStatus(t, "ListBranchProtections of a deleted repository", err, codes.NotFound, "repository not found")
		_, err = env.rules.DeleteBranchProtection(t.Context(), &gitv1.DeleteBranchProtectionRequest{RepositoryId: id, Branch: "main"})
		wantStatus(t, "DeleteBranchProtection in a deleted repository", err, codes.NotFound, "repository not found")
	})
}

// At most 100 rules; replacing one is always allowed, also concurrently at
// the limit.
func TestBranchProtectionLimit(t *testing.T) {
	forEachMode(t, func(t *testing.T, env *testEnv) {
		r := env.create(t, &gitv1.CreateRepositoryRequest{OwnerId: env.newOwner(t), Name: "payments"})
		id := r.GetId()
		for i := range 99 {
			env.setRule(t, id, fmt.Sprintf("b%03d", i), gitv1.PushAccess_PUSH_ACCESS_WRITE)
		}

		// Two new rules at once, with room for one: exactly one gets in.
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Go(func() {
				_, errs[i] = env.rules.SetBranchProtection(t.Context(), &gitv1.SetBranchProtectionRequest{
					RepositoryId: id, Branch: fmt.Sprintf("race%d", i),
					PushAccess: gitv1.PushAccess_PUSH_ACCESS_WRITE, MergeAccess: gitv1.MergeAccess_MERGE_ACCESS_WRITE,
				})
			})
		}
		wg.Wait()
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Errorf("two new rules for the 100th place: errors %v and %v, want exactly one to fail", errs[0], errs[1])
		}
		for _, err := range errs {
			if err != nil {
				wantCode(t, "SetBranchProtection of the 101st rule", err, codes.FailedPrecondition)
			}
		}
		if n := env.count(t, `SELECT count(*) FROM git_svc.protected_branches WHERE repository_id = $1`, id); n != 100 {
			t.Errorf("%d rules, want 100", n)
		}

		if resp := env.setRule(t, id, "b000", gitv1.PushAccess_PUSH_ACCESS_NOBODY); resp.GetCreated() {
			t.Error("replacing a rule at the limit reported created = true")
		}
	})
}

// ListBranches marks protected branches, DeleteBranch refuses them, and the
// rules go with the repository's row.
func TestProtectedBranchesInOtherServices(t *testing.T) {
	forEachMode(t, func(t *testing.T, env *testEnv) {
		owner := env.newOwner(t)
		r := env.create(t, &gitv1.CreateRepositoryRequest{OwnerId: owner, Name: "payments"})
		id := r.GetId()
		t.Cleanup(func() {
			// The deletion's RepositoryPushed event; t.Context is canceled by now.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := env.pool.Exec(ctx, `DELETE FROM git_svc.outbox WHERE aggregate_id = $1`, id); err != nil {
				t.Errorf("delete events of repository %s: %v", id, err)
			}
		})

		git := newGitClient(t)
		work := filepath.Join(t.TempDir(), "w")
		gitOut(t, git, "", "init", "--quiet", "--initial-branch=main", work)
		gitOut(t, git, work, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--quiet", "--allow-empty", "-m", "first")
		sha := gitOut(t, git, work, "rev-parse", "HEAD")
		gitOut(t, git, work, "push", "--quiet", fileURL(env.layout.RepoPath(uuid.MustParse(id))),
			"HEAD:refs/heads/main", "HEAD:refs/heads/release", "HEAD:refs/heads/feature")
		env.setRule(t, id, "release", gitv1.PushAccess_PUSH_ACCESS_NOBODY)

		resp, err := env.refs.ListBranches(t.Context(), &gitv1.ListBranchesRequest{RepositoryId: id})
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range resp.GetBranches() {
			if b.GetProtected() != (b.GetName() == "release") {
				t.Errorf("branch %s: protected = %v", b.GetName(), b.GetProtected())
			}
		}

		del := func(branch string) error {
			_, err := env.ops.DeleteBranch(t.Context(), &gitv1.DeleteBranchRequest{
				RepositoryId: id, Name: branch, ExpectedSha: sha, UserId: owner,
			})
			return err
		}
		wantStatus(t, "DeleteBranch(release)", del("release"), codes.FailedPrecondition, "the branch is protected and cannot be deleted")
		if err := del("feature"); err != nil {
			t.Errorf("DeleteBranch(feature) error = %v", err)
		}

		// A soft delete keeps the rules; removing the row removes them.
		if _, err := env.client.DeleteRepository(t.Context(), &gitv1.DeleteRepositoryRequest{Id: id}); err != nil {
			t.Fatal(err)
		}
		if n := env.count(t, `SELECT count(*) FROM git_svc.protected_branches WHERE repository_id = $1`, id); n != 1 {
			t.Errorf("%d rules after a soft delete, want 1", n)
		}
		if _, err := env.pool.Exec(t.Context(), `DELETE FROM git_svc.repositories WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		if n := env.count(t, `SELECT count(*) FROM git_svc.protected_branches WHERE repository_id = $1`, id); n != 0 {
			t.Errorf("%d rules after the row was removed, want 0", n)
		}
	})
}

func wantStatus(t *testing.T, call string, err error, code codes.Code, msg string) {
	t.Helper()
	if st, _ := status.FromError(err); st.Code() != code || st.Message() != msg {
		t.Errorf("%s: error = %v, want %v %q", call, err, code, msg)
	}
}
