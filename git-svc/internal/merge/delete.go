package merge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
	"github.com/git2-project/git2-codeplane/git-svc/internal/repo"
)

// ErrBranchMoved means a branch no longer points to the commit the caller
// expected. Nothing changed.
var ErrBranchMoved = errors.New("the branch moved")

// ErrBranchBusy means git could not delete a branch that still points to
// the commit the caller expected, usually because a push or another
// deletion holds a lock on it. Nothing changed, and trying again may work.
var ErrBranchBusy = errors.New("the branch is being updated")

// ErrDefaultBranch means a request would delete the repository's default
// branch, which git-svc never does.
var ErrDefaultBranch = errors.New("the default branch cannot be deleted")

// ErrProtectedBranch means a request would delete a protected branch, which
// git-svc never does (ADR 0018).
var ErrProtectedBranch = errors.New("a protected branch cannot be deleted")

// ErrRulesUnavailable means git-svc could not read a branch's rule, so it
// did not delete the branch. Trying again later may work.
var ErrRulesUnavailable = errors.New("the branch rules could not be read")

// Deletion is the deletion of a branch on a user's behalf.
type Deletion struct {
	RepositoryID uuid.UUID
	Branch       string
	ExpectedSHA  string    // the commit the user saw
	UserID       uuid.UUID // becomes the pusher of the event
}

// DeleteBranch deletes d.Branch if it still points to d.ExpectedSHA, and
// records the deletion as a push. It returns ErrDefaultBranch for the
// repository's default branch, ErrProtectedBranch for a protected one,
// ErrRulesUnavailable when its rule could not be read, ErrBranchNotFound for
// a branch that does not exist, ErrBranchMoved for one that points to
// another commit, and ErrBranchBusy when git could not delete it for another
// reason; in each case nothing changed.
//
// `update-ref -d <ref> <old>` refuses when the ref is no longer at <old>,
// so a commit pushed in the meantime is never lost.
func (s *Service) DeleteBranch(ctx context.Context, d Deletion) error {
	if err := d.validate(); err != nil {
		return err
	}
	r, err := s.repos.Get(ctx, d.RepositoryID)
	if err != nil {
		return err
	}
	if d.Branch == r.DefaultBranch {
		return ErrDefaultBranch
	}
	// Never treat the branch as unprotected because its rule could not be
	// read (ADR 0018).
	switch _, err := s.repos.GetBranchProtection(ctx, d.RepositoryID, d.Branch); {
	case err == nil:
		return ErrProtectedBranch
	case errors.Is(err, repo.ErrNotFound):
		return err
	case !errors.Is(err, repo.ErrProtectionNotFound):
		s.log.WarnContext(ctx, "branch not deleted: read its rule", slog.String("err", err.Error()))
		return ErrRulesUnavailable
	}

	dir := s.layout.RepoPath(d.RepositoryID)
	ref := "refs/heads/" + d.Branch
	if _, err := s.git.Run(ctx, dir, "update-ref", "--no-deref", "-d", ref, d.ExpectedSHA); err != nil {
		return s.whyNotDeleted(ctx, dir, ref, d.ExpectedSHA, err)
	}
	s.record(ctx, d.RepositoryID, d.UserID, repo.RefUpdate{
		Ref: ref, OldSHA: d.ExpectedSHA, NewSHA: gitcmd.ZeroSHA, Forced: repo.ForcedNo,
	})
	return nil
}

// whyNotDeleted reads ref again after update-ref failed with gitErr: the
// branch does not exist, or it moved. If it is still at expected, git
// failed for another reason, almost always a lock held by an update that
// is still running: a push to the branch, or another deletion rewriting
// packed-refs. That is ErrBranchBusy, and gitErr is logged, so a failure
// that does not go away is still seen.
func (s *Service) whyNotDeleted(ctx context.Context, dir, ref, expected string, gitErr error) error {
	now, ok, err := s.refTip(ctx, dir, ref)
	switch {
	case err != nil:
		return fmt.Errorf("delete branch: %w", gitErr)
	case !ok:
		return ErrBranchNotFound
	case now != expected:
		return ErrBranchMoved
	}
	s.log.WarnContext(ctx, "branch not deleted; it is still at expected_sha",
		slog.String("ref", ref), slog.String("err", gitErr.Error()))
	return ErrBranchBusy
}

// refTip returns the object ref points to; ok is false when ref does not
// exist. It reads exactly ref: rev-parse would also try refs with similar
// names, such as refs/heads/refs/heads/<name>, when ref does not exist.
func (s *Service) refTip(ctx context.Context, dir, ref string) (sha string, ok bool, err error) {
	// for-each-ref also lists the refs below ref/ when ref does not exist,
	// so only an exact name counts.
	out, err := s.git.Run(ctx, dir, "for-each-ref", "--format=%(refname)%00%(objectname)", ref)
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", ref, err)
	}
	for line := range strings.Lines(string(out)) {
		name, sha, found := strings.Cut(strings.TrimSuffix(line, "\n"), "\x00")
		if found && name == ref {
			return sha, true, nil
		}
	}
	return "", false, nil
}

// validate checks a deletion before anything is read.
func (d Deletion) validate() error {
	if err := repo.ValidateRefName("name", d.Branch); err != nil {
		return err
	}
	switch {
	case !gitcmd.IsFullSHA(d.ExpectedSHA):
		return invalid("expected_sha", "must be a full 40-character lowercase SHA")
	case d.ExpectedSHA == gitcmd.ZeroSHA:
		// To update-ref, zeros mean "the ref must not exist".
		return invalid("expected_sha", "must not be all zeros")
	}
	return nil
}
