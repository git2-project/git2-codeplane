// Package hook is git-svc's pre-receive hook, which refuses pushes that
// break the rules of protected branches (ADR 0018).
//
// git-svc installs a two-line pre-receive script that runs
// `git-svc hook pre-receive`. For each push, git-svc reads the repository's
// rules, decides for every protected branch whether this pusher may push to
// it directly, and writes the result to a file named in GIT2_BRANCH_RULES:
//
//	deny refs/heads/main
//	allow refs/heads/release
//
// The hook then reads the push's ref updates on stdin and refuses the whole
// push if any update deletes a protected branch, rewrites its history, or
// touches a branch this pusher may not push to. It fails closed: without the
// file, or with a line it does not understand, it refuses everything.
package hook

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// EnvRules names the rules file of a push. git-svc sets it for every push,
// also when the repository has no rules (the file is then empty).
const EnvRules = "GIT2_BRANCH_RULES"

// Command is the argument that runs the hook: `git-svc hook pre-receive`.
const Command = "hook"

// PreReceive is the name of the hook, and the argument after Command.
const PreReceive = "pre-receive"

// branchPrefix starts the refs that rules can match.
const branchPrefix = "refs/heads/"

// ancestorTimeout bounds the check of one update.
const ancestorTimeout = 30 * time.Second

// Rule is the decision for one protected branch and one pusher.
type Rule struct {
	Branch string // without "refs/heads/"
	Allow  bool   // the pusher may push to it directly
}

// FormatRules returns the content of a rules file.
func FormatRules(rules []Rule) []byte {
	var b strings.Builder
	for _, r := range rules {
		if r.Allow {
			b.WriteString("allow ")
		} else {
			b.WriteString("deny ")
		}
		b.WriteString(branchPrefix + r.Branch + "\n")
	}
	return []byte(b.String())
}

// parseRules reads a rules file into ref → allowed.
func parseRules(data string) (map[string]bool, error) {
	rules := map[string]bool{}
	for line := range strings.Lines(data) {
		line = strings.TrimSuffix(line, "\n")
		verb, ref, ok := strings.Cut(line, " ")
		if !ok || !strings.HasPrefix(ref, branchPrefix) || len(ref) == len(branchPrefix) || strings.ContainsAny(ref, " \t\r") {
			return nil, fmt.Errorf("unexpected line in the rules file: %q", line)
		}
		switch verb {
		case "allow":
			rules[ref] = true
		case "deny":
			rules[ref] = false
		default:
			return nil, fmt.Errorf("unexpected line in the rules file: %q", line)
		}
	}
	return rules, nil
}

// Ancestry tells whether oldSHA is an ancestor of newSHA, that is, whether moving
// a branch from oldSHA to newSHA is a fast-forward. An error means it could not
// tell.
type Ancestry func(ctx context.Context, oldSHA, newSHA string) (bool, error)

// Check is one run of the hook. Messages for the pusher go to out, one line
// per refused ref, which git shows as "remote: ...". It returns the hook's
// exit code: 0 accepts the push, anything else refuses all of it.
type Check struct {
	RulesFile  string // the value of EnvRules; "" when it is not set
	Updates    io.Reader
	Out        io.Writer
	IsAncestor Ancestry
}

// Run reads the rules and the updates and decides.
func (c Check) Run(ctx context.Context) int {
	if c.RulesFile == "" {
		return c.refuse("git2: push refused: the branch rules were not passed to the hook; try again later")
	}
	data, err := os.ReadFile(c.RulesFile)
	if err != nil {
		return c.refuse("git2: push refused: the branch rules could not be read; try again later")
	}
	rules, err := parseRules(string(data))
	if err != nil {
		return c.refuse("git2: push refused: the branch rules could not be read; try again later")
	}

	refused := false
	scanner := bufio.NewScanner(c.Updates)
	scanner.Buffer(make([]byte, 0, 64<<10), 64<<10)
	for scanner.Scan() {
		oldSHA, newSHA, ref, ok := parseUpdate(scanner.Text())
		if !ok {
			return c.refuse("git2: push refused: unexpected input from git")
		}
		allow, protected := rules[ref]
		if !protected {
			continue
		}
		if reason := c.why(ctx, allow, oldSHA, newSHA); reason != "" {
			c.say("git2: " + strings.TrimPrefix(ref, branchPrefix) + " is protected: " + reason)
			refused = true
		}
	}
	if scanner.Err() != nil {
		return c.refuse("git2: push refused: unexpected input from git")
	}
	if refused {
		return 1
	}
	return 0
}

// why returns why an update of a protected branch is refused, or "".
func (c Check) why(ctx context.Context, allow bool, oldSHA, newSHA string) string {
	switch {
	case isZero(newSHA):
		return "it cannot be deleted"
	case !allow:
		return "you may not push to it directly"
	case isZero(oldSHA):
		// Creating the branch is a direct push, and allowed here.
		return ""
	}
	ok, err := c.IsAncestor(ctx, oldSHA, newSHA)
	switch {
	case err != nil:
		return "git2 could not check that the push is a fast-forward; try again later"
	case !ok:
		return "force-pushes are not allowed"
	}
	return ""
}

func (c Check) refuse(msg string) int {
	c.say(msg)
	return 1
}

func (c Check) say(msg string) {
	_, _ = fmt.Fprintln(c.Out, msg)
}

// parseUpdate parses one "<old> <new> <ref>" line of git's input.
func parseUpdate(line string) (oldSHA, newSHA, ref string, ok bool) {
	oldSHA, rest, ok1 := strings.Cut(line, " ")
	newSHA, ref, ok2 := strings.Cut(rest, " ")
	if !ok1 || !ok2 || !isObjectID(oldSHA) || !isObjectID(newSHA) || !strings.HasPrefix(ref, "refs/") {
		return "", "", "", false
	}
	return oldSHA, newSHA, ref, true
}

// isObjectID reports whether s is a full SHA-1 or SHA-256 object ID in
// lowercase hex.
func isObjectID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// isZero reports whether an object ID means "no object".
func isZero(s string) bool {
	return strings.Trim(s, "0") == ""
}

// GitAncestry runs `git merge-base --is-ancestor` with the hook's own
// environment. That environment must not be rebuilt as package gitcmd does:
// during pre-receive the pushed objects are still in quarantine, and only
// the variables receive-pack sets (GIT_DIR, GIT_OBJECT_DIRECTORY,
// GIT_ALTERNATE_OBJECT_DIRECTORIES, GIT_QUARANTINE_PATH) let git see them.
func GitAncestry(ctx context.Context, oldSHA, newSHA string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, ancestorTimeout)
	defer cancel()
	// Both IDs were checked to be hex object IDs, so neither is an option.
	cmd := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", oldSHA, newSHA) //nolint:gosec // G204: fixed command, checked object IDs.
	cmd.Env = os.Environ()
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &exitErr) && exitErr.ExitCode() == 1:
		return false, nil
	}
	return false, err
}

// Main runs the hook named in args (`pre-receive`) with the process's
// stdin, stderr and environment, and returns the exit code. git-svc's main
// calls it for `git-svc hook ...`; tests call it from TestMain, so that the
// test binary can be the hook.
func Main(args []string) int {
	if len(args) != 1 || args[0] != PreReceive {
		_, _ = fmt.Fprintln(os.Stderr, "git2: push refused: unknown hook")
		return 2
	}
	return Check{
		RulesFile:  os.Getenv(EnvRules),
		Updates:    os.Stdin,
		Out:        os.Stderr,
		IsAncestor: GitAncestry,
	}.Run(context.Background())
}
