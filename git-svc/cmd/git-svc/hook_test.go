package main

import (
	"os"
	"testing"

	"github.com/git2-project/git2-codeplane/git-svc/internal/hook"
)

// TestMain lets the test binary be git-svc's pre-receive hook. The HTTP
// servers these tests start install a hook that runs
// `<this binary> hook pre-receive`, and check it at startup; without this,
// that check would run every test again.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == hook.Command {
		os.Exit(run(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// `git-svc hook` runs the hook without reading any configuration, and
// refuses when git-svc did not pass the branch rules.
func TestRunHookWithoutRules(t *testing.T) {
	t.Setenv(hook.EnvRules, "")
	t.Setenv("POSTGRES_DSN", "") // the configuration would be invalid
	if code := run([]string{hook.Command, hook.PreReceive}); code != 1 {
		t.Errorf("run(hook pre-receive) without rules = %d, want 1", code)
	}
	if code := run([]string{hook.Command, "update"}); code != 2 {
		t.Errorf("run(hook update) = %d, want 2", code)
	}
}
