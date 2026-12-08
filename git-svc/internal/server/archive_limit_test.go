package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	gitv1 "github.com/git2-project/git2-codeplane/gen/go/git/v1"
	"github.com/git2-project/git2-codeplane/git-svc/internal/browse"
	"github.com/git2-project/git2-codeplane/git-svc/internal/gitcmd"
	"github.com/git2-project/git2-codeplane/git-svc/internal/storage"
)

// TestGetArchiveLimit runs GetArchive while every slot but one is taken. A
// call that finds no slot answers UNAVAILABLE before any message, and the
// slot of a call is free again however it ended: complete, failed or
// canceled by the client (ADR 0016). No database is needed.
func TestGetArchiveLimit(t *testing.T) {
	reader, commits, id := newArchiveServer(t)
	ctx := t.Context()
	req := &gitv1.GetArchiveRequest{RepositoryId: id.String(), Ref: "main"}

	held := make([]browse.Archive, 0, browse.MaxArchives)
	t.Cleanup(func() {
		for _, a := range held {
			a.Close()
		}
	})
	for range browse.MaxArchives - 1 {
		a, err := reader.OpenArchive(ctx, id, "main")
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, a)
	}

	// wantFreeSlot checks that the last slot is free again: taking it
	// succeeds. A canceled call frees it only once the server notices, so
	// this waits a little.
	wantFreeSlot := func(after string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			a, err := reader.OpenArchive(ctx, id, "main")
			if err == nil {
				a.Close()
				return
			}
			if !errors.Is(err, browse.ErrBusy) || time.Now().After(deadline) {
				t.Fatalf("after %s: OpenArchive() error = %v, want the slot free", after, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	// Complete.
	stream, err := commits.GetArchive(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	for {
		_, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("GetArchive: Recv() error = %v", err)
		}
	}
	wantFreeSlot("a complete stream")

	// Failed before a slot is taken: the ref does not exist, so OpenArchive
	// refuses the call before it takes a slot, and no slot may leak. A failure
	// while the slot is held is freed by the same deferred Close as the
	// canceled call below.
	stream, err = commits.GetArchive(ctx, &gitv1.GetArchiveRequest{RepositoryId: id.String(), Ref: "nope"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); status.Code(err) != codes.NotFound {
		t.Fatalf("GetArchive(nope): Recv() error = %v, want NOT_FOUND", err)
	}
	wantFreeSlot("a failed call")

	// Canceled by the client in the middle of the archive.
	cctx, cancel := context.WithCancel(ctx)
	stream, err = commits.GetArchive(cctx, req)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // the commit, then the first piece of the archive
		if _, err := stream.Recv(); err != nil {
			t.Fatalf("GetArchive: Recv() error = %v", err)
		}
	}
	cancel()
	wantFreeSlot("a canceled call")

	// Every slot taken: refused at once, before the first message.
	last, err := reader.OpenArchive(ctx, id, "main")
	if err != nil {
		t.Fatal(err)
	}
	held = append(held, last)
	stream, err = commits.GetArchive(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); status.Code(err) != codes.Unavailable {
		t.Fatalf("GetArchive with every slot taken: Recv() error = %v, want UNAVAILABLE", err)
	}

	// A slot freed: the next call gets the whole archive.
	last.Close()
	stream, err = commits.GetArchive(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var got int
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("GetArchive after a slot was freed: Recv() error = %v", err)
		}
		got += len(resp.GetData())
	}
	if got < 20<<20 {
		t.Errorf("GetArchive after a slot was freed sent %d bytes, want the whole archive", got)
	}
}

// newArchiveServer serves CommitService over bufconn for one repository
// whose main branch holds a 20 MiB file: far more than gRPC's flow control
// lets the server send before the client reads, so a client can cancel in
// the middle of the archive.
func newArchiveServer(t *testing.T) (*browse.Service, gitv1.CommitServiceClient, uuid.UUID) {
	t.Helper()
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

	client := newGitClient(t)
	work := filepath.Join(t.TempDir(), "w")
	gitOut(t, client, "", "clone", "--quiet", fileURL(layout.RepoPath(id)), work)
	big := bytes.Repeat([]byte("0123456789abcdef"), 20<<20/16)
	if err := os.WriteFile(filepath.Join(work, "big.txt"), big, 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, client, work, "add", "--all")
	gitOut(t, client, work, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--quiet", "-m", "big")
	gitOut(t, client, work, "push", "--quiet", "origin", "HEAD:refs/heads/main")

	reader := browse.NewService(oneRepo{id: id}, layout, git)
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
	return reader, gitv1.NewCommitServiceClient(conn), id
}
