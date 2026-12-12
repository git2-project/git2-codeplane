package server

import (
	"context"
	"log/slog"

	"google.golang.org/protobuf/types/known/timestamppb"

	gitv1 "github.com/git2-project/git2-codeplane/gen/go/git/v1"
	"github.com/git2-project/git2-codeplane/git-svc/internal/repo"
)

// protectionServer implements gitv1.BranchProtectionServiceServer on top of
// repo.Service (ADR 0018).
type protectionServer struct {
	gitv1.UnimplementedBranchProtectionServiceServer

	repos *repo.Service
	log   *slog.Logger
}

func (s *protectionServer) SetBranchProtection(ctx context.Context, req *gitv1.SetBranchProtectionRequest) (*gitv1.SetBranchProtectionResponse, error) {
	id, err := repo.ParseID("repository_id", req.GetRepositoryId())
	if err != nil {
		return nil, toStatus(ctx, s.log, err)
	}
	p, created, err := s.repos.SetBranchProtection(ctx, id, repo.BranchProtection{
		Branch:            req.GetBranch(),
		PushAccess:        pushAccessFromProto(req.GetPushAccess()),
		MergeAccess:       mergeAccessFromProto(req.GetMergeAccess()),
		RequiredApprovals: int(req.GetRequiredApprovals()),
	})
	if err != nil {
		return nil, toStatus(ctx, s.log, err)
	}
	return &gitv1.SetBranchProtectionResponse{Protection: protectionToProto(p), Created: created}, nil
}

func (s *protectionServer) GetBranchProtection(ctx context.Context, req *gitv1.GetBranchProtectionRequest) (*gitv1.GetBranchProtectionResponse, error) {
	id, err := repo.ParseID("repository_id", req.GetRepositoryId())
	if err != nil {
		return nil, toStatus(ctx, s.log, err)
	}
	p, err := s.repos.GetBranchProtection(ctx, id, req.GetBranch())
	if err != nil {
		return nil, toStatus(ctx, s.log, err)
	}
	return &gitv1.GetBranchProtectionResponse{Protection: protectionToProto(p)}, nil
}

func (s *protectionServer) ListBranchProtections(ctx context.Context, req *gitv1.ListBranchProtectionsRequest) (*gitv1.ListBranchProtectionsResponse, error) {
	id, err := repo.ParseID("repository_id", req.GetRepositoryId())
	if err != nil {
		return nil, toStatus(ctx, s.log, err)
	}
	rules, err := s.repos.ListBranchProtections(ctx, id)
	if err != nil {
		return nil, toStatus(ctx, s.log, err)
	}
	resp := &gitv1.ListBranchProtectionsResponse{Protections: make([]*gitv1.BranchProtection, 0, len(rules))}
	for _, p := range rules {
		resp.Protections = append(resp.Protections, protectionToProto(p))
	}
	return resp, nil
}

func (s *protectionServer) DeleteBranchProtection(ctx context.Context, req *gitv1.DeleteBranchProtectionRequest) (*gitv1.DeleteBranchProtectionResponse, error) {
	id, err := repo.ParseID("repository_id", req.GetRepositoryId())
	if err != nil {
		return nil, toStatus(ctx, s.log, err)
	}
	if err := s.repos.DeleteBranchProtection(ctx, id, req.GetBranch()); err != nil {
		return nil, toStatus(ctx, s.log, err)
	}
	return &gitv1.DeleteBranchProtectionResponse{}, nil
}

func protectionToProto(p repo.BranchProtection) *gitv1.BranchProtection {
	return &gitv1.BranchProtection{
		Branch:            p.Branch,
		PushAccess:        pushAccessToProto(p.PushAccess),
		MergeAccess:       mergeAccessToProto(p.MergeAccess),
		RequiredApprovals: int32(p.RequiredApprovals), //nolint:gosec // G115: 0 to 10, checked when saved.
		CreatedAt:         timestamppb.New(p.CreatedAt),
		UpdatedAt:         timestamppb.New(p.UpdatedAt),
	}
}

// pushAccessFromProto maps an unknown or unset value to "", which
// repo.Service rejects as INVALID_ARGUMENT.
func pushAccessFromProto(a gitv1.PushAccess) repo.PushAccess {
	switch a {
	case gitv1.PushAccess_PUSH_ACCESS_NOBODY:
		return repo.PushNobody
	case gitv1.PushAccess_PUSH_ACCESS_MAINTAIN:
		return repo.PushMaintain
	case gitv1.PushAccess_PUSH_ACCESS_WRITE:
		return repo.PushWrite
	default:
		return ""
	}
}

func pushAccessToProto(a repo.PushAccess) gitv1.PushAccess {
	switch a {
	case repo.PushNobody:
		return gitv1.PushAccess_PUSH_ACCESS_NOBODY
	case repo.PushMaintain:
		return gitv1.PushAccess_PUSH_ACCESS_MAINTAIN
	case repo.PushWrite:
		return gitv1.PushAccess_PUSH_ACCESS_WRITE
	default:
		return gitv1.PushAccess_PUSH_ACCESS_UNSPECIFIED
	}
}

// mergeAccessFromProto maps an unknown or unset value to "", as
// pushAccessFromProto does.
func mergeAccessFromProto(a gitv1.MergeAccess) repo.MergeAccess {
	switch a {
	case gitv1.MergeAccess_MERGE_ACCESS_MAINTAIN:
		return repo.MergeMaintain
	case gitv1.MergeAccess_MERGE_ACCESS_WRITE:
		return repo.MergeWrite
	default:
		return ""
	}
}

func mergeAccessToProto(a repo.MergeAccess) gitv1.MergeAccess {
	switch a {
	case repo.MergeMaintain:
		return gitv1.MergeAccess_MERGE_ACCESS_MAINTAIN
	case repo.MergeWrite:
		return gitv1.MergeAccess_MERGE_ACCESS_WRITE
	default:
		return gitv1.MergeAccess_MERGE_ACCESS_UNSPECIFIED
	}
}
