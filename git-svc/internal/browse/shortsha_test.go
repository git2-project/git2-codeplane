package browse

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // G505: git's object IDs are SHA-1; nothing here is a secret.
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
	"github.com/git2-project/git2-codeplane/git-svc/internal/repo"
)

// prefixLen is the shortest SHA that GetCommit takes.
const prefixLen = 7

// TestGetCommitShortSHA covers every way a short SHA can match objects. The
// answer comes from git's exit codes and output, never from its messages.
// Objects that share a prefix are found by hashing candidates until two
// prefixes match, and then stored with hash-object; this takes well under a
// second.
func TestGetCommitShortSHA(t *testing.T) {
	e := newEnv(t)
	s := newSample(t, e)
	dir := e.layout.RepoPath(s.id)
	tree := s.w.git(t, 0, "", "rev-parse", s.c1+"^{tree}")

	// commit and blob make distinct contents for each salt and i.
	commit := func(salt string) func(int) object {
		return func(i int) object {
			return object{"commit", fmt.Sprintf("tree %s\nauthor A <a@example.com> %d +0000\n"+
				"committer A <a@example.com> %d +0000\n\n%s %d\n", tree, 1000+i, 1000+i, salt, i)}
		}
	}
	blob := func(salt string) func(int) object {
		return func(i int) object { return object{"blob", fmt.Sprintf("%s %d\n", salt, i)} }
	}

	lone := commit("lone commit")(0)
	commitAndBlob := sharedPrefix(t, commit("commit beside a blob"), blob("blob beside a commit"))
	twoCommits := sharedPrefix(t, commit("first of two commits"), commit("second of two commits"))
	twoBlobs := sharedPrefix(t, blob("first of two blobs"), blob("second of two blobs"))
	loneBlob := blob("lone blob")(0)
	for _, o := range []object{lone, commitAndBlob[0], commitAndBlob[1], twoCommits[0], twoCommits[1], twoBlobs[0], twoBlobs[1], loneBlob} {
		if got := e.writeObject(t, dir, o); got != o.id() {
			t.Fatalf("git stored %s as %s, the test computed %s", o.typ, got, o.id())
		}
	}
	missing := blob("never stored")(0)

	for _, tt := range []struct {
		name    string
		sha     string
		want    string // the commit found, or "" for an error
		wantErr error  // ErrCommitNotFound, or nil with want == "" for INVALID_ARGUMENT
	}{
		{"one commit", lone.prefix(), lone.id(), nil},
		{"a commit and a blob", commitAndBlob[0].prefix(), commitAndBlob[0].id(), nil},
		{"two commits", twoCommits[0].prefix(), "", nil},
		{"two blobs", twoBlobs[0].prefix(), "", nil},
		{"one blob", loneBlob.prefix(), "", ErrCommitNotFound},
		{"nothing", missing.prefix(), "", ErrCommitNotFound},
		{"a blob's full SHA", loneBlob.id(), "", ErrCommitNotFound},
	} {
		c, err := e.svc.GetCommit(t.Context(), s.id, tt.sha)
		switch {
		case tt.want != "":
			if err != nil || c.SHA != tt.want {
				t.Errorf("%s: GetCommit(%s) = %s, %v; want %s", tt.name, tt.sha, c.SHA, err, tt.want)
			}
		case tt.wantErr != nil:
			wantErr(t, tt.name+": GetCommit("+tt.sha+")", err, tt.wantErr)
		default:
			var invalidErr *repo.ValidationError
			if !errors.As(err, &invalidErr) || !strings.Contains(invalidErr.Reason, "more than one object") {
				t.Errorf("%s: GetCommit(%s) error = %v, want INVALID_ARGUMENT for an ambiguous prefix", tt.name, tt.sha, err)
			}
		}
	}
}

// object is a git object that a test computes and stores.
type object struct {
	typ, content string
}

// id is the object's ID: the SHA-1 of its header and content, as git
// computes it.
func (o object) id() string {
	sum := sha1.Sum([]byte(fmt.Sprintf("%s %d\x00%s", o.typ, len(o.content), o.content))) //nolint:gosec // G401: see the import.
	return hex.EncodeToString(sum[:])
}

func (o object) prefix() string { return o.id()[:prefixLen] }

// sharedPrefix returns an object from a and one from b whose IDs share their
// first prefixLen characters.
func sharedPrefix(t *testing.T, a, b func(int) object) [2]object {
	t.Helper()
	fromA := map[string]object{}
	fromB := map[string]object{}
	for i := range 4 << 20 {
		oa, ob := a(i), b(i)
		if other, ok := fromB[oa.prefix()]; ok {
			return [2]object{oa, other}
		}
		fromA[oa.prefix()] = oa
		if other, ok := fromA[ob.prefix()]; ok {
			return [2]object{other, ob}
		}
		fromB[ob.prefix()] = ob
	}
	t.Fatal("found no two objects with the same prefix")
	return [2]object{}
}

// writeObject writes o into the repository at dir and returns the ID git gave it.
func (e *env) writeObject(t *testing.T, dir string, o object) string {
	t.Helper()
	var out bytes.Buffer
	opts := gitcmd.StreamOptions{Dir: dir, Stdin: strings.NewReader(o.content), Stdout: &out}
	if err := e.client.Stream(t.Context(), opts, "hash-object", "-w", "-t", o.typ, "--stdin"); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out.String())
}
