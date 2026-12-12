package smarthttp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func oidOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestLFSPushAndCloneWithGitLFS pushes and clones LFS files with an
// unmodified git-lfs client (NFR-27).
func TestLFSPushAndCloneWithGitLFS(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs is not installed")
	}
	env := newTestEnv(t)
	id := env.createRepo(t)
	// The client's global config gets git-lfs's filters, as `git lfs
	// install` does for a user.
	env.gitOK(t, "", "lfs", "install", "--skip-repo")

	work := env.clone(t, id)
	env.gitOK(t, work, "config", "http.extraHeader", HeaderUserID+": "+env.user.String())
	env.gitOK(t, work, "lfs", "track", "*.bin")
	content := randomBytes(t, 300<<10)
	if err := os.WriteFile(filepath.Join(work, "big.bin"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	env.gitOK(t, work, "add", ".gitattributes", "big.bin")
	env.gitOK(t, work, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--quiet", "-m", "large file")
	env.gitOK(t, work, "push", "--quiet", "origin", "HEAD:refs/heads/main")

	oid := oidOf(content)
	if size, ok, err := env.store.HasLFSObject(id, oid); err != nil || !ok || size != int64(len(content)) {
		t.Fatalf("server has object = %d, %v, %v; want %d bytes", size, ok, err, len(content))
	}
	// Git itself got only the pointer.
	pointer := env.gitOK(t, "", "--git-dir="+env.layout.RepoPath(id), "cat-file", "-p", "main:big.bin")
	if !strings.Contains(pointer, "oid sha256:"+oid) {
		t.Errorf("pushed big.bin = %q, want an LFS pointer", pointer)
	}

	clone := env.clone(t, id)
	got, err := os.ReadFile(filepath.Join(clone, "big.bin"))
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("cloned big.bin = %d bytes, %v; want the %d-byte file", len(got), err, len(content))
	}
	env.gitOK(t, clone, "lfs", "fsck")
}

func TestLFSBatch(t *testing.T) {
	env := newTestEnv(t)
	id := env.createRepo(t)
	stored := []byte("already stored")
	if err := env.store.PutLFSObject(t.Context(), id, oidOf(stored), int64(len(stored)), bytes.NewReader(stored)); err != nil {
		t.Fatal(err)
	}
	env.store.SetMaxLFSObjectSize(1000)
	missing := oidOf([]byte("missing"))
	path := "/" + id.String() + ".git/info/lfs/objects/batch"
	user := map[string]string{HeaderUserID: env.user.String(), "Content-Type": lfsMediaType}

	batch := func(header map[string]string, body string) (response, batchResponse) {
		t.Helper()
		resp := env.do(t, "POST", path, header, strings.NewReader(body))
		var out batchResponse
		if resp.status == 200 {
			if ct := resp.header.Get("Content-Type"); ct != lfsMediaType {
				t.Errorf("Content-Type = %q, want %q", ct, lfsMediaType)
			}
			if err := json.Unmarshal([]byte(resp.body), &out); err != nil {
				t.Fatalf("answer %q: %v", resp.body, err)
			}
		}
		return resp, out
	}
	objects := func(op string, objs ...string) string {
		return `{"operation":"` + op + `","transfers":["basic"],"objects":[` + strings.Join(objs, ",") + `]}`
	}
	obj := func(oid string, size int) string {
		b, _ := json.Marshal(map[string]any{"oid": oid, "size": size})
		return string(b)
	}
	base := env.url + "/" + id.String() + ".git/info/lfs/objects/"

	// Download: the stored object gets a link, the missing one an error.
	resp, out := batch(nil, objects("download", obj(oidOf(stored), len(stored)), obj(missing, 7)))
	if resp.status != 200 || out.Transfer != "basic" || len(out.Objects) != 2 {
		t.Fatalf("download batch = %d %s", resp.status, resp.body)
	}
	if got := out.Objects[0].Actions["download"].Href; got != base+oidOf(stored) {
		t.Errorf("download href = %q, want %q", got, base+oidOf(stored))
	}
	if e := out.Objects[1].Error; e == nil || e.Code != 404 || out.Objects[1].Actions != nil {
		t.Errorf("missing object = %+v, want error 404", out.Objects[1])
	}

	// Upload: only what the server lacks, within the limit.
	resp, out = batch(user, objects("upload", obj(oidOf(stored), len(stored)), obj(missing, 7), obj(missing, 1001), obj("BAD", 1), obj(missing, -1)))
	if resp.status != 200 || len(out.Objects) != 5 {
		t.Fatalf("upload batch = %d %s", resp.status, resp.body)
	}
	if o := out.Objects[0]; o.Actions != nil || o.Error != nil {
		t.Errorf("stored object = %+v, want no action", o)
	}
	if got := out.Objects[1].Actions["upload"].Href; got != base+missing {
		t.Errorf("upload href = %q, want %q", got, base+missing)
	}
	for i, want := range []string{"limit of 1000 bytes", "oid", "size"} {
		if e := out.Objects[2+i].Error; e == nil || e.Code != 422 || !strings.Contains(e.Message, want) {
			t.Errorf("object %d = %+v, want error 422 about %q", 2+i, out.Objects[2+i], want)
		}
	}

	// The gateway's URL for the repository is used for links.
	header := map[string]string{HeaderRepoURL: "https://git2.example/alice/assets.git"}
	if _, out = batch(header, objects("download", obj(oidOf(stored), len(stored)))); out.Objects[0].Actions["download"].Href != "https://git2.example/alice/assets.git/info/lfs/objects/"+oidOf(stored) {
		t.Errorf("href with %s = %q", HeaderRepoURL, out.Objects[0].Actions["download"].Href)
	}
	for _, bad := range []string{"ftp://x/a.git", "https://x/a", "https://user:pw@x/a.git", "/alice/a.git"} {
		header[HeaderRepoURL] = bad
		if _, out = batch(header, objects("download", obj(oidOf(stored), len(stored)))); !strings.HasPrefix(out.Objects[0].Actions["download"].Href, base) {
			t.Errorf("href with %s %q = %q, want git-svc's own URL", HeaderRepoURL, bad, out.Objects[0].Actions["download"].Href)
		}
	}

	for _, tt := range []struct {
		name   string
		path   string
		header map[string]string
		body   string
		want   int
	}{
		{"upload without a user", path, nil, objects("upload", obj(missing, 7)), 403},
		{"unknown operation", path, nil, objects("delete", obj(missing, 7)), 422},
		{"other hash", path, nil, `{"operation":"download","hash_algo":"sha512","objects":[]}`, 409},
		{"no basic transfer", path, nil, `{"operation":"download","transfers":["ssh"],"objects":[]}`, 422},
		{"not JSON", path, nil, `{`, 422},
		{"unknown repository", "/" + uuid.NewString() + ".git/info/lfs/objects/batch", nil, objects("download"), 404},
		{"not a repository path", "/x.git/info/lfs/objects/batch", nil, objects("download"), 404},
		{"too many objects", path, nil, objects("download", strings.TrimSuffix(strings.Repeat(obj(missing, 7)+",", maxBatchObjects+1), ",")), 422},
	} {
		resp := env.do(t, "POST", tt.path, tt.header, strings.NewReader(tt.body))
		if resp.status != tt.want {
			t.Errorf("%s: status %d, want %d (%s)", tt.name, resp.status, tt.want, resp.body)
		}
		var msg struct{ Message string }
		if err := json.Unmarshal([]byte(resp.body), &msg); err != nil || msg.Message == "" {
			t.Errorf("%s: body %q, want a JSON message", tt.name, resp.body)
		}
	}

	// No locking API (FR-37).
	if resp := env.do(t, "POST", "/"+id.String()+".git/info/lfs/locks/verify", user, strings.NewReader(`{}`)); resp.status != 404 {
		t.Errorf("locks/verify: status %d, want 404", resp.status)
	}
}

func TestLFSUploadAndDownload(t *testing.T) {
	env := newTestEnv(t)
	id := env.createRepo(t)
	content := []byte("an LFS object")
	oid := oidOf(content)
	path := "/" + id.String() + ".git/info/lfs/objects/" + oid
	user := map[string]string{HeaderUserID: env.user.String()}

	if resp := env.do(t, "GET", path, nil, nil); resp.status != 404 {
		t.Errorf("GET before upload: status %d, want 404", resp.status)
	}
	if resp := env.do(t, "PUT", path, nil, bytes.NewReader(content)); resp.status != 403 {
		t.Errorf("PUT without a user: status %d, want 403", resp.status)
	}
	if resp := env.do(t, "PUT", path, user, strings.NewReader("other content")); resp.status != 422 {
		t.Errorf("PUT of other content: status %d, want 422", resp.status)
	}
	if _, ok, _ := env.store.HasLFSObject(id, oid); ok {
		t.Fatal("content that does not match its OID was stored")
	}
	env.store.SetMaxLFSObjectSize(int64(len(content)) - 1)
	if resp := env.do(t, "PUT", path, user, bytes.NewReader(content)); resp.status != 413 || !strings.Contains(resp.body, "limit") {
		t.Errorf("PUT over the limit: %d %s, want 413 with the limit", resp.status, resp.body)
	}
	env.store.SetMaxLFSObjectSize(0)

	for range 2 { // the second upload of the same object is fine too
		if resp := env.do(t, "PUT", path, user, bytes.NewReader(content)); resp.status != 200 {
			t.Fatalf("PUT: %d %s, want 200", resp.status, resp.body)
		}
	}
	resp := env.do(t, "GET", path, nil, nil)
	if resp.status != 200 || resp.body != string(content) || resp.header.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("GET = %d %q (%s), want 200 with the content", resp.status, resp.body, resp.header.Get("Content-Type"))
	}
	resp = env.do(t, "GET", path, map[string]string{"Range": "bytes=3-"}, nil)
	if resp.status != 206 || resp.body != string(content[3:]) {
		t.Errorf("GET with a range = %d %q, want 206 %q", resp.status, resp.body, content[3:])
	}

	for _, tt := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/" + id.String() + ".git/info/lfs/objects/" + strings.ToUpper(oid), 404},
		{"PUT", "/" + id.String() + ".git/info/lfs/objects/batch", 422},
		{"GET", "/" + uuid.NewString() + ".git/info/lfs/objects/" + oid, 404},
	} {
		if resp := env.do(t, tt.method, tt.path, user, bytes.NewReader(content)); resp.status != tt.want {
			t.Errorf("%s %s: status %d, want %d", tt.method, tt.path, resp.status, tt.want)
		}
	}
	assertNoUploads(t, env)
}

func TestLFSOffWithoutStore(t *testing.T) {
	env := newTestEnv(t, func(o *Options) { o.LFS = nil })
	id := env.createRepo(t)
	resp := env.do(t, "POST", "/"+id.String()+".git/info/lfs/objects/batch", nil, strings.NewReader(`{"operation":"download","objects":[]}`))
	if resp.status != 404 {
		t.Errorf("batch without an LFS store: status %d, want 404", resp.status)
	}
}

// assertNoUploads checks that no upload file was left in tmp.
func assertNoUploads(t *testing.T, env *testEnv) {
	t.Helper()
	entries, err := os.ReadDir(env.layout.TmpDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("left in tmp: %s", e.Name())
	}
}

// TestLFSBackupAndRestore backs a repository with LFS files up as backup-svc
// does (a bundle, then every LFS object) and restores it on a fresh storage
// root as git2ctl restore does (RestoreBundle, then PutLFSObject): a clone
// of the restored repository has the files, and git lfs fsck is clean.
func TestLFSBackupAndRestore(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs is not installed")
	}
	src := newTestEnv(t)
	id := src.createRepo(t)
	src.gitOK(t, "", "lfs", "install", "--skip-repo")
	work := src.clone(t, id)
	src.gitOK(t, work, "config", "http.extraHeader", HeaderUserID+": "+src.user.String())
	src.gitOK(t, work, "lfs", "track", "*.bin")
	files := map[string][]byte{"a.bin": randomBytes(t, 100<<10), "b.bin": randomBytes(t, 1000), "empty.bin": {}}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(work, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	src.gitOK(t, work, "add", ".")
	src.gitOK(t, work, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--quiet", "-m", "assets")
	src.gitOK(t, work, "push", "--quiet", "origin", "HEAD:refs/heads/main")

	// Backup: the bundle first, then the objects.
	var bundle bytes.Buffer
	if _, err := src.store.WriteBundle(t.Context(), id, &bundle); err != nil {
		t.Fatal(err)
	}
	objects, more, err := src.store.ListLFSObjects(id, "", 1000)
	if err != nil || more || len(objects) != 2 { // git-lfs does not store the empty file
		t.Fatalf("ListLFSObjects() = %v, %v, %v; want 2 objects", objects, more, err)
	}
	backup := map[string][]byte{}
	for _, o := range objects {
		f, _, err := src.store.OpenLFSObject(id, o.OID)
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		_, err = b.ReadFrom(f)
		_ = f.Close()
		if err != nil {
			t.Fatal(err)
		}
		backup[o.OID] = b.Bytes()
	}

	// Restore on a fresh storage root.
	dst := newTestEnv(t)
	if err := dst.store.Restore(t.Context(), id, "main", &bundle); err != nil {
		t.Fatal(err)
	}
	dst.repos.add(id)
	for oid, data := range backup {
		if err := dst.store.PutLFSObject(t.Context(), id, oid, int64(len(data)), bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}

	dst.gitOK(t, "", "lfs", "install", "--skip-repo")
	clone := dst.clone(t, id)
	for name, content := range files {
		got, err := os.ReadFile(filepath.Join(clone, name))
		if err != nil || !bytes.Equal(got, content) {
			t.Errorf("restored %s = %d bytes, %v; want %d bytes", name, len(got), err, len(content))
		}
	}
	dst.gitOK(t, clone, "lfs", "fsck")
}
