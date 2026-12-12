package server

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	gitv1 "github.com/git2-project/git2-codeplane/gen/go/git/v1"
)

// UpdateRepository against PostgreSQL and real git (git2-codeplane#59).

func (e *testEnv) update(t *testing.T, req *gitv1.UpdateRepositoryRequest) *gitv1.Repository {
	t.Helper()
	resp, err := e.client.UpdateRepository(t.Context(), req)
	if err != nil {
		t.Fatalf("UpdateRepository(%v) error = %v", req, err)
	}
	return resp.GetRepository()
}

// head returns what HEAD of the repository on disk points to.
func (e *testEnv) head(t *testing.T, id string) string {
	t.Helper()
	return gitOut(t, newGitClient(t), e.layout.RepoPath(uuid.MustParse(id)), "symbolic-ref", "HEAD")
}

// pushBranches pushes one commit to each branch of the repository.
func (e *testEnv) pushBranches(t *testing.T, id string, branches ...string) {
	t.Helper()
	git := newGitClient(t)
	work := filepath.Join(t.TempDir(), "w")
	gitOut(t, git, "", "init", "--quiet", "--initial-branch=main", work)
	gitOut(t, git, work, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--quiet", "--allow-empty", "-m", "first")
	refspecs := []string{"push", "--quiet", fileURL(e.layout.RepoPath(uuid.MustParse(id)))}
	for _, b := range branches {
		refspecs = append(refspecs, "HEAD:refs/heads/"+b)
	}
	gitOut(t, git, work, refspecs...)
}

func TestUpdateRepository(t *testing.T) {
	forEachMode(t, func(t *testing.T, env *testEnv) {
		r := env.create(t, &gitv1.CreateRepositoryRequest{OwnerId: env.newOwner(t), Name: "payments", Description: proto.String("old")})
		env.pushBranches(t, r.GetId(), "main", "develop")

		// Only the description; the default branch is left as it is.
		got := env.update(t, &gitv1.UpdateRepositoryRequest{Id: r.GetId(), Description: proto.String("Payments service")})
		if got.GetDescription() != "Payments service" || got.GetDefaultBranch() != "main" || got.GetName() != "payments" ||
			!got.GetUpdatedAt().AsTime().After(r.GetUpdatedAt().AsTime()) || !got.GetCreatedAt().AsTime().Equal(r.GetCreatedAt().AsTime()) {
			t.Errorf("after the description update: %v", got)
		}

		// Only the default branch: HEAD moves with it, and a clone checks it out.
		got = env.update(t, &gitv1.UpdateRepositoryRequest{Id: r.GetId(), DefaultBranch: proto.String("develop")})
		if got.GetDefaultBranch() != "develop" || got.GetDescription() != "Payments service" {
			t.Errorf("after the default branch update: %v", got)
		}
		if h := env.head(t, r.GetId()); h != "refs/heads/develop" {
			t.Errorf("HEAD = %s, want refs/heads/develop", h)
		}
		git := newGitClient(t)
		clone := filepath.Join(t.TempDir(), "c")
		gitOut(t, git, "", "clone", "--quiet", fileURL(env.layout.RepoPath(uuid.MustParse(r.GetId()))), clone)
		if b := gitOut(t, git, clone, "branch", "--show-current"); b != "develop" {
			t.Errorf("a clone checks out %s, want develop", b)
		}

		// Reads see the change.
		read, err := env.client.GetRepository(t.Context(), &gitv1.GetRepositoryRequest{Id: r.GetId()})
		if err != nil || !proto.Equal(read.GetRepository(), got) {
			t.Errorf("GetRepository() = %v, %v; want %v", read.GetRepository(), err, got)
		}

		// "" clears the description.
		got = env.update(t, &gitv1.UpdateRepositoryRequest{Id: r.GetId(), Description: proto.String("")})
		if got.GetDescription() != "" {
			t.Errorf("description = %q after clearing it", got.GetDescription())
		}

		// HEAD that no longer matches the row, as when restoreHead failed:
		// saving the same default branch points it back, and changes nothing
		// in the row.
		gitOut(t, newGitClient(t), env.layout.RepoPath(uuid.MustParse(r.GetId())), "symbolic-ref", "HEAD", "refs/heads/main")
		repaired := env.update(t, &gitv1.UpdateRepositoryRequest{Id: r.GetId(), DefaultBranch: proto.String("develop")})
		if h := env.head(t, r.GetId()); h != "refs/heads/develop" || !proto.Equal(repaired, got) {
			t.Errorf("after saving the same default branch: HEAD %s, repository %v; want refs/heads/develop and no change", h, repaired)
		}

		// Nothing set, or the same values: nothing changes, updated_at included.
		for _, req := range []*gitv1.UpdateRepositoryRequest{
			{Id: r.GetId()},
			{Id: r.GetId(), DefaultBranch: proto.String("develop"), Description: proto.String("")},
		} {
			same := env.update(t, req)
			if !proto.Equal(same, got) {
				t.Errorf("UpdateRepository(%v) = %v, want the repository unchanged: %v", req, same, got)
			}
		}
	})
}

func TestUpdateRepositoryDefaultBranchRules(t *testing.T) {
	forEachMode(t, func(t *testing.T, env *testEnv) {
		// Without branches, any valid name is taken, and the first push makes it real.
		empty := env.create(t, &gitv1.CreateRepositoryRequest{OwnerId: env.newOwner(t), Name: "empty"})
		got := env.update(t, &gitv1.UpdateRepositoryRequest{Id: empty.GetId(), DefaultBranch: proto.String("trunk")})
		if got.GetDefaultBranch() != "trunk" || env.head(t, empty.GetId()) != "refs/heads/trunk" {
			t.Errorf("empty repository: default branch %q, HEAD %s; want trunk", got.GetDefaultBranch(), env.head(t, empty.GetId()))
		}

		// With branches, the new default branch must be one of them.
		r := env.create(t, &gitv1.CreateRepositoryRequest{OwnerId: env.newOwner(t), Name: "payments"})
		env.pushBranches(t, r.GetId(), "main", "release/1.x")
		before, err := env.client.GetRepository(t.Context(), &gitv1.GetRepositoryRequest{Id: r.GetId()})
		if err != nil {
			t.Fatal(err)
		}
		for _, branch := range []string{"nope", "release"} {
			_, err := env.client.UpdateRepository(t.Context(), &gitv1.UpdateRepositoryRequest{
				Id: r.GetId(), DefaultBranch: proto.String(branch), Description: proto.String("changed"),
			})
			wantCode(t, "UpdateRepository to missing branch "+branch, err, codes.FailedPrecondition)
		}
		after, err := env.client.GetRepository(t.Context(), &gitv1.GetRepositoryRequest{Id: r.GetId()})
		if err != nil || !proto.Equal(after.GetRepository(), before.GetRepository()) || env.head(t, r.GetId()) != "refs/heads/main" {
			t.Errorf("a refused update changed the repository: %v (HEAD %s)", after.GetRepository(), env.head(t, r.GetId()))
		}
		if got := env.update(t, &gitv1.UpdateRepositoryRequest{Id: r.GetId(), DefaultBranch: proto.String("release/1.x")}); got.GetDefaultBranch() != "release/1.x" {
			t.Errorf("default branch = %q, want release/1.x", got.GetDefaultBranch())
		}
	})
}

func TestUpdateRepositoryErrors(t *testing.T) {
	forEachMode(t, func(t *testing.T, env *testEnv) {
		r := env.create(t, &gitv1.CreateRepositoryRequest{OwnerId: env.newOwner(t), Name: "payments"})
		for _, tc := range []struct {
			name string
			req  *gitv1.UpdateRepositoryRequest
		}{
			{"bad id", &gitv1.UpdateRepositoryRequest{Id: "x", Description: proto.String("d")}},
			{"empty default branch", &gitv1.UpdateRepositoryRequest{Id: r.GetId(), DefaultBranch: proto.String("")}},
			{"invalid default branch", &gitv1.UpdateRepositoryRequest{Id: r.GetId(), DefaultBranch: proto.String("a..b")}},
			{"default branch like an option", &gitv1.UpdateRepositoryRequest{Id: r.GetId(), DefaultBranch: proto.String("-x")}},
			{"description too long", &gitv1.UpdateRepositoryRequest{Id: r.GetId(), Description: proto.String(strings.Repeat("d", 2001))}},
		} {
			_, err := env.client.UpdateRepository(t.Context(), tc.req)
			wantCode(t, "UpdateRepository with "+tc.name, err, codes.InvalidArgument)
		}

		_, err := env.client.UpdateRepository(t.Context(), &gitv1.UpdateRepositoryRequest{Id: uuid.NewString(), Description: proto.String("d")})
		wantCode(t, "UpdateRepository of an unknown repository", err, codes.NotFound)
		if _, err := env.client.DeleteRepository(t.Context(), &gitv1.DeleteRepositoryRequest{Id: r.GetId()}); err != nil {
			t.Fatal(err)
		}
		_, err = env.client.UpdateRepository(t.Context(), &gitv1.UpdateRepositoryRequest{Id: r.GetId(), Description: proto.String("d")})
		wantCode(t, "UpdateRepository of a deleted repository", err, codes.NotFound)
	})
}

// Concurrent updates of one repository are applied one after the other:
// HEAD and the row end up naming the same branch.
func TestConcurrentDefaultBranchUpdates(t *testing.T) {
	forEachMode(t, func(t *testing.T, env *testEnv) {
		r := env.create(t, &gitv1.CreateRepositoryRequest{OwnerId: env.newOwner(t), Name: "payments"})
		branches := []string{"a", "b", "c", "d", "e", "f"}
		env.pushBranches(t, r.GetId(), branches...)

		var wg sync.WaitGroup
		for _, b := range branches {
			wg.Go(func() {
				if _, err := env.client.UpdateRepository(t.Context(), &gitv1.UpdateRepositoryRequest{Id: r.GetId(), DefaultBranch: proto.String(b)}); err != nil {
					t.Errorf("UpdateRepository(%s) error = %v", b, err)
				}
			})
		}
		wg.Wait()
		read, err := env.client.GetRepository(t.Context(), &gitv1.GetRepositoryRequest{Id: r.GetId()})
		if err != nil {
			t.Fatal(err)
		}
		if h := env.head(t, r.GetId()); h != "refs/heads/"+read.GetRepository().GetDefaultBranch() {
			t.Errorf("HEAD = %s, row = %s; want them to agree", h, read.GetRepository().GetDefaultBranch())
		}
	})
}
