package server

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	gitv1 "github.com/git2-project/git2-codeplane/gen/go/git/v1"
	"github.com/git2-project/git2-codeplane/git-svc/internal/browse"
	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
	"github.com/git2-project/git2-codeplane/git-svc/internal/storage"
)

// grpcDefaultMaxRecv is how large a message a gRPC client accepts unless it
// raises its limit, as dash-api does not (ADR 0013).
const grpcDefaultMaxRecv = 4 << 20

// TestGetCommitFitsInOneMessage builds the largest GetCommit answer that
// git-svc's limits allow: 300 changed files whose paths are each 4096 bytes
// (Linux's PATH_MAX and the longest path a request may name) on both sides,
// and more patches than the commit's limit. The answer must still reach a
// client with gRPC's default message limit. The commit message is not
// limited at all (#10), so it is short here. No database is needed.
func TestGetCommitFitsInOneMessage(t *testing.T) {
	layout := storage.NewLayout(t.TempDir())
	if err := layout.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	git, err := gitcmd.New(layout.HomeDir())
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	if err := storage.NewStore(layout, git).Init(t.Context(), id, "main"); err != nil {
		t.Fatal(err)
	}

	// The commits are built with plumbing, because no file system takes
	// such names.
	client := newGitClient(t)
	work := filepath.Join(t.TempDir(), "w")
	gitOut(t, client, "", "init", "--quiet", "--bare", work)
	const files, bigFiles = 300, 12
	name := func(i int) string { return fmt.Sprintf("%03d-", i) + strings.Repeat("n", 4096-4) }
	// content is what file i holds in version v. Each big file's patch
	// replaces 1,000 lines of 100 bytes: about 200 KB, under the per-file
	// limit, and the 12 of them pass the commit's limit together.
	content := func(i int, v string) string {
		if i < bigFiles {
			return strings.Repeat(fmt.Sprintf("%s %03d ", v, i)+strings.Repeat("x", 90)+"\n", 1000)
		}
		return v + "\n"
	}
	tree := func(v string) string {
		dir := t.TempDir()
		paths := make([]string, files)
		for i := range files {
			paths[i] = filepath.Join(dir, fmt.Sprintf("%03d", i))
			if err := os.WriteFile(paths[i], []byte(content(i, v)), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		blobs := strings.Fields(gitIn(t, client, work, strings.Join(paths, "\n")+"\n", "hash-object", "-w", "--stdin-paths"))
		var entries strings.Builder
		for i, blob := range blobs {
			fmt.Fprintf(&entries, "100644 blob %s\t%s\x00", blob, name(i))
		}
		return gitIn(t, client, work, entries.String(), "mktree", "-z")
	}
	ident := []string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}
	first := gitOut(t, client, work, append(ident, "commit-tree", tree("old"), "-m", "first")...)
	second := gitOut(t, client, work, append(ident, "commit-tree", tree("new"), "-p", first, "-m", "second")...)
	gitOut(t, client, work, "push", "--quiet", fileURL(layout.RepoPath(id)), second+":refs/heads/main")

	commits := serveCommits(t, browse.NewService(oneRepo{id: id}, layout, git))
	resp, err := commits.GetCommit(t.Context(), &gitv1.GetCommitRequest{RepositoryId: id.String(), Sha: second})
	if err != nil {
		t.Fatalf("GetCommit() error = %v, want an answer under %d bytes", err, grpcDefaultMaxRecv)
	}
	if size := proto.Size(resp); size >= grpcDefaultMaxRecv {
		t.Errorf("GetCommit() answer is %d bytes, want under %d", size, grpcDefaultMaxRecv)
	}

	listed, paths, kept, cut := len(resp.GetFiles()), 0, 0, 0
	for _, f := range resp.GetFiles() {
		paths += len(f.GetOldPath()) + len(f.GetNewPath())
		kept += len(f.GetPatch())
		if f.GetTruncated() {
			cut++
		}
	}
	// Every file is listed with both paths, and the long paths left less
	// room for patches: some were kept, and the rest were cut.
	if listed != files || paths != files*2*4096 || kept == 0 || cut == 0 {
		t.Errorf("GetCommit() = %d files, %d path bytes, %d patch bytes kept, %d cut", listed, paths, kept, cut)
	}
}

// serveCommits serves CommitService over bufconn and returns a client with
// gRPC's default limits.
func serveCommits(t *testing.T, reader *browse.Service) gitv1.CommitServiceClient {
	t.Helper()
	srv := New(slog.New(slog.NewTextHandler(t.Output(), nil)), nil, reader, nil, Options{})
	lis := bufconn.Listen(1 << 20)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	})
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return gitv1.NewCommitServiceClient(conn)
}

// gitIn runs git in dir with input on its standard input, and returns its
// trimmed stdout.
func gitIn(t *testing.T, git *gitcmd.Runner, dir, input string, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	opts := gitcmd.StreamOptions{Dir: dir, Stdin: strings.NewReader(input), Stdout: &out}
	if err := git.Stream(t.Context(), opts, args...); err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(out.String())
}
