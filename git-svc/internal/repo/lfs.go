package repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/google/uuid"

	"github.com/git2-project/git2-codeplane/git-svc/internal/storage"
)

// Git LFS objects for backups and restores (ADR 0015, ADR 0019). Git
// bundles hold Git objects only, so BundleService copies each repository's
// LFS objects next to its bundle.

// LFSObject is one complete LFS object of a repository.
type LFSObject = storage.LFSObject

// ListLFSParams is the input of ListLFSObjects.
type ListLFSParams struct {
	RepositoryID uuid.UUID
	PageSize     int32  // 0 means the default page size of ListAll
	PageToken    string // empty for the first page
}

// LFSPage is one page of ListLFSObjects.
type LFSPage struct {
	Objects       []LFSObject
	NextPageToken string // empty on the last page
}

// lfsCursor is the position after the last object of a ListLFSObjects page,
// which is sorted by OID.
type lfsCursor struct {
	Repo uuid.UUID `json:"r"` // the token is only valid for this repository
	OID  string    `json:"l"`
}

// ParseOID checks an LFS object ID: the SHA-256 of the content as 64
// lowercase hex characters, as git-lfs writes it. field names the input in
// the error.
func ParseOID(field, s string) (string, error) {
	switch {
	case s == "":
		return "", invalid(field, "is required")
	case !storage.ValidOID(s):
		return "", invalid(field, "must be 64 lowercase hex characters (SHA-256)")
	}
	return s, nil
}

// ListLFSObjects returns one page of the LFS objects of the live repository
// p.RepositoryID, sorted by OID, with the paging rules of ListAll. Only
// complete objects are listed. A repository without LFS objects gives an
// empty page.
func (s *Service) ListLFSObjects(ctx context.Context, p ListLFSParams) (LFSPage, error) {
	size, err := pageSize(p.PageSize, defaultAllPageSize, maxAllPageSize)
	if err != nil {
		return LFSPage{}, err
	}
	after := ""
	if p.PageToken != "" {
		var c lfsCursor
		if err := DecodePageToken(p.PageToken, &c); err != nil || !storage.ValidOID(c.OID) {
			return LFSPage{}, invalid("page_token", "is invalid")
		}
		if c.Repo != p.RepositoryID {
			return LFSPage{}, invalid("page_token", "was issued for a different repository_id")
		}
		after = c.OID
	}
	if _, err := s.Get(ctx, p.RepositoryID); err != nil {
		return LFSPage{}, err
	}

	objects, more, err := s.store.ListLFSObjects(p.RepositoryID, after, size)
	if err != nil {
		return LFSPage{}, s.lfsError(p.RepositoryID, "list LFS objects", err)
	}
	page := LFSPage{Objects: objects}
	if more && len(objects) > 0 {
		page.NextPageToken = EncodePageToken(lfsCursor{Repo: p.RepositoryID, OID: objects[len(objects)-1].OID})
	}
	return page, nil
}

// OpenLFSObject opens the LFS object oid of the live repository id for
// reading and returns its size. The caller closes it.
//
// A missing repository gives ErrNotFound. A live repository without the
// object gives ErrLFSObjectMissing: the object store lost something a
// pointer may need, and a backup must not skip it quietly.
func (s *Service) OpenLFSObject(ctx context.Context, id uuid.UUID, oid string) (io.ReadCloser, int64, error) {
	if _, err := s.Get(ctx, id); err != nil {
		return nil, 0, err
	}
	f, size, err := s.store.OpenLFSObject(id, oid)
	if errors.Is(err, storage.ErrLFSObjectNotFound) {
		return nil, 0, fmt.Errorf("open LFS object %s of %s: %w", oid, id, ErrLFSObjectMissing)
	}
	if err != nil {
		return nil, 0, s.lfsError(id, "open LFS object", err)
	}
	return f, size, nil
}

// PutLFSObject stores the LFS object oid, of size bytes, in the live
// repository id from r, for a restore. The repository must have its files,
// so RestoreBundle runs first.
//
// It returns ErrNotFound for no live repository, ErrNoFiles if the
// repository has no files, and ErrLFSObjectExists if the object is already
// there; then r is not read and nothing changes. A size over the LFS limit
// gives a *LFSTooLargeError before r is read. Content that does not match
// oid or size gives a *ValidationError for "data". Nothing is kept on any
// error. A restore writes no event and runs no hooks.
func (s *Service) PutLFSObject(ctx context.Context, id uuid.UUID, oid string, size int64, r io.Reader) error {
	if size < 0 {
		return invalid("size_bytes", "must not be negative")
	}
	if _, err := s.Get(ctx, id); err != nil {
		return err
	}
	err := s.store.PutLFSObject(ctx, id, oid, size, r)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, storage.ErrLFSObjectExists):
		return fmt.Errorf("put LFS object %s of %s: %w", oid, id, ErrLFSObjectExists)
	case errors.Is(err, storage.ErrTooLarge):
		s.log.WarnContext(ctx, "LFS object over the limit",
			slog.String("repository_id", id.String()), slog.Int64("limit_bytes", s.store.MaxLFSObjectSize()))
		return &LFSTooLargeError{Limit: s.store.MaxLFSObjectSize()}
	case errors.Is(err, storage.ErrLFSSizeMismatch):
		return invalid("data", "does not have size_bytes bytes")
	case errors.Is(err, storage.ErrLFSHashMismatch):
		return invalid("data", "does not match oid (SHA-256)")
	}
	return s.lfsError(id, "put LFS object", err)
}

// lfsError maps a storage error about a repository's files: trashed is
// ErrNotFound, as the delete committed after the row was read, and no files
// is ErrNoFiles.
func (s *Service) lfsError(id uuid.UUID, what string, err error) error {
	switch {
	case errors.Is(err, storage.ErrTrashed):
		return fmt.Errorf("%s of %s: %w", what, id, ErrNotFound)
	case errors.Is(err, storage.ErrNoFiles):
		return fmt.Errorf("%s of %s: %w", what, id, ErrNoFiles)
	}
	return fmt.Errorf("%s of %s: %w", what, id, err)
}
