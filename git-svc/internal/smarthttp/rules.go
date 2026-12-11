package smarthttp

import (
	"context"
	"fmt"
	"os"

	"github.com/google/uuid"

	"github.com/git2-project/git2-codeplane/git-svc/internal/hook"
	"github.com/git2-project/git2-codeplane/git-svc/internal/repo"
)

// pushLevel returns the pusher's level from the gateway's X-Git2-Repo-Role
// header. Without the header a push counts as "write": the gateway lets
// only writers push, so that is the lowest level a pusher can have, and a
// "maintain" rule still refuses the push (ADR 0018). ok is false for an
// unknown value and for "read", which may not push.
func pushLevel(header string) (level repo.Level, ok bool) {
	if header == "" {
		return repo.LevelWrite, true
	}
	level, err := repo.ParseLevel(header)
	if err != nil || level < repo.LevelWrite {
		return 0, false
	}
	return level, true
}

// newRulesFile reads the repository's rules and writes, for this pusher,
// the rules file that the pre-receive hook reads (package hook). The file is
// written also when there are no rules: the hook refuses a push without it.
// The push uses these rules; one saved while it runs applies from the next.
func (s *Server) newRulesFile(ctx context.Context, id uuid.UUID, level repo.Level) (string, error) {
	protections, err := s.opts.Rules.ListBranchProtections(ctx, id)
	if err != nil {
		return "", fmt.Errorf("read branch rules: %w", err)
	}
	rules := make([]hook.Rule, 0, len(protections))
	for _, p := range protections {
		rules = append(rules, hook.Rule{Branch: p.Branch, Allow: p.PushAccess.Allows(level)})
	}

	f, err := os.CreateTemp(s.opts.Layout.TmpDir(), "push-*.rules")
	if err != nil {
		return "", fmt.Errorf("create branch rules file: %w", err)
	}
	_, err = f.Write(hook.FormatRules(rules))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		s.removeFile(f.Name(), "branch rules file")
		return "", fmt.Errorf("write branch rules file: %w", err)
	}
	return f.Name(), nil
}
