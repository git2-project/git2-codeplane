package smarthttp

import (
	"os"
	"testing"

	"github.com/git2-project/git2-codeplane/git-svc/internal/hook"
)

// TestMain lets the test binary be git-svc's pre-receive hook: New installs
// a hook that runs `<this binary> hook pre-receive` (Options.Executable is
// left empty), so the tests push through the real hook without building
// git-svc first (ADR 0018).
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == hook.Command {
		os.Exit(hook.Main(os.Args[2:]))
	}
	os.Exit(m.Run())
}
