package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Level is a user's level on a repository, as dash-api's repository access
// computes it (repo-access v0): read < write < maintain. git-svc does not
// know users; the gateway sends the pusher's level with each push (ADR 0018).
type Level int

// The repository levels, lowest first.
const (
	LevelRead Level = iota + 1
	LevelWrite
	LevelMaintain
)

// ParseLevel parses a level as the gateway sends it: "read", "write" or
// "maintain".
func ParseLevel(s string) (Level, error) {
	switch s {
	case "read":
		return LevelRead, nil
	case "write":
		return LevelWrite, nil
	case "maintain":
		return LevelMaintain, nil
	}
	return 0, invalid("level", `must be "read", "write" or "maintain"`)
}

// PushAccess says who may push directly to a protected branch.
type PushAccess string

// The values of PushAccess, as stored in git_svc.protected_branches.
const (
	PushNobody   PushAccess = "nobody"
	PushMaintain PushAccess = "maintain"
	PushWrite    PushAccess = "write"
)

// Allows reports whether a user with level l may push directly.
func (a PushAccess) Allows(l Level) bool {
	switch a {
	case PushWrite:
		return l >= LevelWrite
	case PushMaintain:
		return l >= LevelMaintain
	default:
		return false
	}
}

// MergeAccess says who may merge into a protected branch. Only dash-api
// applies it; git-svc stores it next to the push rule (ADR 0018).
type MergeAccess string

// The values of MergeAccess, as stored in git_svc.protected_branches.
const (
	MergeMaintain MergeAccess = "maintain"
	MergeWrite    MergeAccess = "write"
)

// Limits of branch protection (ADR 0018).
const (
	// MaxBranchProtections is the most rules one repository may have.
	MaxBranchProtections = 100
	// MaxRequiredApprovals is the most approvals a rule may require.
	MaxRequiredApprovals = 10
)

// ErrProtectionNotFound means the branch has no protection rule.
var ErrProtectionNotFound = errors.New("branch protection not found")

// ErrTooManyProtections means a new rule would take the repository past
// MaxBranchProtections. Nothing changed.
var ErrTooManyProtections = errors.New("too many protected branches")

// BranchProtection is the rule of one protected branch.
type BranchProtection struct {
	Branch            string // without "refs/heads/"
	PushAccess        PushAccess
	MergeAccess       MergeAccess
	RequiredApprovals int
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// validate checks a rule before it is stored.
func (p BranchProtection) validate() error {
	if err := ValidateRefName("branch", p.Branch); err != nil {
		return err
	}
	switch p.PushAccess {
	case PushNobody, PushMaintain, PushWrite:
	default:
		return invalid("push_access", "must be set")
	}
	switch p.MergeAccess {
	case MergeMaintain, MergeWrite:
	default:
		return invalid("merge_access", "must be set")
	}
	if p.RequiredApprovals < 0 || p.RequiredApprovals > MaxRequiredApprovals {
		return invalid("required_approvals", fmt.Sprintf("must be between 0 and %d", MaxRequiredApprovals))
	}
	return nil
}

// protectionColumns are the rule columns, in the order scanProtection reads
// them.
const protectionColumns = `p.branch, p.push_access, p.merge_access, p.required_approvals, p.created_at, p.updated_at`

const (
	// The repository's row is locked, so that two calls cannot both add the
	// 100th rule, and a delete waits until the rule is stored. FOR NO KEY
	// UPDATE does not block the foreign key check of the insert.
	lockRepositorySQL = `
SELECT 1 FROM git_svc.repositories
WHERE id = $1 AND deleted_at IS NULL
FOR NO KEY UPDATE`

	countProtectionsSQL = `
SELECT count(*), coalesce(bool_or(branch = $2), false)
FROM git_svc.protected_branches
WHERE repository_id = $1`

	upsertProtectionSQL = `
INSERT INTO git_svc.protected_branches (repository_id, branch, push_access, merge_access, required_approvals)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (repository_id, branch) DO UPDATE
SET push_access = EXCLUDED.push_access,
    merge_access = EXCLUDED.merge_access,
    required_approvals = EXCLUDED.required_approvals,
    updated_at = now()
RETURNING created_at, updated_at`

	// The repository's row tells "no repository" (no row) from "no rule"
	// (a row of NULLs) in one round trip.
	getProtectionSQL = `
SELECT ` + protectionColumns + `
FROM git_svc.repositories r
LEFT JOIN git_svc.protected_branches p ON p.repository_id = r.id AND p.branch = $2
WHERE r.id = $1 AND r.deleted_at IS NULL`

	// COLLATE "C" sorts by bytes, as ListBranches does.
	listProtectionsSQL = `
SELECT ` + protectionColumns + `
FROM git_svc.repositories r
LEFT JOIN git_svc.protected_branches p ON p.repository_id = r.id
WHERE r.id = $1 AND r.deleted_at IS NULL
ORDER BY p.branch COLLATE "C"`

	deleteProtectionSQL = `
DELETE FROM git_svc.protected_branches p
USING git_svc.repositories r
WHERE p.repository_id = $1 AND p.branch = $2
  AND r.id = p.repository_id AND r.deleted_at IS NULL`
)

// SetBranchProtection creates or replaces the rule of p.Branch in the live
// repository id. created is true when the branch had no rule. A new rule
// beyond MaxBranchProtections is ErrTooManyProtections; replacing a rule is
// always allowed. The branch need not exist.
func (s *Service) SetBranchProtection(ctx context.Context, id uuid.UUID, p BranchProtection) (_ BranchProtection, created bool, err error) {
	if err := p.validate(); err != nil {
		return BranchProtection{}, false, err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var one int
		if err := tx.QueryRow(ctx, lockRepositorySQL, id).Scan(&one); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return fmt.Errorf("lock repository: %w", err)
		}
		var (
			count  int
			exists bool
		)
		if err := tx.QueryRow(ctx, countProtectionsSQL, id, p.Branch).Scan(&count, &exists); err != nil {
			return fmt.Errorf("count rules: %w", err)
		}
		if !exists && count >= MaxBranchProtections {
			return ErrTooManyProtections
		}
		created = !exists
		return tx.QueryRow(ctx, upsertProtectionSQL, id, p.Branch, string(p.PushAccess), string(p.MergeAccess), p.RequiredApprovals).
			Scan(&p.CreatedAt, &p.UpdatedAt)
	})
	if err != nil {
		return BranchProtection{}, false, fmt.Errorf("set protection of branch in repository %s: %w", id, err)
	}
	return p, created, nil
}

// GetBranchProtection returns the rule of branch in the live repository id:
// ErrNotFound for no such repository, ErrProtectionNotFound for a branch
// without a rule.
func (s *Service) GetBranchProtection(ctx context.Context, id uuid.UUID, branch string) (BranchProtection, error) {
	if err := ValidateRefName("branch", branch); err != nil {
		return BranchProtection{}, err
	}
	p, ok, err := scanProtection(s.pool.QueryRow(ctx, getProtectionSQL, id, branch))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return BranchProtection{}, fmt.Errorf("get branch protection: %w", ErrNotFound)
	case err != nil:
		return BranchProtection{}, fmt.Errorf("get branch protection in repository %s: %w", id, err)
	case !ok:
		return BranchProtection{}, ErrProtectionNotFound
	}
	return p, nil
}

// ListBranchProtections returns every rule of the live repository id, by
// branch name in byte order. There are at most MaxBranchProtections.
func (s *Service) ListBranchProtections(ctx context.Context, id uuid.UUID) ([]BranchProtection, error) {
	rows, err := s.pool.Query(ctx, listProtectionsSQL, id)
	if err != nil {
		return nil, fmt.Errorf("list branch protections of repository %s: %w", id, err)
	}
	found := false
	rules, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*BranchProtection, error) {
		found = true
		p, ok, err := scanProtection(row)
		if err != nil || !ok {
			return nil, err
		}
		return &p, nil
	})
	if err != nil {
		return nil, fmt.Errorf("list branch protections of repository %s: %w", id, err)
	}
	if !found {
		return nil, fmt.Errorf("list branch protections: %w", ErrNotFound)
	}
	out := make([]BranchProtection, 0, len(rules))
	for _, p := range rules {
		if p != nil {
			out = append(out, *p)
		}
	}
	return out, nil
}

// DeleteBranchProtection removes the rule of branch in the live repository
// id: ErrNotFound for no such repository, ErrProtectionNotFound for a
// branch without a rule.
func (s *Service) DeleteBranchProtection(ctx context.Context, id uuid.UUID, branch string) error {
	if err := ValidateRefName("branch", branch); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, deleteProtectionSQL, id, branch)
	if err != nil {
		return fmt.Errorf("delete branch protection in repository %s: %w", id, err)
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	if _, err := s.Get(ctx, id); err != nil {
		return err
	}
	return ErrProtectionNotFound
}

// scanProtection reads one row of protectionColumns. ok is false for the
// row of NULLs of a repository without a (matching) rule.
func scanProtection(row pgx.Row) (p BranchProtection, ok bool, err error) {
	var (
		branch, push, merge *string
		approvals           *int16
		created, updated    *time.Time
	)
	if err := row.Scan(&branch, &push, &merge, &approvals, &created, &updated); err != nil {
		return BranchProtection{}, false, err
	}
	if branch == nil {
		return BranchProtection{}, false, nil
	}
	return BranchProtection{
		Branch:            *branch,
		PushAccess:        PushAccess(*push),
		MergeAccess:       MergeAccess(*merge),
		RequiredApprovals: int(*approvals),
		CreatedAt:         *created,
		UpdatedAt:         *updated,
	}, true, nil
}
