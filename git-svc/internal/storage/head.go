package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
)

// Branches says whether a repository has any branch, and whether it has one
// branch in particular.
type Branches struct {
	Any    bool // the repository has at least one branch
	Exists bool // the branch asked about exists
}

// CheckBranch reports whether the repository of id has branches, and
// whether refs/heads/<branch> is one of them. The branch name must already
// be validated.
func (s *Store) CheckBranch(ctx context.Context, id uuid.UUID, branch string) (Branches, error) {
	dir, err := s.repoDir(id)
	if err != nil {
		return Branches{}, err
	}
	out, err := s.git.Run(ctx, dir, "for-each-ref", "--count=1", "--format=%(refname)", "refs/heads/")
	if err != nil {
		return Branches{}, fmt.Errorf("list branches: %w", err)
	}
	b := Branches{Any: strings.TrimSpace(string(out)) != ""}
	if !b.Any {
		return b, nil
	}
	// show-ref --verify reads exactly this ref; exit code 1 means it is not
	// there.
	_, err = s.git.Run(ctx, dir, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	var gitErr *gitcmd.Error
	switch {
	case err == nil:
		b.Exists = true
	case errors.As(err, &gitErr) && gitErr.ExitCode == 1:
	default:
		return Branches{}, fmt.Errorf("look up branch: %w", err)
	}
	return b, nil
}

// SetHead points HEAD of the repository of id to refs/heads/<branch>, which
// makes it the branch that clones check out. The branch name must already
// be validated; it need not exist.
func (s *Store) SetHead(ctx context.Context, id uuid.UUID, branch string) error {
	dir, err := s.repoDir(id)
	if err != nil {
		return err
	}
	// A validated name never starts with "-", and it follows HEAD, so it is
	// not read as an option.
	if _, err := s.git.Run(ctx, dir, "symbolic-ref", "HEAD", "refs/heads/"+branch); err != nil {
		return fmt.Errorf("set HEAD: %w", err)
	}
	return nil
}

// repoDir returns the directory of the repository of id, checked to be
// inside the repositories directory.
func (s *Store) repoDir(id uuid.UUID) (string, error) {
	path := s.layout.RepoPath(id)
	if err := within(s.layout.ReposDir(), path); err != nil {
		return "", err
	}
	return path, nil
}
