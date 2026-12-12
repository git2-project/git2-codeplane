package browse

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/git2-project/git2-codeplane/git-svc/internal/repo"
)

func TestListBranches(t *testing.T) {
	e := newEnv(t)
	s := newSample(t, e)
	for _, b := range []string{"zeta", "feature", "Fix-UI"} {
		s.w.git(t, 0, "", "branch", b, s.c1)
	}
	s.w.push(t, "refs/heads/zeta", "refs/heads/feature", "refs/heads/Fix-UI")

	page, err := e.svc.ListBranches(t.Context(), s.id, "", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	// The default branch first, then by name in byte order.
	if got := branchNames(page.Branches); got != "main Fix-UI feature zeta" || page.NextPageToken != "" {
		t.Errorf("branches = %q (next %q), want main Fix-UI feature zeta", got, page.NextPageToken)
	}
	main := page.Branches[0]
	if !main.Default || main.Commit.SHA != s.c3 || main.Commit.Title != "third" || page.Branches[1].Default {
		t.Errorf("main = %+v, want the default branch at %s", main, s.c3)
	}
	c := page.Branches[3].Commit // zeta, at c1
	if c.SHA != s.c1 || c.Title != "first" || c.Message != "first\n\nwith a body" || len(c.ParentSHAs) != 0 ||
		c.Author != (Signature{Name: "Ada", Email: "ada@example.com", Time: time.Unix(1000, 0).UTC()}) ||
		c.Committer.Name != "Cy" || c.Committer.Email != "cy@example.com" {
		t.Errorf("zeta's commit = %+v", c)
	}

	if page, err := e.svc.ListBranches(t.Context(), s.id, "FI", 0, ""); err != nil || branchNames(page.Branches) != "Fix-UI" {
		t.Errorf("ListBranches(FI) = %q, %v; want Fix-UI", branchNames(page.Branches), err)
	}

	// One branch per page.
	var all []string
	token := ""
	for range 5 {
		page, err := e.svc.ListBranches(t.Context(), s.id, "", 1, token)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, branchNames(page.Branches))
		if token = page.NextPageToken; token == "" {
			break
		}
	}
	if got := join(all); got != "main Fix-UI feature zeta" {
		t.Errorf("paged branches = %q", got)
	}

	_, err = e.svc.ListBranches(t.Context(), uuid.New(), "", 1, token)
	if err == nil {
		t.Error("a token of another repository was accepted")
	}
	for _, bad := range []string{"garbage", repo.EncodePageToken(refCursor{Repo: e.newRepo(t)})} {
		_, err := e.svc.ListBranches(t.Context(), s.id, "", 1, bad)
		assertInvalid(t, "ListBranches(token "+bad+")", err)
	}
	_, err = e.svc.ListBranches(t.Context(), s.id, "", -1, "")
	assertInvalid(t, "ListBranches(page_size -1)", err)
	_, err = e.svc.ListBranches(t.Context(), s.id, string(make([]byte, 256)), 0, "")
	assertInvalid(t, "ListBranches(long query)", err)
}

func TestListTags(t *testing.T) {
	e := newEnv(t)
	s := newSample(t, e)
	s.w.git(t, 0, "", "tag", "light-old", s.c1)                               // date of c1: 1000
	s.w.git(t, 5000, "", "tag", "-a", "-m", "Release 1\n\nNotes", "v1", s.c2) // tagged at 5000
	s.w.git(t, 0, "", "tag", "light-new", s.c3)                               // date of c3: 3000
	s.w.git(t, 0, "", "tag", "same-date", s.c3)                               // also 3000: by name
	s.w.push(t, "--tags")

	page, err := e.svc.ListTags(t.Context(), s.id, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := tagNames(page.Tags); got != "v1 light-new same-date light-old" {
		t.Errorf("tags = %q, want newest first", got)
	}
	v1 := page.Tags[0]
	if !v1.Annotated || v1.Message != "Release 1\n\nNotes" || v1.Commit == nil || v1.Commit.SHA != s.c2 {
		t.Errorf("v1 = %+v, want an annotated tag of %s", v1, s.c2)
	}
	if light := page.Tags[3]; light.Annotated || light.Message != "" || light.Commit == nil || light.Commit.SHA != s.c1 {
		t.Errorf("light-old = %+v, want a lightweight tag of %s", light, s.c1)
	}

	var all []string
	token := ""
	for range 5 {
		page, err := e.svc.ListTags(t.Context(), s.id, 3, token)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, tagNames(page.Tags))
		if token = page.NextPageToken; token == "" {
			break
		}
	}
	if got := join(all); got != "v1 light-new same-date light-old" {
		t.Errorf("paged tags = %q", got)
	}
}

func TestListTagsThroughOtherTags(t *testing.T) {
	e := newEnv(t)
	s := newSample(t, e)
	s.w.git(t, 1000, "", "tag", "-a", "-m", "inner", "inner", s.c2)
	s.w.git(t, 2000, "", "tag", "-a", "-m", "outer", "outer", "inner")
	s.w.git(t, 3000, "", "tag", "-a", "-m", "outermost", "outermost", "outer")
	readme := s.c3 + ":README.md"
	s.w.git(t, 0, "", "tag", "file-light", readme)
	s.w.git(t, 4000, "", "tag", "-a", "-m", "file", "file", readme)
	s.w.git(t, 5000, "", "tag", "-a", "-m", "of file", "of-file", "file")
	s.w.push(t, "--tags")

	page, err := e.svc.ListTags(t.Context(), s.id, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Tags) != 6 {
		t.Fatalf("tags = %q, want 6", tagNames(page.Tags))
	}
	for _, tag := range page.Tags {
		switch tag.Name {
		case "inner", "outer", "outermost":
			if tag.Commit == nil || tag.Commit.SHA != s.c2 || tag.Message != tag.Name {
				t.Errorf("%s = %+v, want its own message and commit %s", tag.Name, tag, s.c2)
			}
		default:
			if tag.Commit != nil {
				t.Errorf("%s has commit %s, want none: it leads to a file", tag.Name, tag.Commit.SHA)
			}
		}
	}
}

func TestListTagsLeavesOutSignatures(t *testing.T) {
	const (
		pgp = "-----BEGIN PGP SIGNATURE-----\n\nabc\n-----END PGP SIGNATURE-----\n"
		ssh = "-----BEGIN SSH SIGNATURE-----\nabc\n-----END SSH SIGNATURE-----\n"
	)
	e := newEnv(t)
	s := newSample(t, e)

	want := map[string]string{}
	for _, tt := range []struct{ name, message, signature, want string }{
		// The lines of the first paragraph must stay lines.
		{"pgp", "Release notes\nsecond line\n\nMore notes\n", pgp, "Release notes\nsecond line\n\nMore notes"},
		{"ssh", "Release notes\n", ssh, "Release notes"},
		{"only-signature", "", pgp, ""},
		{"unsigned", "Release notes\n", "", "Release notes"},
	} {
		object := fmt.Sprintf("object %s\ntype commit\ntag %s\ntagger Ada <ada@example.com> 1000 +0000\n\n%s%s",
			s.c1, tt.name, tt.message, tt.signature)
		s.w.git(t, 0, "", "update-ref", "refs/tags/"+tt.name, s.w.stdin(t, object, "mktag"))
		want[tt.name] = tt.want
	}
	s.w.push(t, "--tags")

	page, err := e.svc.ListTags(t.Context(), s.id, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Tags) != len(want) {
		t.Fatalf("tags = %q, want %d", tagNames(page.Tags), len(want))
	}
	for _, tag := range page.Tags {
		if !tag.Annotated || tag.Message != want[tag.Name] {
			t.Errorf("%s: annotated %v, message %q; want annotated, %q", tag.Name, tag.Annotated, tag.Message, want[tag.Name])
		}
	}
}

// A ref name need not be UTF-8. The page token must bring it back byte for
// byte: if it came back different, a page could start before the end of the
// last one, and the same page would repeat forever.
func TestPagesOfRefsThatAreNotUTF8(t *testing.T) {
	e := newEnv(t)
	s := newSample(t, e)
	names := []string{"y\xc3", "z\xfe", "z\xff"}
	var refs []string
	for _, n := range names {
		refs = append(refs, "refs/heads/"+n, "refs/tags/"+n)
	}
	e.addPackedRefs(t, s.id, s.c1, refs...)

	const invalid = "�"
	allTags := "y" + invalid + " z" + invalid + " z" + invalid

	var got []string
	token := ""
	for range 10 {
		page, err := e.svc.ListBranches(t.Context(), s.id, "", 1, token)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, branchNames(page.Branches))
		if token = page.NextPageToken; token == "" {
			break
		}
	}
	if got := join(got); got != "main "+allTags {
		t.Errorf("paged branches = %q, want %q", got, "main "+allTags)
	}

	got = nil
	token = ""
	for range 10 {
		page, err := e.svc.ListTags(t.Context(), s.id, 1, token)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, tagNames(page.Tags))
		if token = page.NextPageToken; token == "" {
			break
		}
	}
	if got := join(got); got != allTags {
		t.Errorf("paged tags = %q, want %q", got, allTags)
	}
}

func branchNames(bs []Branch) string {
	var names []string
	for _, b := range bs {
		names = append(names, b.Name)
	}
	return join(names)
}

func tagNames(ts []Tag) string {
	var names []string
	for _, tag := range ts {
		names = append(names, tag.Name)
	}
	return join(names)
}

func join(parts []string) string {
	out := ""
	for _, p := range parts {
		if out != "" {
			out += " "
		}
		out += p
	}
	return out
}

// A commit with an encoding header reads the same in every RPC: git log
// re-encodes it to UTF-8, and every listing now reads commits with git log.
// for-each-ref, which ListBranches and ListTags used before, does not.
func TestCommitWithEncodingReadsTheSameEverywhere(t *testing.T) {
	e := newEnv(t)
	s := newSample(t, e)
	tree := s.w.git(t, 0, "", "rev-parse", s.c3+"^{tree}")
	latin1 := "tree " + tree + "\nparent " + s.c3 + "\n" +
		"author Caf\xe9 <cafe@example.com> 4000 +0000\n" +
		"committer Ma\xefa <maia@example.com> 4000 +0000\n" +
		"encoding ISO-8859-1\n\ncaf\xe9\n\nm\xeame\n"
	sha := s.w.stdin(t, latin1, "hash-object", "-w", "-t", "commit", "--stdin")
	s.w.git(t, 0, "", "update-ref", "refs/heads/latin", sha)
	s.w.git(t, 0, "", "tag", "latin-light", sha)
	s.w.git(t, 5000, "", "tag", "-a", "-m", "annotated", "latin-annotated", sha)
	s.w.push(t, "refs/heads/latin", "--tags")

	want := func(where string, c *Commit) {
		t.Helper()
		if c == nil || c.SHA != sha || c.Title != "café" || c.Message != "café\n\nmême" ||
			c.Author.Name != "Café" || c.Committer.Name != "Maïa" {
			t.Errorf("%s = %+v, want title café, author Café, committer Maïa", where, c)
		}
	}
	branches, err := e.svc.ListBranches(t.Context(), s.id, "latin", 0, "")
	if err != nil || len(branches.Branches) != 1 {
		t.Fatalf("ListBranches(latin) = %+v, %v", branches, err)
	}
	want("ListBranches", &branches.Branches[0].Commit)

	tags, err := e.svc.ListTags(t.Context(), s.id, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range tags.Tags {
		want("ListTags "+tag.Name, tag.Commit)
	}

	commits, err := e.svc.ListCommits(t.Context(), s.id, "latin", "", 1, "")
	if err != nil || len(commits.Commits) != 1 {
		t.Fatalf("ListCommits(latin) = %+v, %v", commits, err)
	}
	want("ListCommits", &commits.Commits[0])

	detail, err := e.svc.GetCommit(t.Context(), s.id, sha)
	if err != nil {
		t.Fatal(err)
	}
	want("GetCommit", &detail.Commit)
}

// On Linux, git takes a ref name that is not UTF-8 as an argument, so the
// message of such an annotated tag is found. Windows passes arguments as
// UTF-16, so the name cannot be named there; the issue (#9) checked both.
func TestListTagsMessageOfNameThatIsNotUTF8(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot pass a name that is not UTF-8 to git as an argument")
	}
	e := newEnv(t)
	s := newSample(t, e)
	s.w.git(t, 1000, "", "tag", "-a", "-m", "odd", "plain", s.c1)
	s.w.push(t, "refs/tags/plain")
	object := s.w.git(t, 0, "", "rev-parse", "refs/tags/plain")
	// A packed ref, with the commit it peels to, as git pack-refs writes it.
	packed := "# pack-refs with: peeled fully-peeled \n" + object + " refs/tags/z\xff\n^" + s.c1 + "\n"
	if err := os.WriteFile(filepath.Join(e.layout.RepoPath(s.id), "packed-refs"), []byte(packed), 0o600); err != nil {
		t.Fatal(err)
	}

	page, err := e.svc.ListTags(t.Context(), s.id, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range page.Tags {
		if tag.Message != "odd" || tag.Commit == nil || tag.Commit.SHA != s.c1 {
			t.Errorf("%q = message %q, commit %v; want odd at %s", tag.Name, tag.Message, tag.Commit, s.c1)
		}
	}
}

// ListBranches marks the branches that a rule names, by their exact name. A
// rule may name a branch that does not exist.
func TestListBranchesMarksProtected(t *testing.T) {
	e := newEnv(t)
	s := newSample(t, e)
	for _, b := range []string{"feature", "mainline"} {
		s.w.git(t, 0, "", "branch", b, s.c1)
	}
	s.w.push(t, "refs/heads/feature", "refs/heads/mainline")
	e.repos.protect(s.id, "main", "feature", "gone")

	page, err := e.svc.ListBranches(t.Context(), s.id, "", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, b := range page.Branches {
		got[b.Name] = b.Protected
	}
	if want := map[string]bool{"main": true, "feature": true, "mainline": false}; !maps.Equal(got, want) {
		t.Errorf("protected = %v, want %v", got, want)
	}

	e.repos.mu.Lock()
	e.repos.rulesErr = errors.New("database down")
	e.repos.mu.Unlock()
	if _, err := e.svc.ListBranches(t.Context(), s.id, "", 0, ""); err == nil {
		t.Error("ListBranches with unreadable rules: error = nil, want the failure")
	}
}
