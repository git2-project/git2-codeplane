package server

import (
	"context"
	"errors"
	"io"

	"google.golang.org/grpc"

	gitv1 "github.com/git2-project/git2-codeplane/gen/go/git/v1"
	"github.com/git2-project/git2-codeplane/git-svc/internal/repo"
)

// Git LFS objects on the backup port (ADR 0015, ADR 0019).

func (s *bundleServer) ListLFSObjects(ctx context.Context, req *gitv1.ListLFSObjectsRequest) (*gitv1.ListLFSObjectsResponse, error) {
	id, err := repo.ParseID("repository_id", req.GetRepositoryId())
	if err != nil {
		return nil, toStatus(ctx, s.log, err)
	}
	page, err := s.repos.ListLFSObjects(ctx, repo.ListLFSParams{RepositoryID: id, PageSize: req.GetPageSize(), PageToken: req.GetPageToken()})
	if err != nil {
		return nil, toStatus(ctx, s.log, err)
	}
	resp := &gitv1.ListLFSObjectsResponse{
		Objects:       make([]*gitv1.LFSObject, 0, len(page.Objects)),
		NextPageToken: page.NextPageToken,
	}
	for _, o := range page.Objects {
		resp.Objects = append(resp.Objects, &gitv1.LFSObject{Oid: o.OID, SizeBytes: o.Size})
	}
	return resp, nil
}

func (s *bundleServer) GetLFSObject(req *gitv1.GetLFSObjectRequest, stream grpc.ServerStreamingServer[gitv1.GetLFSObjectResponse]) error {
	ctx := stream.Context()
	id, err := repo.ParseID("repository_id", req.GetRepositoryId())
	if err != nil {
		return toStatus(ctx, s.log, err)
	}
	oid, err := repo.ParseOID("oid", req.GetOid())
	if err != nil {
		return toStatus(ctx, s.log, err)
	}
	f, _, err := s.repos.OpenLFSObject(ctx, id, oid)
	if err != nil {
		return toStatus(ctx, s.log, err)
	}
	defer func() { _ = f.Close() }()

	buf := make([]byte, bundleChunk)
	for {
		n, err := io.ReadFull(f, buf)
		if n > 0 {
			if sendErr := stream.Send(&gitv1.GetLFSObjectResponse{Data: append([]byte(nil), buf[:n]...)}); sendErr != nil {
				return toStatus(ctx, s.log, streamError(ctx, sendErr))
			}
		}
		switch {
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			return nil
		case err != nil:
			return toStatus(ctx, s.log, err)
		}
	}
}

func (s *bundleServer) PutLFSObject(stream grpc.ClientStreamingServer[gitv1.PutLFSObjectRequest, gitv1.PutLFSObjectResponse]) error {
	ctx := stream.Context()
	first, err := stream.Recv()
	if errors.Is(err, io.EOF) {
		return toStatus(ctx, s.log, &repo.ValidationError{Field: "repository_id", Reason: "is required"})
	}
	if err != nil {
		return toStatus(ctx, s.log, streamError(ctx, err))
	}
	id, err := repo.ParseID("repository_id", first.GetRepositoryId())
	if err != nil {
		return toStatus(ctx, s.log, err)
	}
	oid, err := repo.ParseOID("oid", first.GetOid())
	if err != nil {
		return toStatus(ctx, s.log, err)
	}
	data := &lfsReceiver{ctx: ctx, stream: stream, pending: first.GetData()}
	if err := s.repos.PutLFSObject(ctx, id, oid, first.GetSizeBytes(), data); err != nil {
		return toStatus(ctx, s.log, err)
	}
	return stream.SendAndClose(&gitv1.PutLFSObjectResponse{})
}

// lfsReceiver reads the object data of PutLFSObject's stream, message by
// message, starting with the first message's data.
type lfsReceiver struct {
	ctx     context.Context // the stream's context, to tell why Recv failed
	stream  grpc.ClientStreamingServer[gitv1.PutLFSObjectRequest, gitv1.PutLFSObjectResponse]
	pending []byte
}

func (r *lfsReceiver) Read(p []byte) (int, error) {
	for len(r.pending) == 0 {
		msg, err := r.stream.Recv()
		if err != nil {
			return 0, streamError(r.ctx, err) // io.EOF at the end of the stream
		}
		if msg.GetRepositoryId() != "" || msg.GetOid() != "" || msg.GetSizeBytes() != 0 {
			return 0, &repo.ValidationError{Field: "repository_id, oid and size_bytes", Reason: "must be set in the first message only"}
		}
		r.pending = msg.GetData()
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}
