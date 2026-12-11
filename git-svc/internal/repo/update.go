package repo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrDefaultBranchMissing means an update names a default branch that does
// not exist in a repository that has branches. Nothing changed.
var ErrDefaultBranchMissing = errors.New("the default branch does not exist")

const (
	// The row stays locked until the transaction ends, so two updates of one
	// repository do not interleave their HEAD changes. FOR NO KEY UPDATE, as
	// the protected-branch rules' foreign key only needs a key share.
	getForUpdateSQL = `
SELECT ` + columns + `
FROM git_svc.repositories
WHERE id = $1 AND deleted_at IS NULL
FOR NO KEY UPDATE`

	updateSQL = `
UPDATE git_svc.repositories
SET default_branch = $2, description = $3, updated_at = now()
WHERE id = $1
RETURNING updated_at`
)

// UpdateParams is the input of Update. A nil field is left as it is.
type UpdateParams struct {
	ID            uuid.UUID
	DefaultBranch *string
	Description   *string // "" clears the description
}

// Update changes the metadata of the live repository p.ID and returns it.
//
// A new default branch moves HEAD too. In a repository that has branches it
// must be one of them, or Update returns ErrDefaultBranchMissing: a clone
// must not get a HEAD that points nowhere. In a repository without branches
// any valid name is taken, as in Create; the first push to it makes it real.
//
// A default branch equal to the current one sets HEAD again, which repairs
// a HEAD that no longer matches the row; the row is not changed for it.
//
// updated_at changes only when a value does. No event is written: no
// service follows metadata changes yet.
func (s *Service) Update(ctx context.Context, p UpdateParams) (Repository, error) {
	if p.DefaultBranch != nil {
		if err := ValidateBranch(*p.DefaultBranch); err != nil {
			return Repository{}, err
		}
	}
	if p.Description != nil {
		if err := ValidateDescription(*p.Description); err != nil {
			return Repository{}, err
		}
	}

	var (
		r       Repository
		oldHead string // the default branch before, when HEAD was moved
	)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		if r, err = scanRepository(tx.QueryRow(ctx, getForUpdateSQL, p.ID)); err != nil {
			return err
		}
		branch, description := r.DefaultBranch, r.Description
		if p.DefaultBranch != nil {
			branch = *p.DefaultBranch
		}
		if p.Description != nil {
			description = *p.Description
		}
		if p.DefaultBranch != nil && branch == r.DefaultBranch {
			// Saving the current default branch again points HEAD at it
			// again: the repair when restoreHead failed. symbolic-ref is
			// idempotent, and the row is not touched for it.
			if err := s.store.SetHead(ctx, p.ID, branch); err != nil {
				return err
			}
		}
		if branch == r.DefaultBranch && description == r.Description {
			return nil // nothing changes in the row, updated_at included
		}

		if branch != r.DefaultBranch {
			b, err := s.store.CheckBranch(ctx, p.ID, branch)
			if err != nil {
				return err
			}
			if b.Any && !b.Exists {
				return ErrDefaultBranchMissing
			}
			// Disk first, under the row's lock; undone below if the row is
			// not updated.
			if err := s.store.SetHead(ctx, p.ID, branch); err != nil {
				return err
			}
			oldHead = r.DefaultBranch
		}
		if err := tx.QueryRow(ctx, updateSQL, p.ID, branch, description).Scan(&r.UpdatedAt); err != nil {
			return fmt.Errorf("update repository: %w", err)
		}
		r.DefaultBranch, r.Description = branch, description
		return nil
	})
	if err != nil {
		if oldHead != "" {
			s.restoreHead(ctx, p.ID, oldHead)
		}
		return Repository{}, fmt.Errorf("update repository %s: %w", p.ID, err)
	}
	return r, nil
}

// restoreHead points HEAD back to the default branch in the row, after an
// update moved HEAD but could not change the row. If that fails too, HEAD
// and the row disagree: the error is logged, with the repair, which is an
// UpdateRepository that sets the same default branch again.
func (s *Service) restoreHead(ctx context.Context, id uuid.UUID, branch string) {
	if err := s.store.SetHead(context.WithoutCancel(ctx), id, branch); err != nil {
		s.log.ErrorContext(ctx, "HEAD no longer matches the default branch in the database; repair it with UpdateRepository setting default_branch to the same value",
			slog.String("repository_id", id.String()), slog.String("default_branch", branch), slog.String("err", err.Error()))
	}
}
