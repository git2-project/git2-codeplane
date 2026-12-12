package hook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	zero = "0000000000000000000000000000000000000000"
	a    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	b    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// ancestry is a fake Ancestry: a → b is a fast-forward, b → a is not, and
// anything else fails.
func ancestry(_ context.Context, oldSHA, newSHA string) (bool, error) {
	switch {
	case oldSHA == a && newSHA == b:
		return true, nil
	case oldSHA == b && newSHA == a:
		return false, nil
	}
	return false, errors.New("not commits")
}

func TestCheck(t *testing.T) {
	rules := "deny refs/heads/main\nallow refs/heads/release\n"
	tests := []struct {
		name    string
		updates string
		code    int
		out     []string // lines, in order
	}{
		{"no updates", "", 0, nil},
		{"unprotected branch, any update", a + " " + zero + " refs/heads/feature\n" + b + " " + a + " refs/heads/feature\n", 0, nil},
		{"tag named like a protected branch", a + " " + zero + " refs/tags/main\n", 0, nil},
		{"other case", a + " " + zero + " refs/heads/Main\n", 0, nil},
		{"prefix of a protected branch", a + " " + b + " refs/heads/main/x\n", 0, nil},
		{"allowed fast-forward", a + " " + b + " refs/heads/release\n", 0, nil},
		{"allowed creation", zero + " " + a + " refs/heads/release\n", 0, nil},
		{"denied push", a + " " + b + " refs/heads/main\n", 1, []string{"git2: main is protected: you may not push to it directly"}},
		{"denied creation", zero + " " + a + " refs/heads/main\n", 1, []string{"git2: main is protected: you may not push to it directly"}},
		{"deletion of an allowed branch", a + " " + zero + " refs/heads/release\n", 1, []string{"git2: release is protected: it cannot be deleted"}},
		{"deletion of a denied branch", a + " " + zero + " refs/heads/main\n", 1, []string{"git2: main is protected: it cannot be deleted"}},
		{"force-push", b + " " + a + " refs/heads/release\n", 1, []string{"git2: release is protected: force-pushes are not allowed"}},
		{"check fails", a + " " + strings.Repeat("c", 40) + " refs/heads/release\n", 1,
			[]string{"git2: release is protected: git2 could not check that the push is a fast-forward; try again later"}},
		{
			"one line per refused ref, the rest goes through",
			a + " " + b + " refs/heads/main\n" + a + " " + b + " refs/heads/feature\n" + b + " " + zero + " refs/heads/release\n", 1,
			[]string{"git2: main is protected: you may not push to it directly", "git2: release is protected: it cannot be deleted"},
		},
		{"SHA-256 IDs", strings.Repeat("0", 64) + " " + strings.Repeat("d", 64) + " refs/heads/main\n", 1,
			[]string{"git2: main is protected: you may not push to it directly"}},
		{"no trailing newline", a + " " + b + " refs/heads/main", 1, []string{"git2: main is protected: you may not push to it directly"}},
		{"malformed line", "garbage\n", 1, []string{"git2: push refused: unexpected input from git"}},
		{"short ID", "abc " + b + " refs/heads/feature\n", 1, []string{"git2: push refused: unexpected input from git"}},
		{"not a ref", a + " " + b + " HEAD\n", 1, []string{"git2: push refused: unexpected input from git"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			code := Check{RulesFile: writeRules(t, rules), Updates: strings.NewReader(tt.updates), Out: &out, IsAncestor: ancestry}.Run(t.Context())
			if code != tt.code {
				t.Errorf("Run() = %d, want %d", code, tt.code)
			}
			var want string
			for _, l := range tt.out {
				want += l + "\n"
			}
			if out.String() != want {
				t.Errorf("output = %q, want %q", out.String(), want)
			}
		})
	}
}

// The hook refuses every push when it cannot know the rules.
func TestCheckFailsClosed(t *testing.T) {
	update := a + " " + b + " refs/heads/feature\n"
	tests := []struct {
		name      string
		rulesFile string
	}{
		{"variable not set", ""},
		{"file missing", filepath.Join(t.TempDir(), "gone.rules")},
		{"unknown verb", writeRules(t, "maybe refs/heads/main\n")},
		{"not a branch", writeRules(t, "deny refs/tags/v1\n")},
		{"no branch name", writeRules(t, "deny refs/heads/\n")},
		{"no ref", writeRules(t, "deny\n")},
		{"CRLF", writeRules(t, "deny refs/heads/main\r\n")},
		{"empty line", writeRules(t, "deny refs/heads/main\n\n")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			code := Check{RulesFile: tt.rulesFile, Updates: strings.NewReader(update), Out: &out, IsAncestor: ancestry}.Run(t.Context())
			if code == 0 {
				t.Error("Run() = 0, want the push refused")
			}
			if !strings.HasPrefix(out.String(), "git2: push refused: ") || strings.Count(out.String(), "\n") != 1 {
				t.Errorf("output = %q, want one refusal line", out.String())
			}
			if tt.rulesFile != "" && strings.Contains(out.String(), tt.rulesFile) {
				t.Errorf("output %q names the rules file", out.String())
			}
		})
	}
}

func TestFormatRules(t *testing.T) {
	rules := []Rule{{Branch: "main"}, {Branch: "release/1.x", Allow: true}}
	got := string(FormatRules(rules))
	if want := "deny refs/heads/main\nallow refs/heads/release/1.x\n"; got != want {
		t.Errorf("FormatRules() = %q, want %q", got, want)
	}
	parsed, err := parseRules(got)
	if err != nil || len(parsed) != 2 || parsed["refs/heads/main"] || !parsed["refs/heads/release/1.x"] {
		t.Errorf("parseRules(FormatRules()) = %v, %v; want main denied, release/1.x allowed", parsed, err)
	}
	if got := FormatRules(nil); len(got) != 0 {
		t.Errorf("FormatRules(nil) = %q, want empty", got)
	}
}

func TestMainUnknownHook(t *testing.T) {
	for _, args := range [][]string{nil, {"update"}, {PreReceive, "extra"}} {
		if code := Main(args); code != 2 {
			t.Errorf("Main(%q) = %d, want 2", args, code)
		}
	}
}

func writeRules(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "push.rules")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
