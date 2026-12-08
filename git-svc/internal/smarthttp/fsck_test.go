package smarthttp

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A push is checked with receive.fsckObjects (ADR 0012): an object that git
// treats as broken or dangerous refuses the whole push, moves no ref and
// records nothing.
func TestPushRefusesMalformedObjects(t *testing.T) {
	tests := []struct {
		name string
		// build returns a commit on top of parent that holds the bad object.
		build func(t *testing.T, e *testEnv, work, parent string) string
		// msgID is git's fsck message ID, which the client sees.
		msgID string
	}{
		{
			name: `tree entry ".."`,
			build: func(t *testing.T, e *testEnv, work, parent string) string {
				return e.commitTree(t, work, parent, e.rawTree(t, work, "100644", "..", e.blob(t, work, "x\n")))
			},
			msgID: "hasDotdot",
		},
		{
			name: `tree entry ".git"`,
			build: func(t *testing.T, e *testEnv, work, parent string) string {
				return e.commitTree(t, work, parent, e.rawTree(t, work, "100644", ".git", e.blob(t, work, "x\n")))
			},
			msgID: "hasDotgit",
		},
		{
			name: `tree entry ".GIT"`,
			build: func(t *testing.T, e *testEnv, work, parent string) string {
				return e.commitTree(t, work, parent, e.rawTree(t, work, "100644", ".GIT", e.blob(t, work, "x\n")))
			},
			msgID: "hasDotgit",
		},
		{
			name: "commit without an email",
			build: func(t *testing.T, e *testEnv, work, parent string) string {
				tree := e.gitOK(t, work, "rev-parse", parent+"^{tree}")
				return e.rawObject(t, work, "commit", []byte("tree "+tree+"\n"+
					"parent "+parent+"\n"+
					"author Test 1700000000 +0000\n"+
					"committer Test <test@example.com> 1700000000 +0000\n"+
					"\nno email\n"))
			},
			msgID: "missingEmail",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t)
			id := env.createRepo(t)
			work := env.clone(t, id)
			good := env.commit(t, work, "a.txt", "1\n")
			env.gitOK(t, work, "-c", env.userHeader(), "push", "--quiet", "origin", "HEAD:refs/heads/main")

			bad := tt.build(t, env, work, good)
			err := env.gitFails(t, work, "-c", env.userHeader(), "push", "origin", bad+":refs/heads/main")
			if !strings.Contains(err.Stderr, tt.msgID) {
				t.Errorf("push stderr = %q, want git's %s message", err.Stderr, tt.msgID)
			}
			if got := env.gitOK(t, env.layout.RepoPath(id), "rev-parse", "refs/heads/main"); got != good {
				t.Errorf("main = %s after the refused push, want %s", got, good)
			}
			if n := len(env.pushes.all()); n != 1 {
				t.Errorf("%d pushes recorded, want only the first one", n)
			}
		})
	}
}

// Zero-padded modes are not refused (receive.fsck.zeroPaddedFilemode=ignore):
// old tools wrote them, and they are harmless.
func TestPushAcceptsZeroPaddedModes(t *testing.T) {
	env := newTestEnv(t)
	id := env.createRepo(t)
	work := env.clone(t, id)
	good := env.commit(t, work, "a.txt", "1\n")
	env.gitOK(t, work, "-c", env.userHeader(), "push", "--quiet", "origin", "HEAD:refs/heads/main")

	padded := env.commitTree(t, work, good, env.rawTree(t, work, "0100644", "a.txt", env.blob(t, work, "2\n")))
	env.gitOK(t, work, "-c", env.userHeader(), "push", "--quiet", "origin", padded+":refs/heads/main")
	if got := env.gitOK(t, env.layout.RepoPath(id), "rev-parse", "refs/heads/main"); got != padded {
		t.Errorf("main = %s, want the pushed %s", got, padded)
	}
	if n := len(env.pushes.all()); n != 2 {
		t.Errorf("%d pushes recorded, want 2", n)
	}
}

// blob stores content as a blob in dir's repository and returns its ID.
func (e *testEnv) blob(t *testing.T, dir, content string) string {
	t.Helper()
	return e.rawObject(t, dir, "blob", []byte(content))
}

// rawTree stores a tree with one entry, written byte by byte, so that it can
// hold what git itself would never write. It returns the tree's ID.
func (e *testEnv) rawTree(t *testing.T, dir, mode, name, sha string) string {
	t.Helper()
	id, err := hex.DecodeString(sha)
	if err != nil {
		t.Fatal(err)
	}
	return e.rawObject(t, dir, "tree", append([]byte(mode+" "+name+"\x00"), id...))
}

// rawObject stores content as an object of type typ without any check, and
// returns its ID.
func (e *testEnv) rawObject(t *testing.T, dir, typ string, content []byte) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return e.gitOK(t, dir, "hash-object", "-t", typ, "--literally", "-w", "--", file)
}

// commitTree stores a commit of tree with parent, and returns its ID.
func (e *testEnv) commitTree(t *testing.T, dir, parent, tree string) string {
	t.Helper()
	return e.gitOK(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com",
		"commit-tree", tree, "-p", parent, "-m", "raw tree")
}
